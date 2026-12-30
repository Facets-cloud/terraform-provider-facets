package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/facets-cloud/terraform-provider-facets/internal/k8s"
	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// actionsIdentityTypeSuffix is the data source's name after "facets".
const actionsIdentityTypeSuffix = "_actions_identity"

// Set by the control plane on every release. The provider cannot look the
// service account up itself: release pods may not read service accounts in the
// actions namespace.
const (
	envActionsSAName     = "FACETS_ACTIONS_SA_NAME"
	envActionsNamespace  = "FACETS_ACTIONS_NAMESPACE"
	envActionsAWSRoleARN = "FACETS_ACTIONS_AWS_ROLE_ARN"
)

const (
	discoveryPath     = "/.well-known/openid-configuration"
	discoveryTimeout  = 15 * time.Second
	discoveryMaxBytes = 1 << 20
)

// sharedIssuers are issuers that several clusters use. Any of those clusters
// could mint a token with our subject, so a trust on one is unsafe.
var sharedIssuers = []string{
	"https://api.vultr.com/v2/oidc",
}

var _ datasource.DataSource = &ActionsIdentityDataSource{}

func NewActionsIdentityDataSource() datasource.DataSource {
	return &ActionsIdentityDataSource{clusterClient: k8s.GetHTTPClient, publicClient: http.DefaultClient}
}

// ActionsIdentityDataSource describes the OIDC identity that action pods hold,
// in cloud-neutral terms, for modules to build their cloud's trust from.
type ActionsIdentityDataSource struct {
	// Test seams.
	clusterClient func() (*http.Client, string, error)
	publicClient  *http.Client
}

type actionsIdentityModel struct {
	Issuer     types.String `tfsdk:"issuer"`
	Subject    types.String `tfsdk:"subject"`
	Audience   types.String `tfsdk:"audience"`
	TokenPath  types.String `tfsdk:"token_path"`
	JWKSURI    types.String `tfsdk:"jwks_uri"`
	AWSRoleARN types.String `tfsdk:"aws_role_arn"`
}

func (d *ActionsIdentityDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + actionsIdentityTypeSuffix
}

func (d *ActionsIdentityDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The OIDC identity Facets actions run as. A module builds its own cloud's trust " +
			"from these values, so an action can call that cloud without a stored key. Takes no arguments " +
			"and creates nothing.",
		Attributes: map[string]schema.Attribute{
			"issuer": schema.StringAttribute{
				Description: "Token issuer (`iss`) of the control plane's cluster",
				Computed:    true,
			},
			"subject": schema.StringAttribute{
				Description: "Token subject (`sub`): system:serviceaccount:<namespace>:<name>. Every action " +
					"of the control plane, in every environment, has this subject.",
				Computed: true,
			},
			"audience": schema.StringAttribute{
				Description: "Audience (`aud`) of the token at token_path",
				Computed:    true,
			},
			"token_path": schema.StringAttribute{
				Description: "Path of the token file in every action step",
				Computed:    true,
			},
			"jwks_uri": schema.StringAttribute{
				Description: "Public URL of the issuer's signing keys. Null when the issuer is not public.",
				Computed:    true,
			},
			"aws_role_arn": schema.StringAttribute{
				Description: "AWS role the actions service account holds. Null unless the control plane " +
					"runs on AWS and publishes one.",
				Computed: true,
			},
		},
	}
}

func (d *ActionsIdentityDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	subject, err := actionsSubject()
	if err != nil {
		resp.Diagnostics.AddError("Actions identity not available", err.Error())
		return
	}

	issuer, err := d.clusterIssuer(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Could not read the cluster's token issuer", err.Error())
		return
	}
	for _, shared := range sharedIssuers {
		if strings.EqualFold(strings.TrimSuffix(issuer, "/"), shared) {
			resp.Diagnostics.AddError("Token issuer is shared between clusters",
				fmt.Sprintf("The cluster's issuer %s is used by other clusters too, and any of them could "+
					"issue a token for %s. A cloud that trusts it would trust them all, so keyless access is not "+
					"possible from this control plane. Options: run the control plane on a cluster with its own "+
					"public issuer (EKS and GKE have one), or see the legacy section of the facets_actions "+
					"documentation.", issuer, subject))
			return
		}
	}

	model := actionsIdentityModel{
		Issuer:     types.StringValue(issuer),
		Subject:    types.StringValue(subject),
		Audience:   types.StringValue(tekton.ActionTokenAudience),
		TokenPath:  types.StringValue(tekton.ActionTokenPath),
		JWKSURI:    types.StringNull(),
		AWSRoleARN: types.StringNull(),
	}
	if arn := strings.TrimSpace(os.Getenv(envActionsAWSRoleARN)); arn != "" {
		model.AWSRoleARN = types.StringValue(arn)
	}

	public, err := d.publicDocument(ctx, issuer)
	switch {
	case err != nil:
		resp.Diagnostics.AddWarning("Token issuer is not public",
			fmt.Sprintf("Could not verify the cluster's issuer from its public URL: %s.\n\n"+
				"AWS and Azure read the signing keys from that URL, so a trust on this issuer will not "+
				"work there. GCP works only if the cluster's keys are uploaded to the workload identity "+
				"pool provider. jwks_uri is null. If the issuer is normally public this may be a "+
				"temporary network failure.", err))
	case public.Issuer != issuer:
		resp.Diagnostics.AddError("Token issuer mismatch",
			fmt.Sprintf("The cluster issues tokens as %q, but the document at %s names %q. No cloud would "+
				"accept the tokens.", issuer, discoveryURL(issuer), public.Issuer))
		return
	default:
		model.JWKSURI = types.StringValue(public.JWKSURI)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &model)...)
}

// actionsSubject builds the subject from what the control plane set. It never
// falls back to a default service account: on a shared control plane that one
// belongs to every tenant.
func actionsSubject() (string, error) {
	name, namespace := os.Getenv(envActionsSAName), os.Getenv(envActionsNamespace)
	for _, v := range []struct{ env, value string }{{envActionsSAName, name}, {envActionsNamespace, namespace}} {
		if v.value == "" {
			return "", fmt.Errorf("%s is not set. The control plane sets it on every release once actions "+
				"have their own service account; this control plane does not support keyless actions yet", v.env)
		}
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return "", fmt.Errorf("%s=%q is not a service account name: %s", envActionsSAName, name, strings.Join(errs, "; "))
	}
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return "", fmt.Errorf("%s=%q is not a namespace: %s", envActionsNamespace, namespace, strings.Join(errs, "; "))
	}
	return "system:serviceaccount:" + namespace + ":" + name, nil
}

type discoveryDocument struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

func discoveryURL(base string) string { return strings.TrimSuffix(base, "/") + discoveryPath }

func (d *ActionsIdentityDataSource) clusterIssuer(ctx context.Context) (string, error) {
	client, host, err := d.clusterClient()
	if err != nil {
		return "", err
	}
	doc, err := fetchDiscovery(ctx, client, discoveryURL(host))
	if err != nil {
		return "", fmt.Errorf("%w. The provider's service account needs the "+
			"system:service-account-issuer-discovery ClusterRole", err)
	}
	if doc.Issuer == "" {
		return "", fmt.Errorf("the cluster's discovery document names no issuer")
	}
	return doc.Issuer, nil
}

// publicDocument fetches the issuer's document as a cloud would. An error means
// the issuer or its keys are not public.
//
// ponytail: this runs inside the cluster, so an internal DNS name that resolves
// from here passes as public. Only private addresses and cluster names are caught;
// a real check needs a vantage point outside.
func (d *ActionsIdentityDataSource) publicDocument(ctx context.Context, issuer string) (*discoveryDocument, error) {
	if err := checkPublicURL(issuer); err != nil {
		return nil, fmt.Errorf("issuer %w", err)
	}
	doc, err := fetchDiscovery(ctx, d.publicClient, discoveryURL(issuer))
	if err != nil {
		return nil, err
	}
	// A wrong issuer is reported as such, whatever its keys look like.
	if doc.Issuer == issuer {
		if err := checkPublicURL(doc.JWKSURI); err != nil {
			return nil, fmt.Errorf("jwks_uri %w", err)
		}
	}
	return doc, nil
}

func checkPublicURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%q is not a URL", raw)
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" || host == "" {
		return fmt.Errorf("%q is not an https URL", raw)
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsPrivate() || !ip.IsGlobalUnicast() {
			return fmt.Errorf("%q is a private address", raw)
		}
		return nil
	}
	if !strings.Contains(host, ".") || strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".local") {
		return fmt.Errorf("%q is a cluster-internal name", raw)
	}
	return nil
}

func fetchDiscovery(ctx context.Context, client *http.Client, target string) (*discoveryDocument, error) {
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned %s", target, resp.Status)
	}
	var doc discoveryDocument
	if err := json.NewDecoder(io.LimitReader(resp.Body, discoveryMaxBytes)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("GET %s returned no valid discovery document: %w", target, err)
	}
	return &doc, nil
}
