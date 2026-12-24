package access

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const pendingPersonID = "pending/"

type personResource struct{ api *client }

type personModel struct {
	ID          types.String `tfsdk:"id"`
	Email       types.String `tfsdk:"email"`
	Groups      types.List   `tfsdk:"groups"`
	DirectRoles types.Set    `tfsdk:"direct_roles"`
}

func NewPerson() resource.Resource { return &personResource{} }

func (r *personResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_access_person"
}

func (r *personResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{Attributes: map[string]schema.Attribute{
		"id":           schema.StringAttribute{Computed: true},
		"email":        schema.StringAttribute{Required: true},
		"groups":       schema.ListAttribute{Required: true, ElementType: types.StringType},
		"direct_roles": schema.SetAttribute{Optional: true, Computed: true, ElementType: types.StringType, Validators: []validator.Set{setvalidator.SizeAtLeast(1)}},
	}}
}

func (r *personResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.api = configure(req.ProviderData)
	if req.ProviderData != nil && r.api == nil {
		missingConfiguration(&resp.Diagnostics)
	}
}

func (r *personResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var config, plan personModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.Groups.IsUnknown() {
		if len(plan.Groups.Elements()) == 0 && config.DirectRoles.IsNull() {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("direct_roles"), guestRoles())...)
		} else if len(plan.Groups.Elements()) != 0 && !config.DirectRoles.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("direct_roles"), "Direct roles require no groups", "Remove direct_roles or set groups to an empty list.")
		}
	}
	for _, role := range config.DirectRoles.Elements() {
		if value := role.(types.String); !value.IsUnknown() && strings.EqualFold(value.ValueString(), "CC-ADMIN") {
			resp.Diagnostics.AddAttributeError(path.Root("direct_roles"), "Admin access is protected", "Choose a role other than CC-ADMIN.")
		}
	}
	if !req.State.Raw.IsNull() {
		var prior personModel
		resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
		if !plan.Email.IsUnknown() && !strings.EqualFold(plan.Email.ValueString(), prior.Email.ValueString()) {
			resp.Diagnostics.AddAttributeError(path.Root("email"), "Person identity changed", "Remove the previous binding safely and import or manage the new person at a separate address.")
		}
	}
}

func guestRoles() types.Set {
	return types.SetValueMust(types.StringType, []attr.Value{types.StringValue(guestRole)})
}

func (c *client) userByID(ctx context.Context, id string) (document, error) {
	if !validSegment(id) || strings.EqualFold(id, "current-user") {
		return nil, errors.New("invalid user ID")
	}
	user, err := c.get(ctx, userPath, id)
	if err != nil {
		return nil, err
	}
	if user["id"] != id {
		return nil, errors.New("user ID differs from the requested ID")
	}
	return user, validateUserIdentity(user)
}

func (c *client) findUser(ctx context.Context, email string) (document, error) {
	c.usersOnce.Do(func() {
		c.usersErr = c.request(ctx, http.MethodGet, userPath, nil, &c.users)
		if c.usersErr == nil && c.users == nil {
			c.usersErr = errors.New("invalid user inventory in Facets response")
		}
	})
	if c.usersErr != nil {
		return nil, c.usersErr
	}
	var id string
	for _, user := range c.users {
		if err := validateUserIdentity(user); err != nil {
			return nil, err
		}
		if strings.EqualFold(user["userName"].(string), email) {
			if id != "" {
				return nil, errors.New("user email is ambiguous")
			}
			id = user["id"].(string)
		}
	}
	if id == "" {
		return nil, nil
	}
	user, err := c.userByID(ctx, id)
	if missing(err) {
		return nil, nil
	}
	if err == nil && !strings.EqualFold(user["userName"].(string), email) {
		return nil, errors.New("user identity changed during discovery")
	}
	return user, err
}

func includesAdmin(roles []string) bool {
	return slices.ContainsFunc(roles, func(role string) bool { return strings.EqualFold(role, "CC-ADMIN") })
}

func protectAdminGroup(group document) error {
	base, ok := group["baseRole"].(string)
	if !ok {
		return errors.New("could not verify the group's base role")
	}
	roles, err := orderedStrings(group["additionalRoles"])
	if err != nil {
		return err
	}
	if group["clusterRoleBindings"] != nil {
		bindings, ok := group["clusterRoleBindings"].(map[string]any)
		if !ok {
			return errors.New("could not verify the group's environment roles")
		}
		for _, role := range bindings {
			name, ok := role.(string)
			if !ok {
				return errors.New("could not verify the group's environment role")
			}
			roles = append(roles, name)
		}
	}
	if strings.EqualFold(group["groupName"].(string), "admins") || includesAdmin(append(roles, base)) {
		return errors.New("cannot manage a person with an admin group")
	}
	return nil
}

func (c *client) personAccess(ctx context.Context, user document) ([]string, []string, error) {
	current, err := c.currentUser(ctx)
	if err != nil {
		return nil, nil, err
	}
	if user["id"] == current["id"] || strings.EqualFold(user["userName"].(string), current["userName"].(string)) {
		return nil, nil, errors.New("cannot manage the signed-in identity")
	}
	if user["serviceAccount"] == true {
		return nil, nil, errors.New("cannot manage a built-in service account")
	}
	ids, legacy, err := groupIDs(user)
	if err != nil {
		return nil, nil, err
	}
	roles, err := orderedStrings(user["roles"])
	if err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 && legacy == "" && includesAdmin(roles) {
		return nil, nil, errors.New("cannot manage a groupless person with direct admin access")
	}
	if len(ids) == 0 && legacy != "" {
		ids = []string{legacy}
	} else if legacy != "" && !slices.Contains(ids, legacy) {
		group, err := c.groupByID(ctx, legacy)
		if err != nil {
			return nil, nil, err
		}
		if err := protectAdminGroup(group); err != nil {
			return nil, nil, err
		}
	}
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		group, err := c.groupByID(ctx, id)
		if err != nil {
			return nil, nil, errors.New("could not resolve a stored person group")
		}
		if err := protectAdminGroup(group); err != nil {
			return nil, nil, err
		}
		names = append(names, group["groupName"].(string))
	}
	return names, roles, nil
}

func (c *client) desiredGroupIDs(ctx context.Context, names []string) ([]string, error) {
	ids := make([]string, 0, len(names))
	for _, name := range names {
		if strings.EqualFold(name, "admins") {
			return nil, errors.New("cannot assign a person to the admins group")
		}
		group, err := c.findGroup(ctx, name)
		if missing(err) || err == nil && group["groupName"] != name {
			return nil, errors.New("group name was not found with that spelling; release the group first")
		}
		if err != nil {
			return nil, err
		}
		if err := protectAdminGroup(group); err != nil {
			return nil, err
		}
		ids = append(ids, group["id"].(string))
	}
	return ids, nil
}

func (c *client) bindPerson(ctx context.Context, user document, ids, desiredRoles []string, newBinding bool) (document, error) {
	currentNames, roles, err := c.personAccess(ctx, user)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		if len(desiredRoles) == 0 || slicesContainBlank(desiredRoles) || includesAdmin(desiredRoles) {
			return nil, errors.New("provide a nonempty direct role set without CC-ADMIN")
		}
	}
	currentIDs, legacy, err := groupIDs(user)
	if err != nil {
		return nil, err
	}
	rolesMatch := len(ids) != 0 || slices.Equal(sortedSet(roles), sortedSet(desiredRoles))
	if newBinding {
		effectiveIDs := currentIDs
		if len(effectiveIDs) == 0 && legacy != "" {
			effectiveIDs = []string{legacy}
		}
		if slices.Equal(effectiveIDs, ids) && rolesMatch {
			return user, nil
		}
		firstSignInGroups := len(effectiveIDs) == 0 ||
			(len(effectiveIDs) == 1 && strings.EqualFold(currentNames[0], "DEFAULT_GROUP") &&
				(legacy == "" || legacy == effectiveIDs[0]))
		hasOtherRole := slices.ContainsFunc(roles, func(role string) bool {
			return !strings.EqualFold(role, guestRole)
		})
		if !firstSignInGroups || hasOtherRole {
			return nil, errors.New("live access differs from the plan; import the person by user ID to review access changes")
		}
		if len(ids) != 0 && len(roles) == 0 {
			// The user update API requires a role even when groups supply the effective grants.
			roles = []string{guestRole}
		}
	} else if slices.Equal(currentIDs, ids) && legacy == "" && rolesMatch {
		return user, nil
	}
	if len(ids) != 0 && len(roles) == 0 {
		return nil, errors.New("the API requires an existing nonempty roles set for a group binding update")
	}
	for key := range user {
		switch key {
		case "id", "userName", "description", "picture", "roles", "groupId", "groupIds", "clusterIds", "teams", "serviceAccount":
		default:
			return nil, errors.New("user response contains an unsupported field; replacement would be unsafe")
		}
	}
	payload := clone(user)
	payload["groupIds"] = ids
	payload["groupId"] = nil
	if len(ids) == 0 {
		payload["roles"] = desiredRoles
	} else {
		payload["roles"] = roles
	}
	id := user["id"].(string)
	route, err := objectRoute("/api/users/", id)
	if err != nil {
		return nil, err
	}
	if err := c.request(ctx, http.MethodPut, route, payload, nil); err != nil {
		return nil, err
	}
	stored, err := c.userByID(ctx, id)
	if err != nil {
		return nil, err
	}
	actualIDs, actualLegacy, err := groupIDs(stored)
	if err != nil {
		return nil, err
	}
	actualRoles, err := orderedStrings(stored["roles"])
	if err != nil {
		return nil, err
	}
	if len(ids) != 0 {
		desiredRoles = roles
	}
	if !slices.Equal(actualIDs, ids) || actualLegacy != "" ||
		!slices.Equal(sortedSet(actualRoles), sortedSet(desiredRoles)) || stored["userName"] != user["userName"] {
		return nil, errors.New("person readback differs from the approved plan")
	}
	return stored, nil
}

func (r *personResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.api.checkEndpoint(ctx, resp.Private, &resp.Diagnostics)
	var plan personModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.write(ctx, &plan, "", &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
		r.api.bindCreate(ctx, resp.Private, &resp.Diagnostics)
	}
}

func (r *personResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.api.checkEndpoint(ctx, req.Private, &resp.Diagnostics)
	var plan, prior personModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.write(ctx, &plan, prior.ID.ValueString(), &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
		r.api.bindCreate(ctx, resp.Private, &resp.Diagnostics)
	}
}

func (r *personResource) write(ctx context.Context, plan *personModel, id string, diagnostics *diag.Diagnostics) {
	var names, roles []string
	diagnostics.Append(plan.Groups.ElementsAs(ctx, &names, false)...)
	if len(names) == 0 {
		diagnostics.Append(plan.DirectRoles.ElementsAs(ctx, &roles, false)...)
	}
	email := plan.Email.ValueString()
	if strings.TrimSpace(email) == "" || strings.TrimSpace(email) != email || slicesContainBlank(names) {
		diagnostics.AddError("Invalid person binding", "Provide an email and use nonempty group names.")
	}
	if diagnostics.HasError() {
		return
	}
	var user document
	var err error
	newBinding := id == "" || id == pendingPersonID
	if newBinding {
		// Check the signed-in name before the discovery endpoint, which can repair Guest roles.
		var current document
		current, err = r.api.currentUser(ctx)
		if err == nil && strings.EqualFold(email, current["userName"].(string)) {
			err = errors.New("cannot manage the signed-in identity")
		}
		if err == nil {
			user, err = r.api.findUser(ctx, email)
		}
	} else {
		user, err = r.api.userByID(ctx, id)
		if err == nil && !strings.EqualFold(user["userName"].(string), email) {
			err = errors.New("person email changed; refresh and review a new plan")
		}
	}
	if err != nil {
		diagnostics.AddError("Facets person lookup failed", err.Error())
		return
	}
	ids, err := r.api.desiredGroupIDs(ctx, names)
	if err != nil {
		diagnostics.AddError("Facets person binding failed", err.Error())
		return
	}
	if user == nil {
		plan.ID = types.StringValue(pendingPersonID)
		if len(names) != 0 {
			plan.DirectRoles = types.SetValueMust(types.StringType, nil)
		}
		diagnostics.AddWarning("Facets person is pending", "The person has not signed in to this control plane. A later run will apply the binding after their account exists.")
		return
	}
	user, err = r.api.bindPerson(ctx, user, ids, roles, newBinding)
	if err != nil {
		diagnostics.AddError("Facets person binding failed", err.Error())
		return
	}
	actual, err := orderedStrings(user["roles"])
	if err != nil {
		diagnostics.AddError("Facets person readback failed", err.Error())
		return
	}
	r.setIdentityAndRoles(ctx, plan, user, actual, diagnostics)
}

func (r *personResource) setIdentityAndRoles(ctx context.Context, model *personModel, user document, roles []string, diagnostics *diag.Diagnostics) {
	id := user["id"].(string)
	email := user["userName"].(string)
	if r.api.containsToken(id) || r.api.containsToken(email) || slices.ContainsFunc(roles, r.api.containsToken) {
		diagnostics.AddError("Invalid Facets response", "A managed person field contained a credential.")
		return
	}
	model.ID = types.StringValue(id)
	value, diags := types.SetValueFrom(ctx, types.StringType, sortedSet(roles))
	diagnostics.Append(diags...)
	model.DirectRoles = value
}

func (r *personResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	r.api.checkEndpoint(ctx, req.Private, &resp.Diagnostics)
	var model personModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var user document
	var err error
	if model.ID.ValueString() == pendingPersonID {
		user, err = r.api.findUser(ctx, model.Email.ValueString())
		if err == nil && user == nil {
			resp.Diagnostics.AddWarning("Facets person is pending", "The person has not signed in to this control plane.")
			return
		}
	} else {
		user, err = r.api.userByID(ctx, model.ID.ValueString())
	}
	if missing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Facets person read failed", err.Error())
		return
	}
	names, roles, err := r.api.personAccess(ctx, user)
	if err != nil {
		resp.Diagnostics.AddError("Facets person read failed", err.Error())
		return
	}
	if slices.ContainsFunc(names, r.api.containsToken) {
		resp.Diagnostics.AddError("Invalid Facets response", "A group name contained a credential.")
		return
	}
	r.setIdentityAndRoles(ctx, &model, user, roles, &resp.Diagnostics)
	// Keep matching config spelling stable while importing the API spelling.
	if !strings.EqualFold(model.Email.ValueString(), user["userName"].(string)) {
		model.Email = types.StringValue(user["userName"].(string))
	}
	groups, diags := types.ListValueFrom(ctx, types.StringType, names)
	model.Groups = groups
	resp.Diagnostics.Append(diags...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
		r.api.bindCreate(ctx, resp.Private, &resp.Diagnostics)
	}
}

func (r *personResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.api.checkEndpoint(ctx, req.Private, &resp.Diagnostics)
	var model personModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() || model.ID.ValueString() == pendingPersonID {
		return
	}
	user, err := r.api.userByID(ctx, model.ID.ValueString())
	if missing(err) {
		return
	}
	if err == nil {
		var groups, roles []string
		groups, roles, err = r.api.personAccess(ctx, user)
		if err == nil && (len(groups) != 0 || !slices.Equal(sortedSet(roles), []string{guestRole})) {
			err = errors.New("set groups to [] and remove direct_roles, then apply before deleting the binding")
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("Cannot remove Facets person binding", err.Error())
	}
}

func (r *personResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validSegment(req.ID) {
		resp.Diagnostics.AddError("Invalid person import ID", "Supply the existing Facets user ID.")
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
