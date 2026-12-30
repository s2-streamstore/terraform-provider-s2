package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/s2-streamstore/s2-sdk-go/s2"
)

// fakeTokenServer implements /v1/access-tokens for one token, normalizing it
// the way S2 does: all op groups are filled in, resource sets matching nothing
// are dropped, and expiry is in UTC.
type fakeTokenServer struct {
	mu       sync.Mutex
	token    *s2.AccessTokenInfo
	issued   int
	failList bool
	// failIssue makes the server issue a token but answer with an error.
	failIssue bool
}

func (f *fakeTokenServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost:
		var args s2.IssueAccessTokenArgs
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		groups := grantedOpGroups(args.Scope.OpGroups)
		args.Scope.OpGroups = &s2.PermittedOperationGroups{Account: &groups[0], Basin: &groups[1], Stream: &groups[2]}
		for _, set := range []**s2.ResourceSet{&args.Scope.Basins, &args.Scope.Streams, &args.Scope.AccessTokens} {
			if *set != nil && (*set).Exact != nil && *(*set).Exact == "" {
				*set = nil
			}
		}
		expiresAt := time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)
		if args.ExpiresAt != nil {
			expiresAt = args.ExpiresAt.UTC()
		}
		f.token = &s2.AccessTokenInfo{ID: args.ID, Scope: args.Scope, AutoPrefixStreams: args.AutoPrefixStreams, ExpiresAt: &expiresAt}
		f.issued++
		if f.failIssue {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(w, `{"code":"other","message":"response lost"}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(s2.IssueAccessTokenResponse{AccessToken: fmt.Sprintf("secret-%d", f.issued)})
	case r.Method == http.MethodGet && f.failList:
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"code":"permission_denied","message":"no list access"}`)
	case r.Method == http.MethodGet:
		page := s2.ListAccessTokensResponse{AccessTokens: []s2.AccessTokenInfo{}}
		if f.token != nil {
			page.AccessTokens = append(page.AccessTokens, *f.token)
		}
		_ = json.NewEncoder(w).Encode(page)
	case r.Method == http.MethodDelete:
		f.token = nil
		w.WriteHeader(http.StatusNoContent)
	}
}

func testAccessTokenConfig(url, attributes, scope string) string {
	return fmt.Sprintf(`
provider "s2" {
  access_token     = "test"
  account_endpoint = %q
  basin_endpoint   = %q
}
resource "s2_access_token" "test" {
  token_id = "token"
  %s
  scope = {
    streams = { prefix = "" }
    %s
  }
}
`, url, url, attributes, scope)
}

// Replacing a token rotates its secret, so only a change in what the token
// grants may do it. Each step also checks that refreshing leaves an empty plan.
func TestAccessTokenReplacedOnlyWhenMeaningChanges(t *testing.T) {
	fake := &fakeTokenServer{}
	server := httptest.NewServer(fake)
	defer server.Close()

	const name = "s2_access_token.test"
	expect := func(action plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, action)}}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			{
				Config: testAccessTokenConfig(server.URL,
					`expires_at = "2030-01-01T02:00:00+02:00"`,
					`op_groups = { stream_read = true }
					basins = { exact = "" }`),
				Check: resource.TestCheckResourceAttr(name, "access_token", "secret-1"),
			},
			{
				Config: testAccessTokenConfig(server.URL,
					`expires_at = "2030-01-01T00:00:00Z"`,
					`op_groups = { stream_read = true, stream_write = false }`),
				ConfigPlanChecks: expect(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "access_token", "secret-1"),
					resource.TestCheckResourceAttr(name, "expires_at", "2030-01-01T00:00:00Z"),
				),
			},
			{
				Config: testAccessTokenConfig(server.URL,
					`expires_at = "2030-01-01T00:00:00Z"`,
					`op_groups = { stream_read = true, stream_write = true }`),
				ConfigPlanChecks: expect(plancheck.ResourceActionReplace),
				Check:            resource.TestCheckResourceAttr(name, "access_token", "secret-2"),
			},
			{
				Config: testAccessTokenConfig(server.URL,
					`expires_at = "2031-01-01T00:00:00Z"`,
					`op_groups = { stream_read = true, stream_write = true }`),
				ConfigPlanChecks: expect(plancheck.ResourceActionReplace),
				Check:            resource.TestCheckResourceAttr(name, "access_token", "secret-3"),
			},
			{
				Config: testAccessTokenConfig(server.URL,
					`expires_at = "2031-01-01T00:00:00Z"`,
					`ops = ["read", "append"]
					access_tokens = { prefix = "a" }`),
				ConfigPlanChecks: expect(plancheck.ResourceActionReplace),
				Check:            resource.TestCheckResourceAttr(name, "access_token", "secret-4"),
			},
			{
				Config: testAccessTokenConfig(server.URL,
					`expires_at = "2031-01-01T00:00:00Z"`,
					`ops = ["read"]
					access_tokens = { prefix = "a" }`),
				ConfigPlanChecks: expect(plancheck.ResourceActionReplace),
				Check:            resource.TestCheckResourceAttr(name, "access_token", "secret-5"),
			},
			{
				Config: testAccessTokenConfig(server.URL,
					`expires_at = "2031-01-01T00:00:00Z"`,
					`ops = ["read"]
					access_tokens = { prefix = "ab" }`),
				ConfigPlanChecks: expect(plancheck.ResourceActionReplace),
				Check:            resource.TestCheckResourceAttr(name, "access_token", "secret-6"),
			},
		},
	})
}

func TestAccessTokenInheritsExpiry(t *testing.T) {
	server := httptest.NewServer(&fakeTokenServer{})
	defer server.Close()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{{
			Config: testAccessTokenConfig(server.URL, "", `ops = ["read", "list-network-policies"]`),
			Check:  resource.TestCheckResourceAttr("s2_access_token.test", "expires_at", "2040-01-01T00:00:00Z"),
		}},
	})
}

// Failing to read back a new token must neither lose it nor rotate its secret.
func TestAccessTokenKeptWhenReadBackFails(t *testing.T) {
	fake := &fakeTokenServer{failList: true}
	server := httptest.NewServer(fake)
	defer server.Close()

	const name = "s2_access_token.test"
	config := testAccessTokenConfig(server.URL, "", `ops = ["read"]`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			{
				// The apply succeeds, but the refresh after it cannot list either.
				Config:      config,
				ExpectError: regexp.MustCompile("Failed Reading Access Token"),
			},
			{
				PreConfig: func() {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					fake.failList = false
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(name, plancheck.ResourceActionNoop),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "access_token", "secret-1"),
					resource.TestCheckResourceAttr(name, "expires_at", "2040-01-01T00:00:00Z"),
				),
			},
		},
	})
	if fake.token != nil {
		t.Fatal("token was not revoked")
	}
}

func TestAccessTokenRemovingAutoPrefixReplaces(t *testing.T) {
	fake := &fakeTokenServer{}
	server := httptest.NewServer(fake)
	defer server.Close()

	const name = "s2_access_token.test"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			{Config: testAccessTokenConfig(server.URL, "auto_prefix_streams = true", `ops = ["read"]`)},
			{
				Config: testAccessTokenConfig(server.URL, "", `ops = ["read"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(name, plancheck.ResourceActionReplace),
				}},
				Check: resource.TestCheckResourceAttr(name, "auto_prefix_streams", "false"),
			},
		},
	})
}

// Replacing a token revokes the old one first, so a value that S2 would reject
// has to fail the plan while the old token still works.
func TestAccessTokenSurvivesInvalidChange(t *testing.T) {
	fake := &fakeTokenServer{}
	server := httptest.NewServer(fake)
	defer server.Close()

	valid := testAccessTokenConfig(server.URL, `expires_at = "2030-01-01T00:00:00Z"`, `ops = ["read"]`)
	steps := []resource.TestStep{{Config: valid}}
	for _, invalid := range []struct{ expiresAt, scope, err string }{
		{"2020-01-01T00:00:00Z", "", "Expiry In The Past"},
		{"9999-12-31T23:59:59Z", "", "Timestamp Too Late"},
		{"2030-01-01T00:00:00Z", `basins = { exact = "My_Basin" }`, "must be empty or a basin name"},
		{"2030-01-01T00:00:00Z", `basins = { prefix = "Bad_" }`, "not beginning with a hyphen"},
		{"2030-01-01T00:00:00Z", `access_tokens = { exact = ".." }`, "Invalid Attribute Value"},
	} {
		steps = append(steps, resource.TestStep{
			Config: testAccessTokenConfig(server.URL,
				fmt.Sprintf("expires_at = %q", invalid.expiresAt), `ops = ["read"]`+"\n"+invalid.scope),
			ExpectError: regexp.MustCompile(invalid.err),
		})
	}
	steps = append(steps, resource.TestStep{
		Config: valid,
		Check:  resource.TestCheckResourceAttr("s2_access_token.test", "access_token", "secret-1"),
	})
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(), Steps: steps})
}

func TestAccessTokenAmbiguousIssueFailure(t *testing.T) {
	server := httptest.NewServer(&fakeTokenServer{failIssue: true})
	defer server.Close()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{{
			Config:      testAccessTokenConfig(server.URL, "", `ops = ["read"]`),
			ExpectError: regexp.MustCompile(`may\s+have\s+been\s+issued\s+anyway`),
		}},
	})
}
