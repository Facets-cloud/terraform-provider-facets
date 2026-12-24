package access

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

var scopeFields = []string{"stackNames", "clusterIds", "accounts", "associatedResourceGroups"}

func protectedGroup(name string) bool {
	switch strings.ToLower(name) {
	case "default_group", "admins":
		return true
	}
	return false
}

func (c *client) readGroup(ctx context.Context, id string) (document, error) {
	raw, err := c.get(ctx, groupPath, id)
	if err != nil {
		return nil, err
	}
	name, ok := raw["groupName"].(string)
	if raw["id"] != id || !ok || name == "" {
		return nil, errors.New("group response has an invalid identity")
	}
	if protectedGroup(name) {
		return nil, errors.New("bootstrap groups cannot be managed")
	}
	if raw["description"] == nil {
		raw["description"] = ""
	}
	for _, key := range append(slices.Clone(scopeFields), "additionalRoles") {
		if raw[key] != nil {
			values, ok := raw[key].([]any)
			if !ok {
				return nil, errors.New("invalid group scope in API response")
			}
			for _, value := range values {
				if name, ok := value.(string); !ok || strings.TrimSpace(name) == "" {
					return nil, errors.New("invalid group scope in API response")
				}
			}
		}
		raw[key] = stringSet(raw[key])
	}
	if value := raw["clusterRoleBindings"]; value != nil {
		bindings, ok := value.(map[string]any)
		if !ok {
			return nil, errors.New("invalid environment bindings in API response")
		}
		for id, role := range bindings {
			name, ok := role.(string)
			if !ok || strings.TrimSpace(id) == "" || strings.TrimSpace(name) == "" {
				return nil, errors.New("invalid environment binding in API response")
			}
		}
	}
	return raw, nil
}

func checkScope(desired document, unrestricted bool) error {
	for _, field := range scopeFields {
		if len(stringSet(desired[field])) == 0 && !unrestricted {
			return errors.New("an empty scope requires allow_unrestricted_scope = true")
		}
	}
	return nil
}

func (c *client) validateGroup(ctx context.Context, desired document, unrestricted bool) error {
	name, ok := desired["groupName"].(string)
	if !ok || strings.TrimSpace(name) == "" || protectedGroup(name) {
		return errors.New("invalid or protected group name")
	}
	if err := checkScope(desired, unrestricted); err != nil {
		return err
	}
	var catalog []struct {
		RoleName string
		BaseRole bool
	}
	if err := c.request(ctx, http.MethodGet, rolePath+"/roles", nil, &catalog); err != nil {
		return err
	}
	if !slices.ContainsFunc(catalog, func(role struct {
		RoleName string
		BaseRole bool
	}) bool {
		return role.BaseRole && role.RoleName == desired["baseRole"]
	}) {
		return errors.New("base_role must be a canonical base role name from the role catalog")
	}

	known := make(map[string]bool, len(catalog))
	for _, role := range catalog {
		known[role.RoleName] = true
	}
	for _, role := range stringSet(desired["additionalRoles"]) {
		if !known[role] {
			return errors.New("additional_roles must use canonical names from the role catalog")
		}
	}
	environments := stringSet(desired["clusterIds"])
	for id, role := range roleBindings(desired["clusterRoleBindings"]) {
		if !known[role] {
			return errors.New("environment_roles must use canonical names from the role catalog")
		}
		if len(environments) != 0 && !slices.Contains(environments, id) {
			return errors.New("an environment role is outside the selected environments")
		}
	}

	return c.validateResourceGroups(ctx, stringSet(desired["stackNames"]), stringSet(desired["associatedResourceGroups"]))
}

func (c *client) validateResourceGroups(ctx context.Context, projects, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if len(projects) == 0 {
		return errors.New("resource group restrictions require explicit projects")
	}
	covered := map[string]bool{}
	for _, id := range ids {
		var scope struct {
			ID           string
			ResourceInfo []struct {
				StackName string
				Resources []struct {
					ResourceType  string
					ResourceNames []string
				}
			}
		}
		route, err := objectRoute("/cc-ui/v1/resource-groups/", id)
		if err != nil {
			return err
		}
		if err := c.request(ctx, http.MethodGet, route, nil, &scope); err != nil {
			return err
		}
		nonempty := false
		for _, project := range scope.ResourceInfo {
			for _, entry := range project.Resources {
				for _, name := range entry.ResourceNames {
					if strings.TrimSpace(name) != "" && strings.TrimSpace(entry.ResourceType) != "" && strings.TrimSpace(project.StackName) != "" {
						nonempty = true
						covered[project.StackName] = true
					}
				}
			}
		}
		if scope.ID != id || !nonempty {
			return errors.New("resource group restriction has no valid resources")
		}
	}
	for _, project := range projects {
		if project != "NONE" && !covered[project] {
			return errors.New("resource group restrictions do not cover every selected project")
		}
	}
	return nil
}

func groupHasAdminRole(group document) bool {
	base, _ := group["baseRole"].(string)
	if adminRole(base) || includesAdmin(stringSet(group["additionalRoles"])) {
		return true
	}
	for _, role := range roleBindings(group["clusterRoleBindings"]) {
		if adminRole(role) {
			return true
		}
	}
	return false
}

func protectedGroupName(name string) bool {
	switch strings.ToLower(name) {
	case "developer", "developers", "viewers":
		return true
	}
	return false
}

func (c *client) checkGroupNameAvailable(ctx context.Context, name, id string) error {
	existing, err := c.findGroup(ctx, name)
	if missing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if existing["id"] != id {
		return errors.New("group already exists; import it after confirming ownership")
	}
	return nil
}

func (c *client) createGroup(ctx context.Context, desired document, unrestricted bool) (document, error) {
	if err := c.validateGroup(ctx, desired, unrestricted); err != nil {
		return nil, err
	}
	if groupHasAdminRole(desired) {
		return nil, errors.New("groups with administrative roles cannot be created")
	}
	if err := c.checkGroupNameAvailable(ctx, desired["groupName"].(string), ""); err != nil {
		return nil, err
	}
	var bytes [12]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return nil, errors.New("could not allocate a group ID")
	}
	id := hex.EncodeToString(bytes[:])
	payload := clone(desired)
	payload["id"] = id
	writeErr := c.request(ctx, http.MethodPost, groupPath, payload, nil)
	if writeErr != nil && !transient(writeErr) {
		return nil, fmt.Errorf("%w; if the group already exists, confirm ownership and import it", writeErr)
	}
	current, readErr := c.readGroup(ctx, id)
	if readErr == nil && sameFields(current, desired, groupFields) {
		return current, nil
	}
	return nil, errors.New("could not confirm the group create; look up the group by name before retrying or importing")
}

func groupPayload(current, desired document) (document, error) {
	payload := clone(desired)
	payload["id"] = current["id"]
	for key, value := range current {
		if _, ok := desired[key]; ok {
			continue
		}
		switch key {
		case "id", "uniqueKey", "versioningKey", "entityType", "repository":
			// Identity and response metadata are not mutable group fields.
		case "changeLog":
			if value == nil {
				continue
			}
			if value == "" {
				return nil, errors.New("an empty group change log cannot round-trip")
			}
			payload[key] = value
		default:
			return nil, errors.New("group response contains an unsupported field; replacement would be unsafe")
		}
	}
	return payload, nil
}

func (c *client) updateGroup(ctx context.Context, id string, prior, desired document, reviewed string, unrestricted bool) (document, error) {
	current, err := c.readGroup(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := c.protectObject(ctx, id, true); err != nil {
		return nil, err
	}
	if reviewed != reviewDigest(current, true) {
		return nil, errors.New("the remote object changed since review; refresh and review a new plan")
	}
	if sameFields(current, desired, groupFields) {
		return current, nil
	}
	if !sameFields(current, prior, groupFields) {
		return nil, errors.New("group changed since the plan; refresh and review a new plan")
	}
	if err := c.validateGroup(ctx, desired, unrestricted); err != nil {
		return nil, err
	}
	if groupHasAdminRole(current) || groupHasAdminRole(desired) {
		return nil, errors.New("groups with administrative roles cannot be updated")
	}
	if current["groupName"] != desired["groupName"] {
		if protectedGroupName(current["groupName"].(string)) {
			return nil, errors.New("bootstrap groups cannot be renamed")
		}
		if err := c.checkGroupNameAvailable(ctx, desired["groupName"].(string), id); err != nil {
			return nil, err
		}
	}
	payload, err := groupPayload(current, desired)
	if err != nil {
		return nil, err
	}
	if err := c.request(ctx, http.MethodPut, groupPath, payload, nil); err != nil {
		return nil, fmt.Errorf("%w; verify stored values and session invalidation before retrying", err)
	}
	return c.readGroup(ctx, id)
}

func (c *client) deleteGroup(ctx context.Context, id string, prior document, reviewed string) error {
	current, err := c.readGroup(ctx, id)
	if err != nil {
		if missing(err) {
			return nil
		}
		return err
	}
	if protectedGroupName(current["groupName"].(string)) {
		return errors.New("bootstrap groups cannot be deleted")
	}
	if groupHasAdminRole(current) {
		return errors.New("groups with administrative roles cannot be deleted")
	}
	if err := c.protectObject(ctx, id, true); err != nil {
		return err
	}
	if reviewed != reviewDigest(current, true) || !sameFields(current, prior, groupFields) {
		return errors.New("the remote object changed since review; refresh and review a new plan")
	}
	route, _ := objectRoute(groupPath, id)
	return c.request(ctx, http.MethodDelete, route, nil, nil)
}
