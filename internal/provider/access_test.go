package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func TestAccessRegistration(t *testing.T) {
	ctx := context.Background()
	p := New("test")()
	var config provider.SchemaResponse
	p.Schema(ctx, provider.SchemaRequest{}, &config)
	for _, name := range []string{"control_plane_url", "control_plane_username", "control_plane_token"} {
		if attr := config.Schema.Attributes[name]; attr == nil || !attr.IsOptional() {
			t.Errorf("missing optional provider attribute %s", name)
		}
	}
	names := make(map[string]bool)
	for _, factory := range p.Resources(ctx) {
		var response resource.MetadataResponse
		factory().Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "facets"}, &response)
		names[response.TypeName] = true
	}
	for _, name := range []string{"facets_access_role", "facets_access_group", "facets_access_person"} {
		if !names[name] {
			t.Errorf("missing resource %s", name)
		}
	}
}
