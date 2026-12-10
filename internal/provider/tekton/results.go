package tekton

import (
	"fmt"
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The action-result contract shared with the Facets control plane.
//
// Every facets_actions Task can return one JSON object. The provider gives
// every Task the plumbing for it -- a facets_result Task result, and
// FACETS_RESULT_FILE on every user step -- plus the action's name and title as
// annotations. Whether a result is collected is not the provider's business:
// the module declares it in facets.yaml (actions.<name>.output_type), and the
// control plane validates the result against that output type. The Task
// carries no schema.
//
// Every value here is matched byte-for-byte by the control plane. Do not change
// any of them without changing it there too.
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
	// carries the whole contract. A Task rendered before the contract existed
	// reads as "", which is what makes its next plan an in-place update.
	ResultContractVersion = "v1"
)

// ActionNamePattern is the naming convention for an action that sets title:
// a snake_case identifier, so it can be the action's key in facets.yaml
// actions:. raptor enforces the same pattern; keep them identical.
var ActionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// ActionNameRule describes ActionNamePattern in messages.
const ActionNameRule = "lowercase letters, digits and underscores, starting with a letter, at most 63 characters (e.g. scale_up)"

// ActionAnnotations returns the annotations every facets_actions Task carries:
// the name always, the title when it is set.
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
// own env so the order stays deterministic. A StepAction `ref` step is left
// alone: Tekton rejects env on it ("env cannot be used with Ref").
func ApplyResultEnv(step map[string]interface{}) {
	if _, isRef := step["ref"]; isRef {
		return
	}
	AddEnvVar(step, ResultFileEnvVar, ResultFileEnvValue)
}

// CheckReservedEnv rejects a step env that sets FACETS_RESULT_FILE. The
// provider injects it on every step, and a second definition would make the
// result path depend on which of the two Kubernetes happens to apply.
func CheckReservedEnv(stepName string, envNames []string) error {
	for _, n := range envNames {
		if n == ResultFileEnvVar {
			return fmt.Errorf("step %q sets %s, which is reserved: the provider sets it on every step", stepName, ResultFileEnvVar)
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
// legacy result-schema annotation; "" otherwise, so the next plan shows one
// in-place update that restores it. A Task rendered by provider 1.4 or earlier
// has none of it.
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
