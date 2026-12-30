package provider

import (
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

var locationNameRegex = regexp.MustCompile(`^[A-Za-z0-9:.-]+$`)

func locationNameValidators() []validator.String {
	return []validator.String{
		stringvalidator.LengthBetween(1, 64),
		stringvalidator.RegexMatches(
			locationNameRegex,
			"must contain only ASCII letters, numbers, colons, hyphens, and periods",
		),
	}
}
