package tekton

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The action-result contract shared with the Facets control plane.
//
// An action that returns a result carries its result schema in Terraform, as
// the result_schema attribute. The provider writes that schema onto the Task
// together with the action's name, and declares a facets_result Task result.
// The action's script writes one JSON object to the file named by
// FACETS_RESULT_FILE; Tekton captures it as the facets_result result, and the
// control plane reads status.results[facets_result] and validates it against
// the schema annotation. A Task returns a result exactly when it carries a
// non-blank schema annotation; no label marks it. The action is identified by
// its name; there is no separate key.
//
// Every value here is matched byte-for-byte by the control plane. Do not change
// any of them without changing it there too.
const (
	// ActionNameAnnotation carries the action's name exactly as configured. The
	// display_name label cannot: label values are sanitized, which is lossy.
	ActionNameAnnotation = "facets.cloud/action-name"
	// ResultSchemaAnnotation carries the result's JSON Schema, as compact JSON.
	// Its presence, non-blank, is what marks a Task as returning a result.
	ResultSchemaAnnotation = "facets.cloud/result-schema"

	// ResultName is the name of the Tekton Task result carrying the JSON object.
	ResultName = "facets_result"
	// ResultDescription is the description of that Task result.
	ResultDescription = "Facets action result (JSON object)"

	// ResultFileEnvVar is the variable each user step writes its result through.
	// It is reserved: a step may not set it itself.
	ResultFileEnvVar = "FACETS_RESULT_FILE"
	// ResultFileEnvValue is Tekton's substitution for the result file's path.
	ResultFileEnvValue = "$(results." + ResultName + ".path)"
)

// ActionContract is an action's result settings as configured on a resource.
// The zero value -- no result schema -- renders nothing at all, which keeps a
// Task built without result_schema identical to one built before it existed.
type ActionContract struct {
	// ActionName is the action's name attribute, unsanitized.
	ActionName string
	// ResultSchema is the normalized result schema (see NormalizeResultSchema),
	// or "" when the action returns no result.
	ResultSchema string
}

// NewActionContract builds the contract for an action. schema is the raw
// result_schema value, or nil when it is null; a non-nil schema must be a JSON
// object, and is normalized.
func NewActionContract(actionName string, schema *string) (ActionContract, error) {
	if schema == nil {
		return ActionContract{}, nil
	}
	normalized, err := NormalizeResultSchema(*schema)
	if err != nil {
		return ActionContract{}, err
	}
	return ActionContract{ActionName: actionName, ResultSchema: normalized}, nil
}

// HasResult reports whether the action returns a result.
func (c ActionContract) HasResult() bool {
	return c.ResultSchema != ""
}

// Annotations returns the Task annotations the contract requires, or nil when
// the action returns no result.
func (c ActionContract) Annotations() map[string]interface{} {
	if !c.HasResult() {
		return nil
	}
	return map[string]interface{}{
		ActionNameAnnotation:   c.ActionName,
		ResultSchemaAnnotation: c.ResultSchema,
	}
}

// Results returns the Task's spec.results, or nil when the action returns no
// result.
func (c ActionContract) Results() []interface{} {
	if !c.HasResult() {
		return nil
	}
	return []interface{}{
		map[string]interface{}{
			"name":        ResultName,
			"type":        "string",
			"description": ResultDescription,
		},
	}
}

// ApplyStepEnv appends FACETS_RESULT_FILE to a user step when the action
// returns a result. It must not be called on a StepAction `ref` step: Tekton
// rejects env on those ("env cannot be used with Ref").
func (c ActionContract) ApplyStepEnv(step map[string]interface{}) {
	if c.HasResult() {
		AddEnvVar(step, ResultFileEnvVar, ResultFileEnvValue)
	}
}

// NormalizeResultSchema parses a result schema and re-encodes it as compact
// JSON with object keys sorted, so that two schemas differing only in
// whitespace or key order render the same annotation. The schema must be a
// single JSON object.
//
// Numbers are kept exactly as written (no float64 round trip). Strings are
// escaped as Terraform's jsonencode escapes them (<, > and & as \u003c and so
// on), so a schema written with jsonencode normalizes to itself and an imported
// schema matches configuration byte-for-byte.
func NormalizeResultSchema(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("result_schema is empty: it must be a JSON Schema object, such as jsonencode({ type = \"object\" })")
	}

	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return "", fmt.Errorf("result_schema is not valid JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("result_schema must be a single JSON object, but has content after it")
	}
	if _, ok := v.(map[string]interface{}); !ok {
		return "", fmt.Errorf("result_schema must be a JSON object (a JSON Schema such as {\"type\": \"object\", ...}), got %s", jsonKind(v))
	}

	out, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("re-encoding result_schema: %w", err)
	}
	return string(out), nil
}

func jsonKind(v interface{}) string {
	switch v.(type) {
	case nil:
		return "null"
	case []interface{}:
		return "an array"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case bool:
		return "a boolean"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// CheckReservedEnv rejects a step env that sets FACETS_RESULT_FILE. The
// provider injects it, and a second definition would make the result path
// depend on which of the two Kubernetes happens to apply.
func CheckReservedEnv(stepName string, envNames []string) error {
	for _, n := range envNames {
		if n == ResultFileEnvVar {
			return fmt.Errorf("step %q sets %s, which is reserved: the provider sets it when result_schema is set",
				stepName, ResultFileEnvVar)
		}
	}
	return nil
}

// ActionContractFromTask reads the contract back from a rendered Task, so that
// Read and import can detect drift. found is false unless the Task carries the
// whole contract -- a non-blank schema annotation, the action-name annotation
// and the facets_result result -- since the control plane needs every part of
// it. A partial contract therefore reads as no result, and the next apply
// restores all of it. Labels play no part: a facets.cloud/result label left by
// an earlier build is ignored here, and dropped on the next write.
func ActionContractFromTask(task *unstructured.Unstructured) (contract ActionContract, found bool) {
	annotations := task.GetAnnotations()
	name, hasName := annotations[ActionNameAnnotation]
	schema := annotations[ResultSchemaAnnotation]
	if !hasName || strings.TrimSpace(schema) == "" {
		return ActionContract{}, false
	}

	results, _, _ := unstructured.NestedSlice(task.Object, "spec", "results")
	for _, r := range results {
		if m, ok := r.(map[string]interface{}); ok && m["name"] == ResultName {
			return ActionContract{ActionName: name, ResultSchema: schema}, true
		}
	}
	return ActionContract{}, false
}

// ActionNameFromTask returns the facets.cloud/action-name annotation: the
// action's name exactly as configured, which -- unlike the sanitized
// display_name label -- import can restore losslessly. facets_actions writes it
// on every Task; ok is false on one rendered before it did, or by a deprecated
// resource.
func ActionNameFromTask(task *unstructured.Unstructured) (name string, ok bool) {
	name, ok = task.GetAnnotations()[ActionNameAnnotation]
	return name, ok
}
