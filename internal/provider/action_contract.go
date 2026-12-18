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

// resultContractModifier plans result_contract as the current contract version
// on every create and update. Read records what the Task actually carries, so
// a Task rendered before the contract existed -- or an older state with no
// value at all -- plans one in-place update that adds it. It never forces a
// replacement.
type resultContractModifier struct{}

var _ planmodifier.String = resultContractModifier{}

func (resultContractModifier) Description(context.Context) string {
	return "Plans the current action-result contract version, so a Task without it is updated in place."
}

func (m resultContractModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (resultContractModifier) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.Plan.Raw.IsNull() { // destroy
		return
	}
	resp.PlanValue = types.StringValue(tekton.ResultContractVersion)
}

func reservedEnvDiags(stepName string, envNames []string) diag.Diagnostics {
	var diags diag.Diagnostics
	if err := tekton.CheckReservedEnv(stepName, envNames); err != nil {
		diags.AddAttributeError(path.Root("steps"), "Reserved environment variable", err.Error())
	}
	return diags
}

// importedActionName returns the name recorded on the Task, or fallback when
// the Task predates the annotation.
func importedActionName(task *unstructured.Unstructured, fallback types.String) types.String {
	if name, ok := tekton.ActionNameFromTask(task); ok {
		return types.StringValue(name)
	}
	return fallback
}

// titleFromTask returns the title annotation as an attribute value, null when
// the Task has none.
func titleFromTask(task *unstructured.Unstructured) types.String {
	if title, ok := tekton.ActionTitleFromTask(task); ok {
		return types.StringValue(title)
	}
	return types.StringNull()
}

// nameGateDiags enforces the naming convention for a new-style action: when
// title is set, name is an identifier -- the action's key in facets.yaml
// actions: -- and must be snake_case. Unknown values are left for apply.
func nameGateDiags(name, title types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	if title.IsNull() || title.IsUnknown() || name.IsNull() || name.IsUnknown() {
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
