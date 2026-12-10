package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton/testfake"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
)

// Tests for the action-result contract on facets_actions. Configurations are
// built as raw tftypes values against the resource's real schema and decoded
// through tfsdk.Config, so the models under test are exactly what Terraform
// would hand the provider. The deprecated facets_tekton_action_kubernetes does
// not support results; only its import fix is covered here.

// testActionName has a space and an apostrophe: the display_name label
// sanitizes both away, while the action-name annotation must keep them.
const testActionName = "Get DB's Status"

// testTaskName is the Task name the buildTask tests render under. The name is
// chosen by Create and kept in state, so buildTask takes it as given.
const testTaskName = "0123456789abcdef0123456789abcdef"

// testSchemaPretty is a result schema as file() would read it: indented, keys
// out of order, a trailing newline.
const testSchemaPretty = `{
  "type": "object",
  "required": ["status"],
  "properties": {
    "status": { "type": "string", "maxLength": 64 },
    "replicas": { "type": "integer", "minimum": 0 }
  }
}
`

// testSchemaNormalized is testSchemaPretty after normalization.
const testSchemaNormalized = `{"properties":{"replicas":{"minimum":0,"type":"integer"},"status":{"maxLength":64,"type":"string"}},"required":["status"],"type":"object"}`

// rawFromSchema builds a raw object for the schema, null everywhere except the
// given attributes.
func rawFromSchema(ctx context.Context, s schema.Schema, vals map[string]tftypes.Value) tftypes.Value {
	objType := s.Type().TerraformType(ctx).(tftypes.Object)
	fields := map[string]tftypes.Value{}
	for name, ft := range objType.AttributeTypes {
		if v, ok := vals[name]; ok {
			fields[name] = v
		} else {
			fields[name] = tftypes.NewValue(ft, nil)
		}
	}
	return tftypes.NewValue(objType, fields)
}

// stepRaw builds one element of the steps list, with env set from envVal and
// every other optional attribute null.
func stepRaw(ctx context.Context, s schema.Schema, name string, envVal func(tftypes.Type) tftypes.Value) tftypes.Value {
	listType := s.Attributes["steps"].GetType().TerraformType(ctx).(tftypes.List)
	elem := listType.ElementType.(tftypes.Object)
	fields := map[string]tftypes.Value{}
	for attr, ft := range elem.AttributeTypes {
		fields[attr] = tftypes.NewValue(ft, nil)
	}
	fields["name"] = tftypes.NewValue(tftypes.String, name)
	fields["image"] = tftypes.NewValue(tftypes.String, "busybox:1")
	fields["script"] = tftypes.NewValue(tftypes.String, "#!/bin/sh\ntrue\n")
	if envVal != nil {
		fields["env"] = envVal(elem.AttributeTypes["env"])
	}
	return tftypes.NewValue(elem, fields)
}

func stepsRaw(ctx context.Context, s schema.Schema, steps ...tftypes.Value) tftypes.Value {
	listType := s.Attributes["steps"].GetType().TerraformType(ctx).(tftypes.List)
	return tftypes.NewValue(listType, steps)
}

// mapEnv returns an env builder for facets_actions, whose env is a map.
func mapEnv(kv map[string]string) func(tftypes.Type) tftypes.Value {
	return func(t tftypes.Type) tftypes.Value {
		vals := map[string]tftypes.Value{}
		for k, v := range kv {
			vals[k] = tftypes.NewValue(tftypes.String, v)
		}
		return tftypes.NewValue(t, vals)
	}
}

// commonVals returns a facets_actions configuration. resultSchema is nil
// (null), a string, or tftypes.UnknownValue.
func commonVals(ctx context.Context, s schema.Schema, resultSchema interface{}, steps tftypes.Value) map[string]tftypes.Value {
	envType := s.Attributes["facets_environment"].GetType().TerraformType(ctx)
	resType := s.Attributes["facets_resource"].GetType().TerraformType(ctx)
	return map[string]tftypes.Value{
		"name":                 tftypes.NewValue(tftypes.String, testActionName),
		"facets_resource_name": tftypes.NewValue(tftypes.String, "db"),
		"facets_environment": tftypes.NewValue(envType, map[string]tftypes.Value{
			"unique_name": tftypes.NewValue(tftypes.String, "dev"),
		}),
		"facets_resource": tftypes.NewValue(resType, map[string]tftypes.Value{
			"kind": tftypes.NewValue(tftypes.String, "postgres"),
		}),
		"namespace":     tftypes.NewValue(tftypes.String, "tekton-pipelines"),
		"result_schema": tftypes.NewValue(tftypes.String, resultSchema),
		"steps":         steps,
	}
}

func contractSchema(ctx context.Context, t *testing.T, r resource.Resource) schema.Schema {
	t.Helper()
	resp := &resource.SchemaResponse{}
	r.Schema(ctx, resource.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Schema returned errors: %v", resp.Diagnostics)
	}
	return resp.Schema
}

// --- facets_actions ------------------------------------------------------

func actionsConfig(ctx context.Context, t *testing.T, resultSchema interface{}, env map[string]string) (*FacetsActionsResource, tfsdk.Config) {
	t.Helper()
	r := &FacetsActionsResource{
		credsFromEnv: func() (map[string]string, error) { return nil, nil },
	}
	s := contractSchema(ctx, t, r)
	var envVal func(tftypes.Type) tftypes.Value
	if env != nil {
		envVal = mapEnv(env)
	}
	steps := stepsRaw(ctx, s, stepRaw(ctx, s, "run", envVal), stepRaw(ctx, s, "report", nil))
	return r, tfsdk.Config{Schema: s, Raw: rawFromSchema(ctx, s, commonVals(ctx, s, resultSchema, steps))}
}

func actionsModel(ctx context.Context, t *testing.T, resultSchema interface{}, env map[string]string) (*FacetsActionsResource, FacetsActionsResourceModel) {
	t.Helper()
	r, cfg := actionsConfig(ctx, t, resultSchema, env)
	var m FacetsActionsResourceModel
	if d := cfg.Get(ctx, &m); d.HasError() {
		t.Fatalf("decoding config: %v", d)
	}
	return r, m
}

func buildActionsTask(ctx context.Context, t *testing.T, resultSchema interface{}, env map[string]string) *unstructured.Unstructured {
	t.Helper()
	r, m := actionsModel(ctx, t, resultSchema, env)
	task, diags := r.buildTask(ctx, &m, testTaskName)
	if diags.HasError() {
		t.Fatalf("buildTask: %v", diags)
	}
	return task
}

func TestFacetsActionsBuildTask_NullSchemaRendersNothing(t *testing.T) {
	ctx := context.Background()
	task := buildActionsTask(ctx, t, nil, map[string]string{"B": "2", "A": "1"})
	assertNoContract(t, task)
}

func TestFacetsActionsBuildTask_ResultSchema(t *testing.T) {
	ctx := context.Background()
	task := buildActionsTask(ctx, t, testSchemaPretty, map[string]string{"B": "2", "A": "1"})
	assertContract(t, task, testActionName, testSchemaNormalized)

	steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
	if len(steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(steps))
	}
	// User env stays sorted, with the result file appended after it.
	if got := envNames(steps[0]); strings.Join(got, ",") != "A,B,FACETS_RESULT_FILE" {
		t.Errorf("step 0 env = %v", got)
	}
	if got := envNames(steps[1]); strings.Join(got, ",") != "FACETS_RESULT_FILE" {
		t.Errorf("step 1 env = %v", got)
	}
}

func TestFacetsActionsBuildTask_ReservedEnvRejected(t *testing.T) {
	ctx := context.Background()
	r, m := actionsModel(ctx, t, `{"type":"object"}`, map[string]string{"FACETS_RESULT_FILE": "/tmp/x"})
	if _, diags := r.buildTask(ctx, &m, testTaskName); !diags.HasError() {
		t.Error("expected buildTask to reject a reserved env var")
	}
}

// A schema unknown at validation is only checked at apply, by buildTask.
func TestFacetsActionsBuildTask_InvalidSchemaRejected(t *testing.T) {
	ctx := context.Background()
	r, m := actionsModel(ctx, t, `["not", "an", "object"]`, nil)
	_, diags := r.buildTask(ctx, &m, testTaskName)
	if !diags.HasError() {
		t.Fatal("expected buildTask to reject a non-object schema")
	}
	if d, ok := diags.Errors()[0].(diag.DiagnosticWithPath); !ok || !d.Path().Equal(path.Root("result_schema")) {
		t.Errorf("error not attributed to result_schema: %v", diags)
	}
}

func TestFacetsActionsValidateConfig(t *testing.T) {
	tests := []struct {
		name         string
		resultSchema interface{}
		env          map[string]string
		wantErr      string
	}{
		{name: "legacy", resultSchema: nil},
		{name: "legacy sets reserved env", resultSchema: nil, env: map[string]string{"FACETS_RESULT_FILE": "x"}},
		{name: "compact schema", resultSchema: `{"type":"object"}`},
		{name: "pretty schema", resultSchema: testSchemaPretty},
		{name: "empty object", resultSchema: `{}`},
		{name: "unknown schema", resultSchema: tftypes.UnknownValue, env: map[string]string{"FACETS_RESULT_FILE": "x"}},
		{name: "invalid JSON", resultSchema: `{"type": "object"`, wantErr: "not valid JSON"},
		{name: "empty string", resultSchema: ``, wantErr: "empty"},
		{name: "array", resultSchema: `[{"type":"object"}]`, wantErr: "must be a JSON object"},
		{name: "string", resultSchema: `"object"`, wantErr: "must be a JSON object"},
		{name: "JSON null", resultSchema: `null`, wantErr: "must be a JSON object"},
		{name: "two objects", resultSchema: `{} {}`, wantErr: "single JSON object"},
		{name: "reserved env", resultSchema: `{"type":"object"}`, env: map[string]string{"FACETS_RESULT_FILE": "x"}, wantErr: "reserved"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			r, cfg := actionsConfig(ctx, t, tt.resultSchema, tt.env)
			resp := &resource.ValidateConfigResponse{}
			r.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: cfg}, resp)
			assertDiag(t, resp, tt.wantErr)
		})
	}
}

// Import reads result_schema back from the Task, normalized, and a refresh
// against configuration written differently keeps the configured form: neither
// shows a diff.
func TestFacetsActionsImportAndRead_ResultSchemaRoundTrip(t *testing.T) {
	ctx := context.Background()
	built := buildActionsTask(ctx, t, testSchemaPretty, nil)

	c := testfake.NewClient(runtime.Object(built))
	r := &FacetsActionsResource{
		clientFactory: func() (dynamic.Interface, error) { return c, nil },
		credsFromEnv:  func() (map[string]string, error) { return nil, nil },
	}
	s := contractSchema(ctx, t, r)

	resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}
	r.ImportState(ctx, resource.ImportStateRequest{ID: built.GetNamespace() + "/" + built.GetName()}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("ImportState: %v", resp.Diagnostics)
	}
	var imported, importedName types.String
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("result_schema"), &imported)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("name"), &importedName)...)
	if imported.ValueString() != testSchemaNormalized {
		t.Errorf("imported result_schema = %v, want %s", imported, testSchemaNormalized)
	}
	// The name comes back verbatim from the action-name annotation.
	if importedName.ValueString() != testActionName {
		t.Errorf("imported name = %v, want %q", importedName, testActionName)
	}

	// Refresh with the configured (pretty) form in state: kept verbatim.
	state := types.StringValue(testSchemaPretty)
	syncResultSchema(built, types.StringValue(testActionName), &state)
	if state.ValueString() != testSchemaPretty {
		t.Errorf("refresh rewrote an equivalent schema: %q", state.ValueString())
	}
}

// facets_tekton_action_kubernetes import must succeed with the attributes it
// cannot reconstruct (labels, steps, params, ...) left null. Handing the
// partial model to State.Set failed with "Value Conversion Error" on the
// first unset object attribute (facets_resource).
func TestK8sImportState_PartialModel(t *testing.T) {
	ctx := context.Background()
	labels := map[string]string{
		"display_name": "Get-DB-s-Status", "resource_name": "db",
		"resource_kind": "postgres", "environment_unique_name": "dev",
	}
	r, _ := resourceWithFake(testfake.Task(k8sReadTestNamespace, k8sReadTestTaskName, labels))
	s := contractSchema(ctx, t, r)
	resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}
	r.ImportState(ctx, resource.ImportStateRequest{ID: k8sReadTestNamespace + "/" + k8sReadTestTaskName}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("ImportState: %v", resp.Diagnostics)
	}

	var name, taskName, resourceName types.String
	var labelsAttr types.Map
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("name"), &name)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("task_name"), &taskName)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("facets_resource_name"), &resourceName)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("labels"), &labelsAttr)...)
	if resp.Diagnostics.HasError() {
		t.Fatalf("reading imported state: %v", resp.Diagnostics)
	}
	if name.ValueString() != "Get-DB-s-Status" {
		t.Errorf("imported name = %v, want the display_name label", name)
	}
	if taskName.ValueString() != k8sReadTestTaskName {
		t.Errorf("imported task_name = %v, want %q", taskName, k8sReadTestTaskName)
	}
	if resourceName.ValueString() != "db" {
		t.Errorf("imported facets_resource_name = %v, want \"db\"", resourceName)
	}
	if !labelsAttr.IsNull() {
		t.Errorf("labels should be left null on import, got %v", labelsAttr)
	}
}

// Without the action-name annotation, facets_actions import leaves name null:
// the display_name label is lossy.
func TestImportState_NameWithoutAnnotation(t *testing.T) {
	ctx := context.Background()
	labels := map[string]string{
		"display_name": "Get-DB-s-Status", "resource_name": "db",
		"resource_kind": "postgres", "environment_unique_name": "dev",
	}
	c := testfake.NewClient(runtime.Object(testfake.Task("tekton-pipelines", "legacy", labels)))
	r := &FacetsActionsResource{
		clientFactory: func() (dynamic.Interface, error) { return c, nil },
		credsFromEnv:  func() (map[string]string, error) { return nil, nil },
	}
	s := contractSchema(ctx, t, r)
	resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "tekton-pipelines/legacy"}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("ImportState: %v", resp.Diagnostics)
	}
	var name types.String
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("name"), &name)...)
	if !name.IsNull() {
		t.Errorf("facets_actions imported name %v from a lossy label", name)
	}
}

// A steps list can be known while an element is not (`steps = [var.ok ?
// local.a : local.b]`). Validation must skip that element, not fail decoding
// the whole list, and still check the known ones.
func TestValidateConfig_UnknownStepElement(t *testing.T) {
	ctx := context.Background()
	r := &FacetsActionsResource{}
	s := contractSchema(ctx, t, r)
	listType := s.Attributes["steps"].GetType().TerraformType(ctx).(tftypes.List)
	unknownStep := tftypes.NewValue(listType.ElementType, tftypes.UnknownValue)

	validate := func(steps tftypes.Value) *resource.ValidateConfigResponse {
		cfg := tfsdk.Config{Schema: s, Raw: rawFromSchema(ctx, s, commonVals(ctx, s, `{"type":"object"}`, steps))}
		resp := &resource.ValidateConfigResponse{}
		r.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: cfg}, resp)
		return resp
	}

	assertDiag(t, validate(stepsRaw(ctx, s, unknownStep, stepRaw(ctx, s, "ok", nil))), "")
	// The known element is still checked.
	reserved := mapEnv(map[string]string{"FACETS_RESULT_FILE": "x"})
	assertDiag(t, validate(stepsRaw(ctx, s, unknownStep, stepRaw(ctx, s, "bad", reserved))), "reserved")
}

func TestSyncResultSchema(t *testing.T) {
	ctx := context.Background()
	built := buildActionsTask(ctx, t, testSchemaPretty, nil)

	withAnnotation := func(key, value string, remove bool) func() *unstructured.Unstructured {
		return func() *unstructured.Unstructured {
			task := built.DeepCopy()
			ann := task.GetAnnotations()
			if remove {
				delete(ann, key)
			} else {
				ann[key] = value
			}
			task.SetAnnotations(ann)
			return task
		}
	}

	tests := []struct {
		name     string
		task     func() *unstructured.Unstructured
		nullName bool
		prior    types.String
		want     types.String
	}{
		{
			name:  "legacy Task, null stays null",
			task:  func() *unstructured.Unstructured { return testfake.Task("ns", "t", nil) },
			prior: types.StringNull(),
			want:  types.StringNull(),
		},
		{
			name:  "import: no prior value takes the normalized annotation",
			task:  built.DeepCopy,
			prior: types.StringNull(),
			want:  types.StringValue(testSchemaNormalized),
		},
		{
			name:  "equivalent configured form is kept",
			task:  built.DeepCopy,
			prior: types.StringValue(testSchemaPretty),
			want:  types.StringValue(testSchemaPretty),
		},
		{
			name:  "compact configured form is kept",
			task:  built.DeepCopy,
			prior: types.StringValue(testSchemaNormalized),
			want:  types.StringValue(testSchemaNormalized),
		},
		{
			name:  "different schema in state is replaced",
			task:  built.DeepCopy,
			prior: types.StringValue(`{"type":"object"}`),
			want:  types.StringValue(testSchemaNormalized),
		},
		{
			name: "old result label from an earlier build is ignored",
			task: func() *unstructured.Unstructured {
				task := built.DeepCopy()
				labels := task.GetLabels()
				labels["facets.cloud/result"] = "true"
				task.SetLabels(labels)
				return task
			},
			prior: types.StringValue(testSchemaPretty),
			want:  types.StringValue(testSchemaPretty),
		},
		{
			name:  "result-schema annotation removed reads as no result",
			task:  withAnnotation(tekton.ResultSchemaAnnotation, "", true),
			prior: types.StringValue(testSchemaPretty),
			want:  types.StringNull(),
		},
		{
			name:  "blank result-schema annotation reads as no result",
			task:  withAnnotation(tekton.ResultSchemaAnnotation, "  ", false),
			prior: types.StringValue(testSchemaPretty),
			want:  types.StringNull(),
		},
		{
			name:  "action-name annotation removed reads as no result",
			task:  withAnnotation(tekton.ActionNameAnnotation, "", true),
			prior: types.StringValue(testSchemaPretty),
			want:  types.StringNull(),
		},
		{
			name:  "action-name annotation edited reads as no result",
			task:  withAnnotation(tekton.ActionNameAnnotation, "Get Status", false),
			prior: types.StringValue(testSchemaPretty),
			want:  types.StringNull(),
		},
		{
			name:     "null name in state (import without one) skips the name check",
			task:     withAnnotation(tekton.ActionNameAnnotation, "Get Status", false),
			nullName: true,
			prior:    types.StringNull(),
			want:     types.StringValue(testSchemaNormalized),
		},
		{
			name: "spec.results removed out of band reads as no result",
			task: func() *unstructured.Unstructured {
				task := built.DeepCopy()
				unstructured.RemoveNestedField(task.Object, "spec", "results")
				return task
			},
			prior: types.StringValue(testSchemaPretty),
			want:  types.StringNull(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := types.StringValue(testActionName)
			if tt.nullName {
				name = types.StringNull()
			}
			got := tt.prior
			syncResultSchema(tt.task(), name, &got)
			if !got.Equal(tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// result_schema must stay plain Optional: a Default (which requires Computed)
// would put a value in the plan of every existing action. The superseded
// attributes must be gone.
func TestResultSchemaAttributeShape(t *testing.T) {
	ctx := context.Background()
	s := contractSchema(ctx, t, NewFacetsActionsResource())
	attr, ok := s.Attributes["result_schema"].(schema.StringAttribute)
	if !ok {
		t.Fatalf("result_schema attribute missing or wrong type: %T", s.Attributes["result_schema"])
	}
	if !attr.IsOptional() || attr.IsComputed() || attr.Default != nil || len(attr.PlanModifiers) != 0 {
		t.Errorf("result_schema should be Optional only with no plan modifiers")
	}
	for _, gone := range []string{"action_key", "result"} {
		if _, ok := s.Attributes[gone]; ok {
			t.Errorf("superseded attribute %q still in the schema", gone)
		}
	}

	// Only facets_actions supports results; the deprecated tekton resources do not.
	for name, r := range map[string]resource.Resource{
		"facets_tekton_action_kubernetes": NewTektonActionKubernetesResource(),
		"facets_tekton_action_aws":        NewTektonActionAWSResource(),
	} {
		if _, ok := contractSchema(ctx, t, r).Attributes["result_schema"]; ok {
			t.Errorf("result_schema must not be on %s", name)
		}
	}
}

// --- helpers --------------------------------------------------------------

// assertNoContract checks a Task carries no part of the result contract. The
// action-name annotation is not part of it: every facets_actions Task has one.
func assertNoContract(t *testing.T, task *unstructured.Unstructured) {
	t.Helper()
	if _, found := task.GetAnnotations()[tekton.ResultSchemaAnnotation]; found {
		t.Error("Task without result_schema gained the result-schema annotation")
	}
	if _, found := tekton.ActionContractFromTask(task); found {
		t.Error("Task without result_schema reads back as returning a result")
	}
	if _, found := task.Object["spec"].(map[string]interface{})["results"]; found {
		t.Error("legacy Task gained spec.results")
	}
	if _, found := task.GetLabels()["facets.cloud/result"]; found {
		t.Error("Task carries the dropped facets.cloud/result label")
	}
	steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
	for i, s := range steps {
		for _, n := range envNames(s) {
			if n == tekton.ResultFileEnvVar {
				t.Errorf("legacy step %d gained %s", i, n)
			}
		}
	}
}

func assertContract(t *testing.T, task *unstructured.Unstructured, wantName, wantSchema string) {
	t.Helper()
	if _, found := task.GetLabels()["facets.cloud/result"]; found {
		t.Error("Task carries the dropped facets.cloud/result label")
	}
	ann := task.GetAnnotations()
	if got := ann[tekton.ActionNameAnnotation]; got != wantName {
		t.Errorf("action-name annotation = %q, want %q (raw, unsanitized)", got, wantName)
	}
	if got := ann[tekton.ResultSchemaAnnotation]; got != wantSchema {
		t.Errorf("result-schema annotation = %q, want %q", got, wantSchema)
	}
	if got, found := tekton.ActionContractFromTask(task); !found || got.ResultSchema != wantSchema || got.ActionName != wantName {
		t.Errorf("Task does not carry the whole contract: %+v found=%v", got, found)
	}
}

func envNames(step interface{}) []string {
	env, _ := step.(map[string]interface{})["env"].([]interface{})
	out := make([]string, 0, len(env))
	for _, e := range env {
		out = append(out, e.(map[string]interface{})["name"].(string))
	}
	return out
}

func assertDiag(t *testing.T, resp *resource.ValidateConfigResponse, wantErr string) {
	t.Helper()
	if wantErr == "" {
		if resp.Diagnostics.HasError() {
			t.Errorf("unexpected diagnostics: %v", resp.Diagnostics)
		}
		return
	}
	for _, d := range resp.Diagnostics.Errors() {
		if strings.Contains(d.Detail(), wantErr) {
			return
		}
	}
	t.Errorf("expected an error containing %q, got %v", wantErr, resp.Diagnostics)
}
