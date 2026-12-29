package access

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
)

const (
	userPath  = "/cc-ui/v1/users/"
	guestRole = "CC-GUEST"
)

func orderedStrings(raw any) ([]string, error) {
	if raw == nil {
		return []string{}, nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, errors.New("invalid collection in Facets response")
	}
	result := make([]string, 0, len(values))
	for _, item := range values {
		value, ok := item.(string)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, errors.New("invalid collection entry in Facets response")
		}
		result = append(result, value)
	}
	return result, nil
}

func groupIDs(user document) ([]string, string, error) {
	ids, err := orderedStrings(user["groupIds"])
	if err != nil {
		return nil, "", err
	}
	legacy, ok := user["groupId"].(string)
	if user["groupId"] != nil && !ok {
		return nil, "", errors.New("invalid legacy group in Facets response")
	}
	return ids, legacy, nil
}

func allGroupIDs(user document) ([]string, error) {
	ids, legacy, err := groupIDs(user)
	if legacy != "" && !slices.Contains(ids, legacy) {
		ids = append(ids, legacy)
	}
	return ids, err
}

func (c *client) currentUser(ctx context.Context) (document, error) {
	user, err := c.get(ctx, userPath, "current-user")
	if err != nil {
		return nil, err
	}
	return user, validateUserIdentity(user)
}

func validateUserIdentity(user document) error {
	id, _ := user["id"].(string)
	name, _ := user["userName"].(string)
	if !validSegment(id) || strings.TrimSpace(name) == "" {
		return errors.New("invalid user identity in Facets response")
	}
	return nil
}

func (c *client) groupByID(ctx context.Context, id string) (document, error) {
	group, err := c.get(ctx, groupPath, id)
	if err != nil {
		return nil, err
	}
	name, _ := group["groupName"].(string)
	if group["id"] != id || strings.TrimSpace(name) == "" {
		return nil, errors.New("invalid group identity in Facets response")
	}
	return group, nil
}

func (c *client) findGroup(ctx context.Context, name string) (document, error) {
	var groups []document
	if err := c.request(ctx, http.MethodGet, groupPath, nil, &groups); err != nil {
		return nil, err
	}
	if groups == nil {
		return nil, errors.New("invalid group inventory in Facets response")
	}
	var match document
	for _, group := range groups {
		groupName, ok := group["groupName"].(string)
		id, _ := group["id"].(string)
		if !ok || !validSegment(id) {
			return nil, errors.New("invalid group identity in Facets response")
		}
		if strings.EqualFold(groupName, name) {
			if match != nil {
				return nil, errors.New("group name is ambiguous")
			}
			match = group
		}
	}
	if match == nil {
		return nil, &apiError{method: http.MethodGet, status: http.StatusNotFound}
	}
	return match, nil
}

func (c *client) protectObject(ctx context.Context, id string, group bool) error {
	user, err := c.currentUser(ctx)
	if err != nil {
		return err
	}
	ids, err := allGroupIDs(user)
	if err != nil {
		return err
	}
	if group {
		if slices.Contains(ids, id) {
			return errors.New("cannot manage a group of the signed-in identity")
		}
		return nil
	}
	roles, err := orderedStrings(user["roles"])
	if err != nil {
		return err
	}
	for _, groupID := range ids {
		group, err := c.groupByID(ctx, groupID)
		if err != nil {
			return err
		}
		base, ok := group["baseRole"].(string)
		if !ok {
			return errors.New("could not verify the signed-in identity's group role")
		}
		roles = append(roles, base)
		additional, err := orderedStrings(group["additionalRoles"])
		if err != nil {
			return err
		}
		roles = append(roles, additional...)
		if group["clusterRoleBindings"] != nil {
			bindings, ok := group["clusterRoleBindings"].(map[string]any)
			if !ok {
				return errors.New("could not verify the signed-in identity's environment roles")
			}
			for _, value := range bindings {
				role, ok := value.(string)
				if !ok {
					return errors.New("could not verify the signed-in identity's environment role")
				}
				roles = append(roles, role)
			}
		}
	}
	for _, role := range roles {
		if strings.EqualFold(role, id) {
			return errors.New("cannot manage a role of the signed-in identity")
		}
	}
	return nil
}
