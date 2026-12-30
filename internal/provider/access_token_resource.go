package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/s2-streamstore/s2-sdk-go/s2"
)

var (
	_ resource.Resource                   = &AccessTokenResource{}
	_ resource.ResourceWithConfigure      = &AccessTokenResource{}
	_ resource.ResourceWithImportState    = &AccessTokenResource{}
	_ resource.ResourceWithValidateConfig = &AccessTokenResource{}
)

type AccessTokenResource struct {
	client *s2.Client
}

type AccessTokenResourceModel struct {
	TokenID           types.String `tfsdk:"token_id"`
	ID                types.String `tfsdk:"id"`
	AutoPrefixStreams types.Bool   `tfsdk:"auto_prefix_streams"`
	ExpiresAt         types.String `tfsdk:"expires_at"`
	AccessToken       types.String `tfsdk:"access_token"`
	Scope             types.Object `tfsdk:"scope"`
}

func NewAccessTokenResource() resource.Resource {
	return &AccessTokenResource{}
}

func (r *AccessTokenResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_access_token"
}

func (r *AccessTokenResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Issues and revokes S2 access tokens.",
		Attributes: map[string]schema.Attribute{
			"token_id": schema.StringAttribute{
				Required:    true,
				Description: "Unique ID of the token. With create_before_destroy, every replacement needs a new ID.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 96),
					stringvalidator.NoneOf(".", ".."),
				},
			},
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "Terraform resource identifier, equal to token_id.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"auto_prefix_streams": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
				Description: "Whether to add scope.streams.prefix to stream names automatically. Defaults to false.",
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.RequiresReplace(),
				},
			},
			"expires_at": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "RFC3339 timestamp when the token expires, for example 2030-01-01T00:00:00Z. If omitted at creation, the token inherits the expiry of the issuing token. Removing this later keeps the current expiry.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					requiresReplaceIfExpiryChanged(),
				},
				Validators: []validator.String{
					rfc3339TimestampString(),
				},
			},
			"access_token": schema.StringAttribute{
				Computed:  true,
				Sensitive: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"scope": schema.SingleNestedAttribute{
				Required: true,
				PlanModifiers: []planmodifier.Object{
					requiresReplaceIfScopeChanged(),
				},
				Attributes: map[string]schema.Attribute{
					"ops": schema.SetAttribute{
						Optional:    true,
						ElementType: types.StringType,
						Validators: []validator.Set{
							setvalidator.ValueStringsAre(stringvalidator.OneOf(accessTokenOperations()...)),
						},
					},
					"basins":        resourceSetAttributeSchema(basinScopeExact, basinScopePrefix),
					"streams":       resourceSetAttributeSchema(streamScopeExact, streamScopePrefix),
					"access_tokens": resourceSetAttributeSchema(tokenScopeExact, tokenScopePrefix),
					"op_groups": schema.SingleNestedAttribute{
						Optional: true,
						Attributes: map[string]schema.Attribute{
							"account_read":  schema.BoolAttribute{Optional: true},
							"account_write": schema.BoolAttribute{Optional: true},
							"basin_read":    schema.BoolAttribute{Optional: true},
							"basin_write":   schema.BoolAttribute{Optional: true},
							"stream_read":   schema.BoolAttribute{Optional: true},
							"stream_write":  schema.BoolAttribute{Optional: true},
						},
					},
				},
			},
		},
	}
}

// Scope values follow the server's rules, because an invalid one would only be
// rejected after the token being replaced was revoked. An empty exact matches
// nothing and an empty prefix matches everything, so both are valid.
var (
	basinScopeExact = []validator.String{stringvalidator.RegexMatches(
		regexp.MustCompile(`^([a-z0-9][a-z0-9-]{6,46}[a-z0-9])?$`),
		"must be empty or a basin name: 8 to 48 lowercase letters, numbers, and hyphens, not beginning or ending with a hyphen",
	)}
	basinScopePrefix = []validator.String{stringvalidator.RegexMatches(
		regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,47})?$`),
		"must be at most 48 lowercase letters, numbers, and hyphens, not beginning with a hyphen",
	)}
	streamScopeExact  = []validator.String{stringvalidator.LengthAtMost(512), stringvalidator.NoneOf(".", "..")}
	streamScopePrefix = []validator.String{stringvalidator.LengthAtMost(512)}
	tokenScopeExact   = []validator.String{stringvalidator.LengthAtMost(96), stringvalidator.NoneOf(".", "..")}
	tokenScopePrefix  = []validator.String{stringvalidator.LengthAtMost(96)}
)

func resourceSetAttributeSchema(exact, prefix []validator.String) schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional: true,
		Attributes: map[string]schema.Attribute{
			"exact": schema.StringAttribute{
				Optional: true,
				Validators: append([]validator.String{
					stringvalidator.ConflictsWith(path.MatchRelative().AtParent().AtName("prefix")),
				}, exact...),
			},
			"prefix": schema.StringAttribute{
				Optional: true,
				Validators: append([]validator.String{
					stringvalidator.ConflictsWith(path.MatchRelative().AtParent().AtName("exact")),
				}, prefix...),
			},
		},
	}
}

func (r *AccessTokenResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	client, ok := req.ProviderData.(*s2.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Provider Configuration Type",
			fmt.Sprintf("Expected *s2.Client, got %T. This is a provider implementation bug.", req.ProviderData),
		)
		return
	}

	r.client = client
}

func (r *AccessTokenResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config AccessTokenResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if config.Scope.IsNull() || config.Scope.IsUnknown() {
		return
	}

	var scope AccessTokenScopeModel
	resp.Diagnostics.Append(config.Scope.As(ctx, &scope, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}

	hasKnownOps := !scope.Ops.IsUnknown()
	hasOps := false
	if !scope.Ops.IsNull() && hasKnownOps {
		hasOps = len(scope.Ops.Elements()) > 0
	}

	hasKnownOpGroups := !scope.OpGroups.IsUnknown()
	hasOpGroupPermissions := false
	opGroupPermissionsUnknown := false
	if !scope.OpGroups.IsNull() && hasKnownOpGroups {
		var groups OpGroupsModel
		resp.Diagnostics.Append(scope.OpGroups.As(ctx, &groups, basetypes.ObjectAsOptions{})...)
		if resp.Diagnostics.HasError() {
			return
		}
		hasOpGroupPermissions = opGroupsHasAnyPermission(groups)
		opGroupPermissionsUnknown = opGroupsHasUnknownPermission(groups)
	}

	if hasKnownOps && hasKnownOpGroups && !hasOps && !hasOpGroupPermissions && !opGroupPermissionsUnknown {
		resp.Diagnostics.AddAttributeError(
			path.Root("scope"),
			"Empty Access Token Permissions",
			"scope must grant at least one permission via scope.ops and/or scope.op_groups.",
		)
	}

	if config.AutoPrefixStreams.IsNull() || config.AutoPrefixStreams.IsUnknown() || !config.AutoPrefixStreams.ValueBool() {
		return
	}

	if scope.Streams.IsUnknown() {
		return
	}

	if scope.Streams.IsNull() {
		resp.Diagnostics.AddAttributeError(
			path.Root("scope").AtName("streams"),
			"Invalid Auto Prefix Streams Scope",
			"When auto_prefix_streams is true, scope.streams.prefix must be configured. Exact stream matching is not allowed with auto-prefixing.",
		)
		return
	}

	var streams ResourceSetModel
	resp.Diagnostics.Append(scope.Streams.As(ctx, &streams, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}

	if streams.Prefix.IsUnknown() {
		return
	}

	if streams.Prefix.IsNull() {
		resp.Diagnostics.AddAttributeError(
			path.Root("scope").AtName("streams").AtName("prefix"),
			"Invalid Auto Prefix Streams Scope",
			"When auto_prefix_streams is true, scope.streams.prefix must be configured. Exact stream matching is not allowed with auto-prefixing.",
		)
	}
}

func (r *AccessTokenResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan AccessTokenResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var scopeModel AccessTokenScopeModel
	resp.Diagnostics.Append(plan.Scope.As(ctx, &scopeModel, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}

	scope, scopeDiags := expandAccessTokenScope(ctx, scopeModel)
	resp.Diagnostics.Append(scopeDiags...)
	if resp.Diagnostics.HasError() {
		return
	}

	issueArgs := s2.IssueAccessTokenArgs{
		ID:    s2.AccessTokenID(plan.TokenID.ValueString()),
		Scope: scope,
	}

	if !plan.AutoPrefixStreams.IsNull() && !plan.AutoPrefixStreams.IsUnknown() {
		issueArgs.AutoPrefixStreams = plan.AutoPrefixStreams.ValueBool()
	}

	if !plan.ExpiresAt.IsNull() && !plan.ExpiresAt.IsUnknown() {
		expiresAt, err := time.Parse(time.RFC3339, plan.ExpiresAt.ValueString())
		if err != nil {
			resp.Diagnostics.AddError("Invalid expires_at", "expires_at must be a valid RFC3339 timestamp")
			return
		}
		issueArgs.ExpiresAt = &expiresAt
	}

	issueResp, err := oneAtATime(ctx, r.client.AccessTokens.Issue, issueArgs)
	if err != nil {
		if isResourceAlreadyExists(err) {
			resp.Diagnostics.AddError(
				"Access Token Already Exists",
				fmt.Sprintf("Access token %q already exists. If it just expired, S2 may take a minute to free its ID. If it is being replaced with create_before_destroy, give the new token a different token_id.", plan.TokenID.ValueString()),
			)
			return
		}
		detail := err.Error()
		var s2Err s2.S2Error
		if errors.As(err, &s2Err) && !s2Err.HasNoSideEffects() {
			detail += fmt.Sprintf("\n\nAccess token %q may have been issued anyway. Terraform does not track it and its secret is lost. "+
				"If it exists, revoke it before applying again.", plan.TokenID.ValueString())
		}
		resp.Diagnostics.AddError("Failed Issuing Access Token", detail)
		return
	}

	state := AccessTokenResourceModel{
		TokenID:           plan.TokenID,
		ID:                plan.TokenID,
		AutoPrefixStreams: types.BoolValue(plan.AutoPrefixStreams.ValueBool()),
		ExpiresAt:         plan.ExpiresAt,
		AccessToken:       types.StringValue(issueResp.AccessToken),
		Scope:             plan.Scope,
	}
	if state.ExpiresAt.IsUnknown() {
		state.ExpiresAt = types.StringNull()
	}
	// The token exists from here on, so record it before anything else can fail.
	// Otherwise it would be live but unknown to Terraform.
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	if resp.Diagnostics.HasError() || !state.ExpiresAt.IsNull() {
		return
	}

	// Without expires_at, the token inherits the expiry of the issuing token.
	info, found, err := findAccessTokenByID(ctx, r.client, issueArgs.ID)
	if err != nil {
		// An error would taint the token, and the next apply would rotate its secret.
		resp.Diagnostics.AddWarning(
			"Access Token Expiry Unknown",
			fmt.Sprintf("Access token %q was issued, but reading its expiry failed. The next refresh will retry.\n\n%s", plan.TokenID.ValueString(), err),
		)
		return
	}
	if !found {
		resp.Diagnostics.AddError("Access Token Not Found", fmt.Sprintf("Access token %q was issued but not found in list response.", plan.TokenID.ValueString()))
		return
	}
	state.ExpiresAt = expiresAtValue(state.ExpiresAt, info.ExpiresAt)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *AccessTokenResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state AccessTokenResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	tokenID := accessTokenIDFromState(state)
	info, found, err := findAccessTokenByID(ctx, r.client, tokenID)
	if err != nil {
		resp.Diagnostics.AddError("Failed Reading Access Token", err.Error())
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}

	scope, scopeDiags := accessTokenScopeValue(ctx, state.Scope, info.Scope)
	resp.Diagnostics.Append(scopeDiags...)
	if resp.Diagnostics.HasError() {
		return
	}

	newState := AccessTokenResourceModel{
		TokenID:           types.StringValue(string(info.ID)),
		ID:                types.StringValue(string(info.ID)),
		AutoPrefixStreams: types.BoolValue(info.AutoPrefixStreams),
		ExpiresAt:         expiresAtValue(state.ExpiresAt, info.ExpiresAt),
		AccessToken:       state.AccessToken,
		Scope:             scope,
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
}

// Update only records the new spelling of an equivalent configuration. Access
// tokens are immutable, so every other change requires replacement.
func (r *AccessTokenResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state AccessTokenResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !plan.ExpiresAt.IsUnknown() {
		state.ExpiresAt = plan.ExpiresAt
	}
	state.Scope = plan.Scope
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *AccessTokenResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state AccessTokenResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	err := r.client.AccessTokens.Revoke(ctx, s2.RevokeAccessTokenArgs{ID: accessTokenIDFromState(state)})
	if err != nil && !isNotFound(err) {
		resp.Diagnostics.AddError("Failed Revoking Access Token", err.Error())
	}
}

func (r *AccessTokenResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("token_id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

func accessTokenIDFromState(state AccessTokenResourceModel) s2.AccessTokenID {
	if !state.TokenID.IsNull() && !state.TokenID.IsUnknown() {
		return s2.AccessTokenID(state.TokenID.ValueString())
	}
	return s2.AccessTokenID(state.ID.ValueString())
}
