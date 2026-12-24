package access

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

func (c *client) readRole(ctx context.Context, id string) (document, error) {
	raw, err := c.get(ctx, rolePath+"/", id)
	if err != nil {
		return nil, err
	}
	if raw["roleName"] != id {
		return nil, errors.New("use the canonical role name with exact spelling; case-only renames are unsupported")
	}
	if raw["roleType"] != "USER_DEFINED" {
		return nil, errors.New("only custom roles can be managed")
	}
	var permissions []string
	entities, ok := raw["entities"].([]any)
	if !ok {
		return nil, errors.New("invalid role permissions in API response")
	}
	for _, entity := range entities {
		entry, ok := entity.(map[string]any)
		if !ok {
			return nil, errors.New("invalid role permission in API response")
		}
		key, ok := entry["key"].(string)
		if !ok || key == "" {
			return nil, errors.New("invalid role permission name in API response")
		}
		permissions = append(permissions, key)
	}
	raw["permissions"] = sortedSet(permissions)
	if raw["description"] == nil {
		raw["description"] = ""
	}
	for _, key := range []string{"k8sRole", "k8sClusterRole"} {
		if raw[key] == nil {
			raw[key] = ""
		}
	}
	return raw, nil
}

func (c *client) validatePermissions(ctx context.Context, desired []string) error {
	var catalog []struct {
		Key              string
		ChildPermissions []string
	}
	if err := c.request(ctx, http.MethodGet, permissionPath, nil, &catalog); err != nil {
		return err
	}
	children := make(map[string][]string, len(catalog))
	for _, item := range catalog {
		children[item.Key] = item.ChildPermissions
	}
	for _, permission := range desired {
		required, ok := children[permission]
		if !ok {
			return errors.New("a requested permission is absent from the permission catalog")
		}
		for _, child := range required {
			if !slices.Contains(desired, child) {
				return errors.New("requested permissions omit a required child permission")
			}
		}
	}
	return nil
}

func accessPermissionsChanged(prior, desired document) bool {
	before, after := stringSet(prior["permissions"]), stringSet(desired["permissions"])
	for _, permission := range []string{
		"USER_WRITE", "USER_DELETE", "USER_GROUP_WRITE", "USER_GROUP_DELETE",
		"CUSTOM_ROLE_WRITE", "CUSTOM_ROLE_DELETE", "CI_USER_TOKEN_MANAGE",
	} {
		if slices.Contains(before, permission) != slices.Contains(after, permission) {
			return true
		}
	}
	return false
}

func (c *client) createRole(ctx context.Context, desired document) (document, error) {
	if accessPermissionsChanged(nil, desired) {
		return nil, errors.New("roles with access-control permissions cannot be created")
	}
	id, _ := desired["roleName"].(string)
	if !validSegment(id) || id == "roles" {
		return nil, errors.New("invalid custom role name")
	}
	if err := c.protectObject(ctx, id, false); err != nil {
		return nil, err
	}
	if _, err := c.readRole(ctx, id); !missing(err) {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("role already exists; import it after confirming ownership")
	}
	if err := c.validatePermissions(ctx, stringSet(desired["permissions"])); err != nil {
		return nil, err
	}
	payload := clone(desired)
	payload["raptorMode"] = "INHERIT"
	if err := c.request(ctx, http.MethodPost, rolePath, payload, nil); err != nil {
		if transient(err) {
			if _, readErr := c.readRole(ctx, id); !missing(readErr) {
				return nil, fmt.Errorf("%w; verify role ownership before importing or retrying", err)
			}
		}
		return nil, err
	}
	current, err := c.readRole(ctx, id)
	if err != nil {
		return nil, errors.New("could not confirm the role create; verify ownership before importing or retrying")
	}
	return current, nil
}

func (c *client) updateRole(ctx context.Context, id string, prior, desired document, reviewed string) (document, error) {
	if desired["roleName"] != id {
		return nil, errors.New("a role name change requires replacement")
	}
	current, err := c.readRole(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := c.protectObject(ctx, id, false); err != nil {
		return nil, err
	}
	if reviewed != reviewDigest(current, false) {
		return nil, errors.New("the remote object changed since review; refresh and review a new plan")
	}
	if sameFields(current, desired, roleFields) {
		return current, nil
	}
	if !sameFields(current, prior, roleFields) {
		return nil, errors.New("role changed since the plan; refresh and review a new plan")
	}
	if accessPermissionsChanged(current, desired) {
		return nil, errors.New("role updates cannot add or remove access-control permissions")
	}
	if current["raptorMode"] != "INHERIT" {
		return nil, errors.New("role updates require inherited Raptor permissions")
	}
	for _, grant := range []string{"K8S_CUSTOM", "K8S_READER", "K8S_DEBUGGER", "K8S_ADMIN", "K8S_CREDENTIALS", "K8S_PERMISSION"} {
		if slices.Contains(stringSet(current["permissions"]), grant) != slices.Contains(stringSet(desired["permissions"]), grant) {
			return nil, errors.New("update would change effective Kubernetes permissions")
		}
	}
	if err := c.validatePermissions(ctx, stringSet(desired["permissions"])); err != nil {
		return nil, err
	}
	payload := clone(desired)
	route, _ := objectRoute(rolePath+"/", id)
	if err := c.request(ctx, http.MethodPut, route, payload, nil); err != nil {
		return nil, fmt.Errorf("%w; verify stored values and session invalidation before retrying", err)
	}
	return c.readRole(ctx, id)
}

func (c *client) deleteRole(ctx context.Context, id string, prior document, reviewed string) error {
	current, err := c.readRole(ctx, id)
	if err != nil {
		if missing(err) {
			return nil
		}
		return err
	}
	if err := c.protectObject(ctx, id, false); err != nil {
		return err
	}
	if reviewed != reviewDigest(current, false) || !sameFields(current, prior, roleFields) {
		return errors.New("the remote object changed since review; refresh and review a new plan")
	}
	if accessPermissionsChanged(current, nil) {
		return errors.New("roles with access-control permissions cannot be deleted")
	}
	var groups []document
	if err := c.request(ctx, http.MethodGet, groupPath, nil, &groups); err != nil {
		return err
	}
	if groups == nil {
		return errors.New("invalid group inventory in API response")
	}
	for _, group := range groups {
		base, ok := group["baseRole"].(string)
		if !ok {
			return errors.New("invalid group role in API response")
		}
		if strings.EqualFold(base, id) {
			return errors.New("role is referenced by a group")
		}
		for _, role := range stringSet(group["additionalRoles"]) {
			if strings.EqualFold(role, id) {
				return errors.New("role is referenced by a legacy group binding")
			}
		}
		if bindings, ok := group["clusterRoleBindings"].(map[string]any); ok {
			for _, value := range bindings {
				if role, ok := value.(string); ok && strings.EqualFold(role, id) {
					return errors.New("role is referenced by an environment binding")
				}
			}
		}
	}
	route, _ := objectRoute(rolePath+"/", id)
	return c.request(ctx, http.MethodDelete, route, nil, nil)
}
