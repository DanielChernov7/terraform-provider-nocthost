package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// privateCreatedKey marks, in the resource's private state, a server that this
// provider created itself (as opposed to one brought in with terraform import
// or created by provider 0.1.1 and earlier).
const privateCreatedKey = "nocthost_created"

var privateCreatedValue = []byte(`{"by":"terraform"}`)

// privateGetter is the part of privatestate.ProviderData the modifiers use.
type privateGetter interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

// createInputReplace is RequiresReplace for create-time inputs the API never
// returns (password, ssh_key, os_id, app_slug, app, ssh_password_login).
//
// After terraform import these are null in state because the API cannot tell
// them, while the configuration has values. Plain RequiresReplace would then
// destroy and recreate a running server on the first apply. This modifier:
//
//   - replaces the server when a known value in state changes (a real change
//     of OS, password or key on a server Terraform knows the inputs of);
//   - replaces it when the state value is null and the server was created by
//     this provider (the input was really absent at first boot);
//   - otherwise (state null after import, or a resource from an older provider
//     version) adopts the configured value in place without touching the
//     server, and says so in a warning.
type createInputReplace struct{}

func (createInputReplace) Description(context.Context) string {
	return "Changing this value replaces the server. After terraform import the configured value is adopted into state without replacing the server."
}

func (m createInputReplace) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

// createInputRequiresReplace returns whether a change from stateValue to planValue
// must replace the server, plus an optional warning.
func createInputRequiresReplace(ctx context.Context, resourceCreate, resourceDestroy bool, attrPath path.Path, stateValue, planValue attr.Value, private privateGetter) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	if resourceCreate || resourceDestroy {
		return false, diags
	}
	if planValue.Equal(stateValue) {
		return false, diags
	}
	if !stateValue.IsNull() && !stateValue.IsUnknown() {
		return true, diags
	}
	// State has no value for this input.
	if private != nil {
		v, d := private.GetKey(ctx, privateCreatedKey)
		diags.Append(d...)
		if len(v) > 0 {
			return true, diags
		}
	}
	if !planValue.IsNull() && !planValue.IsUnknown() {
		diags.AddAttributeWarning(attrPath, "Value adopted without replacing the server",
			"This server was imported (or created by an older provider version), so Terraform does not know the value it was created with. "+
				"The configured value is recorded in state and the server is left as it is: it is not reinstalled and its password or SSH key is not changed. "+
				"Later changes to this value replace the server.")
	}
	return false, diags
}

func (m createInputReplace) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	replace, diags := createInputRequiresReplace(ctx, req.State.Raw.IsNull(), req.Plan.Raw.IsNull(), req.Path, req.StateValue, req.PlanValue, req.Private)
	resp.Diagnostics.Append(diags...)
	resp.RequiresReplace = replace
}

func (m createInputReplace) PlanModifyInt64(ctx context.Context, req planmodifier.Int64Request, resp *planmodifier.Int64Response) {
	replace, diags := createInputRequiresReplace(ctx, req.State.Raw.IsNull(), req.Plan.Raw.IsNull(), req.Path, req.StateValue, req.PlanValue, req.Private)
	resp.Diagnostics.Append(diags...)
	resp.RequiresReplace = replace
}

func (m createInputReplace) PlanModifyBool(ctx context.Context, req planmodifier.BoolRequest, resp *planmodifier.BoolResponse) {
	replace, diags := createInputRequiresReplace(ctx, req.State.Raw.IsNull(), req.Plan.Raw.IsNull(), req.Path, req.StateValue, req.PlanValue, req.Private)
	resp.Diagnostics.Append(diags...)
	resp.RequiresReplace = replace
}

var (
	_ planmodifier.String = createInputReplace{}
	_ planmodifier.Int64  = createInputReplace{}
	_ planmodifier.Bool   = createInputReplace{}
)

// trafficCapActionModifier plans traffic_cap_action when it is not set in
// the configuration: null without a limit, the current value while the limit
// stays, and unknown (chosen by the API per cloud) when a limit is added.
type trafficCapActionModifier struct{}

func (trafficCapActionModifier) Description(context.Context) string {
	return "Null without traffic_cap_gb; otherwise the action the API picked keeps its value."
}

func (m trafficCapActionModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (trafficCapActionModifier) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if !req.ConfigValue.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var gb types.Int64
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("traffic_cap_gb"), &gb)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if gb.IsNull() {
		resp.PlanValue = types.StringNull()
		return
	}
	if gb.IsUnknown() || req.State.Raw.IsNull() {
		return
	}
	var stateGB types.Int64
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("traffic_cap_gb"), &stateGB)...)
	if !stateGB.IsNull() && !req.StateValue.IsNull() && !req.StateValue.IsUnknown() {
		resp.PlanValue = req.StateValue
	}
}
