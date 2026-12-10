package provider

import (
	"context"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// resultSchemaAttribute is facets_actions' result_schema attribute. The
// deprecated facets_tekton_action_kubernetes does not support results.
//
// It has no Default: a default would put a value in the plan of every existing
// action, which is exactly the diff this attribute must not cause. Null means
// the action returns no result.
func resultSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Description: "JSON Schema (draft-07) for the JSON object the action returns, usually " +
			"`jsonencode({...})` or `file(\"${path.module}/schemas/<name>.json\")`. Must be a JSON object. " +
			"When set, the Task declares a `" + tekton.ResultName + "` result, every step receives `" +
			tekton.ResultFileEnvVar + "` (the path to write one JSON object to), and the Task is annotated `" +
			tekton.ResultSchemaAnnotation + "` with this schema, which Facets validates the result against. " +
			"The action is identified by `name`: renaming it starts a new result history in Facets.",
		Optional: true,
	}
}

// stringPtr returns the value of a known, non-null string, or nil.
func stringPtr(v types.String) *string {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	s := v.ValueString()
	return &s
}

// actionContract builds the shared contract from an action's name and its
// result_schema. A null schema contributes nothing.
func actionContract(name, resultSchema types.String) (tekton.ActionContract, diag.Diagnostics) {
	var diags diag.Diagnostics
	contract, err := tekton.NewActionContract(name.ValueString(), stringPtr(resultSchema))
	if err != nil {
		diags.AddAttributeError(path.Root("result_schema"), "Invalid result_schema", err.Error())
	}
	return contract, diags
}

// validateResultSchema reports a result_schema that is not a JSON object.
// Unknown and null values are skipped: unknown ones are checked again once
// known, when the Task is built.
func validateResultSchema(resultSchema types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	if s := stringPtr(resultSchema); s != nil {
		if _, err := tekton.NormalizeResultSchema(*s); err != nil {
			diags.AddAttributeError(path.Root("result_schema"), "Invalid result_schema", err.Error())
		}
	}
	return diags
}

// reservedEnvDiags reports a step that sets FACETS_RESULT_FILE itself. Only
// enforced when result_schema is set, so a configuration that predates results
// keeps validating exactly as it did.
func reservedEnvDiags(stepName string, envNames []string) diag.Diagnostics {
	var diags diag.Diagnostics
	if err := tekton.CheckReservedEnv(stepName, envNames); err != nil {
		diags.AddAttributeError(path.Root("steps"), "Reserved environment variable", err.Error())
	}
	return diags
}

// syncResultSchema refreshes result_schema from the Task in the cluster, so an
// out-of-band edit to the schema annotation -- or the removal of any part of
// the contract -- shows as drift.
//
// name is the action's name in state. An action-name annotation that differs
// from it is drift as well: the control plane would file results under the
// wrong action. It reads as no result, so the next apply rewrites the whole
// contract. A null or unknown name (an import that could not recover it) skips
// the comparison.
//
// The Task holds the normalized schema, while state holds the value as
// configured (jsonencode output, a file's contents with its whitespace). When
// the two normalize to the same JSON the configured form is kept, so a schema
// read back from the cluster never differs from configuration by formatting
// alone.
func syncResultSchema(task *unstructured.Unstructured, name types.String, resultSchema *types.String) {
	onTask, found := tekton.ActionContractFromTask(task)
	if !found {
		*resultSchema = types.StringNull()
		return
	}
	if n := stringPtr(name); n != nil && *n != onTask.ActionName {
		*resultSchema = types.StringNull()
		return
	}
	if current := stringPtr(*resultSchema); current != nil {
		if normalized, err := tekton.NormalizeResultSchema(*current); err == nil && normalized == onTask.ResultSchema {
			return
		}
	}
	*resultSchema = types.StringValue(onTask.ResultSchema)
}

// importedActionName returns the action's name for import: the action-name
// annotation when the Task has one, since it holds the name exactly as
// configured, and otherwise fallback.
func importedActionName(task *unstructured.Unstructured, fallback types.String) types.String {
	if name, ok := tekton.ActionNameFromTask(task); ok {
		return types.StringValue(name)
	}
	return fallback
}

// --- ValidateConfig ------------------------------------------------------
//
// facets_actions' ValidateConfig lives here, beside the contract it checks, so
// the result feature stays out of the resource file other changes touch.

// ValidateConfig checks the action-result contract: result_schema must be a
// JSON object, and with a result schema set no step may set the reserved
// FACETS_RESULT_FILE itself.
func (r *FacetsActionsResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config FacetsActionsResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(validateResultSchema(config.ResultSchema)...)
	if stringPtr(config.ResultSchema) == nil || config.Steps.IsNull() || config.Steps.IsUnknown() {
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

// knownObjects returns the known, non-null objects among a list's elements.
//
// A list can be known while an element is not -- `steps = [var.ok ? local.a :
// local.b]` -- and decoding the whole list into a slice of models then fails
// with a Value Conversion Error, since a model field cannot hold an unknown
// object. Validation skips such elements; they are checked once known.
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

// actionStepEnvNames returns the names a step's env map sets, or none while the
// map is null or unknown.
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
