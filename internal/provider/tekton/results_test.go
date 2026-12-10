package tekton

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func strPtr(s string) *string { return &s }

// The contract values are matched byte-for-byte by the control plane, so they
// are pinned literally here rather than compared against the constants.
func TestActionContract_ConstantsMatchControlPlane(t *testing.T) {
	pinned := map[string]string{
		ActionNameAnnotation:   "facets.cloud/action-name",
		ResultSchemaAnnotation: "facets.cloud/result-schema",
		ResultName:             "facets_result",
		ResultDescription:      "Facets action result (JSON object)",
		ResultFileEnvVar:       "FACETS_RESULT_FILE",
		ResultFileEnvValue:     "$(results.facets_result.path)",
	}
	for got, want := range pinned {
		if got != want {
			t.Errorf("contract drifted: got %q, want %q", got, want)
		}
	}
}

// A null schema must render nothing, or every existing action would show a
// diff on its next plan.
func TestActionContract_NullSchemaRendersNothing(t *testing.T) {
	c, err := NewActionContract("Restart", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c != (ActionContract{}) || c.HasResult() {
		t.Fatalf("null schema produced a contract: %+v", c)
	}

	if c.Annotations() != nil {
		t.Errorf("annotations without a result: %v", c.Annotations())
	}
	if c.Results() != nil {
		t.Errorf("results without a result: %v", c.Results())
	}

	step := map[string]interface{}{"name": "run"}
	c.ApplyStepEnv(step)
	if _, ok := step["env"]; ok {
		t.Errorf("env added without a result: %v", step["env"])
	}
}

func TestActionContract_SchemaRendersContract(t *testing.T) {
	c, err := NewActionContract("Get DB's Status", strPtr("{ \"type\": \"object\" }\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantAnn := map[string]interface{}{
		"facets.cloud/action-name":   "Get DB's Status",
		"facets.cloud/result-schema": `{"type":"object"}`,
	}
	if !reflect.DeepEqual(c.Annotations(), wantAnn) {
		t.Errorf("annotations = %v, want %v", c.Annotations(), wantAnn)
	}

	wantResults := []interface{}{map[string]interface{}{
		"name":        "facets_result",
		"type":        "string",
		"description": "Facets action result (JSON object)",
	}}
	if !reflect.DeepEqual(c.Results(), wantResults) {
		t.Errorf("results = %v, want %v", c.Results(), wantResults)
	}
}

func TestNewActionContract_RejectsInvalidSchema(t *testing.T) {
	if _, err := NewActionContract("a", strPtr("[]")); err == nil {
		t.Error("expected a non-object schema to be rejected")
	}
}

// The result variable is appended after the step's own env, keeping the
// provider-sorted order stable from plan to plan.
func TestActionContract_ApplyStepEnvAppendsLast(t *testing.T) {
	step := map[string]interface{}{
		"env": []interface{}{
			map[string]interface{}{"name": "A", "value": "1"},
		},
	}
	ActionContract{ActionName: "a", ResultSchema: `{}`}.ApplyStepEnv(step)

	env := step["env"].([]interface{})
	if len(env) != 2 {
		t.Fatalf("expected 2 env vars, got %v", env)
	}
	last := env[1].(map[string]interface{})
	if last["name"] != "FACETS_RESULT_FILE" || last["value"] != "$(results.facets_result.path)" {
		t.Errorf("result env = %v", last)
	}
}

func TestNormalizeResultSchema(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr string
	}{
		{name: "compact", raw: `{"type":"object"}`, want: `{"type":"object"}`},
		{name: "whitespace", raw: "\n  {\n\t\"type\" : \"object\" }\n\n", want: `{"type":"object"}`},
		{name: "keys sorted", raw: `{"type":"object","properties":{"b":{},"a":{}}}`, want: `{"properties":{"a":{},"b":{}},"type":"object"}`},
		{name: "empty object", raw: `{}`, want: `{}`},
		// Numbers survive exactly: no float64 round trip.
		{name: "numbers", raw: `{"maximum": 12345678901234567890, "multipleOf": 0.10, "minimum": 1e3}`,
			want: `{"maximum":12345678901234567890,"minimum":1e3,"multipleOf":0.10}`},
		// Escaped the way Terraform's jsonencode escapes, so jsonencode output
		// normalizes to itself.
		{name: "html escaped like jsonencode", raw: `{"pattern":"^<a&b>$"}`, want: `{"pattern":"^\u003ca\u0026b\u003e$"}`},
		{name: "already escaped", raw: `{"pattern":"^\u003ca\u0026b\u003e$"}`, want: `{"pattern":"^\u003ca\u0026b\u003e$"}`},
		{name: "unicode kept", raw: `{"title":"état"}`, want: `{"title":"état"}`},
		{name: "empty", raw: ``, wantErr: "empty"},
		{name: "blank", raw: "  \n", wantErr: "empty"},
		{name: "truncated", raw: `{"type":`, wantErr: "not valid JSON"},
		{name: "not JSON", raw: `type = object`, wantErr: "not valid JSON"},
		{name: "array", raw: `[]`, wantErr: "got an array"},
		{name: "string", raw: `"object"`, wantErr: "got a string"},
		{name: "number", raw: `1`, wantErr: "got a number"},
		{name: "boolean", raw: `true`, wantErr: "got a boolean"},
		{name: "null", raw: `null`, wantErr: "got null"},
		{name: "trailing object", raw: `{} {}`, wantErr: "single JSON object"},
		{name: "trailing garbage", raw: `{}x`, wantErr: "single JSON object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeResultSchema(tt.raw)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
			// Idempotent: the annotation normalizes to itself.
			if again, _ := NormalizeResultSchema(got); again != got {
				t.Errorf("not idempotent: %s -> %s", got, again)
			}
		})
	}
}

func TestCheckReservedEnv(t *testing.T) {
	if err := CheckReservedEnv("run", []string{"A", "B"}); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if err := CheckReservedEnv("run", nil); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	err := CheckReservedEnv("run", []string{"A", "FACETS_RESULT_FILE"})
	if err == nil || !strings.Contains(err.Error(), "reserved") || !strings.Contains(err.Error(), `"run"`) {
		t.Errorf("error = %v, want reserved-name error naming the step", err)
	}
}

// Labels mark nothing: a custom label named like a contract annotation stays
// an ordinary label, and a Task carrying it returns no result.
func TestLabels_CannotMarkAResult(t *testing.T) {
	m := &ResourceMetadata{
		DisplayName: "d",
		CustomLabels: map[string]string{
			"facets.cloud/result":  "true",
			ResultSchemaAnnotation: "x",
			"team":                 "platform",
		},
	}
	labels := m.LabelsAsInterface()
	if labels["facets.cloud/result"] != "true" || labels[ResultSchemaAnnotation] != "x" || labels["team"] != "platform" {
		t.Errorf("custom labels not passed through: %v", labels)
	}

	task := BuildTask(TaskSpec{TaskName: "abc", Namespace: "ns", Labels: labels}, []interface{}{}, []interface{}{})
	if _, found := ActionContractFromTask(task); found {
		t.Error("a Task marked only by labels read as having a result")
	}
}

func TestBuildTask_LegacyOutputHasNoAnnotationsOrResults(t *testing.T) {
	task := BuildTask(TaskSpec{
		TaskName:  "abc",
		Namespace: "tekton-pipelines",
		Labels:    map[string]interface{}{"display_name": "x"},
	}, []interface{}{}, []interface{}{})

	meta := task.Object["metadata"].(map[string]interface{})
	if _, ok := meta["annotations"]; ok {
		t.Errorf("legacy Task gained metadata.annotations: %v", meta)
	}
	spec := task.Object["spec"].(map[string]interface{})
	if _, ok := spec["results"]; ok {
		t.Errorf("legacy Task gained spec.results: %v", spec)
	}

	wantMeta := []string{"labels", "name", "namespace"}
	if got := sortedKeys(meta); !reflect.DeepEqual(got, wantMeta) {
		t.Errorf("metadata keys = %v, want %v", got, wantMeta)
	}
	wantSpec := []string{"description", "params", "steps"}
	if got := sortedKeys(spec); !reflect.DeepEqual(got, wantSpec) {
		t.Errorf("spec keys = %v, want %v", got, wantSpec)
	}
}

func contractTask(c ActionContract) *unstructured.Unstructured {
	return BuildTask(TaskSpec{
		TaskName: "abc", Namespace: "ns", Labels: map[string]interface{}{"display_name": "x"},
		Annotations: c.Annotations(), Results: c.Results(),
	}, []interface{}{}, []interface{}{})
}

func TestBuildTask_EmitsAnnotationsAndResults(t *testing.T) {
	task := contractTask(ActionContract{ActionName: "Get Status", ResultSchema: `{"type":"object"}`})

	ann, found, _ := unstructured.NestedStringMap(task.Object, "metadata", "annotations")
	if !found || ann[ActionNameAnnotation] != "Get Status" || ann[ResultSchemaAnnotation] != `{"type":"object"}` {
		t.Errorf("annotations = %v", ann)
	}
	results, found, _ := unstructured.NestedSlice(task.Object, "spec", "results")
	if !found || len(results) != 1 {
		t.Fatalf("results = %v", results)
	}
	if results[0].(map[string]interface{})["name"] != ResultName {
		t.Errorf("result = %v", results[0])
	}
}

func TestActionContractFromTask(t *testing.T) {
	c := ActionContract{ActionName: "Get DB's Status", ResultSchema: `{"type":"object"}`}

	got, found := ActionContractFromTask(contractTask(c))
	if !found || got != c {
		t.Errorf("round trip = %+v (found=%v), want %+v", got, found, c)
	}
	if _, ok := contractTask(c).GetLabels()["facets.cloud/result"]; ok {
		t.Error("contract rendered a facets.cloud/result label")
	}

	// A Task rendered by an earlier build still carries facets.cloud/result:
	// "true". The label is ignored, so the contract reads the same.
	old := contractTask(c)
	old.SetLabels(map[string]string{"display_name": "x", "facets.cloud/result": "true"})
	if got, found := ActionContractFromTask(old); !found || got != c {
		t.Errorf("Task with the old label = %+v (found=%v), want %+v", got, found, c)
	}

	if _, found := ActionContractFromTask(contractTask(ActionContract{})); found {
		t.Error("legacy Task read as having a result")
	}

	// Any missing part of the contract reads as no result.
	partial := map[string]func(*unstructured.Unstructured){
		"no schema annotation": func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{ActionNameAnnotation: "a"})
		},
		"blank schema annotation": func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{ActionNameAnnotation: "a", ResultSchemaAnnotation: " "})
		},
		"no action-name annotation": func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{ResultSchemaAnnotation: `{}`})
		},
		"no result": func(u *unstructured.Unstructured) {
			unstructured.RemoveNestedField(u.Object, "spec", "results")
		},
	}
	for name, mutate := range partial {
		task := contractTask(c)
		mutate(task)
		if _, found := ActionContractFromTask(task); found {
			t.Errorf("%s: partial contract read as a result", name)
		}
	}
}

func TestActionNameFromTask(t *testing.T) {
	name, ok := ActionNameFromTask(contractTask(ActionContract{ActionName: "Get DB's Status", ResultSchema: `{}`}))
	if !ok || name != "Get DB's Status" {
		t.Errorf("got %q (ok=%v)", name, ok)
	}
	if _, ok := ActionNameFromTask(contractTask(ActionContract{})); ok {
		t.Error("a Task without a result has no action-name annotation")
	}
}

func sortedKeys(m map[string]interface{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
