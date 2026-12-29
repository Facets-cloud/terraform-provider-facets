package provider

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/facets-cloud/terraform-provider-facets/internal/credentials"
	"github.com/facets-cloud/terraform-provider-facets/internal/k8s"
	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

var (
	_ resource.Resource                = &FacetsScaleActionsResource{}
	_ resource.ResourceWithConfigure   = &FacetsScaleActionsResource{}
	_ resource.ResourceWithImportState = &FacetsScaleActionsResource{}
	_ resource.ResourceWithModifyPlan  = &FacetsScaleActionsResource{}
)

const (
	releaseTypeScaleDown = "scale-down"
	releaseTypeScaleUp   = "scale-up"

	// Must start with "facets-action-creds-": the control plane's release-pod-guard
	// admission policy lets release pods write only Secrets with that prefix. The
	// "scale-" part keeps it apart from facets_actions' Secrets, whose suffix is a
	// bare hex hash and so can never begin with "scale-".
	scaleCredentialsSecretPrefix = credentialsSecretPrefix + "-scale"
)

func NewFacetsScaleActionsResource() resource.Resource {
	return &FacetsScaleActionsResource{
		clientFactory: k8s.GetKubernetesClient,
		credsFromEnv:  credentials.FromEnv,
	}
}

// FacetsScaleActionsResource manages the pair of Tekton Tasks the control plane
// runs itself during SCALE_DOWN and SCALE_UP releases of a CRD-driven
// environment. It finds them by `cluster_id` and tekton.ReleaseTypeLabel.
//
// One resource owns both halves so that a module cannot ship a scale-down
// without a scale-up: both blocks are required, and every operation orders its
// writes so that no failure leaves a scale-down Task without its scale-up.
type FacetsScaleActionsResource struct {
	// Test seams, as on FacetsActionsResource.
	clientFactory func() (dynamic.Interface, error)
	credsFromEnv  func() (map[string]string, error)
}

type FacetsScaleActionsResourceModel struct {
	ID                 types.String `tfsdk:"id"`
	Name               types.String `tfsdk:"name"`
	Description        types.String `tfsdk:"description"`
	FacetsResourceName types.String `tfsdk:"facets_resource_name"`
	FacetsEnvironment  types.Object `tfsdk:"facets_environment"`
	FacetsResource     types.Object `tfsdk:"facets_resource"`
	Namespace          types.String `tfsdk:"namespace"`
	CloudAction        types.Bool   `tfsdk:"cloud_action"`
	Labels             types.Map    `tfsdk:"labels"`
	Credentials        types.Map    `tfsdk:"credentials"`
	ScaleDown          types.Object `tfsdk:"scale_down"`
	ScaleUp            types.Object `tfsdk:"scale_up"`
	ScaleDownTaskName  types.String `tfsdk:"scale_down_task_name"`
	ScaleUpTaskName    types.String `tfsdk:"scale_up_task_name"`
	CredentialsSecret  types.String `tfsdk:"credentials_secret"`
	ExtraAudiences     types.List   `tfsdk:"extra_audiences"`
	TokenMounts        types.Map    `tfsdk:"token_mounts"`
}

// scaleTaskModel is one half of the pair.
type scaleTaskModel struct {
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
	Steps       types.List   `tfsdk:"steps"`
}

func (r *FacetsScaleActionsResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_scale_actions"
}

func (r *FacetsScaleActionsResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a paired scale-down and scale-up for a Facets resource: two Tekton " +
			"Tasks that the control plane runs itself, unattended, during SCALE_DOWN and SCALE_UP " +
			"releases of a CRD-driven environment. It selects them by the `cluster_id` label and the " +
			"reserved `" + tekton.ReleaseTypeLabel + "` label (`" + releaseTypeScaleDown + "` or `" +
			releaseTypeScaleUp + "`), which only this resource sets. Both halves are required, so a " +
			"module cannot ship a scale-down without the scale-up that undoes it.\n\n" +
			"Writing the steps:\n\n" +
			"- **Scale-down must record whatever scale-up needs to restore.** Nothing is passed between " +
			"the two runs, so store it on the workload itself, e.g. the previous replica count in an " +
			"annotation, and have scale-up read it back.\n" +
			"- **Both must be idempotent.** A failed scale is retried by re-running every Task again, " +
			"including those that already succeeded, and a scale-up may run against something that " +
			"was never scaled down.\n" +
			"- **No kubeconfig or cloud login is injected.** The steps run with the Tekton pod's " +
			"service account; to call a cloud they exchange the mounted identity token, exactly as for " +
			"facets_actions.\n" +
			"- There are no params: the control plane passes none.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "Resource identifier, in the form " +
					"<namespace>/<scale_down_task_name>/<scale_up_task_name>",
				Computed: true,
			},
			"name": schema.StringAttribute{
				Description: "Identifies this pair within the Facets resource, e.g. `deployment`; a " +
					"module may declare several. The Task names derive from it, so changing it " +
					"replaces both Tasks. The display names live in the scale_down and scale_up blocks.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
					stringvalidator.LengthAtMost(253),
				},
				PlanModifiers: []planmodifier.String{replaceIdentityString()},
			},
			"description": schema.StringAttribute{
				Description: "Description of the pair. Used for a Task whose block sets no description.",
				Optional:    true,
			},
			"facets_resource_name": schema.StringAttribute{
				Description: "Resource name from the Facets blueprint, used to map the Tasks back to it",
				Required:    true,
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
					stringvalidator.LengthAtMost(253),
				},
				PlanModifiers: []planmodifier.String{replaceIdentityString()},
			},
			"facets_environment": schema.SingleNestedAttribute{
				Description: "Facets-managed environment configuration",
				Required:    true,
				Attributes: map[string]schema.Attribute{
					"unique_name": schema.StringAttribute{
						Description: "Unique name of the Facets-managed environment",
						Required:    true,
						Validators: []validator.String{
							stringvalidator.LengthAtLeast(1),
							stringvalidator.LengthAtMost(253),
						},
					},
				},
				PlanModifiers: []planmodifier.Object{replaceIdentityObject()},
			},
			"facets_resource": schema.SingleNestedAttribute{
				Description: "Resource definition from the blueprint. Only `kind` is used, in labels.",
				Required:    true,
				Attributes: map[string]schema.Attribute{
					"kind": schema.StringAttribute{
						Description: "Resource kind",
						Required:    true,
					},
				},
			},
			"namespace": schema.StringAttribute{
				Description: "Namespace for both Tasks and the credentials Secret. Changing it forces " +
					"replacement, since Kubernetes objects cannot move between namespaces.",
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(tektonPipelinesNamespace),
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"cloud_action": schema.BoolAttribute{
				Description: "Whether the steps mutate cloud infrastructure. Sets the `cloud_action` " +
					"label on both Tasks, with the same meaning as on facets_actions.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"labels": schema.MapAttribute{
				Description: "Extra labels for both Tasks. Merged with the generated ones, which win on " +
					"conflict. Keys and values are sanitized to what Kubernetes accepts. `" +
					tekton.ReleaseTypeLabel + "` is set by the provider and cannot be supplied.",
				Optional:    true,
				ElementType: types.StringType,
				Validators:  []validator.Map{noReservedLabels{}},
			},
			"credentials": schema.MapAttribute{
				Description: "Not recommended for cloud keys: use the facets_actions_identity data source. " +
					"Secret values as name => value, written to one Kubernetes Secret attached to " +
					"every step of both Tasks with envFrom. Same sources, precedence and state caveat " +
					"as facets_actions' `credentials`.",
				Optional:    true,
				Sensitive:   true,
				ElementType: types.StringType,
			},
			"scale_down": scaleTaskAttribute("Scales the resource down. Must record whatever scale_up " +
				"needs to restore it."),
			"scale_up": scaleTaskAttribute("Restores what scale_down recorded. Must be safe to run " +
				"when nothing was scaled down."),
			"scale_down_task_name": schema.StringAttribute{
				Description: "Generated name of the scale-down Task",
				Computed:    true,
			},
			"scale_up_task_name": schema.StringAttribute{
				Description: "Generated name of the scale-up Task",
				Computed:    true,
			},
			"credentials_secret": schema.StringAttribute{
				Description: "Name of the Secret the provider maintains for this pair and attaches to " +
					"every step. The name only -- never the credential values.",
				Computed: true,
			},
			"extra_audiences": extraAudiencesAttribute(),
			"token_mounts":    tokenMountsAttribute(),
		},
	}
}

func scaleTaskAttribute(description string) schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Description: description,
		Required:    true,
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				Description: "Display name of the Task, as shown in Facets",
				Required:    true,
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
					stringvalidator.LengthAtMost(253),
				},
			},
			"description": schema.StringAttribute{
				Description: "Description of what the Task does",
				Optional:    true,
			},
			"steps": actionStepsAttribute(),
		},
	}
}

// An identity attribute feeds the Task names, so changing it means new Tasks;
// Update would otherwise look for Tasks that do not exist. A null prior value is
// exempt: a partial import cannot recover it, and the imported Task names stand.
const replaceIdentityDescription = "Changing this replaces both Tasks."

func replaceIdentityString() planmodifier.String {
	return stringplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
			resp.RequiresReplace = !req.StateValue.IsNull()
		}, replaceIdentityDescription, replaceIdentityDescription)
}

func replaceIdentityObject() planmodifier.Object {
	return objectplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
			resp.RequiresReplace = !req.StateValue.IsNull()
		}, replaceIdentityDescription, replaceIdentityDescription)
}

func (r *FacetsScaleActionsResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	// Nothing to configure; clients are built per operation, as in facets_actions.
}

// ModifyPlan plans token_mounts, so a pair written without them converges.
func (r *FacetsScaleActionsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() { // destroy
		return
	}
	resp.Diagnostics.Append(planTokenMounts(ctx, &resp.Plan)...)
}

func (r *FacetsScaleActionsResource) client() (dynamic.Interface, *tekton.ResourceOperations, error) {
	factory := r.clientFactory
	if factory == nil {
		factory = k8s.GetKubernetesClient
	}
	c, err := factory()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}
	return c, tekton.NewResourceOperations(c), nil
}

// scaleCredentialsSecretName names the one Secret both Tasks share, from the
// same identity the Task names hash.
func scaleCredentialsSecretName(resourceName, envName, name string) string {
	return fmt.Sprintf("%s-%s", scaleCredentialsSecretPrefix,
		tekton.GenerateNames(resourceName, envName, name).TaskName)
}

func scaleActionsID(namespace, downTask, upTask string) string {
	return namespace + "/" + downTask + "/" + upTask
}

func (r *FacetsScaleActionsResource) reconcileCredentials(
	ctx context.Context, ops *tekton.ResourceOperations, m *FacetsScaleActionsResourceModel, soft bool,
) diag.Diagnostics {
	creds, err := resolveCredentials(ctx, m.Credentials, r.credsFromEnv)
	if err != nil {
		var diags diag.Diagnostics
		diags.AddError("Invalid action credentials", err.Error())
		return diags
	}
	return writeCredentialsSecret(ctx, ops, namespaceOrDefault(m.Namespace), m.CredentialsSecret.ValueString(), creds, soft)
}

func (r *FacetsScaleActionsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan FacetsScaleActionsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, ops, err := r.client()
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Kubernetes client", err.Error())
		return
	}

	down, up, creds, diags := r.buildTasks(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	ns := namespaceOrDefault(plan.Namespace)
	secret := plan.CredentialsSecret.ValueString()
	resp.Diagnostics.Append(writeCredentialsSecret(ctx, ops, ns, secret, creds, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// State is not saved on error, so nothing would ever delete what this
	// attempt wrote. The Secret goes only once no Task is left that uses it.
	rollbackSecret := func() {
		if len(creds) == 0 {
			return
		}
		if err := ops.DeleteCredentialsSecret(ctx, ns, secret); err != nil {
			resp.Diagnostics.AddWarning("Credentials Secret not rolled back",
				fmt.Sprintf("Secret %s/%s may be left behind: %s. The next apply adopts it.", ns, secret, err))
		}
	}

	// Scale-up first: a scale-down Task on its own would let the control plane
	// take the workload down with nothing to bring it back.
	if err := ops.CreateResource(ctx, up, actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); err != nil {
		resp.Diagnostics.AddError("Error creating scale-up Task", err.Error())
		rollbackSecret()
		return
	}
	if err := ops.CreateResource(ctx, down, actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); err != nil {
		resp.Diagnostics.AddError("Error creating scale-down Task", err.Error())
		if delErr := ops.DeleteResource(ctx, up.GetNamespace(), up.GetName(),
			actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); delErr != nil {
			resp.Diagnostics.AddWarning("Scale-up Task not rolled back",
				fmt.Sprintf("Task %s/%s may be left behind: %s. The next apply adopts it.",
					up.GetNamespace(), up.GetName(), delErr))
			return
		}
		rollbackSecret()
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *FacetsScaleActionsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state FacetsScaleActionsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	client, ops, err := r.client()
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Kubernetes client", err.Error())
		return
	}

	ns := namespaceOrDefault(state.Namespace)
	clusterID := os.Getenv("CLUSTER_ID")
	var missing, drifted []string
	var mounted map[string]string
	for _, half := range []struct{ name, releaseType string }{
		{state.ScaleDownTaskName.ValueString(), releaseTypeScaleDown},
		{state.ScaleUpTaskName.ValueString(), releaseTypeScaleUp},
	} {
		task, err := client.Resource(actionTaskGVR).Namespace(ns).Get(ctx, half.name, metav1.GetOptions{})
		if err != nil {
			// Anything but NotFound is transient and must retain state.
			if !apierrors.IsNotFound(err) {
				resp.Diagnostics.AddError("Error reading Task",
					fmt.Sprintf("Could not read Task %s/%s: %s", ns, half.name, err))
				return
			}
			missing = append(missing, half.name)
			continue
		}
		// The control plane selects on these labels, so a Task without them is
		// as good as missing to a scale release.
		labels := task.GetLabels()
		if got := labels[tekton.ReleaseTypeLabel]; got != half.releaseType {
			drifted = append(drifted, fmt.Sprintf("%s/%s has %s=%q, want %q",
				ns, half.name, tekton.ReleaseTypeLabel, got, half.releaseType))
		} else if want := tekton.SanitizeLabelValue(clusterID); clusterID != "" && labels["cluster_id"] != want {
			drifted = append(drifted, fmt.Sprintf("%s/%s has cluster_id=%q, want %q",
				ns, half.name, labels["cluster_id"], want))
		}
		// Only what both halves mount counts as mounted.
		tokens := tekton.MountedTokens(task)
		if mounted == nil {
			mounted = tokens
		}
		for p, audience := range mounted {
			if got, ok := tokens[p]; !ok || got != audience {
				delete(mounted, p)
			}
		}
	}
	if len(missing) > 0 || len(drifted) > 0 {
		// Either half missing or mislabelled means the pair is broken. Dropping
		// state makes the next apply create the pair again, adopting what is left.
		// Both missing is an ordinary out-of-band delete and needs no warning.
		if len(missing) < 2 {
			problems := drifted
			for _, name := range missing {
				problems = append(problems, fmt.Sprintf("%s/%s is missing", ns, name))
			}
			resp.Diagnostics.AddWarning("Scale action pair out of sync",
				strings.Join(problems, "\n")+"\n\nThe pair is removed from state and the next apply "+
					"rewrites it. Until then a scale release may run only part of it, or none.")
		}
		resp.State.RemoveResource(ctx)
		return
	}

	tokenMounts, diags := types.MapValueFrom(ctx, types.StringType, mounted)
	resp.Diagnostics.Append(diags...)
	state.TokenMounts = tokenMounts

	// Rotation converges through Read, as for facets_actions.
	resp.Diagnostics.Append(r.reconcileCredentials(ctx, ops, &state, true)...)

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *FacetsScaleActionsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan FacetsScaleActionsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, ops, err := r.client()
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Kubernetes client", err.Error())
		return
	}

	down, up, creds, diags := r.buildTasks(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	ns := namespaceOrDefault(plan.Namespace)
	resp.Diagnostics.Append(writeCredentialsSecret(ctx, ops, ns, plan.CredentialsSecret.ValueString(), creds, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Scale-up first, as in Create. On any failure the prior state is kept, so
	// the next apply retries both.
	if err := ops.UpdateResource(ctx, up, actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); err != nil {
		resp.Diagnostics.AddError("Error updating scale-up Task", err.Error())
		return
	}
	if err := ops.UpdateResource(ctx, down, actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); err != nil {
		resp.Diagnostics.AddError("Error updating scale-down Task", err.Error())
		return
	}

	// With no credentials the Tasks no longer reference the Secret; delete it
	// (after the Tasks, which used it until now) so old credentials don't linger.
	if len(creds) == 0 {
		if err := ops.DeleteCredentialsSecret(ctx, ns, plan.CredentialsSecret.ValueString()); err != nil {
			resp.Diagnostics.AddError("Error deleting stale credentials Secret", err.Error())
			return
		}
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *FacetsScaleActionsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state FacetsScaleActionsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, ops, err := r.client()
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Kubernetes client", err.Error())
		return
	}

	ns := namespaceOrDefault(state.Namespace)

	// Scale-down first, and scale-up only once it is gone, so a failure never
	// leaves a scale-down without its scale-up. The Secret goes last, so Tasks a
	// scale release can still run never lose it. State is kept on error and
	// deletes are idempotent on NotFound, so a retry finishes the job.
	if err := ops.DeleteResource(ctx, ns, state.ScaleDownTaskName.ValueString(),
		actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); err != nil {
		resp.Diagnostics.AddError("Error deleting scale-down Task", err.Error())
		return
	}
	if err := ops.DeleteResource(ctx, ns, state.ScaleUpTaskName.ValueString(),
		actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); err != nil {
		resp.Diagnostics.AddError("Error deleting scale-up Task", err.Error())
		return
	}
	if err := ops.DeleteCredentialsSecret(ctx, ns, state.CredentialsSecret.ValueString()); err != nil {
		resp.Diagnostics.AddError("Error deleting credentials Secret", err.Error())
	}
}

// ImportState accepts "<namespace>/<scale-down-task>/<scale-up-task>" (the id)
// or "<scale-down-task>/<scale-up-task>" in the default namespace.
//
// As with facets_actions the import is partial: `name`, facets_resource_name
// and facets_environment are hashed into the Task names and the labels hold
// only sanitized copies, so they must come from configuration. Taking one from
// a label would force a replace whenever sanitization had changed it.
func (r *FacetsScaleActionsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) == 2 {
		parts = append([]string{tektonPipelinesNamespace}, parts...)
	}
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		resp.Diagnostics.AddError("Invalid import ID",
			`Expected "<namespace>/<scale-down-task>/<scale-up-task>" or "<scale-down-task>/<scale-up-task>", got `+req.ID)
		return
	}
	namespace, downName, upName := parts[0], parts[1], parts[2]

	client, _, err := r.client()
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Kubernetes client", err.Error())
		return
	}

	var first map[string]string
	for _, want := range []struct{ name, releaseType string }{
		{downName, releaseTypeScaleDown},
		{upName, releaseTypeScaleUp},
	} {
		task, err := client.Resource(actionTaskGVR).Namespace(namespace).Get(ctx, want.name, metav1.GetOptions{})
		if err != nil {
			resp.Diagnostics.AddError("Error importing resource",
				fmt.Sprintf("Could not find Task %s/%s: %s", namespace, want.name, err))
			return
		}
		labels, _, _ := unstructured.NestedStringMap(task.Object, "metadata", "labels")
		// Catches a swapped ID, which would otherwise import silently and run
		// the halves the wrong way round.
		if labels[tekton.ReleaseTypeLabel] != want.releaseType {
			resp.Diagnostics.AddError("Error importing resource",
				fmt.Sprintf("Task %s/%s has %s=%q, expected %q", namespace, want.name,
					tekton.ReleaseTypeLabel, labels[tekton.ReleaseTypeLabel], want.releaseType))
			return
		}
		if first == nil {
			first = labels
			continue
		}
		// Two halves of different pairs would import cleanly and then never
		// match the names the configuration derives.
		for _, k := range []string{"resource_name", "environment_unique_name"} {
			if labels[k] != first[k] {
				resp.Diagnostics.AddError("Error importing resource",
					fmt.Sprintf("Tasks %s and %s belong to different pairs: %s is %q and %q",
						downName, upName, k, first[k], labels[k]))
				return
			}
		}
	}

	// Set per attribute: the remaining fields stay typed nulls, which a zero-value
	// model cannot express for its maps and objects.
	for attr, v := range map[string]interface{}{
		"id":                   scaleActionsID(namespace, downName, upName),
		"namespace":            namespace,
		"scale_down_task_name": downName,
		"scale_up_task_name":   upName,
		"cloud_action":         first["cloud_action"] == "true",
	} {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attr), v)...)
	}

	resp.Diagnostics.AddWarning("Partial import",
		"Imported namespace, the Task names and cloud_action. You must supply name, "+
			"facets_resource_name, facets_environment, facets_resource, scale_down and scale_up in "+
			"configuration: the Tasks do not retain them losslessly. The credentials Secret is not "+
			"tracked until the next apply.")
}

// scaleTaskName names one half of the pair. It is hashed from the stable
// `name`, not the display names, so renaming the text shown in Facets updates
// the Task in place instead of replacing it. The prefix keeps it apart from
// facets_actions' bare-hash names: an action displayed as "<name>-scale-down"
// on the same resource hashes the same input, and CreateResource would adopt
// (overwrite) the other's Task.
func scaleTaskName(resourceName, envName, name, releaseType string) string {
	return releaseType + "-" + tekton.GenerateNames(resourceName, envName, name+"-"+releaseType).TaskName
}

// buildTasks assembles both Tasks, fills in the computed fields on the model and
// returns the resolved credentials.
func (r *FacetsScaleActionsResource) buildTasks(
	ctx context.Context, plan *FacetsScaleActionsResourceModel,
) (down, up *unstructured.Unstructured, creds map[string]string, diags diag.Diagnostics) {
	// The control plane selects scale Tasks by cluster_id; one labelled with the
	// "na" fallback is never run, so a scale release would silently do nothing.
	if os.Getenv("CLUSTER_ID") == "" {
		diags.AddError("CLUSTER_ID not set",
			"facets_scale_actions labels its Tasks with the CLUSTER_ID environment variable, which the "+
				"control plane uses to select them during a scale release. Set CLUSTER_ID to the "+
				"environment's cluster ID.")
		return nil, nil, nil, diags
	}

	var env tekton.FacetsEnvironmentModel
	diags.Append(plan.FacetsEnvironment.As(ctx, &env, basetypes.ObjectAsOptions{})...)
	var res tekton.FacetsResourceModel
	diags.Append(plan.FacetsResource.As(ctx, &res, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return nil, nil, nil, diags
	}

	namespace := namespaceOrDefault(plan.Namespace)
	resourceName := plan.FacetsResourceName.ValueString()
	envName := env.UniqueName.ValueString()
	name := plan.Name.ValueString()

	downName := scaleTaskName(resourceName, envName, name, releaseTypeScaleDown)
	upName := scaleTaskName(resourceName, envName, name, releaseTypeScaleUp)

	plan.Namespace = types.StringValue(namespace)
	plan.ScaleDownTaskName = types.StringValue(downName)
	plan.ScaleUpTaskName = types.StringValue(upName)
	plan.ID = types.StringValue(scaleActionsID(namespace, downName, upName))
	plan.CredentialsSecret = types.StringValue(scaleCredentialsSecretName(resourceName, envName, name))

	customLabels := map[string]string{}
	if !plan.Labels.IsNull() {
		diags.Append(plan.Labels.ElementsAs(ctx, &customLabels, false)...)
		if diags.HasError() {
			return nil, nil, nil, diags
		}
	}

	// Attach the Secret only when credentials exist, as in facets_actions.
	creds, err := resolveCredentials(ctx, plan.Credentials, r.credsFromEnv)
	if err != nil {
		diags.AddError("Invalid action credentials", err.Error())
		return nil, nil, nil, diags
	}
	secretForSteps := ""
	if len(creds) > 0 {
		secretForSteps = plan.CredentialsSecret.ValueString()
	}

	tokens, tokenMounts, d := resolveTokens(ctx, plan.ExtraAudiences)
	diags.Append(d...)
	if diags.HasError() {
		return nil, nil, nil, diags
	}
	plan.TokenMounts = tokenMounts

	build := func(block types.Object, attr, taskName, releaseType string) *unstructured.Unstructured {
		var m scaleTaskModel
		diags.Append(block.As(ctx, &m, basetypes.ObjectAsOptions{})...)
		var steps []tekton.ActionStepModel
		diags.Append(m.Steps.ElementsAs(ctx, &steps, false)...)
		if diags.HasError() {
			return nil
		}
		if len(steps) == 0 {
			diags.AddError("No steps", attr+" must declare at least one step.")
			return nil
		}

		tektonSteps := make([]interface{}, 0, len(steps))
		for _, s := range steps {
			built, err := tekton.BuildActionStep(ctx, s, secretForSteps)
			if err != nil {
				diags.AddError("Invalid step", fmt.Sprintf("%s: %s", attr, err))
				return nil
			}
			tektonSteps = append(tektonSteps, built)
		}

		metadata := tekton.NewResourceMetadata(m.Name.ValueString(), resourceName, res.Kind.ValueString(),
			envName, plan.CloudAction.ValueBool(), customLabels)
		metadata.ReleaseType = releaseType

		description := m.Name.ValueString()
		if d := plan.Description.ValueString(); d != "" {
			description = d
		}
		if d := m.Description.ValueString(); d != "" {
			description = d
		}

		return tekton.BuildTask(tekton.TaskSpec{
			TaskName:    taskName,
			Namespace:   namespace,
			Description: description,
			Labels:      metadata.LabelsAsInterface(),
			Tokens:      tokens,
		}, tektonSteps, []interface{}{})
	}

	down = build(plan.ScaleDown, "scale_down", downName, releaseTypeScaleDown)
	if diags.HasError() {
		return nil, nil, nil, diags
	}
	up = build(plan.ScaleUp, "scale_up", upName, releaseTypeScaleUp)
	if diags.HasError() {
		return nil, nil, nil, diags
	}
	return down, up, creds, diags
}
