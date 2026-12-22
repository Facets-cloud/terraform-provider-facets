package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/facets-cloud/terraform-provider-facets/internal/credentials"
	"github.com/facets-cloud/terraform-provider-facets/internal/k8s"
	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var (
	_ resource.Resource                   = &FacetsActionsResource{}
	_ resource.ResourceWithConfigure      = &FacetsActionsResource{}
	_ resource.ResourceWithImportState    = &FacetsActionsResource{}
	_ resource.ResourceWithModifyPlan     = &FacetsActionsResource{}
	_ resource.ResourceWithValidateConfig = &FacetsActionsResource{}
)

var actionTaskGVR = k8sschema.GroupVersionResource{Group: "tekton.dev", Version: "v1beta1", Resource: "tasks"}

// credentialsSecretPrefix names the Secret holding an environment's action
// credentials.
const credentialsSecretPrefix = "facets-action-creds"

func NewFacetsActionsResource() resource.Resource {
	return &FacetsActionsResource{
		clientFactory: k8s.GetKubernetesClient,
		credsFromEnv:  credentials.FromEnv,
	}
}

// FacetsActionsResource manages a Tekton Task for a Facets action, for any cloud
// or none.
//
// Two things distinguish it from the per-cloud resources it replaces.
//
// It has no provider credential configuration and no cloud-specific code. The
// credentials an action needs are read from the provider process's environment
// and written to a Kubernetes Secret, which every step consumes through envFrom.
// Because envFrom injects a Secret's keys verbatim, the provider never learns
// what any of them mean -- AWS static keys, an assumed-role session, an Azure
// service principal, a managed identity or a GCP service account all travel the
// same path. The module's own script does whatever login its cloud requires.
//
// It creates no StepAction. That object existed only to inject credentials, and
// Tekton forbids `env` on a step carrying a `ref` while StepActionSpec has no
// `envFrom` at all -- so a StepAction cannot do key-agnostic injection under any
// configuration. Dropping it leaves a single object to manage, which removes the
// create-rollback, the two-object drift detection, and the partial-failure states
// that come with keeping a pair in sync.
type FacetsActionsResource struct {
	// clientFactory and credsFromEnv are seams for tests in this package to
	// inject a fake client and a fixed credential set. Not for use elsewhere.
	clientFactory func() (dynamic.Interface, error)
	credsFromEnv  func() (map[string]string, error)
}

type FacetsActionsResourceModel struct {
	ID                 types.String `tfsdk:"id"`
	Name               types.String `tfsdk:"name"`
	Description        types.String `tfsdk:"description"`
	FacetsResourceName types.String `tfsdk:"facets_resource_name"`
	FacetsEnvironment  types.Object `tfsdk:"facets_environment"`
	FacetsResource     types.Object `tfsdk:"facets_resource"`
	Namespace          types.String `tfsdk:"namespace"`
	CloudAction        types.Bool   `tfsdk:"cloud_action"`
	Labels             types.Map    `tfsdk:"labels"`
	Steps              types.List   `tfsdk:"steps"`
	Params             types.List   `tfsdk:"params"`
	TaskName           types.String `tfsdk:"task_name"`
	Credentials        types.Map    `tfsdk:"credentials"`
	CredentialsSecret  types.String `tfsdk:"credentials_secret"`
	Title              types.String `tfsdk:"title"`
	ResultContract     types.String `tfsdk:"result_contract"`
}

func (r *FacetsActionsResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_actions"
}

func (r *FacetsActionsResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a Tekton Task for a Facets action, for any cloud or none.\n\n" +
			"Cloud credentials are not configured here and never pass through Terraform. The provider " +
			"reads them from its own environment (variables prefixed `" + credentials.EnvPrefix + "`), " +
			"writes them to a Kubernetes Secret, and attaches that Secret to every step with `envFrom`, " +
			"so each key arrives as an environment variable under its own name. Nothing sensitive is " +
			"written to Terraform state, the plan file, or the rendered Task.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "Resource identifier, in the form <namespace>/<task_name>",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				Description: "The action's name. With `title` set it is the action's identifier: " +
					"snake_case (" + tekton.ActionNameRule + "), and the key the action is declared " +
					"under in facets.yaml `actions:` to return output. Without `title` (actions written " +
					"before it existed) it is also what Facets shows, and is not checked. Renaming is an " +
					"in-place update.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
					stringvalidator.LengthAtMost(253),
				},
			},
			"title": schema.StringAttribute{
				Description: "What Facets shows for the action, e.g. \"Scale Up\". Setting it makes `name` " +
					"an identifier that must be snake_case, and gives the Task the result plumbing (the `" +
					tekton.ResultName + "` result, `" + tekton.ResultFileEnvVar + "` on every step and the " +
					"name and title annotations). Every new action should set it: an action returns output " +
					"only when declared in facets.yaml `actions:`, and only an action with a title and a " +
					"snake_case name can be. Without it the Task is exactly what provider 1.4 rendered.",
				Optional: true,
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
					stringvalidator.LengthAtMost(253),
				},
			},
			"description": schema.StringAttribute{
				Description: "Description of what the action does",
				Optional:    true,
			},
			"facets_resource_name": schema.StringAttribute{
				Description: "Resource name from the Facets blueprint, used to map the action back to it",
				Required:    true,
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
					stringvalidator.LengthAtMost(253),
				},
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
				Description: "Namespace for the Task and the credentials Secret. Changing it forces " +
					"replacement, since Kubernetes objects cannot move between namespaces.",
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(tektonPipelinesNamespace),
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"cloud_action": schema.BoolAttribute{
				Description: "Whether this action mutates cloud infrastructure. Sets the `cloud_action` " +
					"label, which decides whether Facets requires RUN_CLOUD_ACTION rather than RUN_ACTION. " +
					"Set it true for anything that changes state outside the cluster -- stopping a " +
					"database, scaling a node group -- because the default grants the weaker permission.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"labels": schema.MapAttribute{
				Description: "Extra labels for the Task. Merged with the generated ones, which win on " +
					"conflict. Keys and values are sanitized to what Kubernetes accepts. `" +
					tekton.ReleaseTypeLabel + "` is reserved for facets_scale_actions.",
				Optional:    true,
				ElementType: types.StringType,
				Validators:  []validator.Map{noReservedLabels{}},
			},
			"steps": actionStepsAttribute(),
			"params": schema.ListNestedAttribute{
				Description: "Parameters the action accepts when triggered",
				Optional:    true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name": schema.StringAttribute{
							Description: "Parameter name",
							Required:    true,
							Validators: []validator.String{
								stringvalidator.LengthAtLeast(1),
								stringvalidator.LengthAtMost(253),
							},
						},
						"type": schema.StringAttribute{
							Description: "Parameter type",
							Required:    true,
							Validators: []validator.String{
								stringvalidator.OneOf("string", "array", "object"),
							},
						},
					},
				},
			},
			"task_name": schema.StringAttribute{
				Description: "Name of the Task, chosen when the action is created and never changed " +
					"afterwards: a hash of resource kind, resource name, environment and action name, with " +
					"a numeric suffix if another action already holds that name. Renaming the action, or " +
					"changing its resource or environment, updates this same Task in place.",
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"credentials": schema.MapAttribute{
				Description: "Cloud credentials as name => value, which the provider writes to a " +
					"Kubernetes Secret and attaches to every step with envFrom. Opaque to the " +
					"provider: whatever keys are supplied arrive in the pod under the same names, so " +
					"AWS keys, an Azure service principal and a GCP service account all work here.\n\n" +
					"Intended for wiring a cloud_account input directly, e.g. " +
					"AZURE_CLIENT_SECRET = var.inputs.cloud_account.attributes.client_secret.\n\n" +
					"Intended to be set by the MODULE from its own cloud_account input, not by whoever " +
					"configures the resource, so no credential field appears in the blueprint spec.\n\n" +
					"Values do NOT appear in the rendered Task -- it carries only a secretRef. They ARE " +
					"persisted in Terraform state, because a resource attribute always is before " +
					"Terraform 1.11's write-only arguments; on 1.11+ this attribute should become " +
					"write-only, which closes that gap with no module change.",
				Optional:    true,
				Sensitive:   true,
				ElementType: types.StringType,
			},
			"credentials_secret": schema.StringAttribute{
				Description: "Name of the Secret the provider maintains for this action and " +
					"attaches to every step, derived from task_name. The name only -- never the " +
					"credential values.",
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"result_contract": schema.StringAttribute{
				Description: "Version of the action-result plumbing on the Task (the `" + tekton.ResultName +
					"` result, `" + tekton.ResultFileEnvVar + "` on every step and the name and title " +
					"annotations): `" + tekton.ResultContractVersion + "` when `title` is set, null when it " +
					"is not (the Task is then exactly what provider 1.4 rendered, so upgrading plans no " +
					"change), and unknown while `title` is. Read records what the Task carries -- `\"\"` " +
					"for only part of it -- so a Task that disagrees with its title is updated in place.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{resultContractModifier{}},
			},
		},
	}
}

// actionStepsAttribute is the `steps` schema shared by facets_actions and both
// blocks of facets_scale_actions, so a step means the same thing in each.
func actionStepsAttribute() schema.ListNestedAttribute {
	return schema.ListNestedAttribute{
		Description: "Steps to run, in order",
		Required:    true,
		NestedObject: schema.NestedAttributeObject{
			Attributes: map[string]schema.Attribute{
				"name": schema.StringAttribute{
					Description: "Step name",
					Required:    true,
					Validators: []validator.String{
						stringvalidator.LengthAtLeast(1),
						stringvalidator.LengthAtMost(253),
					},
				},
				"image": schema.StringAttribute{
					Description: "Container image. Must already contain whatever CLI the script " +
						"uses -- there is no shared base image.",
					Required: true,
				},
				"script": schema.StringAttribute{
					Description: "Script to run. Credentials arrive as environment variables, so " +
						"a cloud login is just the usual command for that cloud.",
					Required: true,
				},
				"env": schema.MapAttribute{
					Description: "Non-sensitive environment variables as name => value, emitted in " +
						"sorted key order. These appear verbatim in the Task, so never put a " +
						"credential here -- credentials come from the environment automatically.",
					Optional:    true,
					ElementType: types.StringType,
				},
				"resources": schema.SingleNestedAttribute{
					Description: "Compute requests and limits",
					Optional:    true,
					Attributes: map[string]schema.Attribute{
						"requests": schema.MapAttribute{
							Description: "Minimum compute resources (cpu, memory)",
							Optional:    true,
							ElementType: types.StringType,
						},
						"limits": schema.MapAttribute{
							Description: "Maximum compute resources (cpu, memory)",
							Optional:    true,
							ElementType: types.StringType,
						},
					},
				},
			},
		},
	}
}

func (r *FacetsActionsResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	// Nothing to configure: this resource takes no provider credentials, which is
	// the point of it. Clients are built lazily per operation so `terraform
	// validate` works without a kubeconfig.
}

func (r *FacetsActionsResource) client() (dynamic.Interface, *tekton.ResourceOperations, error) {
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

// creds resolves the credentials to store for this action.
func (r *FacetsActionsResource) creds(ctx context.Context, m *FacetsActionsResourceModel) (map[string]string, error) {
	declared := types.MapNull(types.StringType)
	if m != nil {
		declared = m.Credentials
	}
	return resolveCredentials(ctx, declared, r.credsFromEnv)
}

// resolveCredentials prefers credentials declared on the resource over the
// provider's environment. A module that wires its cloud_account input in knows
// exactly which account the action should act as; the environment is the
// fallback for runners configured centrally.
func resolveCredentials(ctx context.Context, declared types.Map, fromEnv func() (map[string]string, error)) (map[string]string, error) {
	if !declared.IsNull() && !declared.IsUnknown() {
		out := map[string]string{}
		if diags := declared.ElementsAs(ctx, &out, false); diags.HasError() {
			return nil, fmt.Errorf("reading credentials: %v", diags.Errors())
		}
		if err := credentials.ValidateNames(out); err != nil {
			return nil, err
		}
		return out, nil
	}
	if fromEnv != nil {
		return fromEnv()
	}
	return credentials.FromEnv()
}

// credentialsSecretName derives the Secret name from the action's Task.
//
// One Secret per action, not per environment. Credentials are supplied per
// resource -- a module derives them from its own cloud_account input -- so two
// modules in one environment can legitimately hold different sets. Sharing one
// object made them overwrite each other's keys with no error, and left the
// Secret with no owner to delete it.
//
// Task names are unique within the namespace that every project on a control
// plane shares -- Create never takes a name another action holds -- so the
// Secret name is too.
func credentialsSecretName(taskName string) string {
	return fmt.Sprintf("%s-%s", credentialsSecretPrefix, taskName)
}

// actionIdentity is what identifies an action: the inputs to its Task name
// when it is created, and what decides whether an existing Task is its own.
type actionIdentity struct {
	Kind, ResourceName, EnvName, Name string
}

// identityOf reads an action's identity from a model. known is false when any
// part of it is not yet known (a plan with unknown values).
func identityOf(ctx context.Context, m *FacetsActionsResourceModel) (id actionIdentity, known bool, diags diag.Diagnostics) {
	if m.FacetsEnvironment.IsUnknown() || m.FacetsResource.IsUnknown() ||
		m.FacetsResourceName.IsUnknown() || m.Name.IsUnknown() {
		return actionIdentity{}, false, diags
	}
	var env tekton.FacetsEnvironmentModel
	if !m.FacetsEnvironment.IsNull() {
		diags.Append(m.FacetsEnvironment.As(ctx, &env, basetypes.ObjectAsOptions{})...)
	}
	var res tekton.FacetsResourceModel
	if !m.FacetsResource.IsNull() {
		diags.Append(m.FacetsResource.As(ctx, &res, basetypes.ObjectAsOptions{})...)
	}
	if diags.HasError() || env.UniqueName.IsUnknown() || res.Kind.IsUnknown() {
		return actionIdentity{}, false, diags
	}
	return actionIdentity{
		Kind:         res.Kind.ValueString(),
		ResourceName: m.FacetsResourceName.ValueString(),
		EnvName:      env.UniqueName.ValueString(),
		Name:         m.Name.ValueString(),
	}, true, diags
}

// existingTaskName returns the name of the Task an action already manages.
//
// That is task_name from state, always. The name is chosen once, in Create,
// and never derived again: deriving it from the current name, resource and
// environment is what made renaming an action fail (Update looked for a Task
// under the new name) and would rename every existing Task whenever the
// formula changed.
//
// State without a task_name predates it being recorded. Its Task was named by
// the original formula (tekton.GenerateNames) from the identity in state, which
// is reproduced here so the action keeps its Task rather than being recreated.
// fallback supplies any identity the state lacks. known is false when the name
// cannot be derived: the identity is unknown, or the state lacks part of it
// (hashing a blank name, resource or environment would only name a Task that
// was never created).
func existingTaskName(ctx context.Context, state, fallback *FacetsActionsResourceModel) (name string, known bool, diags diag.Diagnostics) {
	if !state.TaskName.IsUnknown() && state.TaskName.ValueString() != "" {
		return state.TaskName.ValueString(), true, diags
	}

	src := state
	if fallback != nil && (state.Name.IsNull() || state.FacetsResourceName.IsNull() || state.FacetsEnvironment.IsNull()) {
		src = fallback
	}
	id, known, diags := identityOf(ctx, src)
	if !known || diags.HasError() {
		return "", false, diags
	}
	if id.Name == "" || id.ResourceName == "" || id.EnvName == "" {
		return "", false, diags
	}
	return tekton.GenerateNames(id.ResourceName, id.EnvName, id.Name).TaskName, true, diags
}

// ModifyPlan keeps the planned task_name, id and credentials_secret exactly
// what Update will write, for an action that already exists.
//
// task_name never changes after creation (see existingTaskName), and
// UseStateForUnknown already carries it into the plan. What remains are two
// migrations, each of which has to appear in the plan because a Computed value
// drifting cannot by itself produce a diff: Terraform compares configuration
// against state, so a provider-controlled value that changes during refresh is
// simply recorded.
//
// The credentials Secret name used to hash facets_environment.unique_name, so
// every action in an environment shared one object. Actions deployed under that
// scheme have to be re-rendered against their own Secret, and this is what puts
// them in the plan. Correcting it in Read would be worse than doing nothing: it
// would repair state while leaving the Task still referencing the old Secret.
//
// State with no task_name at all gets the name its Task was created under.
func (r *FacetsActionsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() { // destroy
		return
	}
	var plan FacetsActionsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Nothing to migrate on create, but an action without a title is told how
	// to become one that can return output.
	if req.State.Raw.IsNull() {
		if plan.Title.IsNull() && !plan.Name.IsUnknown() {
			resp.Diagnostics.Append(oldStyleWarning(plan.Name.ValueString())...)
		}
		return
	}

	var state FacetsActionsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.Title.IsNull() && !plan.Name.IsUnknown() && !plan.Name.Equal(state.Name) {
		resp.Diagnostics.Append(oldStyleWarning(plan.Name.ValueString())...)
	}

	// A namespace change replaces the resource, and the replacement is planned
	// as a create, which chooses its own name.
	if !plan.Namespace.Equal(state.Namespace) {
		return
	}

	taskName, known, diags := existingTaskName(ctx, &state, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	want := FacetsActionsResourceModel{
		TaskName:          types.StringUnknown(),
		ID:                types.StringUnknown(),
		CredentialsSecret: types.StringUnknown(),
	}
	if known {
		want.TaskName = types.StringValue(taskName)
		want.ID = types.StringValue(namespaceOrDefault(state.Namespace) + "/" + taskName)
		want.CredentialsSecret = types.StringValue(credentialsSecretName(taskName))
	}
	if plan.TaskName.Equal(want.TaskName) && plan.ID.Equal(want.ID) && plan.CredentialsSecret.Equal(want.CredentialsSecret) {
		return
	}

	plan.TaskName, plan.ID, plan.CredentialsSecret = want.TaskName, want.ID, want.CredentialsSecret
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

func (r *FacetsActionsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan FacetsActionsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, ops, err := r.client()
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Kubernetes client", err.Error())
		return
	}

	resp.Diagnostics.Append(r.claimTaskAndCredentials(ctx, ops, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// claimTaskAndCredentials gives an action that has no Task yet its Task and
// its credentials Secret, and records their names on the model. Create uses
// it, and so does Update for state that cannot say which Task the action has.
func (r *FacetsActionsResource) claimTaskAndCredentials(
	ctx context.Context, ops *tekton.ResourceOperations, plan *FacetsActionsResourceModel,
) diag.Diagnostics {
	// The Task comes first, because it is what decides the name -- and so the
	// Secret's name. Writing the Secret before the name is claimed could put
	// this action's credentials into a Secret another action owns.
	outcome, diags := r.claimTask(ctx, ops, plan)
	if diags.HasError() {
		return diags
	}

	credDiags := r.reconcileCredentials(ctx, ops, plan, false)
	diags.Append(credDiags...)
	if credDiags.HasError() {
		// A Task whose steps reference a Secret that does not exist starts and
		// fails at the pod, so a Task this apply created is removed again. One it
		// adopted was already there and stays; either way the next apply adopts
		// whatever remains and retries the Secret.
		if outcome == tekton.ClaimCreated {
			ns := namespaceOrDefault(plan.Namespace)
			if err := ops.DeleteResource(ctx, ns, plan.TaskName.ValueString(),
				actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); err != nil {
				diags.AddWarning("Task not rolled back",
					fmt.Sprintf("Could not remove Task %s/%s after the credentials Secret failed: %s. "+
						"The next apply adopts it.", ns, plan.TaskName.ValueString(), err))
			}
		}
	}
	return diags
}

// claimTask creates the action's Task under a name no other action holds, and
// records that name on the model.
//
// A Task provider 1.4 or earlier created for this action, under the original
// name formula (tekton.GenerateNames), is adopted first. With state, an
// upgraded action keeps that name (see existingTaskName); without it -- after
// terraform state rm or a state reset -- nothing else would find the Task, and
// Create would leave it behind as a second, stale copy of the action that the
// control plane lists next to the new one. Only a facets_actions Task of this
// action's identity qualifies (tekton.IsFacetsActionsTask), never one a
// deprecated or scale-action resource holds under the same name.
//
// Otherwise the first candidate is a hash of the action's identity
// (tekton.GenerateActionTaskName). A Task already under that name is adopted
// if it is this action's own -- left by an apply whose state was never saved --
// which keeps apply retries safe. If it belongs to a different action the next
// candidate is tried, "<hash>-2" and so on, rather than overwriting it.
func (r *FacetsActionsResource) claimTask(
	ctx context.Context, ops *tekton.ResourceOperations, plan *FacetsActionsResourceModel,
) (tekton.ClaimOutcome, diag.Diagnostics) {
	id, known, diags := identityOf(ctx, plan)
	if diags.HasError() {
		return tekton.ClaimTaken, diags
	}
	if !known {
		diags.AddError("Unknown action identity",
			"name, facets_resource_name, facets_resource.kind and facets_environment.unique_name must be known to create the action.")
		return tekton.ClaimTaken, diags
	}

	owns := func(existing *unstructured.Unstructured) bool {
		return tekton.ActionTaskOwnedBy(existing, id.Kind, id.ResourceName, id.EnvName, id.Name)
	}

	legacy, buildDiags := r.buildTask(ctx, plan, tekton.GenerateNames(id.ResourceName, id.EnvName, id.Name).TaskName)
	diags.Append(buildDiags...)
	if diags.HasError() {
		return tekton.ClaimTaken, diags
	}
	adopted, err := ops.AdoptExisting(ctx, legacy, actionTaskGVR, func(existing *unstructured.Unstructured) bool {
		return owns(existing) && tekton.IsFacetsActionsTask(existing)
	})
	if err != nil {
		diags.AddError("Error adopting Task", err.Error())
		return tekton.ClaimTaken, diags
	}
	if adopted {
		return tekton.ClaimAdopted, diags
	}

	base := tekton.GenerateActionTaskName(id.Kind, id.ResourceName, id.EnvName, id.Name)
	taken := make([]string, 0, tekton.MaxActionTaskNameAttempts)
	for attempt := 1; attempt <= tekton.MaxActionTaskNameAttempts; attempt++ {
		name := tekton.ActionTaskNameCandidate(base, attempt)
		task, buildDiags := r.buildTask(ctx, plan, name)
		diags.Append(buildDiags...)
		if diags.HasError() {
			return tekton.ClaimTaken, diags
		}

		outcome, err := ops.CreateOrAdopt(ctx, task, actionTaskGVR, owns)
		if err != nil {
			diags.AddError("Error creating Task", err.Error())
			return tekton.ClaimTaken, diags
		}
		if outcome != tekton.ClaimTaken {
			return outcome, diags
		}
		taken = append(taken, name)
	}

	diags.AddError("No free Task name",
		fmt.Sprintf("Every candidate Task name in namespace %s already belongs to another action: %s. "+
			"An action is identified by its resource kind, resource name, environment and name; "+
			"delete the stale Tasks or rename the action.",
			namespaceOrDefault(plan.Namespace), strings.Join(taken, ", ")))
	return tekton.ClaimTaken, diags
}

func (r *FacetsActionsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state FacetsActionsResourceModel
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

	// Recording the name of a Task the state predates recording is not drift:
	// it is the Task this action has always managed.
	taskName, known, diags := existingTaskName(ctx, &state, nil)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !known {
		// A warning, and the state is kept as it is. An error would fail every
		// plan, a destroy included, so the action could never be removed.
		// Dropping it from state would let a destroy finish without Delete ever
		// running, and with it the "Task not deleted" warning. Kept, the action
		// goes where it was headed: Delete warns, and Update claims a Task for
		// it as Create would.
		resp.Diagnostics.Append(unknownTaskNameWarning(&state)...)
		return
	}
	if state.TaskName.ValueString() != taskName {
		state.TaskName = types.StringValue(taskName)
		state.ID = types.StringValue(ns + "/" + taskName)
	}

	task, err := client.Resource(actionTaskGVR).Namespace(ns).
		Get(ctx, taskName, metav1.GetOptions{})
	if err != nil {
		// Only a genuine NotFound means it is gone. A transient failure -- 503,
		// Forbidden, timeout -- must retain state, or the next apply tries to
		// recreate an object that is still there.
		if apierrors.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Error reading Task",
			fmt.Sprintf("Could not read Task %s/%s: %s", ns, taskName, err))
		return
	}

	// Record the result plumbing the Task actually carries. Against what the
	// title plans (resultContractModifier), a Task that disagrees with its
	// title -- one with a title rendered by 1.4, or one without a title that
	// still has the plumbing -- plans one in-place update; a 1.4 Task of an
	// action without a title reads null, as planned, and plans none.
	state.ResultContract = resultContractFromTask(task)
	// A title edited or removed out of band shows as drift. An action without a
	// title has nothing to compare: a stray annotation is dropped on its next
	// update.
	if !state.Title.IsNull() {
		state.Title = titleFromTask(task)
	}

	// Credentials live outside Terraform, so no attribute changes when they
	// rotate and Terraform would otherwise never call Update. Reconciling here is
	// what makes rotation converge. The reconcile compares before writing, so a
	// plan against unchanged credentials performs no write.
	resp.Diagnostics.Append(r.reconcileCredentials(ctx, ops, &state, true)...)

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update renders the action onto the Task it already manages. Every argument
// but namespace updates in place, including the name, resource and environment
// that the Task name was derived from at creation: the Task keeps its name and
// takes the new labels and annotation.
//
// The one exception is state that cannot say which Task that is: no task_name,
// and not enough identity to derive one. The action then claims a Task as
// Create does, rather than fail every apply.
func (r *FacetsActionsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state FacetsActionsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, ops, err := r.client()
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Kubernetes client", err.Error())
		return
	}

	taskName, known, diags := existingTaskName(ctx, &state, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !known {
		// The state cannot say which Task the action has (see Read), so there is
		// none to update. The plan left task_name unknown (ModifyPlan), and the
		// action claims one the way Create does: its own Task is adopted if the
		// planned identity finds it, and a new one is created otherwise.
		resp.Diagnostics.Append(r.claimTaskAndCredentials(ctx, ops, &plan)...)
		if resp.Diagnostics.HasError() {
			return
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
		return
	}

	task, diags := r.buildTask(ctx, &plan, taskName)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Credentials first: the name is already this action's, so its Secret is
	// too, and a Task whose steps reference a Secret that does not exist yet
	// starts and fails at the pod -- a much worse signal than a failed apply.
	resp.Diagnostics.Append(r.reconcileCredentials(ctx, ops, &plan, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := ops.UpdateResource(ctx, task, actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource); err != nil {
		resp.Diagnostics.AddError("Error updating Task", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *FacetsActionsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state FacetsActionsResourceModel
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
	taskName, known, diags := existingTaskName(ctx, &state, nil)
	resp.Diagnostics.Append(diags...)

	// Both objects belong to this action alone, so both go. Attempted
	// best-effort: a failure on one must not leave the other behind, and both
	// deletes are idempotent on NotFound so retries are safe.
	var taskErr error
	if known && taskName != "" {
		taskErr = ops.DeleteResource(ctx, ns, taskName,
			actionTaskGVR.Group, actionTaskGVR.Version, actionTaskGVR.Resource)
	} else {
		// Not an error: the resource is leaving state either way, and failing
		// would only block the destroy. But a Task left behind still shows in
		// Facets as an action, so say so rather than skip it silently.
		resp.Diagnostics.Append(orphanedTaskWarning(ctx, &state, ns)...)
	}
	secretErr := ops.DeleteCredentialsSecret(ctx, ns, state.CredentialsSecret.ValueString())

	if taskErr != nil {
		resp.Diagnostics.AddError("Error deleting Task", taskErr.Error())
	}
	if secretErr != nil {
		// Surfaced rather than swallowed: a credential left in the cluster after
		// teardown is exactly what this delete exists to prevent.
		resp.Diagnostics.AddError("Error deleting credentials Secret", secretErr.Error())
	}
}

// unknownTaskNameWarning reports that Read could not tell which Task the action
// has, and so refreshed nothing.
func unknownTaskNameWarning(state *FacetsActionsResourceModel) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.AddWarning("Unknown Task name",
		fmt.Sprintf("The state of facets_actions %q (facets_resource_name %q) records no task_name and not "+
			"enough of the action's identity to derive one, so its Task was not refreshed. The next apply "+
			"claims a Task for it as a create would, adopting the action's own if it finds it. A destroy "+
			"removes the action from state without deleting a Task.",
			state.Name.ValueString(), state.FacetsResourceName.ValueString()))
	return diags
}

// orphanedTaskWarning reports that Delete could not tell which Task the action
// had, naming the action as far as its state allows.
func orphanedTaskWarning(ctx context.Context, state *FacetsActionsResourceModel, ns string) diag.Diagnostics {
	var diags diag.Diagnostics
	var env tekton.FacetsEnvironmentModel
	if !state.FacetsEnvironment.IsNull() && !state.FacetsEnvironment.IsUnknown() {
		_ = state.FacetsEnvironment.As(ctx, &env, basetypes.ObjectAsOptions{})
	}
	diags.AddWarning("Task not deleted",
		fmt.Sprintf("facets_actions %q (facets_resource_name %q, environment %q, namespace %s) was removed "+
			"from state, but its state records no task_name and not enough of the action's identity to "+
			"derive one, so its Task was not deleted. If it has one, the Task is still in the cluster and "+
			"Facets still lists it as an action: find it with `kubectl get tasks -n %s --show-labels` "+
			"(labels resource_name, display_name, environment_unique_name) and delete it by hand.",
			state.Name.ValueString(), state.FacetsResourceName.ValueString(), env.UniqueName.ValueString(), ns, ns))
	return diags
}

// ImportState accepts "<task-name>" or "<namespace>/<task-name>".
//
// `name` is deliberately not reconstructed from the display_name label: that
// label is sanitized for Kubernetes and cannot round-trip a name containing a
// space or any other rejected character. Importing a silently wrong value is
// worse than leaving it for the operator to supply. facets_actions writes the
// name verbatim to the facets.cloud/action-name annotation on the Task of every
// action with a title, so `name` is imported from that; the Task of an action
// without a title, like every Task provider 1.4 rendered, lacks it.
func (r *FacetsActionsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	namespace, taskName := tektonPipelinesNamespace, req.ID
	if idx := strings.Index(req.ID, "/"); idx >= 0 {
		namespace, taskName = req.ID[:idx], req.ID[idx+1:]
	}
	if taskName == "" || namespace == "" {
		resp.Diagnostics.AddError("Invalid import ID",
			`Expected "<task-name>" or "<namespace>/<task-name>", got `+req.ID)
		return
	}

	client, _, err := r.client()
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Kubernetes client", err.Error())
		return
	}

	task, err := client.Resource(actionTaskGVR).Namespace(namespace).Get(ctx, taskName, metav1.GetOptions{})
	if err != nil {
		resp.Diagnostics.AddError("Error importing resource",
			fmt.Sprintf("Could not find Task %s/%s: %s", namespace, taskName, err))
		return
	}

	labels, _, _ := unstructured.NestedStringMap(task.Object, "metadata", "labels")

	state := FacetsActionsResourceModel{
		ID:                 types.StringValue(namespace + "/" + taskName),
		Namespace:          types.StringValue(namespace),
		TaskName:           types.StringValue(taskName),
		FacetsResourceName: types.StringValue(labels["resource_name"]),
		CloudAction:        types.BoolValue(labels["cloud_action"] == "true"),
		CredentialsSecret:  types.StringValue(credentialsSecretName(taskName)),
		// Only from the action-name annotation, which is lossless; never from
		// the display_name label (see above).
		Name:           importedActionName(task),
		Title:          titleFromTask(task),
		ResultContract: resultContractFromTask(task),
	}

	fields := "namespace, task_name, facets_resource_name, cloud_action"
	mustSupply := "name, "
	if !state.Name.IsNull() {
		fields, mustSupply = "name, "+fields, ""
	}
	imported := fields
	if !state.Title.IsNull() {
		imported += " and title"
	}
	resp.Diagnostics.AddWarning("Partial import",
		"Imported "+imported+". You must supply "+mustSupply+
			"facets_environment, facets_resource, steps and params in configuration: the Task does not "+
			"retain them losslessly.")
	resp.Diagnostics.Append(setImportedState(ctx, &resp.State, &state)...)
}

// reconcileCredentials writes the environment's credentials into the Secret.
//
// When soft is true (the Read path) failures surface as warnings, because Read
// must not break a plan. Create and Update fail hard: a missing or stale Secret
// there means the action cannot work, and reporting success would hide it.
func (r *FacetsActionsResource) reconcileCredentials(
	ctx context.Context, ops *tekton.ResourceOperations, m *FacetsActionsResourceModel, soft bool,
) diag.Diagnostics {
	var diags diag.Diagnostics

	creds, err := r.creds(ctx, m)
	if err != nil {
		diags.AddError("Invalid action credentials", err.Error())
		return diags
	}
	return writeCredentialsSecret(ctx, ops, namespaceOrDefault(m.Namespace), m.CredentialsSecret.ValueString(), creds, soft)
}

// writeCredentialsSecret reconciles the Secret, failing softly on the Read path.
func writeCredentialsSecret(
	ctx context.Context, ops *tekton.ResourceOperations, ns, secret string, creds map[string]string, soft bool,
) diag.Diagnostics {
	var diags diag.Diagnostics
	if len(creds) == 0 {
		// Legitimate: an action driving only the cluster needs no cloud
		// credentials, and the pod's service account already covers it.
		return diags
	}
	if secret == "" {
		return diags
	}

	if _, err := ops.ReconcileCredentialsSecret(ctx, ns, secret, creds); err != nil {
		msg := fmt.Sprintf("Could not write the action credentials Secret %s/%s: %s", ns, secret, err)
		if soft {
			diags.AddWarning("Action credentials not reconciled",
				msg+"\n\nThe action will keep using whatever credentials are already in the cluster.")
		} else {
			diags.AddError("Action credentials not reconciled", msg)
		}
	}
	return diags
}

func namespaceOrDefault(ns types.String) string {
	if ns.IsNull() || ns.ValueString() == "" {
		return tektonPipelinesNamespace
	}
	return ns.ValueString()
}

// buildTask assembles the Task under taskName and fills in the computed fields
// on the model. The name is the caller's to choose: claimTask picks it when the
// action is created, and every later render reuses the one in state.
func (r *FacetsActionsResource) buildTask(ctx context.Context, plan *FacetsActionsResourceModel, taskName string) (*unstructured.Unstructured, diag.Diagnostics) {
	var diags diag.Diagnostics

	var env tekton.FacetsEnvironmentModel
	diags.Append(plan.FacetsEnvironment.As(ctx, &env, basetypes.ObjectAsOptions{})...)
	var res tekton.FacetsResourceModel
	diags.Append(plan.FacetsResource.As(ctx, &res, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return nil, diags
	}
	if taskName == "" {
		diags.AddError("Internal error", "buildTask called without a Task name")
		return nil, diags
	}

	namespace := namespaceOrDefault(plan.Namespace)

	plan.Namespace = types.StringValue(namespace)
	plan.TaskName = types.StringValue(taskName)
	plan.ID = types.StringValue(namespace + "/" + taskName)
	plan.CredentialsSecret = types.StringValue(credentialsSecretName(taskName))

	customLabels := map[string]string{}
	if !plan.Labels.IsNull() {
		diags.Append(plan.Labels.ElementsAs(ctx, &customLabels, false)...)
		if diags.HasError() {
			return nil, diags
		}
	}

	metadata := tekton.NewResourceMetadata(
		plan.Name.ValueString(),
		plan.FacetsResourceName.ValueString(),
		res.Kind.ValueString(),
		env.UniqueName.ValueString(),
		plan.CloudAction.ValueBool(),
		customLabels,
	)

	var steps []tekton.ActionStepModel
	diags.Append(plan.Steps.ElementsAs(ctx, &steps, false)...)
	if diags.HasError() {
		return nil, diags
	}
	if len(steps) == 0 {
		diags.AddError("No steps", "An action must declare at least one step.")
		return nil, diags
	}

	// Attach the Secret only when credentials exist. Referencing a Secret that
	// was never created would leave every pod stuck in CreateContainerConfigError.
	creds, err := r.creds(ctx, plan)
	if err != nil {
		diags.AddError("Invalid action credentials", err.Error())
		return nil, diags
	}
	secretForSteps := ""
	if len(creds) > 0 {
		secretForSteps = plan.CredentialsSecret.ValueString()
	}

	diags.Append(applyTitleDiags(plan.Title)...)
	diags.Append(nameGateDiags(plan.Name, plan.Title)...)
	if diags.HasError() {
		return nil, diags
	}

	// An action with a title gets the result plumbing; one without gets none of
	// it, so its Task is exactly what provider 1.4 rendered (rendersResult).
	withResult := rendersResult(plan.Title)

	// With a title, every step gets FACETS_RESULT_FILE, after its own sorted env
	// so the order stays deterministic. Every step here is a user step -- this
	// resource renders no StepAction ref, which Tekton would reject env on. The
	// name is reserved on every action either way (reservedEnvDiags).
	tektonSteps := make([]interface{}, 0, len(steps))
	for _, s := range steps {
		diags.Append(reservedEnvDiags(s.Name.ValueString(), actionStepEnvNames(s))...)
		if diags.HasError() {
			return nil, diags
		}
		built, err := tekton.BuildActionStep(ctx, s, secretForSteps)
		if err != nil {
			diags.AddError("Invalid step", err.Error())
			return nil, diags
		}
		if withResult {
			tekton.ApplyResultEnv(built)
		}
		tektonSteps = append(tektonSteps, built)
	}

	taskParams := []interface{}{}
	if !plan.Params.IsNull() {
		var params []tekton.ParamModel
		diags.Append(plan.Params.ElementsAs(ctx, &params, false)...)
		if diags.HasError() {
			return nil, diags
		}
		for _, p := range params {
			taskParams = append(taskParams, map[string]interface{}{
				"name": p.Name.ValueString(),
				"type": p.Type.ValueString(),
			})
		}
	}

	// Tekton shows the description; without one, the title reads better than
	// a snake_case name.
	description := plan.Name.ValueString()
	if t := plan.Title.ValueString(); t != "" {
		description = t
	}
	if !plan.Description.IsNull() && plan.Description.ValueString() != "" {
		description = plan.Description.ValueString()
	}

	labels := metadata.LabelsAsInterface()

	// The Task of an action with a title carries its name verbatim and its
	// title: the action's identity and display name in the control plane, what
	// import restores both from losslessly, and what tells this action's own
	// Task apart from another's when Create finds its name taken. No schema:
	// the control plane takes it from facets.yaml.
	//
	// An action without a title gets neither annotation nor result. The
	// control plane falls back to the display_name label for it, as it always
	// has, and Create's ownership check to the same label (ActionTaskOwnedBy).
	spec := tekton.TaskSpec{
		TaskName:    taskName,
		Namespace:   namespace,
		Description: description,
		Labels:      labels,
	}
	plan.ResultContract = types.StringNull()
	if withResult {
		spec.Annotations = tekton.ActionAnnotations(plan.Name.ValueString(), plan.Title.ValueString())
		spec.Results = tekton.ResultSpec()
		plan.ResultContract = types.StringValue(tekton.ResultContractVersion)
	}

	return tekton.BuildTask(spec, tektonSteps, taskParams), diags
}
