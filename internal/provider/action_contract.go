package provider

import (
	"context"
	"fmt"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// rendersResult reports whether an action's Task carries the result plumbing
// (the facets_result result, FACETS_RESULT_FILE on every step and the
// annotations), which is exactly when title is set. An action without a title
// cannot be declared in facets.yaml actions:, so it could never return a
// result, and its Task stays exactly what provider 1.4 rendered: upgrading
// plans no change for it.
//
// Only called with a known title: buildTask runs at apply, when every value
// is known. The plan, where title can still be unknown, goes through
// resultContractModifier.
func rendersResult(title types.String) bool {
	return !title.IsNull() && !title.IsUnknown()
}

// plannedResultContract is the result_contract a configuration's Task will
// carry: ResultContractVersion when title is set, null when it is not, and
// unknown while title is. An unknown title is never guessed at -- planning
// "v1" for it would make an apply that resolves title to null return a value
// the plan did not promise ("Provider produced inconsistent result"); unknown
// matches whatever the apply renders.
func plannedResultContract(title types.String) types.String {
	switch {
	case title.IsUnknown():
		return types.StringUnknown()
	case title.IsNull():
		return types.StringNull()
	default:
		return types.StringValue(tekton.ResultContractVersion)
	}
}

// resultContractFromTask is what Read and import record for a rendered Task:
// ResultContractVersion for the whole contract, null for none of it (what an
// action without a title renders, and every Task provider 1.4 rendered), and
// "" for only part of it. Against the planned value that makes every Task that
// does not match its title -- an action with a title whose Task lacks the
// plumbing, or one without a title whose Task still has any of it -- an
// in-place update, and leaves a Task that matches with no diff.
func resultContractFromTask(task *unstructured.Unstructured) types.String {
	if v := tekton.ResultContractOf(task); v != "" {
		return types.StringValue(v)
	}
	if tekton.HasResultPlumbing(task) {
		return types.StringValue("")
	}
	return types.StringNull()
}

// resultContractModifier plans result_contract from title (see
// plannedResultContract). Read records what the Task actually carries, so a
// Task that disagrees with its title plans one in-place update and a Task
// that agrees plans none. It never forces a replacement.
type resultContractModifier struct{}

var _ planmodifier.String = resultContractModifier{}

func (resultContractModifier) Description(context.Context) string {
	return "Plans the result contract version when title is set and null when it is not, so a Task " +
		"that disagrees with its title is updated in place."
}

func (m resultContractModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (resultContractModifier) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.Plan.Raw.IsNull() { // destroy
		return
	}
	var title types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("title"), &title)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.PlanValue = plannedResultContract(title)
}

func reservedEnvDiags(stepName string, envNames []string) diag.Diagnostics {
	var diags diag.Diagnostics
	if err := tekton.CheckReservedEnv(stepName, envNames); err != nil {
		diags.AddAttributeError(path.Root("steps"), "Reserved environment variable", err.Error())
	}
	return diags
}

// importedActionName returns the name recorded on the Task, or null when the
// Task predates the annotation: import then leaves name to be supplied rather
// than reconstruct it from the lossy display_name label.
func importedActionName(task *unstructured.Unstructured) types.String {
	if name, ok := tekton.ActionNameFromTask(task); ok {
		return types.StringValue(name)
	}
	return types.StringNull()
}

// titleFromTask returns the title annotation as an attribute value, null when
// the Task has none.
func titleFromTask(task *unstructured.Unstructured) types.String {
	if title, ok := tekton.ActionTitleFromTask(task); ok {
		return types.StringValue(title)
	}
	return types.StringNull()
}

// applyTitleDiags rejects a title that resolved to "" at apply. The schema's
// LengthAtLeast(1) validator catches a literal "" in configuration, but it
// only sees configuration: a title unknown at plan can still resolve to "" at
// apply, and rendering from it would put half the contract on the Task. Only
// buildTask calls this, so a literal "" is reported once, by the validator.
func applyTitleDiags(title types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	if !title.IsNull() && !title.IsUnknown() && title.ValueString() == "" {
		diags.AddAttributeError(path.Root("title"), "Invalid action title",
			"title resolved to an empty string. Leave title unset for an action without output, or give it a value.")
	}
	return diags
}

// nameGateDiags enforces the naming convention for a new-style action: when
// title is set, name is an identifier -- the action's key in facets.yaml
// actions: -- and must be snake_case. Unknown values are left for apply. An
// empty title is not its concern: the schema validator rejects it in
// configuration and applyTitleDiags at apply.
func nameGateDiags(name, title types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	if title.IsNull() || title.IsUnknown() || title.ValueString() == "" {
		return diags
	}
	if name.IsNull() || name.IsUnknown() {
		return diags
	}
	if !tekton.ActionNamePattern.MatchString(name.ValueString()) {
		diags.AddAttributeError(path.Root("name"), "Invalid action name",
			fmt.Sprintf("name %q must be %s. When title is set, name is the action's identifier "+
				"and its key in facets.yaml actions:, and title is what Facets shows.", name.ValueString(), tekton.ActionNameRule))
	}
	return diags
}

// oldStyleWarning tells the author of an action without a title how to make it
// able to return output. It is a warning, never an error: modules written
// before title existed keep working, including on new resources and
// environments.
func oldStyleWarning(name string) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.AddAttributeWarning(path.Root("title"), "Action has no title",
		fmt.Sprintf("Action %q has no title. Set title (what Facets shows) and a snake_case name (%s): "+
			"an action needs both to be declared in facets.yaml actions:, which is what lets it return output. "+
			"Adding them is an in-place update.", name, tekton.ActionNameRule))
	return diags
}

func (r *FacetsActionsResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config FacetsActionsResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(nameGateDiags(config.Name, config.Title)...)

	if config.Steps.IsNull() || config.Steps.IsUnknown() {
		return
	}
	for _, elem := range knownObjects(config.Steps.Elements()) {
		var step tekton.ActionStepModel
		resp.Diagnostics.Append(elem.As(ctx, &step, basetypes.ObjectAsOptions{})...)
		if resp.Diagnostics.HasError() {
			return
		}
		resp.Diagnostics.Append(reservedEnvDiags(step.Name.ValueString(), actionStepEnvNames(step))...)
	}
}

func knownObjects(elems []attr.Value) []types.Object {
	out := make([]types.Object, 0, len(elems))
	for _, e := range elems {
		obj, ok := e.(types.Object)
		if !ok || obj.IsNull() || obj.IsUnknown() {
			continue
		}
		out = append(out, obj)
	}
	return out
}

func actionStepEnvNames(step tekton.ActionStepModel) []string {
	if step.Env.IsNull() || step.Env.IsUnknown() {
		return nil
	}
	names := make([]string, 0, len(step.Env.Elements()))
	for name := range step.Env.Elements() {
		names = append(names, name)
	}
	return names
}
