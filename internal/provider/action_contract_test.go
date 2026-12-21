package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton/testfake"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
)

// Tests for the action-result contract on facets_actions (design v2): the Task
// of an action with a title carries the result plumbing and the name/title
// annotations, and the Task of one without is exactly what provider 1.4
// rendered; the schema lives in facets.yaml, not here. Configurations are built as raw tftypes
// values against the resource's real schema and decoded through tfsdk.Config,
// so the models under test are exactly what Terraform would hand the provider.

// testActionName is an old-style name (no title): a space and an apostrophe,
// which the display_name label sanitizes away and the annotation must keep.
const testActionName = "Get DB's Status"

// testTaskName is the Task name the buildTask tests render under. The name is
// chosen by Create and kept in state, so buildTask takes it as given.
const testTaskName = "0123456789abcdef0123456789abcdef"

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

// commonVals returns a facets_actions configuration. name and title are each
// nil (null), a string, or tftypes.UnknownValue.
func commonVals(ctx context.Context, s schema.Schema, name, title interface{}, steps tftypes.Value) map[string]tftypes.Value {
	envType := s.Attributes["facets_environment"].GetType().TerraformType(ctx)
	resType := s.Attributes["facets_resource"].GetType().TerraformType(ctx)
	return map[string]tftypes.Value{
		"name":                 tftypes.NewValue(tftypes.String, name),
		"title":                tftypes.NewValue(tftypes.String, title),
		"facets_resource_name": tftypes.NewValue(tftypes.String, "db"),
		"facets_environment": tftypes.NewValue(envType, map[string]tftypes.Value{
			"unique_name": tftypes.NewValue(tftypes.String, "dev"),
		}),
		"facets_resource": tftypes.NewValue(resType, map[string]tftypes.Value{
			"kind": tftypes.NewValue(tftypes.String, "postgres"),
		}),
		"namespace": tftypes.NewValue(tftypes.String, "tekton-pipelines"),
		"steps":     steps,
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

func actionsConfig(ctx context.Context, t *testing.T, name, title interface{}, env map[string]string) (*FacetsActionsResource, tfsdk.Config) {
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
	return r, tfsdk.Config{Schema: s, Raw: rawFromSchema(ctx, s, commonVals(ctx, s, name, title, steps))}
}

func actionsModel(ctx context.Context, t *testing.T, name, title interface{}, env map[string]string) (*FacetsActionsResource, FacetsActionsResourceModel) {
	t.Helper()
	r, cfg := actionsConfig(ctx, t, name, title, env)
	var m FacetsActionsResourceModel
	if d := cfg.Get(ctx, &m); d.HasError() {
		t.Fatalf("decoding config: %v", d)
	}
	return r, m
}

func buildActionsTask(ctx context.Context, t *testing.T, name, title interface{}) *unstructured.Unstructured {
	t.Helper()
	r, m := actionsModel(ctx, t, name, title, nil)
	task, diags := r.buildTask(ctx, &m, testTaskName)
	if diags.HasError() {
		t.Fatalf("buildTask: %v", diags)
	}
	want := types.StringValue(tekton.ResultContractVersion)
	if title == nil {
		want = types.StringNull()
	}
	if !m.ResultContract.Equal(want) {
		t.Errorf("buildTask left result_contract = %v, want %v", m.ResultContract, want)
	}
	return task
}

// --- the Task ---------------------------------------------------------------

// An action without a title gets none of the result plumbing -- no annotation,
// no Task result, no FACETS_RESULT_FILE -- and result_contract null.
func TestFacetsActions_NoTitleRendersNoResultPlumbing(t *testing.T) {
	task := buildActionsTask(context.Background(), t, testActionName, nil)
	assertNoPlumbing(t, task)
	if got := resultContractFromTask(task); !got.IsNull() {
		t.Errorf("Read would record result_contract %v for it, want null", got)
	}
}

// The Task of an action without a title is byte-for-byte what provider 1.4.0
// rendered for the same configuration. testdata/facets_actions_task_v1.4.0.json
// was produced by v1.4.0's own buildTask (git archive v1.4.0) for the
// configuration below, so any drift from 1.4 -- which would put every existing
// action in its environment's next plan or apply -- fails here.
func TestFacetsActions_NoTitleTaskMatchesV140(t *testing.T) {
	t.Setenv("CLUSTER_ID", "c-1")
	ctx := context.Background()
	r := &FacetsActionsResource{
		credsFromEnv: func() (map[string]string, error) { return map[string]string{"TOKEN": "x"}, nil },
	}
	s := contractSchema(ctx, t, r)
	objType := s.Type().TerraformType(ctx).(tftypes.Object)
	stepT := objType.AttributeTypes["steps"].(tftypes.List).ElementType.(tftypes.Object)
	resT := stepT.AttributeTypes["resources"].(tftypes.Object)
	paramsT := objType.AttributeTypes["params"].(tftypes.List)
	mapS := tftypes.Map{ElementType: tftypes.String}
	str := func(v string) tftypes.Value { return tftypes.NewValue(tftypes.String, v) }

	run := stepRaw(ctx, s, "run", mapEnv(map[string]string{"B": "2", "A": "1"}))
	var runFields map[string]tftypes.Value
	if err := run.As(&runFields); err != nil {
		t.Fatal(err)
	}
	runFields["resources"] = tftypes.NewValue(resT, map[string]tftypes.Value{
		"requests": tftypes.NewValue(mapS, map[string]tftypes.Value{"cpu": str("100m")}),
		"limits":   tftypes.NewValue(mapS, nil),
	})
	run = tftypes.NewValue(stepT, runFields)

	vals := commonVals(ctx, s, testActionName, nil, stepsRaw(ctx, s, run, stepRaw(ctx, s, "report", nil)))
	vals["cloud_action"] = tftypes.NewValue(tftypes.Bool, false)
	vals["labels"] = tftypes.NewValue(mapS, map[string]tftypes.Value{"team": str("data")})
	vals["params"] = tftypes.NewValue(paramsT, []tftypes.Value{
		tftypes.NewValue(paramsT.ElementType, map[string]tftypes.Value{"name": str("replicas"), "type": str("string")}),
	})
	var m FacetsActionsResourceModel
	if d := (tfsdk.Plan{Schema: s, Raw: rawFromSchema(ctx, s, vals)}).Get(ctx, &m); d.HasError() {
		t.Fatalf("decoding: %v", d)
	}

	// 1.4 named the Task by the original formula; an upgraded action keeps it.
	taskName := tekton.GenerateNames("db", "dev", testActionName).TaskName
	task, diags := r.buildTask(ctx, &m, taskName)
	if diags.HasError() {
		t.Fatalf("buildTask: %v", diags)
	}

	golden, err := os.ReadFile(filepath.Join("testdata", "facets_actions_task_v1.4.0.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(task.Object)
	if err != nil {
		t.Fatal(err)
	}
	var gotV, wantV interface{}
	if err := json.Unmarshal(got, &gotV); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(golden, &wantV); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotV, wantV) {
		pretty, _ := json.MarshalIndent(gotV, "", "  ")
		t.Errorf("Task differs from what v1.4.0 rendered.\n got: %s\nwant: %s", pretty, golden)
	}
}

// An action with a title gets the whole plumbing, both annotations and
// result_contract v1.
func TestFacetsActions_TitleRendersResultPlumbing(t *testing.T) {
	task := buildActionsTask(context.Background(), t, "scale_up", "Scale Up")
	assertPlumbing(t, task)
	ann := task.GetAnnotations()
	if ann[tekton.ActionNameAnnotation] != "scale_up" || ann[tekton.ActionTitleAnnotation] != "Scale Up" {
		t.Errorf("annotations = %v", ann)
	}
	if len(ann) != 2 {
		t.Errorf("unexpected annotations (no schema annotation any more): %v", ann)
	}
}

// FACETS_RESULT_FILE is reserved on every action, with a title or without, so
// adding a title never turns a working step into a rejected one.
func TestFacetsActionsBuildTask_ReservedEnvRejected(t *testing.T) {
	ctx := context.Background()
	for _, title := range []interface{}{"Scale Up", nil} {
		r, m := actionsModel(ctx, t, "scale_up", title, map[string]string{"FACETS_RESULT_FILE": "/tmp/x"})
		_, diags := r.buildTask(ctx, &m, testTaskName)
		assertErrorContains(t, diags, "reserved")
	}
}

// buildTask enforces the gate too, for configuration that was unknown at
// validate time.
func TestFacetsActionsBuildTask_NameGate(t *testing.T) {
	ctx := context.Background()
	r, m := actionsModel(ctx, t, "Scale Up", "Scale Up", nil)
	_, diags := r.buildTask(ctx, &m, testTaskName)
	assertErrorContains(t, diags, "must be lowercase letters")
}

// --- validation ---------------------------------------------------------------

func TestFacetsActionsValidateConfig_NameGate(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, title interface{}
		wantErr     string
	}{
		{"scale_up", "Scale Up", ""},
		{"a", "A", ""},
		{"Scale Up", "Scale Up", "must be lowercase letters"},
		{"scale-up", "Scale Up", "must be lowercase letters"},
		{"_scale", "Scale", "must be lowercase letters"},
		{"1click", "One click", "must be lowercase letters"},
		{"a" + strings.Repeat("b", 63), "Long", "must be lowercase letters"},
		// Old style: no title, any name, no error.
		{"Scale Up", nil, ""},
		{"restart--db", nil, ""},
		// Unknown at validate time: left for apply.
		{tftypes.UnknownValue, "Scale Up", ""},
		{"Scale Up", tftypes.UnknownValue, ""},
	}
	for _, c := range cases {
		_, cfg := actionsConfig(ctx, t, c.name, c.title, nil)
		resp := &resource.ValidateConfigResponse{}
		(&FacetsActionsResource{}).ValidateConfig(ctx, resource.ValidateConfigRequest{Config: cfg}, resp)
		assertDiag(t, resp, c.wantErr)
	}
}

func TestFacetsActionsValidateConfig_ReservedEnvAlways(t *testing.T) {
	ctx := context.Background()
	for _, title := range []interface{}{nil, "Scale Up"} {
		_, cfg := actionsConfig(ctx, t, "scale_up", title, map[string]string{"FACETS_RESULT_FILE": "x"})
		resp := &resource.ValidateConfigResponse{}
		(&FacetsActionsResource{}).ValidateConfig(ctx, resource.ValidateConfigRequest{Config: cfg}, resp)
		assertDiag(t, resp, "reserved")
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
		cfg := tfsdk.Config{Schema: s, Raw: rawFromSchema(ctx, s, commonVals(ctx, s, "scale_up", "Scale Up", steps))}
		resp := &resource.ValidateConfigResponse{}
		r.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: cfg}, resp)
		return resp
	}

	assertDiag(t, validate(stepsRaw(ctx, s, unknownStep, stepRaw(ctx, s, "ok", nil))), "")
	reserved := mapEnv(map[string]string{"FACETS_RESULT_FILE": "x"})
	assertDiag(t, validate(stepsRaw(ctx, s, unknownStep, stepRaw(ctx, s, "bad", reserved))), "reserved")
}

// --- import -------------------------------------------------------------------

// Import restores name and title from the annotations and records the contract
// the Task carries.
func TestFacetsActionsImport_NameTitleAndContract(t *testing.T) {
	ctx := context.Background()
	built := buildActionsTask(ctx, t, "scale_up", "Scale Up")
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
	var name, title, contract types.String
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("name"), &name)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("title"), &title)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("result_contract"), &contract)...)
	if name.ValueString() != "scale_up" || title.ValueString() != "Scale Up" || contract.ValueString() != tekton.ResultContractVersion {
		t.Errorf("imported name=%v title=%v result_contract=%v", name, title, contract)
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

// Without the action-name annotation (an action without a title, or a Task
// provider 1.4 rendered), facets_actions import leaves name null (the
// display_name label is lossy) and records no contract.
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
	var name, contract types.String
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("name"), &name)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("result_contract"), &contract)...)
	if !name.IsNull() {
		t.Errorf("facets_actions imported name %v from a lossy label", name)
	}
	if !contract.IsNull() {
		t.Errorf("legacy Task imported result_contract %v, want null", contract)
	}
}

// --- schema -------------------------------------------------------------------

// result_schema is gone; title is plain Optional (no Default, so no value lands
// in the plan of an existing action); result_contract is Computed with the
// contract modifier.
func TestFacetsActionsSchema_V2Attributes(t *testing.T) {
	ctx := context.Background()
	s := contractSchema(ctx, t, NewFacetsActionsResource())
	for _, gone := range []string{"result_schema", "action_key", "result"} {
		if _, ok := s.Attributes[gone]; ok {
			t.Errorf("superseded attribute %q still in the schema", gone)
		}
	}
	title, ok := s.Attributes["title"].(schema.StringAttribute)
	if !ok || !title.IsOptional() || title.IsComputed() || title.Default != nil || len(title.PlanModifiers) != 0 {
		t.Errorf("title should be Optional only: %+v", s.Attributes["title"])
	}
	rc, ok := s.Attributes["result_contract"].(schema.StringAttribute)
	if !ok || !rc.IsComputed() || rc.IsOptional() || rc.IsRequired() {
		t.Fatalf("result_contract should be Computed only: %+v", s.Attributes["result_contract"])
	}
	if len(rc.PlanModifiers) != 1 {
		t.Fatalf("result_contract plan modifiers = %d", len(rc.PlanModifiers))
	}
	if _, ok := rc.PlanModifiers[0].(resultContractModifier); !ok {
		t.Errorf("result_contract modifier = %T", rc.PlanModifiers[0])
	}

	for name, r := range map[string]resource.Resource{
		"facets_tekton_action_kubernetes": NewTektonActionKubernetesResource(),
		"facets_tekton_action_aws":        NewTektonActionAWSResource(),
	} {
		for _, a := range []string{"title", "result_contract", "result_schema"} {
			if _, ok := contractSchema(ctx, t, r).Attributes[a]; ok {
				t.Errorf("%s must not be on %s", a, name)
			}
		}
	}
}

// The modifier plans from title alone, whatever the state holds: v1 when title
// is set, null when it is not, unknown while it is unknown. Destroy plans are
// left alone.
func TestResultContractModifier(t *testing.T) {
	ctx := context.Background()
	s := contractSchema(ctx, t, NewFacetsActionsResource())
	cases := []struct {
		title interface{}
		want  types.String
	}{
		{"Scale Up", types.StringValue(tekton.ResultContractVersion)},
		{nil, types.StringNull()},
		{tftypes.UnknownValue, types.StringUnknown()},
	}
	for _, c := range cases {
		planRaw := rawFromSchema(ctx, s, map[string]tftypes.Value{"title": tftypes.NewValue(tftypes.String, c.title)})
		for _, state := range []types.String{types.StringNull(), types.StringValue(""), types.StringValue("v1"), types.StringUnknown()} {
			req := planmodifier.StringRequest{
				Plan:       tfsdk.Plan{Schema: s, Raw: planRaw},
				StateValue: state,
				PlanValue:  types.StringUnknown(),
			}
			resp := &planmodifier.StringResponse{PlanValue: req.PlanValue}
			resultContractModifier{}.PlanModifyString(ctx, req, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("title %v: %v", c.title, resp.Diagnostics)
			}
			if !resp.PlanValue.Equal(c.want) {
				t.Errorf("title %v, state %v: planned %v, want %v", c.title, state, resp.PlanValue, c.want)
			}
		}
	}
	destroy := planmodifier.StringRequest{
		Plan:      tfsdk.Plan{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)},
		PlanValue: types.StringNull(),
	}
	resp := &planmodifier.StringResponse{PlanValue: destroy.PlanValue}
	resultContractModifier{}.PlanModifyString(ctx, destroy, resp)
	if !resp.PlanValue.IsNull() {
		t.Errorf("destroy planned %v", resp.PlanValue)
	}
}

// Read records v1 for the whole contract, null for none of it and "" for part
// of it, so only a Task that disagrees with its title plans a change.
func TestResultContractFromTask(t *testing.T) {
	ctx := context.Background()
	full := buildActionsTask(ctx, t, "scale_up", "Scale Up")
	if got := resultContractFromTask(full); !got.Equal(types.StringValue(tekton.ResultContractVersion)) {
		t.Errorf("full plumbing: %v", got)
	}
	if got := resultContractFromTask(buildActionsTask(ctx, t, testActionName, nil)); !got.IsNull() {
		t.Errorf("no plumbing: %v, want null", got)
	}
	partials := map[string]func(*unstructured.Unstructured){
		"no result":      func(u *unstructured.Unstructured) { unstructured.RemoveNestedField(u.Object, "spec", "results") },
		"no annotations": func(u *unstructured.Unstructured) { u.SetAnnotations(nil) },
		"only the title annotation": func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{tekton.ActionTitleAnnotation: "Scale Up"})
			unstructured.RemoveNestedField(u.Object, "spec", "results")
			steps, _, _ := unstructured.NestedSlice(u.Object, "spec", "steps")
			for _, st := range steps {
				delete(st.(map[string]interface{}), "env")
			}
			_ = unstructured.SetNestedSlice(u.Object, steps, "spec", "steps")
		},
	}
	for name, strip := range partials {
		task := full.DeepCopy()
		strip(task)
		if got := resultContractFromTask(task); !got.Equal(types.StringValue("")) {
			t.Errorf("%s: %v, want \"\"", name, got)
		}
	}
}

// --- helpers --------------------------------------------------------------

// assertPlumbing checks the Task carries the whole result plumbing: the
// facets_result result, FACETS_RESULT_FILE as the last env of every step, and
// no schema annotation or result label.
func assertPlumbing(t *testing.T, task *unstructured.Unstructured) {
	t.Helper()
	if got := tekton.ResultContractOf(task); got != tekton.ResultContractVersion {
		t.Errorf("ResultContractOf = %q", got)
	}
	if _, found := task.GetAnnotations()["facets.cloud/result-schema"]; found {
		t.Error("Task carries the retired result-schema annotation")
	}
	if _, found := task.GetLabels()["facets.cloud/result"]; found {
		t.Error("Task carries the dropped facets.cloud/result label")
	}
	steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
	if len(steps) == 0 {
		t.Fatal("no steps")
	}
	for i, s := range steps {
		names := envNames(s)
		if len(names) == 0 || names[len(names)-1] != tekton.ResultFileEnvVar {
			t.Errorf("step %d env = %v, want %s last", i, names, tekton.ResultFileEnvVar)
		}
	}
}

// assertNoPlumbing checks the Task carries no part of the result contract:
// what an action without a title, and every Task provider 1.4, renders.
func assertNoPlumbing(t *testing.T, task *unstructured.Unstructured) {
	t.Helper()
	if tekton.HasResultPlumbing(task) {
		t.Errorf("Task carries result plumbing: annotations=%v", task.GetAnnotations())
	}
	if ann := task.GetAnnotations(); len(ann) != 0 {
		t.Errorf("annotations = %v, want none", ann)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(task.Object, "spec", "results"); found {
		t.Error("Task has spec.results")
	}
	steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
	for i, s := range steps {
		for _, n := range envNames(s) {
			if n == tekton.ResultFileEnvVar {
				t.Errorf("step %d sets %s", i, n)
			}
		}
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

func assertErrorContains(t *testing.T, diags diag.Diagnostics, want string) {
	t.Helper()
	for _, d := range diags.Errors() {
		if strings.Contains(d.Detail(), want) {
			return
		}
	}
	t.Errorf("expected an error containing %q, got %v", want, diags)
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

// A title unknown at plan can resolve to "" at apply, past the config
// validator; the apply must fail rather than render half the contract.
func TestFacetsActionsBuildTask_RejectsATitleThatResolvedEmpty(t *testing.T) {
	ctx := context.Background()
	r, m := actionsModel(ctx, t, "scale_up", "", nil)
	_, diags := r.buildTask(ctx, &m, testTaskName)
	assertErrorContains(t, diags, "resolved to an empty string")
	if n := len(diags.Errors()); n != 1 {
		t.Errorf("empty title at apply produced %d errors, want 1: %v", n, diags)
	}

	if applyTitleDiags(types.StringNull()).HasError() {
		t.Fatal("a null title must stay an old-style action")
	}
	if applyTitleDiags(types.StringUnknown()).HasError() {
		t.Fatal("an unknown title is left for apply")
	}
	// The name gate leaves an empty title alone, so the error is reported once.
	if nameGateDiags(types.StringValue("Scale Up"), types.StringValue("")).HasError() {
		t.Fatal("nameGateDiags reported an empty title; that is applyTitleDiags' job")
	}
}

// A literal title = "" in configuration is one error, from the schema's
// LengthAtLeast(1) validator; ValidateConfig must not add a second one.
func TestFacetsActionsValidateConfig_EmptyTitleIsOneError(t *testing.T) {
	ctx := context.Background()
	r, cfg := actionsConfig(ctx, t, "scale_up", "", nil)
	diags := validateConfig(t, "facets_actions", r, cfg.Raw)
	var errs []string
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			errs = append(errs, d.Summary+": "+d.Detail)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("title = \"\" produced %d errors, want exactly 1: %v", len(errs), errs)
	}
	if !strings.Contains(errs[0], "at least 1") {
		t.Errorf("the one error is not the length validator's: %s", errs[0])
	}
}
