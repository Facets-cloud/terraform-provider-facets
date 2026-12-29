package provider

import (
	"context"
	"reflect"
	"testing"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton/testfake"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

const azureTokenPath = "/var/run/secrets/facets/azure/token"

var (
	defaultMounts = map[string]string{
		tekton.ActionTokenPath: tekton.ActionTokenAudience,
		tekton.GCPTokenPath:    tekton.GCPTokenAudience,
	}
	azureMounts = map[string]string{
		tekton.ActionTokenPath: tekton.ActionTokenAudience,
		tekton.GCPTokenPath:    tekton.GCPTokenAudience,
		azureTokenPath:         "api://AzureADTokenExchange",
	}
)

func extraAudiences(typ tftypes.Object, paths ...tftypes.Value) tftypes.Value {
	listT := typ.AttributeTypes["extra_audiences"].(tftypes.List)
	var vals []tftypes.Value
	for _, p := range paths {
		vals = append(vals, objectValue(listT.ElementType.(tftypes.Object), map[string]tftypes.Value{
			"audience": str("api://AzureADTokenExchange"), "token_path": p,
		}))
	}
	return tftypes.NewValue(listT, vals)
}

func actionConfig(typ tftypes.Object, overrides map[string]tftypes.Value) tftypes.Value {
	stepsT := typ.AttributeTypes["steps"].(tftypes.List)
	attrs := map[string]tftypes.Value{
		"name":                 str("restart"),
		"facets_resource_name": str("api"),
		"facets_environment": objectValue(typ.AttributeTypes["facets_environment"].(tftypes.Object),
			map[string]tftypes.Value{"unique_name": str("prod")}),
		"facets_resource": objectValue(typ.AttributeTypes["facets_resource"].(tftypes.Object),
			map[string]tftypes.Value{"kind": str("service")}),
		"namespace": str(scaleTestNamespace),
		"steps": tftypes.NewValue(stepsT, []tftypes.Value{objectValue(stepsT.ElementType.(tftypes.Object),
			map[string]tftypes.Value{"name": str("run"), "image": str("busybox"), "script": str("true")})}),
	}
	for k, v := range overrides {
		attrs[k] = v
	}
	return objectValue(typ, attrs)
}

type tokenResource interface {
	resource.Resource
	resource.ResourceWithModifyPlan
}

type tokenCase struct {
	typeName  string
	taskAttrs []string
	config    func(tftypes.Object, map[string]tftypes.Value) tftypes.Value
	build     func(dynamic.Interface) tokenResource
}

func tokenCases() []tokenCase {
	noCreds := func() (map[string]string, error) { return nil, nil }
	return []tokenCase{
		{"facets_actions", []string{"task_name"}, actionConfig, func(c dynamic.Interface) tokenResource {
			return &FacetsActionsResource{clientFactory: func() (dynamic.Interface, error) { return c, nil }, credsFromEnv: noCreds}
		}},
		{"facets_scale_actions", []string{"scale_down_task_name", "scale_up_task_name"}, scaleConfig, func(c dynamic.Interface) tokenResource {
			return &FacetsScaleActionsResource{clientFactory: func() (dynamic.Interface, error) { return c, nil }, credsFromEnv: noCreds}
		}},
	}
}

func attrsOf(t *testing.T, raw tftypes.Value) map[string]tftypes.Value {
	t.Helper()
	var m map[string]tftypes.Value
	if err := raw.As(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func mountsOf(t *testing.T, raw tftypes.Value) map[string]string {
	t.Helper()
	var vals map[string]tftypes.Value
	if err := attrsOf(t, raw)["token_mounts"].As(&vals); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range vals {
		var s string
		if err := v.As(&s); err != nil {
			t.Fatal(err)
		}
		out[k] = s
	}
	return out
}

// An action deployed before tokens existed must gain them on the next apply,
// and then plan clean.
func TestTokens_CreateDriftAndConverge(t *testing.T) {
	for _, tc := range tokenCases() {
		t.Run(tc.typeName, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv("CLUSTER_ID", scaleTestClusterID)
			c := testfake.NewClient()
			r := tc.build(c)
			plan, typ := resourceSchema(t, r)

			live := func(attrs map[string]tftypes.Value, want map[string]string) {
				t.Helper()
				for _, a := range tc.taskAttrs {
					var name string
					if err := attrs[a].As(&name); err != nil {
						t.Fatal(err)
					}
					task, err := getTask(t, c, name)
					if err != nil {
						t.Fatal(err)
					}
					if got := tekton.MountedTokens(task); !reflect.DeepEqual(got, want) {
						t.Errorf("%s mounts %v, want %v", a, got, want)
					}
				}
			}
			read := func(s tfsdk.State) tfsdk.State {
				t.Helper()
				resp := resource.ReadResponse{State: s}
				r.Read(ctx, resource.ReadRequest{State: s}, &resp)
				if resp.Diagnostics.HasError() {
					t.Fatal(resp.Diagnostics)
				}
				return resp.State
			}
			// planFor proposes the prior state unchanged, as Terraform does when the
			// configuration has not changed.
			planFor := func(s tfsdk.State) tfsdk.Plan {
				t.Helper()
				p := tfsdk.Plan(s)
				resp := resource.ModifyPlanResponse{Plan: p}
				r.ModifyPlan(ctx, resource.ModifyPlanRequest{State: s, Plan: p}, &resp)
				if resp.Diagnostics.HasError() {
					t.Fatal(resp.Diagnostics)
				}
				return resp.Plan
			}

			plan.Raw = tc.config(typ, map[string]tftypes.Value{"extra_audiences": extraAudiences(typ, str(azureTokenPath))})
			created := resource.CreateResponse{State: tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(typ, nil)}}
			r.Create(ctx, resource.CreateRequest{Plan: plan}, &created)
			if created.Diagnostics.HasError() {
				t.Fatal(created.Diagnostics)
			}
			live(attrsOf(t, created.State.Raw), azureMounts)

			state := read(created.State)
			if p := planFor(state); !p.Raw.Equal(state.Raw) {
				t.Fatalf("fresh resource does not plan clean:\n%s\n%s", p.Raw, state.Raw)
			}

			// Strip the tokens from the last Task only: for the pair, one stale half
			// must be enough.
			var name string
			if err := attrsOf(t, state.Raw)[tc.taskAttrs[len(tc.taskAttrs)-1]].As(&name); err != nil {
				t.Fatal(err)
			}
			task, err := getTask(t, c, name)
			if err != nil {
				t.Fatal(err)
			}
			unstructured.RemoveNestedField(task.Object, "spec", "volumes")
			unstructured.RemoveNestedField(task.Object, "spec", "stepTemplate")
			if err := c.Tracker().Update(testfake.TaskGVR, task, scaleTestNamespace); err != nil {
				t.Fatal(err)
			}

			state = read(state)
			if got := mountsOf(t, state.Raw); len(got) != 0 {
				t.Fatalf("Read reports %v on a Task without tokens", got)
			}
			next := planFor(state)
			if got := mountsOf(t, next.Raw); !reflect.DeepEqual(got, azureMounts) {
				t.Fatalf("planned token_mounts = %v", got)
			}
			// Nothing else may churn.
			before, after := attrsOf(t, state.Raw), attrsOf(t, next.Raw)
			for k := range before {
				if k != "token_mounts" && !before[k].Equal(after[k]) {
					t.Errorf("%s changed: %s -> %s", k, before[k], after[k])
				}
			}

			updated := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: next}, &updated)
			if updated.Diagnostics.HasError() {
				t.Fatal(updated.Diagnostics)
			}
			live(attrsOf(t, updated.State.Raw), azureMounts)
			state = read(updated.State)
			if p := planFor(state); !p.Raw.Equal(state.Raw) {
				t.Error("does not plan clean after converging")
			}
		})
	}
}

func TestTokens_DefaultsWithoutExtraAudiences(t *testing.T) {
	for _, tc := range tokenCases() {
		r := tc.build(testfake.NewClient())
		plan, typ := resourceSchema(t, r)
		plan.Raw = tc.config(typ, nil)
		if diags := planTokenMounts(context.Background(), &plan); diags.HasError() {
			t.Fatal(diags)
		}
		if got := mountsOf(t, plan.Raw); !reflect.DeepEqual(got, defaultMounts) {
			t.Errorf("%s: token_mounts = %v", tc.typeName, got)
		}

		plan.Raw = tc.config(typ, map[string]tftypes.Value{
			"extra_audiences": extraAudiences(typ, tftypes.NewValue(tftypes.String, tftypes.UnknownValue))})
		if diags := planTokenMounts(context.Background(), &plan); diags.HasError() {
			t.Fatal(diags)
		}
		if attrsOf(t, plan.Raw)["token_mounts"].IsKnown() {
			t.Errorf("%s: token_mounts known while a path is unknown", tc.typeName)
		}
	}
}

func TestExtraAudiences_Validation(t *testing.T) {
	unknown := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	for _, tc := range tokenCases() {
		r := tc.build(nil)
		_, typ := resourceSchema(t, r)
		for _, v := range []struct {
			name  string
			paths []tftypes.Value
			ok    bool
		}{
			{"valid", []tftypes.Value{str(azureTokenPath)}, true},
			{"unknown", []tftypes.Value{unknown, str(azureTokenPath)}, true},
			{"duplicate", []tftypes.Value{str(azureTokenPath), str(azureTokenPath)}, false},
			{"duplicate beside unknown", []tftypes.Value{str(azureTokenPath), unknown, str(azureTokenPath)}, false},
			{"reserved", []tftypes.Value{str(tekton.GCPTokenPath)}, false},
		} {
			cfg := tc.config(typ, map[string]tftypes.Value{"extra_audiences": extraAudiences(typ, v.paths...)})
			diags := validateConfig(t, tc.typeName, r, cfg)
			if rejected := hasDiag(diags, "Invalid extra audience"); rejected == v.ok || (v.ok && len(diags) != 0) {
				t.Errorf("%s %s: diagnostics = %v, want ok=%v", tc.typeName, v.name, diags, v.ok)
			}
		}
	}
}
