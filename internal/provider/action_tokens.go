package provider

import (
	"context"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type extraAudienceModel struct {
	Audience  types.String `tfsdk:"audience"`
	TokenPath types.String `tfsdk:"token_path"`
}

// extraAudiencesAttribute and tokenMountsAttribute are shared by facets_actions
// and facets_scale_actions.
func extraAudiencesAttribute() schema.ListNestedAttribute {
	return schema.ListNestedAttribute{
		Description: "Additional identity tokens for targets that do not accept the `" +
			tekton.ActionTokenAudience + "` audience, such as Azure. Each is mounted on every step " +
			"at its own path.",
		Optional:   true,
		Validators: []validator.List{mountableTokenPaths{}},
		NestedObject: schema.NestedAttributeObject{
			Attributes: map[string]schema.Attribute{
				"audience": schema.StringAttribute{
					Description: "The token's `aud`, exactly as the target expects it, e.g. " +
						"`api://AzureADTokenExchange`",
					Required:   true,
					Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
				},
				"token_path": schema.StringAttribute{
					Description: "Token file path, in a directory of its own under /var/run/secrets/, " +
						"e.g. `/var/run/secrets/facets/azure/token`",
					Required: true,
				},
			},
		},
	}
}

func tokenMountsAttribute() schema.MapAttribute {
	return schema.MapAttribute{
		Description: "Identity tokens mounted on every step, as token path => audience. Read back from " +
			"the cluster, so a Task written before these existed, or changed by hand, is updated by the " +
			"next apply. Holds no token.",
		Computed:    true,
		ElementType: types.StringType,
	}
}

// mountableTokenPaths rejects paths the provider or the cluster already uses,
// and paths that collide with each other, as soon as they are known.
type mountableTokenPaths struct{}

func (mountableTokenPaths) Description(context.Context) string {
	return "each token_path must be in a directory of its own under /var/run/secrets/"
}

func (v mountableTokenPaths) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (mountableTokenPaths) ValidateList(ctx context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	var known []tekton.TokenMount
	for _, e := range req.ConfigValue.Elements() {
		obj, ok := e.(types.Object)
		if !ok {
			continue
		}
		// Null and unknown both skip: null is reported as a missing required
		// attribute, and unknown is checked again once planned or applied.
		p, ok := obj.Attributes()["token_path"].(types.String)
		if !ok || p.IsNull() || p.IsUnknown() {
			continue
		}
		// The audience has its own validator; only the path is judged here.
		known = append(known, tekton.TokenMount{Audience: "any", Path: p.ValueString()})
	}
	if _, err := tekton.ActionTokens(known); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid extra audience", err.Error())
	}
}

// resolveTokens returns every token to mount and its token_mounts value.
func resolveTokens(ctx context.Context, extra types.List) ([]tekton.TokenMount, types.Map, diag.Diagnostics) {
	var models []extraAudienceModel
	diags := extra.ElementsAs(ctx, &models, false)
	if diags.HasError() {
		return nil, types.MapNull(types.StringType), diags
	}
	mounts := make([]tekton.TokenMount, 0, len(models))
	for _, m := range models {
		mounts = append(mounts, tekton.TokenMount{Audience: m.Audience.ValueString(), Path: m.TokenPath.ValueString()})
	}
	tokens, err := tekton.ActionTokens(mounts)
	if err != nil {
		diags.AddAttributeError(path.Root("extra_audiences"), "Invalid extra audience", err.Error())
		return nil, types.MapNull(types.StringType), diags
	}
	byPath := make(map[string]string, len(tokens))
	for _, t := range tokens {
		byPath[t.Path] = t.Audience
	}
	value, d := types.MapValueFrom(ctx, types.StringType, byPath)
	diags.Append(d...)
	return tokens, value, diags
}

// planTokenMounts plans token_mounts from the configuration. Read records what
// the live Task mounts, but Terraform does not treat a changed Computed value as
// a reason to update; planning the wanted value is what makes an old Task differ
// and converge.
func planTokenMounts(ctx context.Context, plan *tfsdk.Plan) diag.Diagnostics {
	var extra types.List
	diags := plan.GetAttribute(ctx, path.Root("extra_audiences"), &extra)
	if diags.HasError() {
		return diags
	}
	raw, err := extra.ToTerraformValue(ctx)
	if err != nil {
		diags.AddError("Reading extra_audiences", err.Error())
		return diags
	}
	want := types.MapUnknown(types.StringType)
	if raw.IsFullyKnown() {
		var d diag.Diagnostics
		_, want, d = resolveTokens(ctx, extra)
		diags.Append(d...)
		if diags.HasError() {
			return diags
		}
	}
	diags.Append(plan.SetAttribute(ctx, path.Root("token_mounts"), want)...)
	return diags
}
