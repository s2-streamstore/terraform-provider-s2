package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

var _ validator.Object = retentionPolicySetValidator{}

// retentionPolicySetValidator rejects a retention_policy block that sets
// neither age nor infinite. Streams always have a resolved policy, so an empty
// block can never match what the server returns.
type retentionPolicySetValidator struct{}

func (v retentionPolicySetValidator) Description(_ context.Context) string {
	return "one of age or infinite must be set"
}

func (v retentionPolicySetValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v retentionPolicySetValidator) ValidateObject(ctx context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	var policy RetentionPolicyModel
	resp.Diagnostics.Append(req.ConfigValue.As(ctx, &policy, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}

	if policy.Age.IsNull() && policy.Infinite.IsNull() {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Empty Retention Policy",
			"Set age or infinite, or omit the retention_policy block to use the basin's default.",
		)
	}
}
