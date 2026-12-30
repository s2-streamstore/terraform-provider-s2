package provider

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	providerschema "github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/s2-streamstore/s2-sdk-go/s2"
)

var _ provider.Provider = &S2Provider{}

type S2Provider struct {
	version string
}

type S2ProviderModel struct {
	AccessToken     types.String `tfsdk:"access_token"`
	AccountEndpoint types.String `tfsdk:"account_endpoint"`
	BasinEndpoint   types.String `tfsdk:"basin_endpoint"`
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &S2Provider{version: version}
	}
}

func (p *S2Provider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "s2"
	resp.Version = p.version
}

func (p *S2Provider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = providerschema.Schema{
		Description: "Terraform provider for S2 basins, streams, and access tokens.",
		Attributes: map[string]providerschema.Attribute{
			"access_token": providerschema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "S2 access token. Can also be set via S2_ACCESS_TOKEN.",
			},
			"account_endpoint": providerschema.StringAttribute{
				Optional:    true,
				Description: "S2 account endpoint. Can also be set via S2_ACCOUNT_ENDPOINT. Defaults to the S2 production endpoint. Set basin_endpoint as well when using http.",
			},
			"basin_endpoint": providerschema.StringAttribute{
				Optional:    true,
				Description: "S2 basin endpoint. Supports a leading {basin} label (e.g. \"{basin}.b.s2.dev\"). Must use the same scheme as account_endpoint, and no path other than /v1. Can also be set via S2_BASIN_ENDPOINT. Defaults to the S2 production endpoint.",
			},
		},
	}
}

func (p *S2Provider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var config S2ProviderModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Falling back to the environment or to production here could send requests,
	// and the access token, to the wrong place.
	if config.AccessToken.IsUnknown() || config.AccountEndpoint.IsUnknown() || config.BasinEndpoint.IsUnknown() {
		client, err := newUnknownConfigClient()
		if err != nil {
			resp.Diagnostics.AddError("Invalid S2 Client Configuration", err.Error())
			return
		}
		resp.DataSourceData = client
		resp.ResourceData = client
		return
	}

	accessToken := strings.TrimSpace(config.AccessToken.ValueString())
	accountEndpoint := strings.TrimSpace(config.AccountEndpoint.ValueString())
	basinEndpoint := strings.TrimSpace(config.BasinEndpoint.ValueString())

	if accessToken == "" {
		accessToken = strings.TrimSpace(os.Getenv("S2_ACCESS_TOKEN"))
	}
	if accountEndpoint == "" {
		accountEndpoint = strings.TrimSpace(os.Getenv("S2_ACCOUNT_ENDPOINT"))
	}
	if basinEndpoint == "" {
		basinEndpoint = strings.TrimSpace(os.Getenv("S2_BASIN_ENDPOINT"))
	}

	if accessToken == "" {
		resp.Diagnostics.AddError(
			"Missing S2 Access Token",
			"The provider cannot create an S2 client because access_token is unset. Set provider.access_token or the S2_ACCESS_TOKEN environment variable.",
		)
		return
	}

	client, err := s2.New(accessToken, &s2.ClientOptions{
		Endpoints: clientEndpoints(accountEndpoint, basinEndpoint),
		// Use net/http's default transport: the SDK's own connection pool ignores
		// proxy environment variables and requires HTTP/2.
		HTTPClient: &http.Client{},
	})
	if err != nil {
		detail := err.Error()
		if accountEndpoint == "" && basinEndpoint != "" {
			detail += "\n\naccount_endpoint is not set, so it defaults to https://" + defaultAccountEndpoint + "."
		}
		if basinEndpoint == "" && accountEndpoint != "" {
			detail += "\n\nbasin_endpoint is not set, so it defaults to https://" + defaultBasinEndpoint + "."
		}
		resp.Diagnostics.AddError("Invalid S2 Client Configuration", detail)
		return
	}
	resp.DataSourceData = client
	resp.ResourceData = client
}

func (p *S2Provider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewBasinResource,
		NewStreamResource,
		NewAccessTokenResource,
	}
}

func (p *S2Provider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewBasinDataSource,
		NewStreamDataSource,
		NewLocationsDataSource,
		NewDefaultLocationDataSource,
	}
}

const (
	defaultAccountEndpoint = "a.s2.dev"
	defaultBasinEndpoint   = "{basin}.b.s2.dev"
)

// clientEndpoints returns the SDK endpoints for the user-supplied ones, or nil
// if neither is set. The SDK needs both, so an unset one gets its default.
func clientEndpoints(account, basin string) *s2.Endpoints {
	if account == "" && basin == "" {
		return nil
	}
	if account == "" {
		account = defaultAccountEndpoint
	}
	if basin == "" {
		basin = defaultBasinEndpoint
	}
	return &s2.Endpoints{Account: normalizeEndpoint(account), Basin: normalizeEndpoint(basin)}
}

// normalizeEndpoint adapts endpoint forms this provider has always accepted to
// what the SDK takes: it drops an explicit /v1 path, which the SDK adds itself,
// and defaults local endpoints to http.
func normalizeEndpoint(endpoint string) string {
	endpoint = strings.TrimSuffix(strings.TrimSuffix(endpoint, "/"), "/v1")
	if strings.Contains(endpoint, "://") {
		return endpoint
	}
	host, _, _ := strings.Cut(endpoint, ":")
	if host == "localhost" || host == "127.0.0.1" {
		return "http://" + endpoint
	}
	return endpoint
}

// newUnknownConfigClient returns a client for planning while the provider
// configuration is not fully known. Every request fails without being sent, so
// new resources can be planned but nothing can be read.
func newUnknownConfigClient() (*s2.Client, error) {
	return s2.New("unknown", &s2.ClientOptions{
		Endpoints:   &s2.Endpoints{Account: "unknown.invalid", Basin: "{basin}.unknown.invalid"},
		HTTPClient:  &http.Client{Transport: unknownConfigTransport{}},
		RetryConfig: &s2.RetryConfig{MaxAttempts: new(1)},
	})
}

type unknownConfigTransport struct{}

func (unknownConfigTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("the s2 provider configuration depends on values that are not known until apply")
}
