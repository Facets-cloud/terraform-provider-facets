package provider

import (
	"context"
	"fmt"
	"reflect"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

// setImportedState writes the non-null attributes of a partially populated
// resource model into an import's state, leaving every other attribute null.
//
// ImportState cannot hand such a model to State.Set: a zero-valued types.Map,
// types.List or types.Object -- labels, steps, params, ... which import cannot
// reconstruct -- has no element or attribute type, and the conversion fails
// with "Value Conversion Error" before anything is written. Setting attribute
// by attribute leaves those null with the types the schema gives them.
func setImportedState(ctx context.Context, state *tfsdk.State, model interface{}) diag.Diagnostics {
	var diags diag.Diagnostics

	v := reflect.ValueOf(model)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		name := t.Field(i).Tag.Get("tfsdk")
		if name == "" || name == "-" {
			continue
		}
		val, ok := v.Field(i).Interface().(attr.Value)
		if !ok {
			diags.AddError("Internal error during import",
				fmt.Sprintf("model field %s is not an attr.Value", t.Field(i).Name))
			continue
		}
		if val.IsNull() {
			continue
		}
		diags.Append(state.SetAttribute(ctx, path.Root(name), val)...)
	}
	return diags
}
