package provider

import (
	"context"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/s2-streamstore/s2-sdk-go/s2"
)

// The server normalizes what it returns for an access token: every op group is
// filled in, resource sets that match nothing are dropped, and expiry is in UTC.
// Replacing a token rotates its secret, so only a change in meaning may do that,
// not a difference in spelling.

func requiresReplaceIfScopeChanged() planmodifier.Object {
	const description = "Requires replacement if the scope grants different access."
	return objectplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
			planned, err := req.PlanValue.ToTerraformValue(ctx)
			if err != nil || !planned.IsFullyKnown() {
				resp.RequiresReplace = true
				return
			}
			plan, diags := expandAccessTokenScopeObject(ctx, req.PlanValue)
			resp.Diagnostics.Append(diags...)
			state, diags := expandAccessTokenScopeObject(ctx, req.StateValue)
			resp.Diagnostics.Append(diags...)
			resp.RequiresReplace = !accessTokenScopesEquivalent(plan, state)
		},
		description, description,
	)
}

func requiresReplaceIfExpiryChanged() planmodifier.String {
	const description = "Requires replacement if the expiry is a different point in time."
	return stringplanmodifier.RequiresReplaceIf(
		func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
			// Without expires_at the token keeps the expiry it was issued with.
			if req.ConfigValue.IsNull() {
				return
			}
			planned, err := time.Parse(time.RFC3339, req.PlanValue.ValueString())
			resp.RequiresReplace = err != nil || !isSameInstant(req.StateValue, planned)
			if resp.RequiresReplace && err == nil && planned.Before(time.Now()) {
				// The live token would be revoked before S2 rejects its replacement.
				resp.Diagnostics.AddAttributeError(
					req.Path,
					"Access Token Expiry In The Past",
					"S2 does not issue tokens that have already expired. Set expires_at to a future time.",
				)
			}
		},
		description, description,
	)
}

// accessTokenScopeValue returns the state value for scope, keeping prior when it
// grants the same access.
func accessTokenScopeValue(ctx context.Context, prior types.Object, scope s2.AccessTokenScope) (types.Object, diag.Diagnostics) {
	if !prior.IsNull() && !prior.IsUnknown() {
		priorScope, diags := expandAccessTokenScopeObject(ctx, prior)
		if diags.HasError() {
			return prior, diags
		}
		if accessTokenScopesEquivalent(priorScope, scope) {
			return prior, nil
		}
	}

	model, diags := flattenAccessTokenScope(ctx, scope)
	if diags.HasError() {
		return prior, diags
	}
	return types.ObjectValueFrom(ctx, accessTokenScopeAttrTypes(), model)
}

// expiresAtValue returns the state value for expiresAt, keeping prior when it is
// the same point in time.
func expiresAtValue(prior types.String, expiresAt *time.Time) types.String {
	if expiresAt == nil {
		return types.StringNull()
	}
	if isSameInstant(prior, *expiresAt) {
		return prior
	}
	return types.StringValue(expiresAt.UTC().Format(time.RFC3339Nano))
}

func isSameInstant(value types.String, instant time.Time) bool {
	parsed, err := time.Parse(time.RFC3339, value.ValueString())
	return err == nil && parsed.Equal(instant)
}

func expandAccessTokenScopeObject(ctx context.Context, object types.Object) (s2.AccessTokenScope, diag.Diagnostics) {
	var model AccessTokenScopeModel
	if diags := object.As(ctx, &model, basetypes.ObjectAsOptions{}); diags.HasError() {
		return s2.AccessTokenScope{}, diags
	}
	return expandAccessTokenScope(ctx, model)
}

func accessTokenScopesEquivalent(a, b s2.AccessTokenScope) bool {
	return resourceSetsEquivalent(a.Basins, b.Basins) &&
		resourceSetsEquivalent(a.Streams, b.Streams) &&
		resourceSetsEquivalent(a.AccessTokens, b.AccessTokens) &&
		grantedOpGroups(a.OpGroups) == grantedOpGroups(b.OpGroups) &&
		slices.Equal(sortedOps(a.Ops), sortedOps(b.Ops))
}

// resourceSetsEquivalent treats an absent set and an empty exact match alike:
// both match no resources.
func resourceSetsEquivalent(a, b *s2.ResourceSet) bool {
	type matcher struct {
		kind, value string
	}
	normalize := func(rs *s2.ResourceSet) matcher {
		switch {
		case rs == nil:
			return matcher{}
		case rs.Unknown != "":
			return matcher{kind: "unknown", value: rs.Unknown}
		case rs.Prefix != nil:
			return matcher{kind: "prefix", value: *rs.Prefix}
		case rs.Exact != nil && *rs.Exact != "":
			return matcher{kind: "exact", value: *rs.Exact}
		default:
			return matcher{}
		}
	}
	return normalize(a) == normalize(b)
}

func grantedOpGroups(groups *s2.PermittedOperationGroups) [3]s2.ReadWritePermissions {
	var granted [3]s2.ReadWritePermissions
	if groups == nil {
		return granted
	}
	for i, group := range []*s2.ReadWritePermissions{groups.Account, groups.Basin, groups.Stream} {
		if group != nil {
			granted[i] = *group
		}
	}
	return granted
}

func sortedOps(ops []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(ops)))
}
