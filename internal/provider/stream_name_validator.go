package provider

import (
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

const maxNewStreamNameBytes = 253

// streamNameValidators allows up to 512 bytes, which older streams can have.
// StreamResource.ModifyPlan applies the lower limit for new streams.
func streamNameValidators() []validator.String {
	return []validator.String{
		stringvalidator.LengthBetween(1, 512),
		stringvalidator.NoneOf(".", ".."),
	}
}
