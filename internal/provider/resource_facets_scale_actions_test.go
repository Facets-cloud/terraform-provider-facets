package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton/testfake"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const scaleTestNamespace = "tekton-pipelines"

// --- Value builders --------------------------------------------------------

func str(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }

func strMap(m map[string]string) tftypes.Value {
	vals := map[string]tftypes.Value{}
	for k, v := range m {
		vals[k] = str(v)
	}
	return tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, vals)
}

// objectValue builds a value of typ, null for every attribute not given.
func objectValue(typ tftypes.Object, attrs map[string]tftypes.Value) tftypes.Value {
	vals := map[string]tftypes.Value{}
	for name, at := range typ.AttributeTypes {
		if v, ok := attrs[name]; ok {
			vals[name] = v
		} else {
			vals[name] = tftypes.NewValue(at, nil)
		}
	}
	return tftypes.NewValue(typ, vals)
}

func resourceSchema(t *testing.T, r resource.Resource) (tfsdk.Plan, tftypes.Object) {
	t.Helper()
	var resp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", resp.Diagnostics)
	}
	typ := resp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	return tfsdk.Plan{Schema: resp.Schema}, typ
}

// scaleBlock builds a scale_down / scale_up value with one step.
func scaleBlock(typ tftypes.Object, attr, display string) tftypes.Value {
	blockT := typ.AttributeTypes[attr].(tftypes.Object)
	listT := blockT.AttributeTypes["steps"].(tftypes.List)
	stepT := listT.ElementType.(tftypes.Object)
	step := objectValue(stepT, map[string]tftypes.Value{
		"name":   str("run"),
		"image":  str("bitnami/kubectl:1.31"),
		"script": str("echo " + attr),
	})
	return objectValue(blockT, map[string]tftypes.Value{
		"name":  str(display),
		"steps": tftypes.NewValue(listT, []tftypes.Value{step}),
	})
}

// scaleConfig is a complete facets_scale_actions value; overrides replace
// top-level attributes (pass a typed null to drop one).
func scaleConfig(typ tftypes.Object, overrides map[string]tftypes.Value) tftypes.Value {
	attrs := map[string]tftypes.Value{
		"name":                 str("deployment"),
		"facets_resource_name": str("api"),
		"facets_environment": objectValue(typ.AttributeTypes["facets_environment"].(tftypes.Object),
			map[string]tftypes.Value{"unique_name": str("prod")}),
		"facets_resource": objectValue(typ.AttributeTypes["facets_resource"].(tftypes.Object),
			map[string]tftypes.Value{"kind": str("service")}),
		"namespace":    str(scaleTestNamespace),
		"cloud_action": tftypes.NewValue(tftypes.Bool, false),
		"scale_down":   scaleBlock(typ, "scale_down", "Scale down deployment"),
		"scale_up":     scaleBlock(typ, "scale_up", "Scale up deployment"),
	}
	for k, v := range overrides {
		attrs[k] = v
	}
	return objectValue(typ, attrs)
}

func scaleResourceWithFake(creds map[string]string, seed ...runtime.Object) (*FacetsScaleActionsResource, *dynamicfake.FakeDynamicClient) {
	c := testfake.NewClient(seed...)
	return &FacetsScaleActionsResource{
		clientFactory: func() (dynamic.Interface, error) { return c, nil },
		credsFromEnv:  func() (map[string]string, error) { return creds, nil },
	}, c
}

// createScale runs Create against the given config and returns the new state.
func createScale(t *testing.T, r *FacetsScaleActionsResource, cfg tftypes.Value) (tfsdk.State, FacetsScaleActionsResourceModel, diag.Diagnostics) {
	t.Helper()
	plan, typ := resourceSchema(t, r)
	plan.Raw = cfg
	resp := resource.CreateResponse{State: tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(typ, nil)}}
	r.Create(context.Background(), resource.CreateRequest{Plan: plan}, &resp)
	var m FacetsScaleActionsResourceModel
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Get(context.Background(), &m)...)
	}
	return resp.State, m, resp.Diagnostics
}

func getTask(t *testing.T, c dynamic.Interface, name string) (*unstructured.Unstructured, error) {
	t.Helper()
	return c.Resource(testfake.TaskGVR).Namespace(scaleTestNamespace).Get(context.Background(), name, metav1.GetOptions{})
}

// --- Create ----------------------------------------------------------------

func TestScaleCreate_TwoTasksWithReleaseTypeLabels(t *testing.T) {
	r, c := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	_, m, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatalf("create: %v", diags)
	}

	wantDown := tekton.GenerateNames("api", "prod", "deployment-scale-down").TaskName
	wantUp := tekton.GenerateNames("api", "prod", "deployment-scale-up").TaskName
	if m.ScaleDownTaskName.ValueString() != wantDown || m.ScaleUpTaskName.ValueString() != wantUp {
		t.Fatalf("task names = %s / %s, want %s / %s",
			m.ScaleDownTaskName.ValueString(), m.ScaleUpTaskName.ValueString(), wantDown, wantUp)
	}
	if want := scaleTestNamespace + "/" + wantDown + "/" + wantUp; m.ID.ValueString() != want {
		t.Errorf("id = %q, want %q", m.ID.ValueString(), want)
	}

	for _, tc := range []struct{ name, releaseType, display string }{
		{wantDown, "scale-down", "Scale-down-deployment"},
		{wantUp, "scale-up", "Scale-up-deployment"},
	} {
		task, err := getTask(t, c, tc.name)
		if err != nil {
			t.Fatalf("task %s: %v", tc.name, err)
		}
		labels := task.GetLabels()
		want := map[string]string{
			tekton.ReleaseTypeLabel:   tc.releaseType,
			"display_name":            tc.display,
			"resource_name":           "api",
			"resource_kind":           "service",
			"environment_unique_name": "prod",
			"cloud_action":            "false",
		}
		for k, v := range want {
			if labels[k] != v {
				t.Errorf("%s: label %s = %q, want %q", tc.releaseType, k, labels[k], v)
			}
		}
		if _, ok := labels["cluster_id"]; !ok {
			t.Errorf("%s: missing cluster_id label, which the control plane selects on", tc.releaseType)
		}
		params, _, _ := unstructured.NestedSlice(task.Object, "spec", "params")
		if len(params) != 0 {
			t.Errorf("%s: params = %v, want none (the control plane passes none)", tc.releaseType, params)
		}
	}
}

// The control plane runs the Tasks unattended; renaming the text shown in
// Facets must not change which objects exist.
func TestScaleNames_StableAcrossDisplayNameChange(t *testing.T) {
	r, _ := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	_, a, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatal(diags)
	}
	r2, _ := scaleResourceWithFake(nil)
	_, b, diags := createScale(t, r2, scaleConfig(typ, map[string]tftypes.Value{
		"scale_down": scaleBlock(typ, "scale_down", "Put it to sleep"),
	}))
	if diags.HasError() {
		t.Fatal(diags)
	}
	if a.ScaleDownTaskName != b.ScaleDownTaskName {
		t.Errorf("display name changed the Task name: %s -> %s", a.ScaleDownTaskName, b.ScaleDownTaskName)
	}
}

func TestScaleCreate_OneSharedSecret(t *testing.T) {
	r, c := scaleResourceWithFake(map[string]string{"AWS_ACCESS_KEY_ID": "x"})
	_, typ := resourceSchema(t, r)
	_, m, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatalf("create: %v", diags)
	}

	secret := m.CredentialsSecret.ValueString()
	if !strings.HasPrefix(secret, scaleCredentialsSecretPrefix+"-") {
		t.Errorf("credentials_secret = %q, want prefix %s", secret, scaleCredentialsSecretPrefix)
	}
	if _, err := c.Resource(testfake.SecretGVR).Namespace(scaleTestNamespace).Get(context.Background(), secret, metav1.GetOptions{}); err != nil {
		t.Fatalf("secret not created: %v", err)
	}

	for _, name := range []string{m.ScaleDownTaskName.ValueString(), m.ScaleUpTaskName.ValueString()} {
		task, _ := getTask(t, c, name)
		steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
		envFrom, _, _ := unstructured.NestedSlice(steps[0].(map[string]interface{}), "envFrom")
		if len(envFrom) != 1 {
			t.Fatalf("task %s: envFrom = %v, want the shared Secret", name, envFrom)
		}
		ref, _, _ := unstructured.NestedString(envFrom[0].(map[string]interface{}), "secretRef", "name")
		if ref != secret {
			t.Errorf("task %s references %q, want %q", name, ref, secret)
		}
	}
}

func TestScaleCreate_GeneratedLabelsWinAndReservedKeyDropped(t *testing.T) {
	r, c := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	_, m, diags := createScale(t, r, scaleConfig(typ, map[string]tftypes.Value{
		"labels": strMap(map[string]string{
			"resource_name": "spoofed",
			"team":          "payments",
		}),
	}))
	if diags.HasError() {
		t.Fatalf("create: %v", diags)
	}
	task, _ := getTask(t, c, m.ScaleUpTaskName.ValueString())
	labels := task.GetLabels()
	if labels["resource_name"] != "api" {
		t.Errorf("custom label overrode a generated one: resource_name = %q", labels["resource_name"])
	}
	if labels["team"] != "payments" {
		t.Errorf("custom label dropped: team = %q", labels["team"])
	}

	// Schema validation stops the reserved key at plan time, but skips unknown
	// values; the label builder must drop it too.
	md := tekton.NewResourceMetadata("x", "api", "service", "prod", false,
		map[string]string{tekton.ReleaseTypeLabel: "scale-down"})
	if _, ok := md.Labels()[tekton.ReleaseTypeLabel]; ok {
		t.Error("a custom label set the reserved release-type label")
	}
	md.ReleaseType = "scale-up"
	md.CustomLabels = map[string]string{tekton.ReleaseTypeLabel: "scale-down"}
	if got := md.Labels()[tekton.ReleaseTypeLabel]; got != "scale-up" {
		t.Errorf("release-type = %q, want the generated scale-up", got)
	}
}

// A scale-down left behind on its own would let the control plane take the
// workload down with nothing to bring it back.
func TestScaleCreate_ScaleDownFails_NoHalfPairLeft(t *testing.T) {
	r, c := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	down := tekton.GenerateNames("api", "prod", "deployment-scale-down").TaskName
	up := tekton.GenerateNames("api", "prod", "deployment-scale-up").TaskName
	testfake.WithErrorOnGVRAndName(c, "create", testfake.TaskGVR, down, testfake.ErrInternalServer("etcd unavailable"))

	_, _, diags := createScale(t, r, scaleConfig(typ, nil))
	if !diags.HasError() {
		t.Fatal("expected the scale-down create error to surface")
	}
	if _, err := getTask(t, c, up); !apierrors.IsNotFound(err) {
		t.Errorf("scale-up Task not rolled back: err=%v", err)
	}
}

func TestScaleCreate_ScaleUpFails_ScaleDownNeverCreated(t *testing.T) {
	r, c := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	down := tekton.GenerateNames("api", "prod", "deployment-scale-down").TaskName
	up := tekton.GenerateNames("api", "prod", "deployment-scale-up").TaskName
	testfake.WithErrorOnGVRAndName(c, "create", testfake.TaskGVR, up, testfake.ErrInternalServer("etcd unavailable"))

	_, _, diags := createScale(t, r, scaleConfig(typ, nil))
	if !diags.HasError() {
		t.Fatal("expected the scale-up create error to surface")
	}
	if _, err := getTask(t, c, down); !apierrors.IsNotFound(err) {
		t.Errorf("scale-down Task created without its scale-up: err=%v", err)
	}
}

// --- Read --------------------------------------------------------------------

func readScale(t *testing.T, r *FacetsScaleActionsResource, state tfsdk.State) resource.ReadResponse {
	t.Helper()
	resp := resource.ReadResponse{State: state}
	r.Read(context.Background(), resource.ReadRequest{State: state}, &resp)
	return resp
}

func TestScaleRead_BothPresent_KeepsState(t *testing.T) {
	r, _ := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	state, _, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatal(diags)
	}
	resp := readScale(t, r, state)
	if resp.Diagnostics.HasError() || resp.State.Raw.IsNull() {
		t.Fatalf("healthy pair dropped from state: %v", resp.Diagnostics)
	}
}

func TestScaleRead_EitherTaskMissing_RemovesState(t *testing.T) {
	for _, missing := range []string{"scale-down", "scale-up"} {
		t.Run(missing, func(t *testing.T) {
			r, c := scaleResourceWithFake(nil)
			_, typ := resourceSchema(t, r)
			state, m, diags := createScale(t, r, scaleConfig(typ, nil))
			if diags.HasError() {
				t.Fatal(diags)
			}
			name := m.ScaleDownTaskName.ValueString()
			if missing == "scale-up" {
				name = m.ScaleUpTaskName.ValueString()
			}
			if err := c.Resource(testfake.TaskGVR).Namespace(scaleTestNamespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			resp := readScale(t, r, state)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			if !resp.State.Raw.IsNull() {
				t.Error("pair with a missing half kept in state; the next apply would not recreate it")
			}
			if resp.Diagnostics.WarningsCount() == 0 {
				t.Error("no warning that the surviving half can still be run")
			}
		})
	}
}

func TestScaleRead_TransientError_RetainsState(t *testing.T) {
	r, c := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	state, _, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatal(diags)
	}
	testfake.WithError(c, "get", testfake.TaskGVR, testfake.ErrServiceUnavailable("apiserver down"))
	resp := readScale(t, r, state)
	if !resp.Diagnostics.HasError() {
		t.Error("expected the transient error to surface")
	}
	if resp.State.Raw.IsNull() {
		t.Error("transient error dropped state; the next apply would recreate live Tasks")
	}
}

// --- Delete ------------------------------------------------------------------

func deleteScale(r *FacetsScaleActionsResource, state tfsdk.State) diag.Diagnostics {
	resp := resource.DeleteResponse{State: state}
	r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
	return resp.Diagnostics
}

func TestScaleDelete_RemovesBothTasksAndSecret(t *testing.T) {
	r, c := scaleResourceWithFake(map[string]string{"AWS_ACCESS_KEY_ID": "x"})
	_, typ := resourceSchema(t, r)
	state, m, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatal(diags)
	}
	if diags := deleteScale(r, state); diags.HasError() {
		t.Fatalf("delete: %v", diags)
	}
	for _, name := range []string{m.ScaleDownTaskName.ValueString(), m.ScaleUpTaskName.ValueString()} {
		if _, err := getTask(t, c, name); !apierrors.IsNotFound(err) {
			t.Errorf("task %s still present: err=%v", name, err)
		}
	}
	if _, err := c.Resource(testfake.SecretGVR).Namespace(scaleTestNamespace).Get(context.Background(), m.CredentialsSecret.ValueString(), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("credentials Secret still present: err=%v", err)
	}
}

func TestScaleDelete_ScaleDownFails_ScaleUpKept(t *testing.T) {
	r, c := scaleResourceWithFake(map[string]string{"AWS_ACCESS_KEY_ID": "x"})
	_, typ := resourceSchema(t, r)
	state, m, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatal(diags)
	}
	testfake.WithErrorOnGVRAndName(c, "delete", testfake.TaskGVR, m.ScaleDownTaskName.ValueString(),
		testfake.ErrForbidden(testfake.TaskGVR, m.ScaleDownTaskName.ValueString()))

	if diags := deleteScale(r, state); !diags.HasError() {
		t.Fatal("expected the scale-down delete error to surface")
	}
	if _, err := getTask(t, c, m.ScaleUpTaskName.ValueString()); err != nil {
		t.Errorf("scale-up deleted while its scale-down survives: err=%v", err)
	}
	if _, err := c.Resource(testfake.SecretGVR).Namespace(scaleTestNamespace).Get(context.Background(), m.CredentialsSecret.ValueString(), metav1.GetOptions{}); err != nil {
		t.Errorf("Secret deleted while Tasks referencing it survive: err=%v", err)
	}
}

// --- Update ------------------------------------------------------------------

func TestScaleUpdate_RewritesBothTasks(t *testing.T) {
	r, c := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	state, m, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatal(diags)
	}

	plan, _ := resourceSchema(t, r)
	plan.Raw = scaleConfig(typ, map[string]tftypes.Value{
		"cloud_action": tftypes.NewValue(tftypes.Bool, true),
	})
	resp := resource.UpdateResponse{State: state}
	r.Update(context.Background(), resource.UpdateRequest{Plan: plan, State: state}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics)
	}
	for _, name := range []string{m.ScaleDownTaskName.ValueString(), m.ScaleUpTaskName.ValueString()} {
		task, _ := getTask(t, c, name)
		if got := task.GetLabels()["cloud_action"]; got != "true" {
			t.Errorf("task %s: cloud_action = %q after update, want true", name, got)
		}
	}
}

// --- Import ------------------------------------------------------------------

func TestScaleImport_RejectsMismatchedTasks(t *testing.T) {
	pair := func(name, releaseType, resourceName string) *unstructured.Unstructured {
		return testfake.Task(scaleTestNamespace, name, map[string]string{
			tekton.ReleaseTypeLabel:   releaseType,
			"resource_name":           resourceName,
			"environment_unique_name": "prod",
		})
	}
	r, _ := scaleResourceWithFake(nil,
		pair("down", "scale-down", "api"), pair("up", "scale-up", "api"), pair("other-up", "scale-up", "worker"))
	_, typ := resourceSchema(t, r)
	plan, _ := resourceSchema(t, r)

	importID := func(id string) resource.ImportStateResponse {
		resp := resource.ImportStateResponse{State: tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(typ, nil)}}
		r.ImportState(context.Background(), resource.ImportStateRequest{ID: id}, &resp)
		return resp
	}
	if resp := importID("up/down"); !resp.Diagnostics.HasError() {
		t.Error("swapped import ID accepted")
	}
	if resp := importID("down/other-up"); !resp.Diagnostics.HasError() {
		t.Error("halves of different pairs accepted")
	}
	resp := importID(scaleTestNamespace + "/down/up")
	if resp.Diagnostics.HasError() {
		t.Fatalf("valid import ID rejected: %v", resp.Diagnostics)
	}
	var m FacetsScaleActionsResourceModel
	resp.State.Get(context.Background(), &m)
	if m.ScaleDownTaskName.ValueString() != "down" || m.ScaleUpTaskName.ValueString() != "up" ||
		m.ID.ValueString() != scaleTestNamespace+"/down/up" {
		t.Errorf("imported state = %s / %s / %s", m.ID, m.ScaleDownTaskName, m.ScaleUpTaskName)
	}
}

// --- Config validation (through the provider server, as Terraform calls it) ---

func validateConfig(t *testing.T, typeName string, r resource.Resource, cfg tftypes.Value) []*tfprotov6.Diagnostic {
	t.Helper()
	_, typ := resourceSchema(t, r)
	dv, err := tfprotov6.NewDynamicValue(typ, cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := providerserver.NewProtocol6(New("test")())()
	resp, err := srv.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: typeName,
		Config:   &dv,
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Diagnostics
}

func hasDiag(diags []*tfprotov6.Diagnostic, summary string) bool {
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityError && d.Summary == summary {
			return true
		}
	}
	return false
}

func TestScaleConfig_BothBlocksRequired(t *testing.T) {
	r := NewFacetsScaleActionsResource()
	_, typ := resourceSchema(t, r)

	if diags := validateConfig(t, "facets_scale_actions", r, scaleConfig(typ, nil)); len(diags) != 0 {
		for _, d := range diags {
			t.Errorf("complete config rejected: %s: %s", d.Summary, d.Detail)
		}
	}
	for _, missing := range []string{"scale_down", "scale_up"} {
		cfg := scaleConfig(typ, map[string]tftypes.Value{missing: tftypes.NewValue(typ.AttributeTypes[missing], nil)})
		if !hasDiag(validateConfig(t, "facets_scale_actions", r, cfg), "Missing Configuration for Required Attribute") {
			t.Errorf("config without %s accepted", missing)
		}
	}
}

func TestReservedLabel_RejectedOnEveryResourceWithLabels(t *testing.T) {
	cases := []struct {
		typeName string
		r        resource.Resource
	}{
		{"facets_actions", NewFacetsActionsResource()},
		{"facets_tekton_action_kubernetes", NewTektonActionKubernetesResource()},
		{"facets_scale_actions", NewFacetsScaleActionsResource()},
	}
	for _, tc := range cases {
		_, typ := resourceSchema(t, tc.r)
		// The second key sanitizes to the reserved one.
		for _, key := range []string{tekton.ReleaseTypeLabel, "facets.cloud/release type"} {
			cfg := objectValue(typ, map[string]tftypes.Value{"labels": strMap(map[string]string{key: "scale-down"})})
			if !hasDiag(validateConfig(t, tc.typeName, tc.r, cfg), "Reserved label") {
				t.Errorf("%s accepted labels key %q", tc.typeName, key)
			}
		}
		cfg := objectValue(typ, map[string]tftypes.Value{"labels": strMap(map[string]string{"team": "payments"})})
		if hasDiag(validateConfig(t, tc.typeName, tc.r, cfg), "Reserved label") {
			t.Errorf("%s rejected an ordinary label", tc.typeName)
		}
	}
}

// facets_tekton_action_aws has no labels attribute, so the reserved key cannot
// reach it. Adding one must bring the validator with it.
func TestReservedLabel_AWSActionHasNoLabels(t *testing.T) {
	var resp resource.SchemaResponse
	NewTektonActionAWSResource().Schema(context.Background(), resource.SchemaRequest{}, &resp)
	if _, ok := resp.Schema.Attributes["labels"]; ok {
		t.Error("facets_tekton_action_aws gained a labels attribute: add noReservedLabels to it")
	}
}

// Identity changes must replace (Update would look for Tasks that do not exist),
// except straight after a partial import, which leaves the prior value null.
func TestScaleIdentity_ReplaceUnlessImported(t *testing.T) {
	_, typ := resourceSchema(t, NewFacetsScaleActionsResource())
	stateRaw := scaleConfig(typ, nil)
	for _, tc := range []struct {
		prior tftypes.Value
		want  bool
	}{
		{str("deployment"), true},
		{tftypes.NewValue(tftypes.String, nil), false},
	} {
		req := planmodifier.StringRequest{
			State:      tfsdk.State{Raw: stateRaw},
			Plan:       tfsdk.Plan{Raw: stateRaw},
			StateValue: types.StringNull(),
			PlanValue:  types.StringValue("statefulset"),
		}
		if !tc.prior.IsNull() {
			req.StateValue = types.StringValue("deployment")
		}
		var resp planmodifier.StringResponse
		replaceIdentityString().PlanModifyString(context.Background(), req, &resp)
		if resp.RequiresReplace != tc.want {
			t.Errorf("prior=%v: RequiresReplace = %v, want %v", tc.prior, resp.RequiresReplace, tc.want)
		}
	}
}
