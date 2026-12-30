package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/boolvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/s2-streamstore/s2-sdk-go/s2"
)

var (
	_ resource.Resource                = &BasinResource{}
	_ resource.ResourceWithConfigure   = &BasinResource{}
	_ resource.ResourceWithImportState = &BasinResource{}
)

type BasinResource struct {
	client *s2.Client
}

type BasinResourceModel struct {
	Name                 types.String `tfsdk:"name"`
	Location             types.String `tfsdk:"location"`
	State                types.String `tfsdk:"state"`
	CreateStreamOnAppend types.Bool   `tfsdk:"create_stream_on_append"`
	CreateStreamOnRead   types.Bool   `tfsdk:"create_stream_on_read"`
	StreamCipher         types.String `tfsdk:"stream_cipher"`
	DefaultStreamConfig  types.Object `tfsdk:"default_stream_config"`
}

func NewBasinResource() resource.Resource {
	return &BasinResource{}
}

func (r *BasinResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_basin"
}

func (r *BasinResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages an S2 basin. Creating a basin that already exists fails; import it instead.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: basinNameValidators(),
			},
			"location": schema.StringAttribute{
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
				Validators: locationNameValidators(),
			},
			"state": schema.StringAttribute{
				Computed: true,
			},
			"create_stream_on_append": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"create_stream_on_read": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"stream_cipher": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "Encryption algorithm for new streams. Removing this keeps the basin's current algorithm.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
				Validators: []validator.String{
					stringvalidator.OneOf(string(s2.EncryptionAlgorithmAegis256), string(s2.EncryptionAlgorithmAes256Gcm)),
				},
			},
		},
		Blocks: map[string]schema.Block{
			"default_stream_config": schema.SingleNestedBlock{
				Description: "Default configuration for new streams. Omit this block to leave these defaults managed by S2.",
				PlanModifiers: []planmodifier.Object{
					objectplanmodifier.UseStateForUnknown(),
				},
				Attributes: map[string]schema.Attribute{
					"storage_class": schema.StringAttribute{
						Description: "Storage-class name. If omitted at creation, uses the location's default.",
						Optional:    true,
						Computed:    true,
						PlanModifiers: []planmodifier.String{
							// The prior value is null when the block is being added.
							stringplanmodifier.UseNonNullStateForUnknown(),
						},
					},
				},
				Blocks: map[string]schema.Block{
					"retention_policy": schema.SingleNestedBlock{
						Validators: []validator.Object{
							retentionPolicySetValidator{},
						},
						Attributes: map[string]schema.Attribute{
							"age": schema.Int64Attribute{
								Optional: true,
								PlanModifiers: []planmodifier.Int64{
									int64planmodifier.UseStateForUnknown(),
								},
								Validators: []validator.Int64{
									int64validator.AtLeast(1),
									int64validator.ConflictsWith(path.MatchRelative().AtParent().AtName("infinite")),
								},
							},
							"infinite": schema.BoolAttribute{
								Optional: true,
								Validators: []validator.Bool{
									boolvalidator.Equals(true),
									boolvalidator.ConflictsWith(path.MatchRelative().AtParent().AtName("age")),
								},
							},
						},
					},
					"timestamping": schema.SingleNestedBlock{
						Attributes: map[string]schema.Attribute{
							"mode": schema.StringAttribute{
								Optional: true,
								Computed: true,
								Validators: []validator.String{
									stringvalidator.OneOf(string(s2.TimestampingModeClientPrefer), string(s2.TimestampingModeClientRequire), string(s2.TimestampingModeArrival)),
								},
							},
							"uncapped": schema.BoolAttribute{
								Optional: true,
								Computed: true,
							},
						},
					},
					"delete_on_empty": schema.SingleNestedBlock{
						Attributes: map[string]schema.Attribute{
							"min_age_secs": schema.Int64Attribute{
								Optional:    true,
								Computed:    true,
								Description: minAgeSecsDescription,
								Validators: []validator.Int64{
									int64validator.AtLeast(0),
								},
							},
						},
					},
				},
			},
		},
	}
}

func (r *BasinResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *BasinResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan BasinResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	createArgs := s2.CreateBasinArgs{
		Basin: s2.BasinName(plan.Name.ValueString()),
	}
	if !plan.Location.IsNull() && !plan.Location.IsUnknown() {
		location := s2.LocationName(plan.Location.ValueString())
		createArgs.Location = &location
	}

	basinConfig := &s2.BasinConfig{}
	setConfig := false

	if !plan.CreateStreamOnAppend.IsNull() && !plan.CreateStreamOnAppend.IsUnknown() {
		value := plan.CreateStreamOnAppend.ValueBool()
		basinConfig.CreateStreamOnAppend = &value
		setConfig = true
	}
	if !plan.CreateStreamOnRead.IsNull() && !plan.CreateStreamOnRead.IsUnknown() {
		value := plan.CreateStreamOnRead.ValueBool()
		basinConfig.CreateStreamOnRead = &value
		setConfig = true
	}
	if !plan.StreamCipher.IsNull() && !plan.StreamCipher.IsUnknown() {
		algorithm := s2.EncryptionAlgorithm(plan.StreamCipher.ValueString())
		basinConfig.StreamCipher = &algorithm
		setConfig = true
	}
	if !plan.DefaultStreamConfig.IsNull() && !plan.DefaultStreamConfig.IsUnknown() {
		var cfgModel StreamConfigModel
		cfgDiags := plan.DefaultStreamConfig.As(ctx, &cfgModel, basetypes.ObjectAsOptions{})
		resp.Diagnostics.Append(cfgDiags...)
		if resp.Diagnostics.HasError() {
			return
		}

		streamConfig, streamConfigDiags := expandStreamConfig(cfgModel)
		resp.Diagnostics.Append(streamConfigDiags...)
		if resp.Diagnostics.HasError() {
			return
		}
		if streamConfig != nil {
			basinConfig.DefaultStreamConfig = streamConfig
			setConfig = true
		}
	}
	if setConfig {
		createArgs.Config = basinConfig
	}

	basin, err := oneAtATime(ctx, r.client.Basins.Create, createArgs)
	if err != nil {
		if isResourceAlreadyExists(err) {
			resp.Diagnostics.AddError(
				"Basin Already Exists",
				fmt.Sprintf("Basin name %q is already taken. If the basin is in your account, for example because an earlier apply was interrupted, import it. "+
					"Basin names are globally unique, so another account may also be using it.", plan.Name.ValueString()),
			)
			return
		}
		if isBasinDeletionPending(err) {
			resp.Diagnostics.AddError(
				"Basin Deletion Pending",
				fmt.Sprintf("Basin %q is currently being deleted. Wait for deletion to complete before creating it again.", plan.Name.ValueString()),
			)
			return
		}
		if isTransactionConflict(err) {
			resp.Diagnostics.AddError(
				"Basin Operation Conflict",
				fmt.Sprintf("Another operation is in progress for basin %q. Retry this apply.", plan.Name.ValueString()),
			)
			return
		}
		resp.Diagnostics.AddError("Failed to Create Basin", err.Error())
		return
	}

	config, err := oneAtATime(ctx, r.client.Basins.GetConfig, basin.Name)
	if err != nil {
		// Without state, the next apply would find the basin already taken. With an
		// error, Terraform would replace it.
		resp.Diagnostics.AddWarning(
			"Basin Configuration Not Read Back",
			fmt.Sprintf("Basin %q was created, but reading its configuration failed. The next refresh will retry.\n\n%s", plan.Name.ValueString(), err),
		)
		config = basinConfig
	}

	state := flattenBasinModelFromAPI(ctx, *basin, config)
	state.Name = plan.Name
	if (state.Location.IsNull() || state.Location.IsUnknown()) && !plan.Location.IsNull() && !plan.Location.IsUnknown() {
		state.Location = plan.Location
	}
	state.DefaultStreamConfig = applyDefaultStreamConfigNullOverrides(ctx, plan.DefaultStreamConfig, state.DefaultStreamConfig)

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *BasinResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state BasinResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	name := s2.BasinName(state.Name.ValueString())
	config, err := oneAtATime(ctx, r.client.Basins.GetConfig, name)
	if err != nil {
		if isNotFound(err) || isBasinDeletionPending(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed Reading Basin", err.Error())
		return
	}

	basinInfo, found, err := findBasinByName(ctx, r.client, name)
	if err != nil {
		resp.Diagnostics.AddError("Failed Listing Basin", err.Error())
		return
	}
	if !found || basinInfo.DeletedAt != nil {
		resp.State.RemoveResource(ctx)
		return
	}

	newState := flattenBasinModelFromAPI(ctx, basinInfo, config)
	newState.Name = state.Name
	if newState.Location.IsNull() || newState.Location.IsUnknown() {
		newState.Location = state.Location
	}
	newState.DefaultStreamConfig = applyDefaultStreamConfigNullOverrides(ctx, state.DefaultStreamConfig, newState.DefaultStreamConfig)

	resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
}

func (r *BasinResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan BasinResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var prior BasinResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}

	reconfigure := s2.BasinReconfiguration{}
	if !plan.CreateStreamOnAppend.IsNull() && !plan.CreateStreamOnAppend.IsUnknown() {
		value := plan.CreateStreamOnAppend.ValueBool()
		reconfigure.CreateStreamOnAppend = &value
	}
	if !plan.CreateStreamOnRead.IsNull() && !plan.CreateStreamOnRead.IsUnknown() {
		value := plan.CreateStreamOnRead.ValueBool()
		reconfigure.CreateStreamOnRead = &value
	}
	if !plan.StreamCipher.IsNull() && !plan.StreamCipher.IsUnknown() {
		algorithm := s2.EncryptionAlgorithm(plan.StreamCipher.ValueString())
		reconfigure.StreamCipher = &algorithm
	} else if !prior.StreamCipher.IsNull() && !prior.StreamCipher.IsUnknown() {
		reconfigure.ClearStreamCipher = true
	}
	if !plan.DefaultStreamConfig.IsNull() && !plan.DefaultStreamConfig.IsUnknown() {
		var cfgModel StreamConfigModel
		cfgDiags := plan.DefaultStreamConfig.As(ctx, &cfgModel, basetypes.ObjectAsOptions{})
		resp.Diagnostics.Append(cfgDiags...)
		if resp.Diagnostics.HasError() {
			return
		}

		var priorCfgModel *StreamConfigModel
		if !prior.DefaultStreamConfig.IsNull() && !prior.DefaultStreamConfig.IsUnknown() {
			var cfg StreamConfigModel
			priorDiags := prior.DefaultStreamConfig.As(ctx, &cfg, basetypes.ObjectAsOptions{})
			resp.Diagnostics.Append(priorDiags...)
			if resp.Diagnostics.HasError() {
				return
			}
			priorCfgModel = &cfg
		}

		reconfiguredStream, reconfigureDiags := expandStreamReconfigurationWithPrior(cfgModel, priorCfgModel)
		resp.Diagnostics.Append(reconfigureDiags...)
		if resp.Diagnostics.HasError() {
			return
		}
		reconfigure.DefaultStreamConfig = &reconfiguredStream
	} else if !prior.DefaultStreamConfig.IsNull() && !prior.DefaultStreamConfig.IsUnknown() {
		reconfigure.ClearDefaultStreamConfig = true
	}

	config, err := oneAtATime(ctx, r.client.Basins.Reconfigure, s2.ReconfigureBasinArgs{
		Basin:  s2.BasinName(plan.Name.ValueString()),
		Config: reconfigure,
	})
	if err != nil {
		resp.Diagnostics.AddError("Failed Updating Basin", err.Error())
		return
	}

	basinInfo, found, err := findBasinByName(ctx, r.client, s2.BasinName(plan.Name.ValueString()))
	if err != nil {
		resp.Diagnostics.AddError("Failed Listing Basin", err.Error())
		return
	}
	if !found {
		resp.Diagnostics.AddError("Basin Not Found After Update", fmt.Sprintf("Basin %q no longer exists.", plan.Name.ValueString()))
		return
	}

	state := flattenBasinModelFromAPI(ctx, basinInfo, config)
	state.Name = plan.Name
	if state.Location.IsNull() || state.Location.IsUnknown() {
		state.Location = plan.Location
	}
	state.DefaultStreamConfig = applyDefaultStreamConfigNullOverrides(ctx, plan.DefaultStreamConfig, state.DefaultStreamConfig)

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *BasinResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state BasinResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	basinName := s2.BasinName(state.Name.ValueString())
	deleteDeadline := time.Now().Add(basinAsyncTimeout)
	deleteBackoff := initialPollBackoff

	for {
		err := r.client.Basins.Delete(ctx, basinName)
		if err == nil || isNotFound(err) || isBasinDeletionPending(err) {
			break
		}
		if isTransactionConflict(err) || isUnavailable(err) {
			if sleepErr := sleepWithBackoff(ctx, deleteDeadline, &deleteBackoff); sleepErr != nil {
				resp.Diagnostics.AddError(
					"Failed Deleting Basin",
					fmt.Sprintf("Timed out waiting to initiate deletion for basin %q: %v", state.Name.ValueString(), err),
				)
				return
			}
			continue
		}

		resp.Diagnostics.AddError("Failed Deleting Basin", err.Error())
		return
	}

	if err := waitForBasinDeletion(ctx, r.client, basinName, basinAsyncTimeout); err != nil {
		resp.Diagnostics.AddError("Failed Waiting for Basin Deletion", err.Error())
	}
}

func (r *BasinResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("name"), req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	config, err := oneAtATime(ctx, r.client.Basins.GetConfig, s2.BasinName(req.ID))
	if err != nil {
		resp.Diagnostics.AddError("Failed Reading Basin Configuration", err.Error())
		return
	}
	state := flattenBasinModelFromAPI(ctx, s2.BasinInfo{}, config)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("default_stream_config"), state.DefaultStreamConfig)...)
}

func flattenBasinModelFromAPI(ctx context.Context, info s2.BasinInfo, config *s2.BasinConfig) BasinResourceModel {
	state := BasinResourceModel{
		Name:                 types.StringValue(string(info.Name)),
		Location:             types.StringNull(),
		State:                basinStateValue(info),
		CreateStreamOnAppend: types.BoolNull(),
		CreateStreamOnRead:   types.BoolNull(),
		StreamCipher:         types.StringNull(),
		DefaultStreamConfig:  nullStreamConfigObject(),
	}

	if info.Location != nil {
		state.Location = types.StringValue(string(*info.Location))
	}

	if config == nil {
		return state
	}
	if config.CreateStreamOnAppend != nil {
		state.CreateStreamOnAppend = types.BoolValue(*config.CreateStreamOnAppend)
	}
	if config.CreateStreamOnRead != nil {
		state.CreateStreamOnRead = types.BoolValue(*config.CreateStreamOnRead)
	}
	if config.StreamCipher != nil {
		state.StreamCipher = types.StringValue(string(*config.StreamCipher))
	}

	flattenedStreamConfig := flattenStreamConfig(config.DefaultStreamConfig)
	obj, diags := types.ObjectValueFrom(ctx, streamConfigAttrTypes(), flattenedStreamConfig)
	if !diags.HasError() {
		state.DefaultStreamConfig = obj
	}

	return state
}
