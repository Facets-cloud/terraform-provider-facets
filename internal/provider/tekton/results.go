package tekton

import (
	"fmt"
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The action-result contract shared with the Facets control plane.
//
// A facets_actions Task can return one JSON object. The provider gives the
// Task of every action that sets title the plumbing for it -- a facets_result
// Task result, and FACETS_RESULT_FILE on every user step -- plus the action's
// name and title as annotations. An action without a title gets none of it:
// its Task is exactly what provider 1.4 rendered, so upgrading changes nothing
// for it. Whether a result is collected is not the provider's business: the
// module declares it in facets.yaml (actions.<name>.output_type), which only
// an action with a title can be, and the control plane validates the result
// against that output type. The Task carries no schema.
//
// The control plane reads ActionNameAnnotation, ActionTitleAnnotation and
// ResultName by these exact strings, so none of them may change without
// changing it there too. ResultFileEnvVar is how a step finds the result
// file and must not change either: module scripts write to it. The remaining
// values -- ResultDescription and ResultContractVersion -- are the provider's
// own; the control plane never reads them.
const (
	// ActionNameAnnotation carries the action's name exactly as configured. The
	// display_name label cannot: label values are sanitized, which is lossy. It
	// is the action's identity in the control plane and the key it is declared
	// under in facets.yaml actions:.
	ActionNameAnnotation = "facets.cloud/action-name"
	// ActionTitleAnnotation carries the action's title, what the UI shows. It is
	// present only when title is set.
	ActionTitleAnnotation = "facets.cloud/action-title"

	// ResultName is the name of the Tekton Task result carrying the JSON object.
	ResultName = "facets_result"
	// ResultDescription is the description of that Task result.
	ResultDescription = "Facets action result (JSON object)"

	// ResultFileEnvVar is the variable each user step writes its result through.
	// It is reserved: a step may not set it itself.
	ResultFileEnvVar = "FACETS_RESULT_FILE"
	// ResultFileEnvValue is Tekton's substitution for the result file's path.
	ResultFileEnvValue = "$(results." + ResultName + ".path)"

	// ResultContractVersion is the value of result_contract for a Task that
	// carries the whole contract, which is what an action with a title plans.
	ResultContractVersion = "v1"
)

// ActionNamePattern is the naming convention for an action that sets title:
// a snake_case identifier, so it can be the action's key in facets.yaml
// actions:. raptor enforces the same pattern; keep them identical.
var ActionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// ActionNameRule describes ActionNamePattern in messages.
const ActionNameRule = "lowercase letters, digits and underscores, starting with a letter, at most 63 characters (e.g. scale_up)"

// ActionAnnotations returns the annotations of the Task of an action that sets
// title: its name verbatim and its title. An action without a title gets no
// annotations at all (see the contract above), so facets_actions never calls
// this with an empty title: it rejects one at validate and at apply. The
// empty-title branch is defensive, for any other caller, and omits the title
// annotation rather than writing a blank one.
func ActionAnnotations(name, title string) map[string]interface{} {
	a := map[string]interface{}{ActionNameAnnotation: name}
	if title != "" {
		a[ActionTitleAnnotation] = title
	}
	return a
}

// ResultSpec returns the Task's spec.results: the single facets_result.
func ResultSpec() []interface{} {
	return []interface{}{
		map[string]interface{}{
			"name":        ResultName,
			"type":        "string",
			"description": ResultDescription,
		},
	}
}

// ApplyResultEnv appends FACETS_RESULT_FILE to a user step, after the step's
// own env so the order stays deterministic. The `ref` check is defensive:
// facets_actions renders no StepAction `ref` step (only the deprecated
// per-cloud resources do, and they never call this), but if a caller ever
// passed one it must be left alone, since Tekton rejects env on it ("env
// cannot be used with Ref").
func ApplyResultEnv(step map[string]interface{}) {
	if _, isRef := step["ref"]; isRef {
		return
	}
	AddEnvVar(step, ResultFileEnvVar, ResultFileEnvValue)
}

// CheckReservedEnv rejects a step env that sets FACETS_RESULT_FILE, whether or
// not the action has a title. The provider injects it on every step of an
// action with a title, where a second definition would make the result path
// depend on which of the two Kubernetes happens to apply; reserving it on
// every action keeps adding a title from ever turning a working step into a
// rejected one.
func CheckReservedEnv(stepName string, envNames []string) error {
	for _, n := range envNames {
		if n == ResultFileEnvVar {
			return fmt.Errorf("step %q sets %s, which is reserved: the provider sets it on every step of an action with a title", stepName, ResultFileEnvVar)
		}
	}
	return nil
}

// legacyResultSchemaAnnotation was written by the pre-release result_schema
// build. A Task that still has it is rewritten once, which drops it.
const legacyResultSchemaAnnotation = "facets.cloud/result-schema"

// ResultContractOf reports the result contract a rendered Task carries:
// ResultContractVersion when it has the action-name annotation, the
// facets_result result and FACETS_RESULT_FILE on every non-ref step, and no
// legacy result-schema annotation; "" otherwise. A Task rendered by provider
// 1.4 or earlier, or for an action without a title, has none of it.
//
// Skipping `ref` steps mirrors ApplyResultEnv and is defensive in the same
// way: a facets_actions Task has none, so on the Tasks this is called for
// every step is checked.
func ResultContractOf(task *unstructured.Unstructured) string {
	annotations := task.GetAnnotations()
	if _, ok := annotations[ActionNameAnnotation]; !ok {
		return ""
	}
	if _, ok := annotations[legacyResultSchemaAnnotation]; ok {
		return ""
	}
	results, _, _ := unstructured.NestedSlice(task.Object, "spec", "results")
	hasResult := false
	for _, r := range results {
		if m, ok := r.(map[string]interface{}); ok && m["name"] == ResultName {
			hasResult = true
		}
	}
	if !hasResult {
		return ""
	}
	steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
	for _, s := range steps {
		step, ok := s.(map[string]interface{})
		if !ok {
			return ""
		}
		if _, isRef := step["ref"]; isRef {
			continue
		}
		if !stepHasEnv(step, ResultFileEnvVar, ResultFileEnvValue) {
			return ""
		}
	}
	return ResultContractVersion
}

// HasResultPlumbing reports whether a rendered Task carries any part of the
// result contract: either annotation, the legacy result-schema annotation, the
// facets_result result, or FACETS_RESULT_FILE on any step. A Task with none of
// it is exactly what an action without a title renders; one with only part of
// it has to be re-rendered whichever way its title points.
func HasResultPlumbing(task *unstructured.Unstructured) bool {
	annotations := task.GetAnnotations()
	for _, key := range []string{ActionNameAnnotation, ActionTitleAnnotation, legacyResultSchemaAnnotation} {
		if _, ok := annotations[key]; ok {
			return true
		}
	}
	results, _, _ := unstructured.NestedSlice(task.Object, "spec", "results")
	for _, r := range results {
		if m, ok := r.(map[string]interface{}); ok && m["name"] == ResultName {
			return true
		}
	}
	steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
	for _, s := range steps {
		step, ok := s.(map[string]interface{})
		if !ok {
			continue
		}
		env, _ := step["env"].([]interface{})
		for _, e := range env {
			if m, ok := e.(map[string]interface{}); ok && m["name"] == ResultFileEnvVar {
				return true
			}
		}
	}
	return false
}

// stepHasEnv reports whether a step sets name=value in its env list.
func stepHasEnv(step map[string]interface{}, name, value string) bool {
	env, _ := step["env"].([]interface{})
	for _, e := range env {
		if m, ok := e.(map[string]interface{}); ok && m["name"] == name && m["value"] == value {
			return true
		}
	}
	return false
}

// ActionNameFromTask returns the facets.cloud/action-name annotation: the
// action's name exactly as configured, which -- unlike the sanitized
// display_name label -- import can restore losslessly. ok is false on a Task
// rendered before facets_actions wrote it, or by a deprecated resource.
func ActionNameFromTask(task *unstructured.Unstructured) (name string, ok bool) {
	name, ok = task.GetAnnotations()[ActionNameAnnotation]
	return name, ok
}

// ActionTitleFromTask returns the facets.cloud/action-title annotation.
func ActionTitleFromTask(task *unstructured.Unstructured) (title string, ok bool) {
	title, ok = task.GetAnnotations()[ActionTitleAnnotation]
	return title, ok
}
