package provider

import (
	"context"
	"testing"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton/testfake"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// Phase 2 tests for the Kubernetes Tekton Action resource Read path.
//
// These tests target r.readResourceState directly with a fake dynamic client
// and a constructed state model — bypassing the terraform-plugin-framework
// req/resp plumbing that would otherwise require building tfsdk.State by
// hand. The lifecycle method (Read) is a thin wrapper that delegates to this
// helper; the bug-prone code lives entirely inside the helper.
//
// The headline tests are
// TestK8sReadResourceState_TaskGet*_StateRetainedAndErrorSurfaced, which
// reproduce issue #9 (Read silently wipes state on any K8s API error, not
// just NotFound). They assert the POST-FIX behavior: state is retained and a
// diagnostic error is surfaced. They FAIL on `main` today and PASS once #9
// lands.

const (
	k8sReadTestNamespace = "tekton-pipelines"
	k8sReadTestTaskName  = "task-abc123"
)

// stateForRead returns a minimal TektonActionKubernetesResourceModel populated
// with just the namespace and task name fields that readResourceState reads.
// Other fields are left zero-valued — they aren't relevant to Read.
func stateForRead(namespace, taskName string) TektonActionKubernetesResourceModel {
	return TektonActionKubernetesResourceModel{
		Namespace: types.StringValue(namespace),
		TaskName:  types.StringValue(taskName),
	}
}

// resourceWithFake constructs a TektonActionKubernetesResource wired to a
// fake dynamic client via the package-private clientFactory field. Any seed
// objects are passed through to the fake client unchanged.
//
// The concrete *FakeDynamicClient type is returned (rather than dynamic.Interface)
// so callers can pass it to testfake.WithError to install reactors.
func resourceWithFake(seed ...*unstructured.Unstructured) (*TektonActionKubernetesResource, *dynamicfake.FakeDynamicClient) {
	objs := make([]runtime.Object, 0, len(seed))
	for _, s := range seed {
		objs = append(objs, s)
	}
	c := testfake.NewClient(objs...)
	r := &TektonActionKubernetesResource{
		clientFactory: func() (dynamic.Interface, error) { return c, nil },
	}
	return r, c
}

// --- Happy path -----------------------------------------------------------

func TestK8sReadResourceState_TaskHealthy_KeepState(t *testing.T) {
	task := testfake.Task(k8sReadTestNamespace, k8sReadTestTaskName, nil)
	r, c := resourceWithFake(task)

	remove, diags := r.readResourceState(context.Background(), c, stateForRead(k8sReadTestNamespace, k8sReadTestTaskName))
	if remove {
		t.Errorf("expected state retained for healthy Task, got removeFromState=true")
	}
	if diags.HasError() {
		t.Errorf("unexpected error diagnostics: %v", diags)
	}
}

// --- Genuine deletion (correct current behavior) -------------------------

func TestK8sReadResourceState_TaskNotFound_RemoveFromState(t *testing.T) {
	r, c := resourceWithFake() // empty cluster

	remove, diags := r.readResourceState(context.Background(), c, stateForRead(k8sReadTestNamespace, k8sReadTestTaskName))
	if !remove {
		t.Errorf("expected removeFromState=true when Task is genuinely missing, got false")
	}
	if diags.HasError() {
		t.Errorf("unexpected error diagnostics: %v", diags)
	}
}

// --- Bug #9 post-fix assertions (FAIL on main, PASS after fix) -----------

// TestK8sReadResourceState_TaskGet503_StateRetainedAndErrorSurfaced asserts
// the POST-FIX behavior for issue #9. A transient 503 on Task Get must NOT
// wipe state — instead, state is retained and a diagnostic error surfaces
// telling the operator the apiserver call failed.
//
// FAILS on `main` because the current Read clears state on any error.
// Passes once issue #9 fix lands.
//
// See: https://github.com/Facets-cloud/terraform-provider-facets/issues/9
//
//	RCA §9.1 (broader-framing reframe)
func TestK8sReadResourceState_TaskGet503_StateRetainedAndErrorSurfaced(t *testing.T) {
	task := testfake.Task(k8sReadTestNamespace, k8sReadTestTaskName, nil)
	r, c := resourceWithFake(task)
	testfake.WithError(c, "get", testfake.TaskGVR, testfake.ErrServiceUnavailable("apiserver overloaded"))

	remove, diags := r.readResourceState(context.Background(), c, stateForRead(k8sReadTestNamespace, k8sReadTestTaskName))
	if remove {
		t.Errorf("expected state retained on transient 503 (post-fix), got removeFromState=true")
	}
	if !diags.HasError() {
		t.Errorf("expected diagnostic error to surface on 503 (post-fix), got none")
	}
}

// TestK8sReadResourceState_TaskGetForbidden_StateRetainedAndErrorSurfaced
// asserts post-fix behavior. Forbidden must retain state and surface an error.
// FAILS on `main`; passes after issue #9 fix.
func TestK8sReadResourceState_TaskGetForbidden_StateRetainedAndErrorSurfaced(t *testing.T) {
	task := testfake.Task(k8sReadTestNamespace, k8sReadTestTaskName, nil)
	r, c := resourceWithFake(task)
	testfake.WithError(c, "get", testfake.TaskGVR, testfake.ErrForbidden(testfake.TaskGVR, k8sReadTestTaskName))

	remove, diags := r.readResourceState(context.Background(), c, stateForRead(k8sReadTestNamespace, k8sReadTestTaskName))
	if remove {
		t.Errorf("expected state retained on Forbidden (post-fix), got removeFromState=true")
	}
	if !diags.HasError() {
		t.Errorf("expected diagnostic error to surface on Forbidden (post-fix), got none")
	}
}

// TestK8sReadResourceState_TaskGetServerTimeout_StateRetainedAndErrorSurfaced
// asserts post-fix behavior. ServerTimeout must retain state and surface an
// error. FAILS on `main`; passes after issue #9 fix.
func TestK8sReadResourceState_TaskGetServerTimeout_StateRetainedAndErrorSurfaced(t *testing.T) {
	task := testfake.Task(k8sReadTestNamespace, k8sReadTestTaskName, nil)
	r, c := resourceWithFake(task)
	testfake.WithError(c, "get", testfake.TaskGVR, testfake.ErrServerTimeout("read"))

	remove, diags := r.readResourceState(context.Background(), c, stateForRead(k8sReadTestNamespace, k8sReadTestTaskName))
	if remove {
		t.Errorf("expected state retained on ServerTimeout (post-fix), got removeFromState=true")
	}
	if !diags.HasError() {
		t.Errorf("expected diagnostic error to surface on ServerTimeout (post-fix), got none")
	}
}

// TestK8sReadResourceState_TaskGetContextCanceled_StateRetainedAndErrorSurfaced
// asserts post-fix behavior. context.Canceled must retain state and surface an
// error. FAILS on `main`; passes after issue #9 fix.
func TestK8sReadResourceState_TaskGetContextCanceled_StateRetainedAndErrorSurfaced(t *testing.T) {
	task := testfake.Task(k8sReadTestNamespace, k8sReadTestTaskName, nil)
	r, c := resourceWithFake(task)
	testfake.WithError(c, "get", testfake.TaskGVR, testfake.ErrContextCanceled())

	remove, diags := r.readResourceState(context.Background(), c, stateForRead(k8sReadTestNamespace, k8sReadTestTaskName))
	if remove {
		t.Errorf("expected state retained on context.Canceled (post-fix), got removeFromState=true")
	}
	if !diags.HasError() {
		t.Errorf("expected diagnostic error to surface on context.Canceled (post-fix), got none")
	}
}

// --- Factory seam smoke test (Option B verification) --------------------

// TestK8sReadResourceState_TaskMissing_StepActionPresent_AsymmetricDriftSurfaced
// mirrors TestK8sReadResourceState_StepActionMissing_AsymmetricDriftSurfaced
// for the opposite asymmetric branch. Passes today; serves as a regression
// guard so a future refactor can't accidentally drop coverage of the
// Task-missing / StepAction-present case.
func TestK8sReadResourceState_TaskMissing_StepActionPresent_AsymmetricDriftSurfaced(t *testing.T) {
	// Only the StepAction is seeded — Task is intentionally missing.
	sa := testfake.StepAction(k8sReadTestNamespace, k8sStepActionName, nil)
	r, c := resourceWithFake(sa)

	// The state model needs the StepActionName populated for the
	// existence check on StepAction to find it.
	state := stateForRead(k8sReadTestNamespace, k8sReadTestTaskName)
	state.StepActionName = types.StringValue(k8sStepActionName)

	remove, diags := r.readResourceState(context.Background(), c, state)

	if remove {
		t.Errorf("expected state retained on asymmetric drift (post-fix), got removeFromState=true")
	}
	if !diags.HasError() && diags.WarningsCount() == 0 {
		t.Errorf("expected a diagnostic (error or warning) surfacing asymmetric drift; got none")
	}
}

func TestK8sResource_FactorySeam_InjectsFakeClient(t *testing.T) {
	called := false
	fakeClient := testfake.NewClient()
	r := &TektonActionKubernetesResource{
		clientFactory: func() (dynamic.Interface, error) {
			called = true
			return fakeClient, nil
		},
	}

	got, _, err := r.getClient()
	if err != nil {
		t.Fatalf("getClient unexpectedly errored: %v", err)
	}
	if !called {
		t.Error("expected clientFactory to be invoked by getClient")
	}
	if got != fakeClient {
		t.Error("getClient returned a different client than the factory produced")
	}
}

// --- import -------------------------------------------------------------------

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
