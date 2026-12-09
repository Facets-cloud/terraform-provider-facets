package provider

import (
	"context"
	"fmt"

	"github.com/facets-cloud/terraform-provider-facets/internal/provider/tekton"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// noReservedLabels rejects tekton.ReleaseTypeLabel in a `labels` map. The key
// is compared after sanitization, because that is the key that reaches the Task:
// "facets.cloud/release type" would otherwise slip through and be written as
// the reserved label.
type noReservedLabels struct{}

var _ validator.Map = noReservedLabels{}

func (v noReservedLabels) Description(ctx context.Context) string {
	return fmt.Sprintf("must not contain the reserved label %q", tekton.ReleaseTypeLabel)
}

func (v noReservedLabels) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v noReservedLabels) ValidateMap(ctx context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for key := range req.ConfigValue.Elements() {
		if tekton.SanitizeLabelKey(key) != tekton.ReleaseTypeLabel {
			continue
		}
		resp.Diagnostics.AddAttributeError(req.Path, "Reserved label",
			fmt.Sprintf("The label %q is reserved: the control plane runs every Task carrying it during "+
				"SCALE_DOWN and SCALE_UP releases. Use the facets_scale_actions resource, which sets it "+
				"and guarantees every scale-down ships with a matching scale-up.", key))
	}
}
