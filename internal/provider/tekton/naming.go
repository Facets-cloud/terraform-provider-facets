package tekton

import (
	"crypto/md5"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ResourceNames holds the generated names for a Tekton resource
type ResourceNames struct {
	TaskName       string
	StepActionName string
}

// GenerateNames creates deterministic names for Task and StepAction
// Uses MD5 hash of resourceName-envName-displayName for uniqueness
// Both Kubernetes and AWS actions use the same "setup-credentials" prefix
func GenerateNames(resourceName, envName, displayName string) *ResourceNames {
	hashInput := fmt.Sprintf("%s-%s-%s", resourceName, envName, displayName)
	nameHash := fmt.Sprintf("%x", md5.Sum([]byte(hashInput)))

	// Build stepActionName with unified prefix
	stepActionName := fmt.Sprintf("setup-credentials-%s", nameHash)
	if len(stepActionName) > 63 {
		// Keep last 63 chars to preserve unique hash suffix
		stepActionName = stepActionName[len(stepActionName)-63:]
	}

	// TaskName is just the hash
	taskName := nameHash
	if len(taskName) > 63 {
		taskName = taskName[len(taskName)-63:]
	}

	return &ResourceNames{
		TaskName:       taskName,
		StepActionName: stepActionName,
	}
}

// MaxActionTaskNameAttempts bounds how many names facets_actions tries for a
// Task: the base hash, then "<hash>-2" up to "<hash>-<MaxActionTaskNameAttempts>".
const MaxActionTaskNameAttempts = 20

// GenerateActionTaskName returns the base Task name for a NEW facets_actions
// action: the MD5 of resource kind, resource name, environment unique name and
// action name.
//
// It differs from GenerateNames, which the deprecated resources still use, in
// two ways. The kind is part of the identity, so postgres/main and redis/main
// declaring an action of the same name no longer hash to one Task. And each
// field is length-prefixed, so a "-" inside one value cannot shift into the
// next ("a-b"+"c" and "a"+"b-c" hashed identically under GenerateNames).
//
// The name is only computed when an action is created; facets_actions keeps it
// in state from then on, so changing this formula never renames an existing
// Task. The result is 32 hex characters, well inside the 63 Kubernetes allows
// even with an ActionTaskNameCandidate suffix.
func GenerateActionTaskName(resourceKind, resourceName, envName, actionName string) string {
	var b strings.Builder
	for _, field := range []string{resourceKind, resourceName, envName, actionName} {
		fmt.Fprintf(&b, "%d:%s;", len(field), field)
	}
	return fmt.Sprintf("%x", md5.Sum([]byte(b.String())))
}

// ActionTaskNameCandidate returns the attempt'th Task name to try for an
// action whose base name is base: base itself for attempt 1, "<base>-<attempt>"
// after that. Used when an earlier candidate already belongs to another action.
func ActionTaskNameCandidate(base string, attempt int) string {
	if attempt <= 1 {
		return base
	}
	suffix := fmt.Sprintf("-%d", attempt)
	if len(base)+len(suffix) > 63 {
		// Unreachable for a 32-character hash; kept so the 63-character limit
		// holds whatever base is passed in, without losing the suffix.
		base = base[:63-len(suffix)]
	}
	return base + suffix
}

// ActionTaskOwnedBy reports whether an existing Task is the one a facets_actions
// action with this identity would render, so that creating the action may adopt
// it rather than pick another name.
//
// The generated resource_kind, resource_name and environment_unique_name labels
// must equal the sanitized values. The action's name is compared against the
// facets.cloud/action-name annotation, which holds it verbatim; a Task without
// that annotation -- an action without a title, or any Task provider 1.4
// rendered -- is compared on its display_name label instead, sanitized like
// the others.
func ActionTaskOwnedBy(task *unstructured.Unstructured, resourceKind, resourceName, envName, actionName string) bool {
	labels := task.GetLabels()
	if labels["resource_kind"] != SanitizeLabelValue(resourceKind) ||
		labels["resource_name"] != SanitizeLabelValue(resourceName) ||
		labels["environment_unique_name"] != SanitizeLabelValue(envName) {
		return false
	}
	if name, ok := ActionNameFromTask(task); ok {
		return name == actionName
	}
	return labels["display_name"] == SanitizeLabelValue(actionName)
}

// IsFacetsActionsTask reports whether task has the shape only facets_actions
// renders, as opposed to the other resources that name their Tasks with
// GenerateNames and write the same generated labels:
//
//   - facets_tekton_action_kubernetes and facets_tekton_action_aws inject
//     credentials through a setup-credentials StepAction, so their Tasks carry a
//     step with a ref; facets_actions never renders one (credentials arrive by
//     envFrom).
//   - facets_scale_actions Tasks carry ReleaseTypeLabel, which facets_actions
//     never sets.
//
// Used before adopting a Task found under the original name formula, so that
// facets_actions never takes over, and later loses to a destroy in the same
// apply, a Task another resource type owns.
func IsFacetsActionsTask(task *unstructured.Unstructured) bool {
	if _, ok := task.GetLabels()[ReleaseTypeLabel]; ok {
		return false
	}
	steps, _, _ := unstructured.NestedSlice(task.Object, "spec", "steps")
	for _, st := range steps {
		if m, ok := st.(map[string]interface{}); ok {
			if _, hasRef := m["ref"]; hasRef {
				return false
			}
		}
	}
	return true
}
