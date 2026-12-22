package provider

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton/testfake"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// Lifecycle tests for how facets_actions names its Task: chosen once at
// creation, never derived again, never taken from another action, and kept
// across renames and provider upgrades.

const lifecycleNS = "tekton-pipelines"

// actionArgs is one facets_actions configuration plus the computed values a
// state or plan carries. A nil computed value is null; tftypes.UnknownValue is
// unknown.
type actionArgs struct {
	name, resourceName, env, kind string
	title                         interface{}
	taskName, id, credsSecret     interface{}
	resultContract                interface{}
	computedNull                  bool // config: computed-only and defaulted attributes null
	identityNull                  bool // state: resource name, environment and kind null, not blank
}

func baseArgs() actionArgs {
	return actionArgs{name: testActionName, resourceName: "db", env: "dev", kind: "postgres"}
}

// withTask returns a with the computed values state records for taskName.
func (a actionArgs) withTask(taskName string) actionArgs {
	a.taskName = taskName
	a.id = lifecycleNS + "/" + taskName
	a.credsSecret = credentialsSecretName(taskName)
	a.resultContract = contractFor(a.title)
	return a
}

func (a actionArgs) unknownComputed() actionArgs {
	a.taskName, a.id, a.credsSecret = tftypes.UnknownValue, tftypes.UnknownValue, tftypes.UnknownValue
	a.resultContract = contractFor(a.title) // what the plan modifier plans
	return a
}

// titled returns a as an action with a title, whose name is then snake_case.
func (a actionArgs) titled() actionArgs {
	a.name, a.title = "get_db_status", "Get DB status"
	return a
}

// contractFor is the result_contract planned, and recorded, for title: v1 when
// it is set, null when it is not, unknown while it is unknown.
func contractFor(title interface{}) interface{} {
	switch title.(type) {
	case nil:
		return nil
	case string:
		return tekton.ResultContractVersion
	default:
		return tftypes.UnknownValue
	}
}

func actionRaw(ctx context.Context, s schema.Schema, a actionArgs) tftypes.Value {
	envType := s.Attributes["facets_environment"].GetType().TerraformType(ctx)
	resType := s.Attributes["facets_resource"].GetType().TerraformType(ctx)
	vals := map[string]tftypes.Value{
		"name":                 tftypes.NewValue(tftypes.String, a.name),
		"facets_resource_name": tftypes.NewValue(tftypes.String, a.resourceName),
		"facets_environment": tftypes.NewValue(envType, map[string]tftypes.Value{
			"unique_name": tftypes.NewValue(tftypes.String, a.env),
		}),
		"facets_resource": tftypes.NewValue(resType, map[string]tftypes.Value{
			"kind": tftypes.NewValue(tftypes.String, a.kind),
		}),
		"namespace": tftypes.NewValue(tftypes.String, lifecycleNS),
		"title":     tftypes.NewValue(tftypes.String, a.title),
		"steps":     stepsRaw(ctx, s, stepRaw(ctx, s, "run", nil)),
	}
	if !a.computedNull {
		vals["cloud_action"] = tftypes.NewValue(tftypes.Bool, false)
		vals["task_name"] = tftypes.NewValue(tftypes.String, a.taskName)
		vals["id"] = tftypes.NewValue(tftypes.String, a.id)
		vals["credentials_secret"] = tftypes.NewValue(tftypes.String, a.credsSecret)
		vals["result_contract"] = tftypes.NewValue(tftypes.String, a.resultContract)
	}
	if a.identityNull {
		vals["facets_resource_name"] = tftypes.NewValue(tftypes.String, nil)
		vals["facets_environment"] = tftypes.NewValue(envType, nil)
		vals["facets_resource"] = tftypes.NewValue(resType, nil)
	}
	return rawFromSchema(ctx, s, vals)
}

// unnamedStates returns a as state that cannot say which Task it has: no
// task_name, and identity that is blank or missing altogether.
func (a actionArgs) unnamedStates() map[string]actionArgs {
	blank, missing := a, a
	blank.env = ""
	missing.identityNull = true
	return map[string]actionArgs{"blank environment": blank, "null identity": missing}
}

func actionsWithFake(creds map[string]string, seed ...runtime.Object) (*FacetsActionsResource, *dynamicfake.FakeDynamicClient) {
	c := testfake.NewClient(seed...)
	return &FacetsActionsResource{
		clientFactory: func() (dynamic.Interface, error) { return c, nil },
		credsFromEnv:  func() (map[string]string, error) { return creds, nil },
	}, c
}

func doCreate(ctx context.Context, t *testing.T, r *FacetsActionsResource, a actionArgs) (FacetsActionsResourceModel, diag.Diagnostics) {
	t.Helper()
	s := contractSchema(ctx, t, r)
	resp := &resource.CreateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: actionRaw(ctx, s, a.unknownComputed())}}, resp)
	var m FacetsActionsResourceModel
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Get(ctx, &m)...)
	}
	return m, resp.Diagnostics
}

func doUpdate(ctx context.Context, t *testing.T, r *FacetsActionsResource, prior, planned actionArgs) FacetsActionsResourceModel {
	t.Helper()
	s := contractSchema(ctx, t, r)
	resp := &resource.UpdateResponse{State: tfsdk.State{Schema: s, Raw: actionRaw(ctx, s, prior)}}
	r.Update(ctx, resource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: s, Raw: actionRaw(ctx, s, planned)},
		State: tfsdk.State{Schema: s, Raw: actionRaw(ctx, s, prior)},
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %v", resp.Diagnostics)
	}
	var m FacetsActionsResourceModel
	if d := resp.State.Get(ctx, &m); d.HasError() {
		t.Fatalf("reading state: %v", d)
	}
	return m
}

func getLifecycleTask(ctx context.Context, t *testing.T, c dynamic.Interface, name string) *unstructured.Unstructured {
	t.Helper()
	task, err := c.Resource(testfake.TaskGVR).Namespace(lifecycleNS).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading Task %s: %v", name, err)
	}
	return task
}

func taskNames(ctx context.Context, t *testing.T, c dynamic.Interface) []string {
	t.Helper()
	list, err := c.Resource(testfake.TaskGVR).Namespace(lifecycleNS).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing Tasks: %v", err)
	}
	out := []string{}
	for _, item := range list.Items {
		out = append(out, item.GetName())
	}
	return out
}

func secretExists(ctx context.Context, t *testing.T, c dynamic.Interface, name string) bool {
	t.Helper()
	_, err := c.Resource(testfake.SecretGVR).Namespace(lifecycleNS).Get(ctx, name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("reading Secret %s: %v", name, err)
	}
	return err == nil
}

// renderedTask is what facets_actions renders for a under taskName -- a Task
// an earlier apply left in the cluster.
func renderedTask(ctx context.Context, t *testing.T, a actionArgs, taskName string) *unstructured.Unstructured {
	t.Helper()
	r, _ := actionsWithFake(nil)
	s := contractSchema(ctx, t, r)
	var m FacetsActionsResourceModel
	if d := (tfsdk.Plan{Schema: s, Raw: actionRaw(ctx, s, a.unknownComputed())}).Get(ctx, &m); d.HasError() {
		t.Fatalf("decoding: %v", d)
	}
	task, d := r.buildTask(ctx, &m, taskName)
	if d.HasError() {
		t.Fatalf("buildTask: %v", d)
	}
	return task
}

// stripPlumbing makes task look as provider 1.4 or earlier rendered it: no
// annotations, no spec.results, no FACETS_RESULT_FILE.
func stripPlumbing(task *unstructured.Unstructured) {
	task.SetAnnotations(nil)
	unstructured.RemoveNestedField(task.Object, "spec", "results")
	steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
	for _, st := range steps {
		m := st.(map[string]interface{})
		env, _ := m["env"].([]interface{})
		kept := []interface{}{}
		for _, e := range env {
			if e.(map[string]interface{})["name"] != tekton.ResultFileEnvVar {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(m, "env")
		} else {
			m["env"] = kept
		}
	}
	_ = unstructured.SetNestedSlice(task.Object, steps, "spec", "steps")
}

func legacyTaskName(a actionArgs) string {
	return tekton.GenerateNames(a.resourceName, a.env, a.name).TaskName
}

// --- Create ---------------------------------------------------------------

func TestFacetsActionsCreate_NewFormulaAndAnnotation(t *testing.T) {
	ctx := context.Background()
	r, c := actionsWithFake(map[string]string{"TOKEN": "x"})
	a := baseArgs()

	m, diags := doCreate(ctx, t, r, a)
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	want := tekton.GenerateActionTaskName("postgres", "db", "dev", testActionName)
	if m.TaskName.ValueString() != want {
		t.Errorf("task_name = %v, want %q", m.TaskName, want)
	}
	if m.ID.ValueString() != lifecycleNS+"/"+want || m.CredentialsSecret.ValueString() != credentialsSecretName(want) {
		t.Errorf("id/credentials_secret not derived from task_name: %v %v", m.ID, m.CredentialsSecret)
	}
	if !secretExists(ctx, t, c, credentialsSecretName(want)) {
		t.Error("credentials Secret not created")
	}

	// No title: the Task is what 1.4 rendered, with no result plumbing.
	assertNoPlumbing(t, getLifecycleTask(ctx, t, c, want))
	if !m.ResultContract.IsNull() {
		t.Errorf("result_contract = %v, want null", m.ResultContract)
	}

	// With a title: the raw name is annotated and the plumbing is there.
	titled := a.titled()
	m, diags = doCreate(ctx, t, r, titled)
	if diags.HasError() {
		t.Fatalf("Create (titled): %v", diags)
	}
	task := getLifecycleTask(ctx, t, c, m.TaskName.ValueString())
	if got := task.GetAnnotations()[tekton.ActionNameAnnotation]; got != titled.name {
		t.Errorf("action-name annotation = %q, want %q", got, titled.name)
	}
	assertPlumbing(t, task)
	if m.ResultContract.ValueString() != tekton.ResultContractVersion {
		t.Errorf("result_contract = %v", m.ResultContract)
	}
}

// postgres/db and redis/db both declaring the same action used to hash to one
// Task, and Create silently overwrote it. A Task under our name that belongs to
// another action is left alone and the next candidate taken.
func TestFacetsActionsCreate_CollisionWithAnotherActionTakesNextName(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	base := tekton.GenerateActionTaskName(a.kind, a.resourceName, a.env, a.name)

	other := a
	other.kind = "redis"
	theirs := renderedTask(ctx, t, other, base)
	r, c := actionsWithFake(map[string]string{"TOKEN": "x"}, theirs,
		testfake.Secret(lifecycleNS, credentialsSecretName(base), map[string]string{"TOKEN": "theirs"}, nil))

	m, diags := doCreate(ctx, t, r, a)
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	if m.TaskName.ValueString() != base+"-2" {
		t.Fatalf("task_name = %v, want %q", m.TaskName, base+"-2")
	}
	if m.CredentialsSecret.ValueString() != credentialsSecretName(base+"-2") {
		t.Errorf("credentials_secret = %v, want it to follow the chosen Task name", m.CredentialsSecret)
	}

	if got := getLifecycleTask(ctx, t, c, base).GetLabels()["resource_kind"]; got != "redis" {
		t.Errorf("the other action's Task was overwritten: resource_kind = %q", got)
	}
	_, data := secretData(ctx, t, c, credentialsSecretName(base))
	if data["TOKEN"] != "theirs" {
		t.Errorf("the other action's Secret was overwritten: %v", data)
	}
	if got := getLifecycleTask(ctx, t, c, base+"-2").GetLabels()["resource_kind"]; got != "postgres" {
		t.Errorf("our Task has resource_kind %q", got)
	}
}

// A Task this action itself left behind (an apply whose state was never saved)
// is adopted, so retries converge instead of piling up suffixed copies.
func TestFacetsActionsCreate_AdoptsItsOwnTask(t *testing.T) {
	for _, withAnnotation := range []bool{true, false} {
		name := "annotated (title)"
		if !withAnnotation {
			name = "display_name label only"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			a := baseArgs()
			if withAnnotation {
				a = a.titled()
			}
			base := tekton.GenerateActionTaskName(a.kind, a.resourceName, a.env, a.name)
			stale := renderedTask(ctx, t, a, base)
			unstructured.RemoveNestedField(stale.Object, "spec", "steps")
			if !withAnnotation {
				stale.SetAnnotations(nil)
			}
			r, c := actionsWithFake(nil, stale)

			m, diags := doCreate(ctx, t, r, a)
			if diags.HasError() {
				t.Fatalf("Create: %v", diags)
			}
			if m.TaskName.ValueString() != base {
				t.Errorf("task_name = %v, want the adopted %q", m.TaskName, base)
			}
			if names := taskNames(ctx, t, c); len(names) != 1 {
				t.Errorf("want exactly the adopted Task, got %v", names)
			}
			if steps, _, _ := unstructured.NestedSlice(getLifecycleTask(ctx, t, c, base).Object, "spec", "steps"); len(steps) != 1 {
				t.Errorf("adopted Task not re-rendered: %d steps", len(steps))
			}
		})
	}
}

// A 1.4 action that dropped out of state (terraform state rm, a state reset)
// still has its Task under the original name formula. Create adopts it, as an
// upgrade with state keeps using it, instead of leaving it as a second, stale
// copy of the action next to a new one.
func TestFacetsActionsCreate_AdoptsLegacyTaskOfLostState(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	legacy := legacyTaskName(a)
	old := renderedTask(ctx, t, a, legacy)
	stripPlumbing(old)
	r, c := actionsWithFake(map[string]string{"TOKEN": "x"}, old)

	m, diags := doCreate(ctx, t, r, a)
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	if m.TaskName.ValueString() != legacy {
		t.Fatalf("task_name = %v, want the legacy %q", m.TaskName, legacy)
	}
	if names := taskNames(ctx, t, c); len(names) != 1 || names[0] != legacy {
		t.Errorf("want only the adopted legacy Task, got %v", names)
	}
	assertNoPlumbing(t, getLifecycleTask(ctx, t, c, legacy)) // no title: still the 1.4 shape
	if m.CredentialsSecret.ValueString() != credentialsSecretName(legacy) || !secretExists(ctx, t, c, credentialsSecretName(legacy)) {
		t.Errorf("credentials Secret does not follow the adopted name: %v", m.CredentialsSecret)
	}
}

// A Task under the legacy name that is not this action's facets_actions Task
// is never adopted: it may be destroyed by the same apply (a module moving off
// a deprecated resource) or belong to another action. Create takes the new name
// and leaves it untouched.
func TestFacetsActionsCreate_LeavesOtherLegacyTasksAlone(t *testing.T) {
	cases := map[string]func(task *unstructured.Unstructured, a *actionArgs){
		"deprecated resource (setup-credentials ref step)": func(task *unstructured.Unstructured, _ *actionArgs) {
			steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
			ref := map[string]interface{}{"name": "setup-credentials", "ref": map[string]interface{}{"name": "setup-credentials-x"}}
			_ = unstructured.SetNestedSlice(task.Object, append([]interface{}{ref}, steps...), "spec", "steps")
		},
		"scale action (release-type label)": func(task *unstructured.Unstructured, _ *actionArgs) {
			labels := task.GetLabels()
			labels[tekton.ReleaseTypeLabel] = "SCALE_DOWN"
			task.SetLabels(labels)
		},
		"another action": func(_ *unstructured.Unstructured, a *actionArgs) {
			a.kind = "redis"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			a := baseArgs()
			legacy := legacyTaskName(a)
			owner := a
			task := renderedTask(ctx, t, owner, legacy)
			mutate(task, &owner)
			if owner.kind != a.kind {
				task = renderedTask(ctx, t, owner, legacy)
			}
			stripPlumbing(task)
			before := task.DeepCopy()
			r, c := actionsWithFake(map[string]string{"TOKEN": "x"}, task)

			m, diags := doCreate(ctx, t, r, a)
			if diags.HasError() {
				t.Fatalf("Create: %v", diags)
			}
			want := tekton.GenerateActionTaskName(a.kind, a.resourceName, a.env, a.name)
			if m.TaskName.ValueString() != want {
				t.Errorf("task_name = %v, want the new-formula %q", m.TaskName, want)
			}
			after := getLifecycleTask(ctx, t, c, legacy)
			gotSpec, _, _ := unstructured.NestedMap(after.Object, "spec")
			wantSpec, _, _ := unstructured.NestedMap(before.Object, "spec")
			if !equality.Semantic.DeepEqual(gotSpec, wantSpec) {
				t.Errorf("legacy Task was modified:\n got %v\nwant %v", gotSpec, wantSpec)
			}
		})
	}
}

func TestFacetsActionsCreate_NoFreeName(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	base := tekton.GenerateActionTaskName(a.kind, a.resourceName, a.env, a.name)
	other := a
	other.kind = "redis"
	var seed []runtime.Object
	for i := 1; i <= tekton.MaxActionTaskNameAttempts; i++ {
		seed = append(seed, renderedTask(ctx, t, other, tekton.ActionTaskNameCandidate(base, i)))
	}
	r, _ := actionsWithFake(nil, seed...)

	_, diags := doCreate(ctx, t, r, a)
	if !diags.HasError() || !strings.Contains(diags.Errors()[0].Detail(), "already belongs to another action") {
		t.Fatalf("expected a clear no-free-name error, got %v", diags)
	}
}

// The Task is created before its Secret (the Task decides the name); if the
// Secret then fails, a Task this apply created is removed again rather than
// left referencing a Secret that does not exist.
func TestFacetsActionsCreate_SecretFailureRollsBackCreatedTask(t *testing.T) {
	ctx := context.Background()
	r, c := actionsWithFake(map[string]string{"TOKEN": "x"})
	testfake.WithError(c, "create", testfake.SecretGVR, testfake.ErrForbidden(testfake.SecretGVR, "x"))

	_, diags := doCreate(ctx, t, r, baseArgs())
	if !diags.HasError() {
		t.Fatal("expected the Secret failure to fail Create")
	}
	if names := taskNames(ctx, t, c); len(names) != 0 {
		t.Errorf("Task left behind after the Secret failed: %v", names)
	}
}

// --- Update ---------------------------------------------------------------

// An action created by an earlier provider has a Task named by the original
// formula. Updating it keeps that name and that Secret: nothing is recreated.
func TestFacetsActionsUpdate_OldFormulaTaskNameIsKept(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	old := legacyTaskName(a)
	existing := renderedTask(ctx, t, a, old)
	stripPlumbing(existing) // rendered by provider 1.4 or earlier
	r, c := actionsWithFake(map[string]string{"TOKEN": "x"}, existing)

	prior := a.withTask(old) // result_contract null: what Read records for that Task
	planned := a.withTask(old)
	planned.name = "Restart DB" // any change that makes Terraform call Update
	m := doUpdate(ctx, t, r, prior, planned)

	if m.TaskName.ValueString() != old || m.CredentialsSecret.ValueString() != credentialsSecretName(old) ||
		m.ID.ValueString() != lifecycleNS+"/"+old {
		t.Errorf("computed values changed: task_name=%v id=%v credentials_secret=%v", m.TaskName, m.ID, m.CredentialsSecret)
	}
	if names := taskNames(ctx, t, c); len(names) != 1 || names[0] != old {
		t.Errorf("want only the original Task, got %v", names)
	}
	// Still no title: the update keeps the 1.4 shape.
	assertNoPlumbing(t, getLifecycleTask(ctx, t, c, old))
	if !m.ResultContract.IsNull() {
		t.Errorf("result_contract = %v, want null", m.ResultContract)
	}
	if !secretExists(ctx, t, c, credentialsSecretName(old)) {
		t.Error("Secret not written under the existing name")
	}
}

// Renaming an action, or changing its kind, resource or environment, updates
// the same Task in place. It used to fail: Update derived the name again and
// looked for a Task under the new one.
func TestFacetsActionsUpdate_IdentityChangesKeepTheTask(t *testing.T) {
	changes := map[string]func(*actionArgs){
		"name":          func(a *actionArgs) { a.name = "Restart DB" },
		"kind":          func(a *actionArgs) { a.kind = "mysql" },
		"resource name": func(a *actionArgs) { a.resourceName = "primary" },
		"environment":   func(a *actionArgs) { a.env = "staging" },
		"to new style":  func(a *actionArgs) { a.name, a.title = "get_db_status", testActionName },
	}
	for what, change := range changes {
		t.Run(what, func(t *testing.T) {
			ctx := context.Background()
			r, c := actionsWithFake(map[string]string{"TOKEN": "x"})
			a := baseArgs()
			created, diags := doCreate(ctx, t, r, a)
			if diags.HasError() {
				t.Fatalf("Create: %v", diags)
			}
			taskName := created.TaskName.ValueString()

			prior := a.withTask(taskName)
			planned := prior // UseStateForUnknown carries the computed values
			change(&planned)
			m := doUpdate(ctx, t, r, prior, planned)

			if m.TaskName.ValueString() != taskName || m.CredentialsSecret.ValueString() != credentialsSecretName(taskName) {
				t.Errorf("task_name/credentials_secret changed: %v %v", m.TaskName, m.CredentialsSecret)
			}
			if names := taskNames(ctx, t, c); len(names) != 1 || names[0] != taskName {
				t.Errorf("want only the original Task, got %v", names)
			}
			task := getLifecycleTask(ctx, t, c, taskName)
			labels := task.GetLabels()
			if labels["display_name"] != tekton.SanitizeLabelValue(planned.name) ||
				labels["resource_kind"] != planned.kind ||
				labels["resource_name"] != planned.resourceName ||
				labels["environment_unique_name"] != planned.env {
				t.Errorf("labels not updated: %v", labels)
			}
			if planned.title == nil {
				assertNoPlumbing(t, task)
				return
			}
			if got := task.GetAnnotations()[tekton.ActionNameAnnotation]; got != planned.name {
				t.Errorf("action-name annotation = %q, want %q", got, planned.name)
			}
			assertPlumbing(t, task)
		})
	}
}

// State without task_name falls back to the original formula, so the action
// keeps the Task it was created with.
func TestFacetsActionsUpdate_EmptyTaskNameFallsBackToLegacyFormula(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	old := legacyTaskName(a)
	r, c := actionsWithFake(nil, renderedTask(ctx, t, a, old))

	prior := a // task_name, id, credentials_secret, result_contract null
	planned := a.unknownComputed()
	m := doUpdate(ctx, t, r, prior, planned)

	if m.TaskName.ValueString() != old {
		t.Errorf("task_name = %v, want the legacy %q", m.TaskName, old)
	}
	if names := taskNames(ctx, t, c); len(names) != 1 || names[0] != old {
		t.Errorf("want only the original Task, got %v", names)
	}
}

// State that cannot say which Task the action has (no task_name, and a blank
// environment to derive one from) does not fail the apply: Update claims a
// Task as Create would. Here the planned identity finds the action's own Task
// under the original formula, so it is adopted and no second Task appears.
func TestFacetsActionsUpdate_ClaimsATaskWhenTaskNameUnknown(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	for label, prior := range a.unnamedStates() {
		t.Run(label, func(t *testing.T) {
			old := legacyTaskName(a)
			r, c := actionsWithFake(map[string]string{"TOKEN": "x"}, renderedTask(ctx, t, a, old))

			m := doUpdate(ctx, t, r, prior, a.unknownComputed())

			if m.TaskName.ValueString() != old || m.ID.ValueString() != lifecycleNS+"/"+old ||
				m.CredentialsSecret.ValueString() != credentialsSecretName(old) {
				t.Errorf("task_name, id, credentials_secret = %v, %v, %v; want those of %q",
					m.TaskName, m.ID, m.CredentialsSecret, old)
			}
			if names := taskNames(ctx, t, c); len(names) != 1 || names[0] != old {
				t.Errorf("want only the action's own Task, got %v", names)
			}
			if !secretExists(ctx, t, c, credentialsSecretName(old)) {
				t.Error("credentials Secret not written for the claimed Task")
			}
		})
	}
}

// With no Task of its own to find, the same Update creates one under the name
// a new action gets.
func TestFacetsActionsUpdate_CreatesATaskWhenTaskNameUnknown(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	for label, prior := range a.unnamedStates() {
		t.Run(label, func(t *testing.T) {
			r, c := actionsWithFake(nil)

			m := doUpdate(ctx, t, r, prior, a.unknownComputed())

			want := tekton.GenerateActionTaskName(a.kind, a.resourceName, a.env, a.name)
			if m.TaskName.ValueString() != want {
				t.Errorf("task_name = %v, want %q", m.TaskName, want)
			}
			if names := taskNames(ctx, t, c); len(names) != 1 || names[0] != want {
				t.Errorf("want one new Task %q, got %v", want, names)
			}
		})
	}
}

// --- Read / import ----------------------------------------------------------

// Read and import record the result contract the Task carries: v1 for the
// whole of it, null for none.
func TestFacetsActionsReadAndImport_RecordContract(t *testing.T) {
	ctx := context.Background()
	r, c := actionsWithFake(nil)
	a := baseArgs().titled()
	created, diags := doCreate(ctx, t, r, a)
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	taskName := created.TaskName.ValueString()
	s := contractSchema(ctx, t, r)

	read := func(state actionArgs) tfsdk.State {
		t.Helper()
		resp := &resource.ReadResponse{State: tfsdk.State{Schema: s, Raw: actionRaw(ctx, s, state)}}
		r.Read(ctx, resource.ReadRequest{State: resp.State}, resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("Read: %v", resp.Diagnostics)
		}
		return resp.State
	}

	// State without result_contract: Read records the Task's.
	prior := a.withTask(taskName)
	prior.resultContract = nil
	if got := getString(ctx, t, read(prior), "result_contract"); got.ValueString() != tekton.ResultContractVersion {
		t.Errorf("result_contract after Read = %v", got)
	}

	importResp := &resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}
	r.ImportState(ctx, resource.ImportStateRequest{ID: lifecycleNS + "/" + taskName}, importResp)
	if importResp.Diagnostics.HasError() {
		t.Fatalf("ImportState: %v", importResp.Diagnostics)
	}
	if got := getString(ctx, t, importResp.State, "name"); got.ValueString() != a.name {
		t.Errorf("imported name = %v, want %q", got, a.name)
	}
	if got := getString(ctx, t, importResp.State, "result_contract"); got.ValueString() != tekton.ResultContractVersion {
		t.Errorf("imported result_contract = %v", got)
	}

	// The same Task as provider 1.4 rendered it: Read records null, which the
	// title's planned v1 turns into the in-place update that adds the plumbing.
	task := getLifecycleTask(ctx, t, c, taskName)
	stripPlumbing(task)
	if _, err := c.Resource(testfake.TaskGVR).Namespace(lifecycleNS).Update(ctx, task, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := getString(ctx, t, read(a.withTask(taskName)), "result_contract"); !got.IsNull() {
		t.Errorf("result_contract for a Task without the plumbing = %v, want null", got)
	}
}

// A title removed out of band shows as drift; an action without a title has
// nothing to compare.
func TestFacetsActionsRead_TitleDrift(t *testing.T) {
	ctx := context.Background()
	r, c := actionsWithFake(nil)
	a := baseArgs()
	a.name, a.title = "get_db_status", "Get DB status"
	created, diags := doCreate(ctx, t, r, a)
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	taskName := created.TaskName.ValueString()
	if got := getLifecycleTask(ctx, t, c, taskName).GetAnnotations()[tekton.ActionTitleAnnotation]; got != "Get DB status" {
		t.Fatalf("title annotation = %q", got)
	}
	s := contractSchema(ctx, t, r)
	read := func() tfsdk.State {
		t.Helper()
		resp := &resource.ReadResponse{State: tfsdk.State{Schema: s, Raw: actionRaw(ctx, s, a.withTask(taskName))}}
		r.Read(ctx, resource.ReadRequest{State: resp.State}, resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("Read: %v", resp.Diagnostics)
		}
		return resp.State
	}
	if got := getString(ctx, t, read(), "title"); got.ValueString() != "Get DB status" {
		t.Errorf("title after Read = %v", got)
	}

	task := getLifecycleTask(ctx, t, c, taskName)
	task.SetAnnotations(map[string]string{tekton.ActionNameAnnotation: "get_db_status"})
	if _, err := c.Resource(testfake.TaskGVR).Namespace(lifecycleNS).Update(ctx, task, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := getString(ctx, t, read(), "title"); !got.IsNull() {
		t.Errorf("title after removal = %v, want null (drift)", got)
	}
}

// Read on state without task_name records the Task it has always managed
// rather than failing to look up an empty name.
func TestFacetsActionsRead_EmptyTaskNameFallsBackToLegacyFormula(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	old := legacyTaskName(a)
	r, _ := actionsWithFake(nil, renderedTask(ctx, t, a, old))
	s := contractSchema(ctx, t, r)

	resp := &resource.ReadResponse{State: tfsdk.State{Schema: s, Raw: actionRaw(ctx, s, a)}}
	r.Read(ctx, resource.ReadRequest{State: resp.State}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %v", resp.Diagnostics)
	}
	if got := getString(ctx, t, resp.State, "task_name"); got.ValueString() != old {
		t.Errorf("task_name = %v, want %q", got, old)
	}
}

// State with no task_name and not enough identity to derive one must not fail
// the refresh: an error there fails every plan, a destroy included, so Delete
// and its "Task not deleted" warning could never run. Read warns and keeps the
// state exactly as it was.
func TestFacetsActionsRead_WarnsWhenTaskNameUnknown(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	for label, state := range a.unnamedStates() {
		t.Run(label, func(t *testing.T) {
			r, c := actionsWithFake(map[string]string{"TOKEN": "x"}, renderedTask(ctx, t, a, legacyTaskName(a)))
			s := contractSchema(ctx, t, r)

			raw := actionRaw(ctx, s, state)

			resp := &resource.ReadResponse{State: tfsdk.State{Schema: s, Raw: raw}}
			r.Read(ctx, resource.ReadRequest{State: resp.State}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("Read failed instead of warning: %v", resp.Diagnostics)
			}
			found := false
			for _, w := range resp.Diagnostics.Warnings() {
				if w.Summary() == "Unknown Task name" && strings.Contains(w.Detail(), testActionName) {
					found = true
				}
			}
			if !found {
				t.Errorf("no warning naming the action: %v", resp.Diagnostics)
			}
			if !resp.State.Raw.Equal(raw) {
				t.Errorf("Read changed the state:\n got: %v\nwant: %v", resp.State.Raw, raw)
			}
			if names := taskNames(ctx, t, c); len(names) != 1 {
				t.Errorf("Read touched Tasks it could not attribute: %v", names)
			}
			if secretExists(ctx, t, c, credentialsSecretName(legacyTaskName(a))) {
				t.Error("Read wrote a credentials Secret for a Task it could not name")
			}

			// The destroy that follows goes through, with Delete's own warning.
			diags := doDelete(ctx, t, r, state)
			if diags.HasError() || diags.WarningsCount() != 1 {
				t.Errorf("Delete after Read: %v", diags)
			}
		})
	}
}

// --- Delete -----------------------------------------------------------------

func doDelete(ctx context.Context, t *testing.T, r *FacetsActionsResource, state actionArgs) diag.Diagnostics {
	t.Helper()
	s := contractSchema(ctx, t, r)
	st := tfsdk.State{Schema: s, Raw: actionRaw(ctx, s, state)}
	resp := &resource.DeleteResponse{State: st}
	r.Delete(ctx, resource.DeleteRequest{State: st}, resp)
	return resp.Diagnostics
}

// Delete removes the action's Task and Secret, with no warning.
func TestFacetsActionsDelete_RemovesTaskAndSecret(t *testing.T) {
	ctx := context.Background()
	r, c := actionsWithFake(map[string]string{"TOKEN": "x"})
	a := baseArgs()
	created, diags := doCreate(ctx, t, r, a)
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	taskName := created.TaskName.ValueString()

	diags = doDelete(ctx, t, r, a.withTask(taskName))
	if diags.HasError() || diags.WarningsCount() != 0 {
		t.Errorf("Delete: %v", diags)
	}
	if names := taskNames(ctx, t, c); len(names) != 0 {
		t.Errorf("Task left behind: %v", names)
	}
	if secretExists(ctx, t, c, credentialsSecretName(taskName)) {
		t.Error("Secret left behind")
	}
}

// State with no task_name and not enough identity to derive one: Delete can't
// tell which Task is the action's. It deletes nothing it would have to guess
// at, still removes the resource, and warns -- naming the action -- so the
// Task left in the cluster (which Facets still lists) is visible.
func TestFacetsActionsDelete_WarnsWhenTaskNameUnknown(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	existing := renderedTask(ctx, t, a, legacyTaskName(a))
	r, c := actionsWithFake(nil, existing)

	state := a // task_name, id, credentials_secret null
	state.env = ""

	diags := doDelete(ctx, t, r, state)
	if diags.HasError() {
		t.Fatalf("Delete failed instead of warning: %v", diags)
	}
	found := false
	for _, w := range diags.Warnings() {
		if w.Summary() == "Task not deleted" && strings.Contains(w.Detail(), testActionName) &&
			strings.Contains(w.Detail(), `facets_resource_name "db"`) && strings.Contains(w.Detail(), lifecycleNS) {
			found = true
		}
	}
	if !found {
		t.Errorf("no warning naming the action: %v", diags)
	}
	if names := taskNames(ctx, t, c); len(names) != 1 {
		t.Errorf("Delete touched Tasks it could not attribute: %v", names)
	}
}

// --- Plan, through the real framework -------------------------------------

// planAction runs PlanResourceChange through the provider server, so schema
// plan modifiers, defaults and ModifyPlan all apply exactly as under Terraform.
// proposed stands in for Terraform core's proposed new state: configuration,
// with computed values carried over from prior state.
func planAction(ctx context.Context, t *testing.T, prior, proposed actionArgs) (planned tftypes.Value, requiresReplace []*tftypes.AttributePath) {
	t.Helper()
	planned, requiresReplace, _ = planActionFull(ctx, t, prior, proposed)
	return planned, requiresReplace
}

func planActionDiags(ctx context.Context, t *testing.T, prior, proposed actionArgs) []*tfprotov6.Diagnostic {
	t.Helper()
	_, _, d := planActionFull(ctx, t, prior, proposed)
	return d
}

func hasWarning(diags []*tfprotov6.Diagnostic, want string) bool {
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning && strings.Contains(d.Summary+" "+d.Detail, want) {
			return true
		}
	}
	return false
}

func planActionFull(ctx context.Context, t *testing.T, prior, proposed actionArgs) (planned tftypes.Value, requiresReplace []*tftypes.AttributePath, diags []*tfprotov6.Diagnostic) {
	t.Helper()
	server := providerserver.NewProtocol6(New("test")())()
	s := contractSchema(ctx, t, NewFacetsActionsResource())
	typ := s.Type().TerraformType(ctx)

	dv := func(v tftypes.Value) *tfprotov6.DynamicValue {
		d, err := tfprotov6.NewDynamicValue(typ, v)
		if err != nil {
			t.Fatalf("encoding: %v", err)
		}
		return &d
	}
	config := proposed
	config.computedNull = true

	if _, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{}); err != nil {
		t.Fatalf("GetProviderSchema: %v", err)
	}
	resp, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
		TypeName:         "facets_actions",
		PriorState:       dv(actionRaw(ctx, s, prior)),
		ProposedNewState: dv(actionRaw(ctx, s, proposed)),
		Config:           dv(actionRaw(ctx, s, config)),
	})
	if err != nil {
		t.Fatalf("PlanResourceChange: %v", err)
	}
	for _, d := range resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			t.Fatalf("PlanResourceChange: %s: %s", d.Summary, d.Detail)
		}
	}
	planned, err = resp.PlannedState.Unmarshal(typ)
	if err != nil {
		t.Fatalf("decoding plan: %v", err)
	}
	return planned, resp.RequiresReplace, resp.Diagnostics
}

func plannedString(t *testing.T, v tftypes.Value, attr string) tftypes.Value {
	t.Helper()
	var m map[string]tftypes.Value
	if err := v.As(&m); err != nil {
		t.Fatalf("plan is not an object: %v", err)
	}
	return m[attr]
}

// After upgrading the provider, an existing action without a title plans no
// change at all. Its state is what 1.4 stored (no title, no result_contract);
// Read of its 1.4 Task records result_contract null; the plan keeps it null,
// so planned == prior state and Terraform shows nothing for the resource.
func TestFacetsActions_UpgradeWithoutTitlePlansNoDiff(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	legacy := legacyTaskName(a)

	// Read of the Task 1.4 rendered, from the state 1.4 stored.
	old := renderedTask(ctx, t, a, legacy)
	stripPlumbing(old) // a no-op for an action without a title; kept as the 1.4 definition
	r, _ := actionsWithFake(map[string]string{"TOKEN": "x"}, old)
	s := contractSchema(ctx, t, r)
	state14 := a.withTask(legacy)
	state14.resultContract = nil
	resp := &resource.ReadResponse{State: tfsdk.State{Schema: s, Raw: actionRaw(ctx, s, state14)}}
	r.Read(ctx, resource.ReadRequest{State: resp.State}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %v", resp.Diagnostics)
	}
	if !resp.State.Raw.Equal(actionRaw(ctx, s, state14)) {
		diffs, _ := resp.State.Raw.Diff(actionRaw(ctx, s, state14))
		t.Errorf("Read changed the 1.4 state: %v", diffs)
	}

	planned, replace, diags := planActionFull(ctx, t, state14, state14)
	if len(replace) != 0 {
		t.Errorf("upgrade requires replacement: %v", replace)
	}
	if want := actionRaw(ctx, s, state14); !planned.Equal(want) {
		diffs, _ := planned.Diff(want)
		t.Errorf("upgrade without a title plans a diff: %v", diffs)
	}
	if hasWarning(diags, "has no title") {
		t.Errorf("unchanged action without a title warned on upgrade: %v", diags)
	}
}

// Whatever disagrees with its title plans one in-place update, and agreeing
// plans none:
//   - an action given a title (its Task has no plumbing yet) plans v1;
//   - an action without a title whose Task still has the plumbing -- rendered
//     by a 1.5 pre-release, or with the title just removed -- plans null;
//   - a Task with only part of the plumbing ("") plans whatever the title says.
func TestFacetsActionsPlan_ContractFollowsTitle(t *testing.T) {
	ctx := context.Background()
	s := contractSchema(ctx, t, NewFacetsActionsResource())
	a := baseArgs()
	taskName := legacyTaskName(a)

	type contractCase struct {
		name            string
		state, proposed actionArgs
		wantContract    interface{}
		wantUnchanged   bool
	}
	cases := []contractCase{
		{"titled, plumbing present", a.titled().withTask(taskName), a.titled().withTask(taskName), tekton.ResultContractVersion, true},
		{"untitled, no plumbing", a.withTask(taskName), a.withTask(taskName), nil, true},
		{"title added", a.withTask(taskName), a.titled().withTask(taskName), tekton.ResultContractVersion, false},
		{"title removed", a.titled().withTask(taskName), a.withTask(taskName), nil, false},
	}
	untitledWithPlumbing := a.withTask(taskName)
	untitledWithPlumbing.resultContract = tekton.ResultContractVersion
	cases = append(cases, contractCase{"untitled, plumbing left by a pre-release", untitledWithPlumbing, untitledWithPlumbing, nil, false})
	for _, title := range []interface{}{nil, "Get DB status"} {
		partial := a.withTask(taskName)
		if title != nil {
			partial = a.titled().withTask(taskName)
		}
		partial.resultContract = ""
		cases = append(cases, contractCase{fmt.Sprintf("partial plumbing, title %v", title), partial, partial, contractFor(title), false})
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			planned, replace := planAction(ctx, t, c.state, c.proposed)
			if len(replace) != 0 {
				t.Errorf("requires replacement: %v", replace)
			}
			if got := plannedString(t, planned, "result_contract"); !got.Equal(tftypes.NewValue(tftypes.String, c.wantContract)) {
				t.Errorf("planned result_contract = %v, want %v", got, c.wantContract)
			}
			if unchanged := planned.Equal(actionRaw(ctx, s, c.state)); unchanged != c.wantUnchanged {
				diffs, _ := planned.Diff(actionRaw(ctx, s, c.state))
				t.Errorf("unchanged = %v, want %v (diffs %v)", unchanged, c.wantUnchanged, diffs)
			}
		})
	}
}

// An unknown title plans result_contract unknown rather than guessing: the
// apply then renders from the known title and reports whatever it rendered,
// which an unknown planned value always matches.
func TestFacetsActionsPlan_UnknownTitlePlansUnknownContract(t *testing.T) {
	ctx := context.Background()
	a := baseArgs().titled()
	state := a.withTask(legacyTaskName(a))
	proposed := state
	proposed.title = tftypes.UnknownValue
	planned, _ := planAction(ctx, t, state, proposed)
	if got := plannedString(t, planned, "result_contract"); got.IsKnown() {
		t.Errorf("planned result_contract = %v, want unknown", got)
	}

	// Create with an unknown title, then apply with either outcome: the state
	// Create returns is consistent with the unknown plan either way.
	for _, title := range []interface{}{nil, "Get DB status"} {
		r, c := actionsWithFake(nil)
		applied := a
		applied.title = title
		m, diags := doCreate(ctx, t, r, applied)
		if diags.HasError() {
			t.Fatalf("Create (title %v): %v", title, diags)
		}
		want := types.StringNull()
		if title != nil {
			want = types.StringValue(tekton.ResultContractVersion)
		}
		if !m.ResultContract.Equal(want) {
			t.Errorf("title %v: result_contract = %v, want %v", title, m.ResultContract, want)
		}
		if got := tekton.HasResultPlumbing(getLifecycleTask(ctx, t, c, m.TaskName.ValueString())); got != (title != nil) {
			t.Errorf("title %v: plumbing rendered = %v", title, got)
		}
	}
}

// Removing title from an action that had it is one in-place update that drops
// the whole plumbing: the Task goes back to the 1.4 shape, result_contract to
// null, and a refresh afterwards plans no further change.
func TestFacetsActions_RemovingTitleDropsPlumbing(t *testing.T) {
	ctx := context.Background()
	r, c := actionsWithFake(map[string]string{"TOKEN": "x"})
	titled := baseArgs().titled()
	created, diags := doCreate(ctx, t, r, titled)
	if diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	taskName := created.TaskName.ValueString()
	assertPlumbing(t, getLifecycleTask(ctx, t, c, taskName))

	prior := titled.withTask(taskName)
	untitled := prior
	untitled.title = nil
	untitled.resultContract = nil

	planned, replace := planAction(ctx, t, prior, untitled)
	if len(replace) != 0 {
		t.Errorf("removing title requires replacement: %v", replace)
	}
	if got := plannedString(t, planned, "result_contract"); !got.IsNull() {
		t.Errorf("planned result_contract = %v, want null", got)
	}

	m := doUpdate(ctx, t, r, prior, untitled)
	if !m.ResultContract.IsNull() {
		t.Errorf("result_contract after update = %v, want null", m.ResultContract)
	}
	if m.TaskName.ValueString() != taskName {
		t.Errorf("task_name changed: %v", m.TaskName)
	}
	assertNoPlumbing(t, getLifecycleTask(ctx, t, c, taskName))

	s := contractSchema(ctx, t, r)
	resp := &resource.ReadResponse{State: tfsdk.State{Schema: s, Raw: actionRaw(ctx, s, untitled)}}
	r.Read(ctx, resource.ReadRequest{State: resp.State}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %v", resp.Diagnostics)
	}
	if got := getString(ctx, t, resp.State, "result_contract"); !got.IsNull() {
		t.Errorf("result_contract after Read = %v, want null", got)
	}
	if again, _ := planAction(ctx, t, untitled, untitled); !again.Equal(actionRaw(ctx, s, untitled)) {
		diffs, _ := again.Diff(actionRaw(ctx, s, untitled))
		t.Errorf("plan after removing title still has a diff: %v", diffs)
	}
}

// An action without a title is warned, on create and on rename, never
// errored: modules written before title existed keep working.
func TestFacetsActionsPlan_OldStyleWarning(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	state := a.withTask(legacyTaskName(a))

	renamed := state
	renamed.name = "Restart DB"
	if d := planActionDiags(ctx, t, state, renamed); !hasWarning(d, "has no title") {
		t.Errorf("rename without title: no warning in %v", d)
	}
	if d := planActionDiags(ctx, t, state, state); hasWarning(d, "has no title") {
		t.Errorf("unchanged old-style action warned on every plan: %v", d)
	}
	newStyle := state
	newStyle.name, newStyle.title = "restart_db", "Restart DB"
	if d := planActionDiags(ctx, t, state, newStyle); hasWarning(d, "has no title") {
		t.Errorf("new-style action warned: %v", d)
	}
}

// Identity changes plan as in-place updates with task_name, id and
// credentials_secret known and unchanged -- not "(known after apply)", and no
// replacement.
func TestFacetsActionsPlan_IdentityChangesAreInPlace(t *testing.T) {
	changes := map[string]func(*actionArgs){
		"name":          func(a *actionArgs) { a.name = "Restart DB" },
		"kind":          func(a *actionArgs) { a.kind = "mysql" },
		"resource name": func(a *actionArgs) { a.resourceName = "primary" },
		"environment":   func(a *actionArgs) { a.env = "staging" },
		"title":         func(a *actionArgs) { a.name, a.title = "get_db_status", testActionName },
	}
	for what, change := range changes {
		t.Run(what, func(t *testing.T) {
			ctx := context.Background()
			a := baseArgs()
			taskName := legacyTaskName(a)
			state := a.withTask(taskName)
			proposed := state
			change(&proposed)

			planned, replace := planAction(ctx, t, state, proposed)
			if len(replace) != 0 {
				t.Errorf("requires replacement: %v", replace)
			}
			for attr, want := range map[string]string{
				"task_name":          taskName,
				"id":                 lifecycleNS + "/" + taskName,
				"credentials_secret": credentialsSecretName(taskName),
			} {
				if got := plannedString(t, planned, attr); !got.Equal(tftypes.NewValue(tftypes.String, want)) {
					t.Errorf("planned %s = %v, want %q", attr, got, want)
				}
			}
		})
	}
}

// The env-scoped Secret migration still plans: credentials_secret moves to the
// per-action name while task_name stays.
func TestFacetsActionsPlan_LegacySecretNameMigrates(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	taskName := legacyTaskName(a)
	state := a.withTask(taskName)
	state.credsSecret = "facets-action-creds-7811c0a8daaf96f2"

	planned, _ := planAction(ctx, t, state, state)
	if got := plannedString(t, planned, "credentials_secret"); !got.Equal(tftypes.NewValue(tftypes.String, credentialsSecretName(taskName))) {
		t.Errorf("planned credentials_secret = %v", got)
	}
	if got := plannedString(t, planned, "task_name"); !got.Equal(tftypes.NewValue(tftypes.String, taskName)) {
		t.Errorf("planned task_name = %v", got)
	}
}

// State without task_name plans the name its Task was created under, which is
// what Update then writes.
func TestFacetsActionsPlan_EmptyTaskNamePlansLegacyName(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	planned, replace := planAction(ctx, t, a, a)
	if len(replace) != 0 {
		t.Errorf("requires replacement: %v", replace)
	}
	if got := plannedString(t, planned, "task_name"); !got.Equal(tftypes.NewValue(tftypes.String, legacyTaskName(a))) {
		t.Errorf("planned task_name = %v, want %q", got, legacyTaskName(a))
	}
}

// State that cannot name its Task plans task_name, id and credentials_secret
// as unknown, which is what lets Update claim a Task under any name.
func TestFacetsActionsPlan_UnknownTaskNamePlansUnknown(t *testing.T) {
	ctx := context.Background()
	a := baseArgs()
	for label, prior := range a.unnamedStates() {
		t.Run(label, func(t *testing.T) {
			planned, replace := planAction(ctx, t, prior, a)
			if len(replace) != 0 {
				t.Errorf("requires replacement: %v", replace)
			}
			for _, attr := range []string{"task_name", "id", "credentials_secret"} {
				if got := plannedString(t, planned, attr); got.IsKnown() {
					t.Errorf("planned %s = %v, want unknown", attr, got)
				}
			}
		})
	}
}

// Only namespace forces replacement; the computed names carry state forward.
// Any other attribute gaining a plan modifier should be looked at, since that
// is how a RequiresReplace would sneak in.
func TestFacetsActionsSchema_PlanModifiers(t *testing.T) {
	ctx := context.Background()
	s := contractSchema(ctx, t, NewFacetsActionsResource())
	allowed := map[string]string{
		"namespace":          "destroy and recreate",
		"id":                 "state",
		"task_name":          "state",
		"credentials_secret": "state",
		"result_contract":    "contract",
	}
	for name, a := range s.Attributes {
		var mods []string
		switch at := a.(type) {
		case schema.StringAttribute:
			for _, pm := range at.PlanModifiers {
				mods = append(mods, strings.ToLower(pm.Description(ctx)))
			}
		case schema.SingleNestedAttribute:
			for _, pm := range at.PlanModifiers {
				mods = append(mods, strings.ToLower(pm.Description(ctx)))
			}
			for sub, sa := range at.Attributes {
				if str, ok := sa.(schema.StringAttribute); ok && len(str.PlanModifiers) > 0 {
					t.Errorf("%s.%s has plan modifiers", name, sub)
				}
			}
		case schema.BoolAttribute:
			if len(at.PlanModifiers) > 0 {
				t.Errorf("%s has plan modifiers", name)
			}
		}
		want, ok := allowed[name]
		if !ok {
			if len(mods) > 0 {
				t.Errorf("%s has plan modifiers %v", name, mods)
			}
			continue
		}
		if len(mods) != 1 || !strings.Contains(mods[0], want) {
			t.Errorf("%s plan modifiers = %v, want one mentioning %q", name, mods, want)
		}
	}
}

// --- helpers ----------------------------------------------------------------

func getString(ctx context.Context, t *testing.T, st tfsdk.State, attr string) (v types.String) {
	t.Helper()
	if d := st.GetAttribute(ctx, path.Root(attr), &v); d.HasError() {
		t.Fatalf("reading %s: %v", attr, d)
	}
	return v
}

func secretData(ctx context.Context, t *testing.T, c dynamic.Interface, name string) (*unstructured.Unstructured, map[string]string) {
	t.Helper()
	obj, err := c.Resource(testfake.SecretGVR).Namespace(lifecycleNS).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading Secret %s: %v", name, err)
	}
	raw, _, _ := unstructured.NestedStringMap(obj.Object, "data")
	out := map[string]string{}
	for k, v := range raw {
		d, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			t.Fatalf("Secret key %q is not base64: %v", k, err)
		}
		out[k] = string(d)
	}
	return obj, out
}
