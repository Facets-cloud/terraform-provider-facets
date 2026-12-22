package tekton

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The contract values are pinned literally here rather than compared against
// the constants. The control plane reads the two annotation keys and
// facets_result by these exact strings, module scripts use FACETS_RESULT_FILE,
// and raptor checks names with the same pattern; the description and the
// contract version are the provider's own, but changing either rewrites every
// Task that carries them, so they are pinned too.
func TestContract_ConstantsMatchControlPlane(t *testing.T) {
	pinned := map[string]string{
		ActionNameAnnotation:       "facets.cloud/action-name",
		ActionTitleAnnotation:      "facets.cloud/action-title",
		ResultName:                 "facets_result",
		ResultDescription:          "Facets action result (JSON object)",
		ResultFileEnvVar:           "FACETS_RESULT_FILE",
		ResultFileEnvValue:         "$(results.facets_result.path)",
		ResultContractVersion:      "v1",
		ActionNamePattern.String(): `^[a-z][a-z0-9_]{0,62}$`,
	}
	for got, want := range pinned {
		if got != want {
			t.Errorf("contract drifted: got %q, want %q", got, want)
		}
	}
}

func TestActionAnnotations(t *testing.T) {
	if got := ActionAnnotations("Get DB's Status", ""); !reflect.DeepEqual(got, map[string]interface{}{ActionNameAnnotation: "Get DB's Status"}) {
		t.Errorf("no title: %v", got)
	}
	got := ActionAnnotations("scale_up", "Scale Up")
	want := map[string]interface{}{ActionNameAnnotation: "scale_up", ActionTitleAnnotation: "Scale Up"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("with title: %v", got)
	}
}

func TestApplyResultEnv(t *testing.T) {
	step := map[string]interface{}{
		"name": "run",
		"env":  []interface{}{map[string]interface{}{"name": "A", "value": "1"}},
	}
	ApplyResultEnv(step)
	env := step["env"].([]interface{})
	if len(env) != 2 {
		t.Fatalf("env = %v", env)
	}
	last := env[1].(map[string]interface{})
	if last["name"] != ResultFileEnvVar || last["value"] != ResultFileEnvValue {
		t.Errorf("last env = %v", last)
	}

	// Tekton rejects env on a StepAction ref step.
	ref := map[string]interface{}{"name": "login", "ref": map[string]interface{}{"name": "x"}}
	ApplyResultEnv(ref)
	if _, ok := ref["env"]; ok {
		t.Errorf("ref step got env: %v", ref)
	}
}

func TestCheckReservedEnv(t *testing.T) {
	if err := CheckReservedEnv("run", []string{"A", "B"}); err != nil {
		t.Errorf("unexpected: %v", err)
	}
	err := CheckReservedEnv("run", []string{"A", ResultFileEnvVar})
	if err == nil || !strings.Contains(err.Error(), `step "run"`) || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("error = %v, want reserved-name error naming the step", err)
	}
}

func contractTask(annotations map[string]interface{}, results []interface{}) *unstructured.Unstructured {
	return BuildTask(TaskSpec{
		TaskName: "abc", Namespace: "ns", Labels: map[string]interface{}{"display_name": "x"},
		Annotations: annotations, Results: results,
	}, []interface{}{}, []interface{}{})
}

func TestResultContractOf(t *testing.T) {
	full := contractTask(ActionAnnotations("scale_up", "Scale Up"), ResultSpec())
	if got := ResultContractOf(full); got != ResultContractVersion {
		t.Errorf("full contract = %q", got)
	}
	results, _, _ := unstructured.NestedSlice(full.Object, "spec", "results")
	if len(results) != 1 || results[0].(map[string]interface{})["name"] != ResultName {
		t.Errorf("results = %v", results)
	}

	// A Task rendered by provider 1.4 or earlier: neither part.
	if got := ResultContractOf(contractTask(nil, nil)); got != "" {
		t.Errorf("legacy Task = %q", got)
	}
	// Either part missing reads as no contract, so the next apply restores it.
	if got := ResultContractOf(contractTask(ActionAnnotations("a", ""), nil)); got != "" {
		t.Errorf("annotation without result = %q", got)
	}
	if got := ResultContractOf(contractTask(nil, ResultSpec())); got != "" {
		t.Errorf("result without annotation = %q", got)
	}
	// A Task left by the pre-release result_schema build still has the schema
	// annotation: it reads as no contract, so one update drops it.
	v1 := contractTask(map[string]interface{}{ActionNameAnnotation: "a", legacyResultSchemaAnnotation: "{}"}, ResultSpec())
	if got := ResultContractOf(v1); got != "" {
		t.Errorf("v1 Task = %q", got)
	}
}

func TestResultContractOf_StepEnv(t *testing.T) {
	withEnv := map[string]interface{}{"name": "run", "env": []interface{}{
		map[string]interface{}{"name": "A", "value": "1"},
		map[string]interface{}{"name": ResultFileEnvVar, "value": ResultFileEnvValue},
	}}
	ref := map[string]interface{}{"name": "login", "ref": map[string]interface{}{"name": "x"}}
	noEnv := map[string]interface{}{"name": "other", "env": []interface{}{map[string]interface{}{"name": "A", "value": "1"}}}

	task := func(steps ...interface{}) *unstructured.Unstructured {
		t := contractTask(ActionAnnotations("a", ""), ResultSpec())
		_ = unstructured.SetNestedSlice(t.Object, steps, "spec", "steps")
		return t
	}
	if got := ResultContractOf(task(ref, withEnv)); got != ResultContractVersion {
		t.Errorf("ref + env step = %q, want v1 (ref steps carry no env)", got)
	}
	if got := ResultContractOf(task(withEnv, noEnv)); got != "" {
		t.Errorf("a step missing %s = %q, want \"\"", ResultFileEnvVar, got)
	}
}

// HasResultPlumbing is true for any trace of the contract and false only for
// the Task an action without a title renders -- what provider 1.4 rendered.
func TestHasResultPlumbing(t *testing.T) {
	if HasResultPlumbing(contractTask(nil, nil)) {
		t.Error("a Task without any of it reports plumbing")
	}
	withEnv := contractTask(nil, nil)
	_ = unstructured.SetNestedSlice(withEnv.Object, []interface{}{
		map[string]interface{}{"name": "run", "env": []interface{}{
			map[string]interface{}{"name": ResultFileEnvVar, "value": ResultFileEnvValue},
		}},
	}, "spec", "steps")
	traces := map[string]*unstructured.Unstructured{
		"full":               contractTask(ActionAnnotations("a", "A"), ResultSpec()),
		"name annotation":    contractTask(ActionAnnotations("a", ""), nil),
		"title annotation":   contractTask(map[string]interface{}{ActionTitleAnnotation: "A"}, nil),
		"legacy schema":      contractTask(map[string]interface{}{legacyResultSchemaAnnotation: "{}"}, nil),
		"result":             contractTask(nil, ResultSpec()),
		"FACETS_RESULT_FILE": withEnv,
	}
	for name, task := range traces {
		if !HasResultPlumbing(task) {
			t.Errorf("%s: no plumbing reported", name)
		}
	}
}

func TestActionNameAndTitleFromTask(t *testing.T) {
	task := contractTask(ActionAnnotations("Get DB's Status", "Get status"), ResultSpec())
	if name, ok := ActionNameFromTask(task); !ok || name != "Get DB's Status" {
		t.Errorf("name %q (ok=%v)", name, ok)
	}
	if title, ok := ActionTitleFromTask(task); !ok || title != "Get status" {
		t.Errorf("title %q (ok=%v)", title, ok)
	}
	bare := contractTask(nil, nil)
	if _, ok := ActionNameFromTask(bare); ok {
		t.Error("name on a bare Task")
	}
	if _, ok := ActionTitleFromTask(bare); ok {
		t.Error("title on a bare Task")
	}
}

func TestActionNamePattern(t *testing.T) {
	ok := []string{"a", "scale_up", "restart_db_2", "a" + strings.Repeat("b", 62)}
	bad := []string{"", "Scale Up", "scale-up", "_scale", "1click", "scale up", "a" + strings.Repeat("b", 63)}
	for _, s := range ok {
		if !ActionNamePattern.MatchString(s) {
			t.Errorf("%q should match", s)
		}
	}
	for _, s := range bad {
		if ActionNamePattern.MatchString(s) {
			t.Errorf("%q should not match", s)
		}
	}
}

func TestBuildTask_NoAnnotationsOrResultsWhenNoneGiven(t *testing.T) {
	task := BuildTask(TaskSpec{
		TaskName:  "abc",
		Namespace: "tekton-pipelines",
		Labels:    map[string]interface{}{"display_name": "x"},
	}, []interface{}{}, []interface{}{})

	meta := task.Object["metadata"].(map[string]interface{})
	wantMeta := []string{"labels", "name", "namespace"}
	if got := sortedKeys(meta); !reflect.DeepEqual(got, wantMeta) {
		t.Errorf("metadata keys = %v, want %v", got, wantMeta)
	}
	spec := task.Object["spec"].(map[string]interface{})
	wantSpec := []string{"description", "params", "steps"}
	if got := sortedKeys(spec); !reflect.DeepEqual(got, wantSpec) {
		t.Errorf("spec keys = %v, want %v", got, wantSpec)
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
