package access

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const endpointKey = "endpoint"
const createContext = "create_context"

func NewRole() resource.Resource  { return &accessResource{} }
func NewGroup() resource.Resource { return &accessResource{group: true} }

type accessResource struct {
	group bool
	api   *client
}

func (r *accessResource) fields() []field {
	if r.group {
		return groupFields
	}
	return roleFields
}

func (r *accessResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_access_role"
	if r.group {
		resp.TypeName = req.ProviderTypeName + "_access_group"
	}
}

func (r *accessResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attributes := map[string]schema.Attribute{
		"id":          schema.StringAttribute{Computed: true},
		createContext: schema.StringAttribute{Computed: true, Description: "Fingerprint of the control plane reviewed for creation."},
		"description": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("")},
	}
	for _, field := range r.fields() {
		switch {
		case field.name == "additional_roles":
			attributes[field.name] = schema.SetAttribute{Optional: true, Computed: true, ElementType: types.StringType, Default: setdefault.StaticValue(types.SetValueMust(types.StringType, nil))}
		case field.name == "environment_roles":
			attributes[field.name] = schema.MapAttribute{Optional: true, Computed: true, ElementType: types.StringType, Default: mapdefault.StaticValue(types.MapValueMust(types.StringType, nil))}
		case field.name == "k8s_role" || field.name == "k8s_cluster_role":
			attributes[field.name] = schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("")}
		case field.set:
			attributes[field.name] = schema.SetAttribute{Required: true, ElementType: types.StringType}
		case field.name != "description":
			attributes[field.name] = schema.StringAttribute{Required: true}
		}
	}
	if r.group {
		attributes["id"] = schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}}
		attributes["allow_unrestricted_scope"] = schema.BoolAttribute{
			Optional: true, Computed: true, Default: booldefault.StaticBool(false),
			Description: "Explicitly acknowledge that at least one scope list is unrestricted.",
		}
	} else {
		attributes["name"] = schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}}
	}
	resp.Schema = schema.Schema{Attributes: attributes}
}

func (r *accessResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.api = configure(req.ProviderData)
	if req.ProviderData != nil && r.api == nil {
		missingConfiguration(&resp.Diagnostics)
	}
}

func missingConfiguration(diagnostics *diag.Diagnostics) {
	diagnostics.AddError("Access provider configuration required", "Set control_plane_url to an HTTPS origin and supply a known control_plane_username and control_plane_token.")
}

func (r *accessResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		r.checkPlannedAccess(ctx, req, resp, false)
		return
	}
	var newName types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("name"), &newName)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !newName.IsUnknown() {
		if r.group && (protectedGroup(newName.ValueString()) || strings.TrimSpace(newName.ValueString()) == "") {
			resp.Diagnostics.AddAttributeError(path.Root("name"), "Invalid group name", "Choose a nonempty name outside the bootstrap groups.")
		}
		if !r.group && (!validSegment(newName.ValueString()) || newName.ValueString() == "roles") {
			resp.Diagnostics.AddAttributeError(path.Root("name"), "Invalid role name", "Choose a nonempty role name usable as an API identifier.")
		}
	}
	if r.group {
		var allow types.Bool
		resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("allow_unrestricted_scope"), &allow)...)
		for _, field := range groupFields {
			if !slices.Contains(scopeFields, field.key) {
				continue
			}
			var scope types.Set
			resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(field.name), &scope)...)
			if !scope.IsUnknown() && len(scope.Elements()) == 0 && !allow.IsUnknown() && !allow.ValueBool() {
				resp.Diagnostics.AddAttributeError(path.Root(field.name), "Unrestricted scope requires approval", "Set allow_unrestricted_scope = true to acknowledge an empty scope.")
			}
		}
	}
	replacingRole := false
	if !r.group && !newName.IsUnknown() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), newName)...)
		if !req.State.Raw.IsNull() {
			var oldName types.String
			resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("name"), &oldName)...)
			replacingRole = newName != oldName
			if replacingRole && strings.EqualFold(newName.ValueString(), oldName.ValueString()) {
				resp.Diagnostics.AddAttributeError(path.Root("name"), "Unsupported role rename", "The API treats case-only role names as the same identity.")
			}
		}
	}
	r.checkPlannedAccess(ctx, req, resp, replacingRole)
	if resp.Diagnostics.HasError() || r.api == nil {
		return
	}
	var binding types.String
	if req.State.Raw.IsNull() || replacingRole {
		binding = types.StringValue(digest(r.api.base))
	} else {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(createContext), &binding)...)
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(createContext), binding)...)
}

type attributesReader interface {
	GetAttribute(context.Context, path.Path, any) diag.Diagnostics
}

func (r *accessResource) readAttributes(ctx context.Context, reader attributesReader, diagnostics *diag.Diagnostics) (document, bool) {
	values := document{}
	for _, field := range r.fields() {
		if field.name == "environment_roles" {
			var value types.Map
			var roles map[string]string
			diagnostics.Append(reader.GetAttribute(ctx, path.Root(field.name), &value)...)
			diagnostics.Append(value.ElementsAs(ctx, &roles, false)...)
			for id, role := range roles {
				if strings.TrimSpace(id) == "" || strings.TrimSpace(role) == "" {
					diagnostics.AddAttributeError(path.Root(field.name), "Invalid binding", "Use nonempty environment IDs and role names.")
					break
				}
			}
			values[field.key] = roles
		} else if field.set {
			var set types.Set
			diagnostics.Append(reader.GetAttribute(ctx, path.Root(field.name), &set)...)
			var list []string
			diagnostics.Append(set.ElementsAs(ctx, &list, false)...)
			if set.IsNull() || set.IsUnknown() || slicesContainBlank(list) {
				diagnostics.AddAttributeError(path.Root(field.name), "Invalid set", "Provide a known set of nonempty strings.")
			}
			values[field.key] = sortedSet(list)
		} else {
			var value types.String
			diagnostics.Append(reader.GetAttribute(ctx, path.Root(field.name), &value)...)
			if value.IsUnknown() {
				diagnostics.AddAttributeError(path.Root(field.name), "Unknown value", "Provide a known value before applying.")
			}
			values[field.key] = value.ValueString()
		}
	}
	allow := false
	if r.group {
		var value types.Bool
		diagnostics.Append(reader.GetAttribute(ctx, path.Root("allow_unrestricted_scope"), &value)...)
		allow = value.ValueBool()
	}
	return values, allow
}

func slicesContainBlank(values []string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return true
		}
	}
	return false
}

func (r *accessResource) setState(ctx context.Context, state *tfsdk.State, diagnostics *diag.Diagnostics, raw document, id string, allow bool, binding types.String) {
	values := map[string]attr.Value{"id": types.StringValue(id), createContext: binding}
	if r.api.containsToken(id) {
		diagnostics.AddError("Invalid Facets response", "The API returned a credential in the object identity.")
		return
	}
	for _, field := range r.fields() {
		if field.name == "environment_roles" {
			roles := roleBindings(raw[field.key])
			for id, role := range roles {
				if r.api.containsToken(id) || r.api.containsToken(role) {
					diagnostics.AddError("Invalid Facets response", "A managed binding contained a credential.")
					return
				}
			}
			value, diags := types.MapValueFrom(ctx, types.StringType, roles)
			diagnostics.Append(diags...)
			values[field.name] = value
			continue
		}
		if field.set {
			list := stringSet(raw[field.key])
			for _, value := range list {
				if r.api.containsToken(value) {
					diagnostics.AddError("Invalid Facets response", "The API returned a credential in a managed collection.")
					return
				}
			}
			set, diags := types.SetValueFrom(ctx, types.StringType, list)
			diagnostics.Append(diags...)
			values[field.name] = set
			continue
		}
		value, ok := raw[field.key].(string)
		if !ok || r.api.containsToken(value) {
			diagnostics.AddError("Invalid Facets response", "A managed field was invalid or contained a credential.")
			return
		}
		values[field.name] = types.StringValue(value)
	}
	if r.group {
		values["allow_unrestricted_scope"] = types.BoolValue(allow)
	}
	attrTypes := make(map[string]attr.Type, len(values))
	for name, value := range values {
		attrTypes[name] = value.Type(ctx)
	}
	object, diags := types.ObjectValue(attrTypes, values)
	diagnostics.Append(diags...)
	if !diagnostics.HasError() {
		diagnostics.Append(state.Set(ctx, object)...)
	}
}

func (c *client) containsToken(value string) bool {
	return c.token != "" && strings.Contains(value, c.token)
}

type privateState interface {
	GetKey(context.Context, string) ([]byte, diag.Diagnostics)
	SetKey(context.Context, string, []byte) diag.Diagnostics
}

func (c *client) checkEndpoint(ctx context.Context, state privateState, diagnostics *diag.Diagnostics) {
	if c == nil {
		missingConfiguration(diagnostics)
		return
	}
	saved, diags := state.GetKey(ctx, endpointKey)
	diagnostics.Append(diags...)
	if len(saved) != 0 && string(saved) != digest(c.base) {
		diagnostics.AddError("Facets endpoint changed", "Use the original control_plane_url for this Terraform state.")
	}
}

func (c *client) bindCreate(ctx context.Context, state privateState, diagnostics *diag.Diagnostics) {
	c.checkEndpoint(ctx, state, diagnostics)
	if !diagnostics.HasError() {
		diagnostics.Append(state.SetKey(ctx, endpointKey, []byte(digest(c.base)))...)
	}
}

func (r *accessResource) saveReview(ctx context.Context, state privateState, diagnostics *diag.Diagnostics, raw document) {
	if diagnostics.HasError() {
		return
	}
	r.api.bindCreate(ctx, state, diagnostics)
	diagnostics.Append(state.SetKey(ctx, "review", []byte(reviewDigest(raw, r.group)))...)
}

func (r *accessResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	desired, allow := r.readAttributes(ctx, req.Plan, &resp.Diagnostics)
	r.api.checkEndpoint(ctx, resp.Private, &resp.Diagnostics)
	var binding types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(createContext), &binding)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if binding.ValueString() != digest(r.api.base) {
		resp.Diagnostics.AddError("Facets create context changed", "Use the reviewed control plane or review a new plan.")
		return
	}
	var raw document
	var err error
	id := ""
	if r.group {
		raw, err = r.api.createGroup(ctx, desired, allow)
		id, _ = raw["id"].(string)
	} else {
		raw, err = r.api.createRole(ctx, desired)
		id, _ = raw["roleName"].(string)
	}
	r.finishWrite(ctx, &resp.State, &resp.Diagnostics, desired, raw, id, allow, binding, err)
	r.saveReview(ctx, resp.Private, &resp.Diagnostics, raw)
}

func (r *accessResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.api.checkEndpoint(ctx, req.Private, &resp.Diagnostics)
	reviewed, diags := req.Private.GetKey(ctx, "review")
	resp.Diagnostics.Append(diags...)
	prior, _ := r.readAttributes(ctx, req.State, &resp.Diagnostics)
	desired, allow := r.readAttributes(ctx, req.Plan, &resp.Diagnostics)
	var id, binding types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(createContext), &binding)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("id"), &id)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var raw document
	var err error
	if r.group {
		raw, err = r.api.updateGroup(ctx, id.ValueString(), prior, desired, string(reviewed), allow)
	} else {
		raw, err = r.api.updateRole(ctx, id.ValueString(), prior, desired, string(reviewed))
	}
	r.finishWrite(ctx, &resp.State, &resp.Diagnostics, desired, raw, id.ValueString(), allow, binding, err)
	r.saveReview(ctx, resp.Private, &resp.Diagnostics, raw)
}

func (r *accessResource) finishWrite(ctx context.Context, state *tfsdk.State, diagnostics *diag.Diagnostics, desired, raw document, id string, allow bool, binding types.String, err error) {
	if err == nil && !sameFields(raw, desired, r.fields()) {
		err = errors.New("readback differs from the approved plan; reconcile the object before applying again")
	}
	if err != nil {
		diagnostics.AddError("Facets write failed", err.Error())
		return
	}
	r.setState(ctx, state, diagnostics, raw, id, allow, binding)
}

func (r *accessResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	r.api.checkEndpoint(ctx, req.Private, &resp.Diagnostics)
	var id types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("id"), &id)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var raw document
	var err error
	if r.group {
		raw, err = r.api.readGroup(ctx, id.ValueString())
	} else {
		raw, err = r.api.readRole(ctx, id.ValueString())
	}
	if missing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Facets read failed", err.Error())
		return
	}
	if err = r.api.protectObject(ctx, id.ValueString(), r.group); err != nil {
		resp.Diagnostics.AddError("Protected access", err.Error())
		return
	}
	var binding types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(createContext), &binding)...)
	var allow types.Bool
	if r.group {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("allow_unrestricted_scope"), &allow)...)
		if err := r.checkGroupRestrictions(ctx, req.State, raw, &resp.Diagnostics); err != nil {
			resp.Diagnostics.AddError("Resource group restriction is invalid", err.Error())
			return
		}
		// An import records the API scope so an explicit matching configuration can plan cleanly.
		if allow.IsNull() {
			allow = types.BoolValue(checkScope(raw, false) != nil)
		}
	}
	r.setState(ctx, &resp.State, &resp.Diagnostics, raw, id.ValueString(), allow.ValueBool(), binding)
	r.saveReview(ctx, resp.Private, &resp.Diagnostics, raw)
}

func (r *accessResource) checkGroupRestrictions(ctx context.Context, prior tfsdk.State, raw document, diagnostics *diag.Diagnostics) error {
	projects := stringSet(raw["stackNames"])
	ids := stringSet(raw["associatedResourceGroups"])
	if err := r.api.validateResourceGroups(ctx, projects, ids); err != nil {
		return err
	}
	var priorProjects, priorIDs types.Set
	diagnostics.Append(prior.GetAttribute(ctx, path.Root("projects"), &priorProjects)...)
	diagnostics.Append(prior.GetAttribute(ctx, path.Root("resource_group_ids"), &priorIDs)...)
	if priorIDs.IsNull() || diagnostics.HasError() {
		return nil
	}
	var storedProjects, storedIDs []string
	diagnostics.Append(priorProjects.ElementsAs(ctx, &storedProjects, false)...)
	diagnostics.Append(priorIDs.ElementsAs(ctx, &storedIDs, false)...)
	if diagnostics.HasError() || slices.Equal(ids, sortedSet(storedIDs)) && slices.Equal(projects, sortedSet(storedProjects)) {
		return nil
	}
	return r.api.validateResourceGroups(ctx, storedProjects, storedIDs)
}

func (r *accessResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.api.checkEndpoint(ctx, req.Private, &resp.Diagnostics)
	reviewed, diags := req.Private.GetKey(ctx, "review")
	resp.Diagnostics.Append(diags...)
	prior, _ := r.readAttributes(ctx, req.State, &resp.Diagnostics)
	var id types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("id"), &id)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var err error
	if r.group {
		err = r.api.deleteGroup(ctx, id.ValueString(), prior, string(reviewed))
	} else {
		err = r.api.deleteRole(ctx, id.ValueString(), prior, string(reviewed))
	}
	if err != nil {
		resp.Diagnostics.AddError("Facets delete failed", err.Error())
	}
}

func (r *accessResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// Read only the parts of the plan that are known. Apply checks the resolved values again.
func (r *accessResource) knownFields(ctx context.Context, reader attributesReader, diagnostics *diag.Diagnostics) (document, map[string]bool) {
	known := document{}
	partial := map[string]bool{}
	for _, field := range r.fields() {
		switch {
		case field.name == "environment_roles":
			var value types.Map
			diagnostics.Append(reader.GetAttribute(ctx, path.Root(field.name), &value)...)
			if !value.IsUnknown() && !value.IsNull() {
				roles := map[string]string{}
				for key, element := range value.Elements() {
					if element.IsUnknown() {
						partial[field.key] = true
					} else {
						roles[key] = element.(types.String).ValueString()
					}
				}
				known[field.key] = roles
			}
		case field.set:
			var value types.Set
			diagnostics.Append(reader.GetAttribute(ctx, path.Root(field.name), &value)...)
			if !value.IsUnknown() && !value.IsNull() {
				values := make([]string, 0, len(value.Elements()))
				for _, element := range value.Elements() {
					if element.IsUnknown() {
						partial[field.key] = true
					} else {
						values = append(values, element.(types.String).ValueString())
					}
				}
				known[field.key] = values
			}
		default:
			var value types.String
			diagnostics.Append(reader.GetAttribute(ctx, path.Root(field.name), &value)...)
			if !value.IsUnknown() && !value.IsNull() {
				known[field.key] = value.ValueString()
			}
		}
	}
	return known, partial
}

func (r *accessResource) checkPlannedAccess(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, replace bool) {
	if resp.Diagnostics.HasError() {
		return
	}
	create, destroy := req.State.Raw.IsNull(), req.Plan.Raw.IsNull()
	var before, after document
	var partial map[string]bool
	if !create {
		before, _ = r.knownFields(ctx, req.State, &resp.Diagnostics)
	}
	if !destroy {
		after, partial = r.knownFields(ctx, req.Plan, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if !r.group {
		comparedPrior := before
		if partial["permissions"] {
			// Known additions are reviewable before the remaining permissions resolve.
			knownPermissions := stringSet(after["permissions"])
			kept := slices.DeleteFunc(stringSet(before["permissions"]), func(permission string) bool {
				return !slices.Contains(knownPermissions, permission)
			})
			comparedPrior = document{"permissions": kept}
		}
		if ((create || replace) && accessPermissionsChanged(nil, after)) ||
			((destroy || replace) && accessPermissionsChanged(before, nil)) ||
			(!create && !destroy && !replace && after["permissions"] != nil && accessPermissionsChanged(comparedPrior, after)) {
			resp.Diagnostics.AddError("Access-control permissions are protected", "Role writes cannot add or remove access-control permissions.")
		}
		return
	}
	changed := create || destroy
	for _, f := range groupFields {
		if _, ok := after[f.key]; ok && !partial[f.key] && !sameFields(before, after, []field{f}) {
			changed = true
		}
	}
	if changed && (groupHasAdminRole(before) || groupHasAdminRole(after)) {
		resp.Diagnostics.AddError("Administrative groups are protected", "Groups with administrative roles cannot be written.")
	}
	oldName, _ := before["groupName"].(string)
	if newName, ok := after["groupName"].(string); ok && newName != oldName && protectedGroupName(oldName) {
		resp.Diagnostics.AddError("Bootstrap group is protected", "Bootstrap groups cannot be renamed.")
	}
}
