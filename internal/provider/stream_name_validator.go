package provider

import (
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// streamNameValidators allows up to 512 bytes, which older streams can have.
// The server limits the names of new streams to 253 bytes.
func streamNameValidators() []validator.String {
	return []validator.String{
		stringvalidator.LengthBetween(1, 512),
		stringvalidator.NoneOf(".", ".."),
	}
}
