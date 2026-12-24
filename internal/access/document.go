package access

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

type field struct {
	name, key string
	set       bool
}

var roleFields = []field{
	{"name", "roleName", false},
	{"description", "description", false},
	{"permissions", "permissions", true},
	{"k8s_role", "k8sRole", false},
	{"k8s_cluster_role", "k8sClusterRole", false},
}

var groupFields = []field{
	{"name", "groupName", false},
	{"description", "description", false},
	{"base_role", "baseRole", false},
	{"additional_roles", "additionalRoles", true},
	{"environment_roles", "clusterRoleBindings", false},
	{"projects", "stackNames", true},
	{"environment_ids", "clusterIds", true},
	{"accounts", "accounts", true},
	{"resource_group_ids", "associatedResourceGroups", true},
}

func clone(src document) document {
	return maps.Clone(src)
}

func sortedSet(values []string) []string {
	sorted := append([]string{}, values...)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

func stringSet(value any) []string {
	switch values := value.(type) {
	case []string:
		return sortedSet(values)
	case []any:
		result := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				result = append(result, text)
			}
		}
		return sortedSet(result)
	default:
		return []string{}
	}
}

func sameFields(left, right document, fields []field) bool {
	for _, item := range fields {
		if item.name == "environment_roles" {
			if !maps.Equal(roleBindings(left[item.key]), roleBindings(right[item.key])) {
				return false
			}
		} else if item.set {
			if !slices.Equal(stringSet(left[item.key]), stringSet(right[item.key])) {
				return false
			}
		} else {
			a, aOK := left[item.key].(string)
			b, bOK := right[item.key].(string)
			if !aOK || !bOK || a != b {
				return false
			}
		}
	}
	return true
}

// Store only digests of the endpoint and reviewed values in private state.
func digest(value any) string {
	data, _ := json.Marshal(value)
	return fmt.Sprintf("%q", fmt.Sprintf("%x", sha256.Sum256(data)))
}

func reviewDigest(raw document, group bool) string {
	if group {
		fields := clone(raw)
		for _, key := range []string{"uniqueKey", "versioningKey", "entityType", "repository"} {
			delete(fields, key)
		}
		return digest(fields)
	}
	settings := []any{raw["k8sRole"], raw["k8sClusterRole"], raw["raptorMode"], raw["raptorK8sRole"], raw["raptorK8sClusterRole"]}
	if raw["raptorMode"] != "INHERIT" {
		// Custom modes always require manual review before writing.
		settings = append(settings, raw["raptorEntities"])
	}
	return digest(settings)
}

func roleBindings(value any) map[string]string {
	if roles, ok := value.(map[string]string); ok {
		return roles
	}
	roles := map[string]string{}
	if values, ok := value.(map[string]any); ok {
		for key, val := range values {
			if role, ok := val.(string); ok {
				roles[key] = role
			}
		}
	}
	return roles
}
