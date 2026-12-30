package provider

import (
	"context"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

var _ validator.String = rfc3339TimestampValidator{}

// maxTimestamp is the latest time S2 can represent.
var maxTimestamp = time.Date(9999, 12, 30, 22, 0, 0, 999_999_999, time.UTC)

type rfc3339TimestampValidator struct{}

func (v rfc3339TimestampValidator) Description(_ context.Context) string {
	return "value must be a valid RFC3339 timestamp"
}

func (v rfc3339TimestampValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v rfc3339TimestampValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	timestamp, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid RFC3339 Timestamp",
			"Value must be a valid RFC3339 timestamp, for example 2030-01-01T00:00:00Z.",
		)
		return
	}
	if timestamp.After(maxTimestamp) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Timestamp Too Late",
			"Value must not be later than 9999-12-30T22:00:00Z.",
		)
	}
}

func rfc3339TimestampString() validator.String {
	return rfc3339TimestampValidator{}
}
