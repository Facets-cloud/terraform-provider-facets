package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	testIssuer = "https://container.googleapis.com/v1/projects/p/locations/l/clusters/c"
	testJWKS   = testIssuer + "/jwks"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// readIdentity reads the data source against a cluster whose issuer is issuer.
// public answers requests to public URLs; nil means the network is unreachable.
func readIdentity(t *testing.T, issuer string, public func(url string) (int, string)) (actionsIdentityModel, diag.Diagnostics) {
	t.Helper()
	ctx := context.Background()
	cluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		// GKE's in-cluster document names a private address.
		_ = json.NewEncoder(w).Encode(discoveryDocument{Issuer: issuer, JWKSURI: "https://10.0.0.2:443/openid/v1/jwks"})
	}))
	t.Cleanup(cluster.Close)

	d := &ActionsIdentityDataSource{
		clusterClient: func() (*http.Client, string, error) { return cluster.Client(), cluster.URL, nil },
		publicClient: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if public == nil {
				return nil, fmt.Errorf("no route to host")
			}
			code, body := public(r.URL.String())
			return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
	}
	var sch datasource.SchemaResponse
	d.Schema(ctx, datasource.SchemaRequest{}, &sch)
	resp := datasource.ReadResponse{State: tfsdk.State{
		Schema: sch.Schema,
		Raw:    tftypes.NewValue(sch.Schema.Type().TerraformType(ctx), nil),
	}}
	d.Read(ctx, datasource.ReadRequest{}, &resp)
	var m actionsIdentityModel
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Get(ctx, &m)...)
	}
	return m, resp.Diagnostics
}

func serveDoc(issuer, jwks string) func(string) (int, string) {
	return func(url string) (int, string) {
		if url != testIssuer+"/.well-known/openid-configuration" {
			return 404, ""
		}
		return 200, fmt.Sprintf(`{"issuer":%q,"jwks_uri":%q}`, issuer, jwks)
	}
}

func setIdentityEnv(t *testing.T) {
	t.Setenv(envActionsSAName, "acme-actions")
	t.Setenv(envActionsNamespace, "tekton-pipelines")
	t.Setenv(envActionsAWSRoleARN, "")
}

func TestActionsIdentity_PublicIssuer(t *testing.T) {
	setIdentityEnv(t)
	m, diags := readIdentity(t, testIssuer, serveDoc(testIssuer, testJWKS))
	if len(diags) != 0 {
		t.Fatalf("diagnostics: %v", diags)
	}
	for name, got := range map[string][2]string{
		"issuer":     {m.Issuer.ValueString(), testIssuer},
		"subject":    {m.Subject.ValueString(), "system:serviceaccount:tekton-pipelines:acme-actions"},
		"audience":   {m.Audience.ValueString(), tekton.ActionTokenAudience},
		"token_path": {m.TokenPath.ValueString(), tekton.ActionTokenPath},
		"jwks_uri":   {m.JWKSURI.ValueString(), testJWKS},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %q, want %q", name, got[0], got[1])
		}
	}
	if !m.AWSRoleARN.IsNull() {
		t.Errorf("aws_role_arn = %s, want null", m.AWSRoleARN)
	}

	t.Setenv(envActionsAWSRoleARN, "arn:aws:iam::1:role/actions")
	m, _ = readIdentity(t, testIssuer, serveDoc(testIssuer, testJWKS))
	if m.AWSRoleARN.ValueString() != "arn:aws:iam::1:role/actions" {
		t.Errorf("aws_role_arn = %s", m.AWSRoleARN)
	}
}

func TestActionsIdentity_Fails(t *testing.T) {
	for _, tc := range []struct{ name, issuer, documentIssuer, want string }{
		{"mismatch", testIssuer, "https://other.example.com", "Token issuer mismatch"},
		{"trailing slash is a mismatch", testIssuer, testIssuer + "/", "Token issuer mismatch"},
		{"shared", "https://api.vultr.com/v2/oidc", "", "Token issuer is shared between clusters"},
		{"no issuer", "", "", "Could not read the cluster's token issuer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setIdentityEnv(t)
			_, diags := readIdentity(t, tc.issuer, serveDoc(tc.documentIssuer, testJWKS))
			if !diags.HasError() || diags.Errors()[0].Summary() != tc.want {
				t.Errorf("diagnostics = %v, want error %q", diags, tc.want)
			}
		})
	}
}

func TestActionsIdentity_NotPublicWarns(t *testing.T) {
	for _, tc := range []struct {
		name, issuer string
		public       func(string) (int, string)
	}{
		{"cluster name", "https://kubernetes.default.svc.cluster.local", nil},
		{"private address", "https://10.1.2.3", nil},
		{"unreachable", testIssuer, nil},
		{"not found", testIssuer, func(string) (int, string) { return 404, "" }},
		{"not a document", testIssuer, func(string) (int, string) { return 200, "<html>" }},
		{"private keys", testIssuer, serveDoc(testIssuer, "https://10.0.0.2:443/openid/v1/jwks")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setIdentityEnv(t)
			m, diags := readIdentity(t, tc.issuer, tc.public)
			if diags.HasError() || diags.WarningsCount() != 1 {
				t.Fatalf("diagnostics = %v, want one warning", diags)
			}
			detail := diags.Warnings()[0].Detail()
			if !strings.Contains(detail, "AWS and Azure") {
				t.Errorf("warning does not name the clouds: %s", detail)
			}
			if !m.JWKSURI.IsNull() || m.Issuer.ValueString() != tc.issuer {
				t.Errorf("jwks_uri = %s, issuer = %s", m.JWKSURI, m.Issuer)
			}
		})
	}
}

func TestActionsIdentity_EnvRequired(t *testing.T) {
	for _, tc := range []struct{ env, value string }{
		{envActionsSAName, ""},
		{envActionsNamespace, ""},
		{envActionsSAName, "a:b"},
		{envActionsNamespace, "a:b"},
	} {
		t.Run(tc.env+"="+tc.value, func(t *testing.T) {
			setIdentityEnv(t)
			t.Setenv(tc.env, tc.value)
			_, diags := readIdentity(t, testIssuer, serveDoc(testIssuer, testJWKS))
			if !diags.HasError() || !strings.Contains(diags.Errors()[0].Detail(), tc.env) {
				t.Errorf("diagnostics = %v, want an error naming %s", diags, tc.env)
			}
		})
	}
}
