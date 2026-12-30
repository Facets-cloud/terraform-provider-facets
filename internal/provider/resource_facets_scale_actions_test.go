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

const (
	scaleTestNamespace = "tekton-pipelines"
	scaleTestClusterID = "cluster-1155"
)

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

// createScale runs Create against the given config, with CLUSTER_ID set as the
// runner sets it, and returns the new state.
func createScale(t *testing.T, r *FacetsScaleActionsResource, cfg tftypes.Value) (tfsdk.State, FacetsScaleActionsResourceModel, diag.Diagnostics) {
	t.Helper()
	t.Setenv("CLUSTER_ID", scaleTestClusterID)
	return createScaleWithEnv(t, r, cfg)
}

// createScaleWithEnv runs Create with the environment as the caller left it.
func createScaleWithEnv(t *testing.T, r *FacetsScaleActionsResource, cfg tftypes.Value) (tfsdk.State, FacetsScaleActionsResourceModel, diag.Diagnostics) {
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

	wantDown := "scale-down-" + tekton.GenerateNames("api", "prod", "deployment-scale-down").TaskName
	wantUp := "scale-up-" + tekton.GenerateNames("api", "prod", "deployment-scale-up").TaskName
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
			// The control plane selects on it.
			"cluster_id": scaleTestClusterID,
		}
		for k, v := range want {
			if labels[k] != v {
				t.Errorf("%s: label %s = %q, want %q", tc.releaseType, k, labels[k], v)
			}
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

// facets_actions names its Task with the bare hash of the same inputs, so an
// action displayed as "<name>-scale-down" on the same resource and environment
// would otherwise get the same Task, and CreateResource would adopt the other's.
func TestScaleNames_NoCollisionWithFacetsActions(t *testing.T) {
	r, _ := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	_, m, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatal(diags)
	}

	actions := &FacetsActionsResource{}
	aPlan, aTyp := resourceSchema(t, actions)
	stepsT := aTyp.AttributeTypes["steps"].(tftypes.List)
	for _, suffix := range []string{"-scale-down", "-scale-up"} {
		aPlan.Raw = objectValue(aTyp, map[string]tftypes.Value{
			"name":                 str("deployment" + suffix),
			"facets_resource_name": str("api"),
			"facets_environment": objectValue(aTyp.AttributeTypes["facets_environment"].(tftypes.Object),
				map[string]tftypes.Value{"unique_name": str("prod")}),
			"facets_resource": objectValue(aTyp.AttributeTypes["facets_resource"].(tftypes.Object),
				map[string]tftypes.Value{"kind": str("service")}),
			"steps": tftypes.NewValue(stepsT, []tftypes.Value{objectValue(stepsT.ElementType.(tftypes.Object),
				map[string]tftypes.Value{"name": str("run"), "image": str("busybox"), "script": str("true")})}),
		})
		var am FacetsActionsResourceModel
		if diags := aPlan.Get(context.Background(), &am); diags.HasError() {
			t.Fatal(diags)
		}
		// facets_actions picks its Task name when the action is created: the
		// first candidate is this hash of its identity (claimTask).
		id, known, diags := identityOf(context.Background(), &am)
		if diags.HasError() || !known {
			t.Fatalf("identity: known=%v %v", known, diags)
		}
		action := tekton.GenerateActionTaskName(id.Kind, id.ResourceName, id.EnvName, id.Name)
		if action == m.ScaleDownTaskName.ValueString() || action == m.ScaleUpTaskName.ValueString() {
			t.Errorf("facets_actions %q shares Task %s with the scale pair", "deployment"+suffix, action)
		}
	}
	for _, n := range []string{m.ScaleDownTaskName.ValueString(), m.ScaleUpTaskName.ValueString()} {
		if len(n) > 63 {
			t.Errorf("Task name %q is %d chars, over the 63 Kubernetes allows", n, len(n))
		}
	}
}

// A Task labelled with the "na" fallback is never selected by the control
// plane, so the scale release would silently do nothing.
func TestScaleCreate_RequiresClusterID(t *testing.T) {
	t.Setenv("CLUSTER_ID", "")
	r, c := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	_, _, diags := createScaleWithEnv(t, r, scaleConfig(typ, nil))
	if !diags.HasError() {
		t.Fatal("create without CLUSTER_ID succeeded")
	}
	tasks, err := c.Resource(testfake.TaskGVR).Namespace(scaleTestNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks.Items) != 0 {
		t.Errorf("%d Tasks written without CLUSTER_ID", len(tasks.Items))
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
	down := scaleTaskName("api", "prod", "deployment", releaseTypeScaleDown)
	up := scaleTaskName("api", "prod", "deployment", releaseTypeScaleUp)
	testfake.WithErrorOnGVRAndName(c, "create", testfake.TaskGVR, down, testfake.ErrInternalServer("etcd unavailable"))

	_, _, diags := createScale(t, r, scaleConfig(typ, nil))
	if !diags.HasError() {
		t.Fatal("expected the scale-down create error to surface")
	}
	if _, err := getTask(t, c, up); !apierrors.IsNotFound(err) {
		t.Errorf("scale-up Task not rolled back: err=%v", err)
	}
}

// State is not saved on a failed Create, so a Secret left behind has no owner.
func TestScaleCreate_TaskFails_SecretRolledBack(t *testing.T) {
	for _, failing := range []string{releaseTypeScaleUp, releaseTypeScaleDown} {
		t.Run(failing, func(t *testing.T) {
			r, c := scaleResourceWithFake(map[string]string{"AWS_ACCESS_KEY_ID": "x"})
			_, typ := resourceSchema(t, r)
			testfake.WithErrorOnGVRAndName(c, "create", testfake.TaskGVR,
				scaleTaskName("api", "prod", "deployment", failing), testfake.ErrInternalServer("etcd unavailable"))

			if _, _, diags := createScale(t, r, scaleConfig(typ, nil)); !diags.HasError() {
				t.Fatal("expected the create error to surface")
			}
			secret := scaleCredentialsSecretName("api", "prod", "deployment")
			if _, err := c.Resource(testfake.SecretGVR).Namespace(scaleTestNamespace).Get(context.Background(), secret, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Errorf("credentials Secret left behind: err=%v", err)
			}
		})
	}
}

// If the scale-up cannot be rolled back it still references the Secret, which
// must then stay for it to remain runnable.
func TestScaleCreate_RollbackFails_SecretKept(t *testing.T) {
	r, c := scaleResourceWithFake(map[string]string{"AWS_ACCESS_KEY_ID": "x"})
	_, typ := resourceSchema(t, r)
	testfake.WithErrorOnGVRAndName(c, "create", testfake.TaskGVR,
		scaleTaskName("api", "prod", "deployment", releaseTypeScaleDown), testfake.ErrInternalServer("etcd unavailable"))
	testfake.WithErrorOnGVRAndName(c, "delete", testfake.TaskGVR,
		scaleTaskName("api", "prod", "deployment", releaseTypeScaleUp), testfake.ErrInternalServer("etcd unavailable"))

	if _, _, diags := createScale(t, r, scaleConfig(typ, nil)); !diags.HasError() {
		t.Fatal("expected the create error to surface")
	}
	secret := scaleCredentialsSecretName("api", "prod", "deployment")
	if _, err := c.Resource(testfake.SecretGVR).Namespace(scaleTestNamespace).Get(context.Background(), secret, metav1.GetOptions{}); err != nil {
		t.Errorf("Secret deleted while the surviving scale-up references it: err=%v", err)
	}
}

func TestScaleCreate_ScaleUpFails_ScaleDownNeverCreated(t *testing.T) {
	r, c := scaleResourceWithFake(nil)
	_, typ := resourceSchema(t, r)
	down := scaleTaskName("api", "prod", "deployment", releaseTypeScaleDown)
	up := scaleTaskName("api", "prod", "deployment", releaseTypeScaleUp)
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

// The control plane selects on these labels; a Task without them is never run,
// so Read must drop the pair for the next apply to rewrite it.
func TestScaleRead_LabelDrift_RemovesState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		label string
		value string // "" removes the label
	}{
		{"release-type removed", tekton.ReleaseTypeLabel, ""},
		{"release-type wrong", tekton.ReleaseTypeLabel, releaseTypeScaleUp},
		{"cluster_id wrong", "cluster_id", "na"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, c := scaleResourceWithFake(nil)
			_, typ := resourceSchema(t, r)
			state, m, diags := createScale(t, r, scaleConfig(typ, nil))
			if diags.HasError() {
				t.Fatal(diags)
			}
			tasks := c.Resource(testfake.TaskGVR).Namespace(scaleTestNamespace)
			task, err := tasks.Get(context.Background(), m.ScaleDownTaskName.ValueString(), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			labels := task.GetLabels()
			if tc.value == "" {
				delete(labels, tc.label)
			} else {
				labels[tc.label] = tc.value
			}
			task.SetLabels(labels)
			if _, err := tasks.Update(context.Background(), task, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}

			resp := readScale(t, r, state)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			if !resp.State.Raw.IsNull() {
				t.Error("mislabelled pair kept in state; the next apply would not rewrite it")
			}
			if resp.Diagnostics.WarningsCount() == 0 {
				t.Error("no warning about the mislabelled Task")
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

// Removing credentials must not leave the old ones live in the cluster.
func TestScaleUpdate_NoCredentials_DeletesSecret(t *testing.T) {
	r, c := scaleResourceWithFake(map[string]string{"AWS_ACCESS_KEY_ID": "x"})
	_, typ := resourceSchema(t, r)
	state, m, diags := createScale(t, r, scaleConfig(typ, nil))
	if diags.HasError() {
		t.Fatal(diags)
	}
	secrets := c.Resource(testfake.SecretGVR).Namespace(scaleTestNamespace)
	if _, err := secrets.Get(context.Background(), m.CredentialsSecret.ValueString(), metav1.GetOptions{}); err != nil {
		t.Fatalf("secret not created: %v", err)
	}

	r.credsFromEnv = func() (map[string]string, error) { return nil, nil }
	plan, _ := resourceSchema(t, r)
	plan.Raw = scaleConfig(typ, nil)
	resp := resource.UpdateResponse{State: state}
	r.Update(context.Background(), resource.UpdateRequest{Plan: plan, State: state}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics)
	}
	if _, err := secrets.Get(context.Background(), m.CredentialsSecret.ValueString(), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("stale credentials Secret left behind: err=%v", err)
	}
	for _, name := range []string{m.ScaleDownTaskName.ValueString(), m.ScaleUpTaskName.ValueString()} {
		task, _ := getTask(t, c, name)
		steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
		if envFrom, _, _ := unstructured.NestedSlice(steps[0].(map[string]interface{}), "envFrom"); len(envFrom) != 0 {
			t.Errorf("task %s still references a Secret: %v", name, envFrom)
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
	// Validation must not need CLUSTER_ID; only Create and Update do.
	t.Setenv("CLUSTER_ID", "")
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

// Release pods may only write Secrets named facets-action-creds-* (the control
// plane's release-pod-guard), and the scale Secret must never equal an action's.
func TestScaleCredentialsSecretNameIsWritableByReleasePods(t *testing.T) {
	name := scaleCredentialsSecretName("api", "prod", "deployment")
	if !strings.HasPrefix(name, "facets-action-creds-scale-") {
		t.Fatalf("scale Secret %q must start with facets-action-creds-scale-", name)
	}
	if len(name) > 63 {
		t.Fatalf("scale Secret %q is longer than 63 characters", name)
	}
	action := credentialsSecretName(tekton.GenerateNames("api", "prod", "deployment").TaskName)
	if name == action {
		t.Fatalf("scale Secret %q collides with the facets_actions Secret", name)
	}
}
