package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/s2-streamstore/s2-sdk-go/s2"
)

const (
	fakeBasinName  = "tf-fake-basin"
	fakeStreamName = "events"
)

// fakeS2 implements one basin and one stream. With resolveDefaults, it returns
// configs with every default filled in. S2 Lite leaves unset basin defaults out.
type fakeS2 struct {
	t               *testing.T
	mu              sync.Mutex
	resolveDefaults bool
	basin, stream   map[string]any // config, or nil if absent
	created         int
	basinDeletes    int
	streamDeletes   int
	// pendingCreates is how many stream creates still fail because the name is
	// being deleted.
	pendingCreates int
	// recreateOnDelete makes the stream exist again as soon as it is deleted.
	recreateOnDelete bool
	// recreateOnUpdate gives the stream a new creation time when it is updated.
	recreateOnUpdate bool
	configStatus     int
}

func (f *fakeS2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if body != nil {
			_ = json.NewEncoder(w).Encode(body)
		}
	}
	fail := func(status int, code string) {
		reply(status, map[string]any{"code": code, "message": code})
	}
	var body map[string]any
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("decode %s %s: %v", r.Method, r.URL, err)
		}
	}
	basinInfo := map[string]any{"name": fakeBasinName, "created_at": "2026-01-01T00:00:00Z"}
	streamInfo := map[string]any{
		"name":       fakeStreamName,
		"created_at": time.Date(2026, 1, 1, 0, 0, f.created, 0, time.UTC).Format(time.RFC3339),
	}

	switch r.Method + " " + r.URL.Path {
	case "POST /v1/basins":
		if f.basin != nil {
			fail(http.StatusConflict, "resource_already_exists")
			return
		}
		f.basin = map[string]any{}
		if config, ok := body["config"].(map[string]any); ok {
			mergeConfig(f.basin, config)
		}
		reply(http.StatusCreated, basinInfo)
	case "PATCH /v1/basins/" + fakeBasinName:
		mergeConfig(f.basin, body)
		reply(http.StatusOK, f.basinConfig())
	case "GET /v1/basins/" + fakeBasinName:
		switch {
		case f.configStatus != 0:
			fail(f.configStatus, "unavailable")
		case f.basin == nil:
			fail(http.StatusNotFound, "basin_not_found")
		default:
			reply(http.StatusOK, f.basinConfig())
		}
	case "DELETE /v1/basins/" + fakeBasinName:
		f.basin = nil
		f.basinDeletes++
		reply(http.StatusNoContent, nil)
	case "GET /v1/basins":
		basins := []any{}
		if f.basin != nil {
			basins = append(basins, basinInfo)
		}
		reply(http.StatusOK, map[string]any{"basins": basins, "has_more": false})
	case "PUT /v1/streams/" + fakeStreamName:
		if f.pendingCreates > 0 {
			f.pendingCreates--
			fail(http.StatusConflict, "stream_deletion_pending")
			return
		}
		f.stream = map[string]any{}
		mergeConfig(f.stream, body)
		reply(http.StatusCreated, streamInfo)
	case "PATCH /v1/streams/" + fakeStreamName:
		mergeConfig(f.stream, body)
		if f.recreateOnUpdate {
			f.created++
		}
		reply(http.StatusOK, resolveStreamConfig(f.stream))
	case "GET /v1/streams/" + fakeStreamName:
		if f.stream == nil {
			fail(http.StatusNotFound, "stream_not_found")
			return
		}
		reply(http.StatusOK, resolveStreamConfig(f.stream))
	case "DELETE /v1/streams/" + fakeStreamName:
		f.streamDeletes++
		if !f.recreateOnDelete {
			f.stream = nil
		}
		reply(http.StatusNoContent, nil)
	case "GET /v1/streams":
		streams := []any{}
		if f.stream != nil {
			streams = append(streams, streamInfo)
		}
		reply(http.StatusOK, map[string]any{"streams": streams, "has_more": false})
	default:
		f.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeS2) basinConfig() map[string]any {
	config := map[string]any{"create_stream_on_append": false, "create_stream_on_read": false}
	mergeConfig(config, f.basin)
	streamConfig, _ := config["default_stream_config"].(map[string]any)
	if f.resolveDefaults {
		config["default_stream_config"] = resolveStreamConfig(streamConfig)
	} else if len(streamConfig) == 0 {
		delete(config, "default_stream_config")
	}
	return config
}

// mergeConfig applies a PATCH: null clears a field and objects are merged, but a
// retention policy is replaced as a whole.
func mergeConfig(config, patch map[string]any) {
	for key, value := range patch {
		object, isObject := value.(map[string]any)
		switch {
		case value == nil:
			delete(config, key)
		case isObject && key != "retention_policy":
			current := map[string]any{}
			if existing, ok := config[key].(map[string]any); ok {
				mergeConfig(current, existing)
			}
			mergeConfig(current, object)
			if len(current) == 0 {
				delete(config, key)
			} else {
				config[key] = current
			}
		default:
			config[key] = value
		}
	}
}

func resolveStreamConfig(config map[string]any) map[string]any {
	resolved := map[string]any{
		"storage_class":    "express",
		"retention_policy": map[string]any{"age": 604800},
		"timestamping":     map[string]any{"mode": "client-prefer", "uncapped": false},
		"delete_on_empty":  map[string]any{"min_age_secs": 0},
	}
	mergeConfig(resolved, config)
	return resolved
}

func startFakeS2(t *testing.T, fake *fakeS2) string {
	t.Helper()
	fake.t = t
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	return server.URL
}

func fakeProviderConfig(url string) string {
	return fmt.Sprintf(`
provider "s2" {
  access_token     = "test"
  account_endpoint = %q
  basin_endpoint   = %q
}
`, url, url)
}

func fakeBasinConfig(url, body string) string {
	return fakeProviderConfig(url) + fmt.Sprintf("resource \"s2_basin\" \"test\" {\n  name = %q\n%s\n}\n", fakeBasinName, body)
}

func fakeStreamConfig(url, body string) string {
	return fakeProviderConfig(url) + fmt.Sprintf("resource \"s2_stream\" \"test\" {\n  basin = %q\n  name = %q\n%s\n}\n", fakeBasinName, fakeStreamName, body)
}

// Goes from every shape of default_stream_config to every other. Each step also
// checks that the plan is empty afterwards.
func TestBasinDefaultStreamConfigTransitions(t *testing.T) {
	shapes := []string{
		``,
		`default_stream_config {}`,
		`default_stream_config {
			storage_class = "standard"
		}`,
		`default_stream_config {
			retention_policy { age = 86400 }
		}`,
		`default_stream_config {
			retention_policy { infinite = true }
			timestamping { mode = "arrival" }
		}`,
		`default_stream_config {
			timestamping {}
		}`,
		`default_stream_config {
			delete_on_empty {}
		}`,
		`default_stream_config {
			delete_on_empty { min_age_secs = 60 }
		}`,
	}
	for _, resolveDefaults := range []bool{true, false} {
		t.Run(fmt.Sprintf("resolveDefaults=%t", resolveDefaults), func(t *testing.T) {
			fake := &fakeS2{resolveDefaults: resolveDefaults}
			url := startFakeS2(t, fake)
			var steps []resource.TestStep
			for i, from := range shapes {
				for _, to := range shapes[i+1:] {
					steps = append(steps,
						resource.TestStep{Config: fakeBasinConfig(url, from)},
						resource.TestStep{Config: fakeBasinConfig(url, to)},
					)
				}
			}
			steps = append(steps, resource.TestStep{
				PreConfig: func() {
					if fake.basinDeletes != 0 {
						t.Errorf("basin was deleted %d times by config changes", fake.basinDeletes)
					}
				},
				Config: fakeBasinConfig(url, ""),
			})
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(), Steps: steps})
		})
	}
}

func TestBasinCreateLeavesExistingBasinAlone(t *testing.T) {
	fake := &fakeS2{resolveDefaults: true, basin: map[string]any{"create_stream_on_append": true}}
	url := startFakeS2(t, fake)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{{
			Config:      fakeBasinConfig(url, ""),
			ExpectError: regexp.MustCompile("Basin Already Exists"),
		}},
	})
	if fake.basin["create_stream_on_append"] != true || fake.basinDeletes != 0 {
		t.Fatalf("existing basin was changed: %v, %d deletes", fake.basin, fake.basinDeletes)
	}
}

// A new basin whose config cannot be read back must neither be forgotten, which
// would block the next apply, nor be replaced.
func TestBasinKeptWhenReadBackFails(t *testing.T) {
	fake := &fakeS2{resolveDefaults: true, configStatus: http.StatusForbidden}
	url := startFakeS2(t, fake)
	config := fakeBasinConfig(url, "default_stream_config {\n retention_policy { age = 86400 }\n}")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			{
				// The apply succeeds, but the refresh after it fails too.
				Config:      config,
				ExpectError: regexp.MustCompile("Failed Reading Basin"),
			},
			{
				PreConfig: func() {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					fake.configStatus = 0
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("s2_basin.test", plancheck.ResourceActionNoop),
				}},
				Check: resource.TestCheckResourceAttr("s2_basin.test", "default_stream_config.storage_class", "express"),
			},
		},
	})
}

func TestBasinRejectsEmptyRetentionPolicy(t *testing.T) {
	fake := &fakeS2{resolveDefaults: true}
	url := startFakeS2(t, fake)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{{
			Config:      fakeBasinConfig(url, "default_stream_config {\n retention_policy {}\n}"),
			ExpectError: regexp.MustCompile("Empty Retention Policy"),
		}},
	})
	if fake.basin != nil {
		t.Fatal("basin was created")
	}
}

func TestBasinDataSourceReportsUnavailable(t *testing.T) {
	url := startFakeS2(t, &fakeS2{basin: map[string]any{}, configStatus: http.StatusServiceUnavailable})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{{
			Config:      fakeProviderConfig(url) + fmt.Sprintf(`data "s2_basin" "test" { name = %q }`, fakeBasinName),
			ExpectError: regexp.MustCompile("Failed Reading Basin"),
		}},
	})
}

func TestStreamCreateWaitsForPendingDeletion(t *testing.T) {
	fake := &fakeS2{pendingCreates: 2}
	url := startFakeS2(t, fake)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps:                    []resource.TestStep{{Config: fakeStreamConfig(url, "")}},
	})
}

func TestStreamDestroyWhenRecreatedByProducer(t *testing.T) {
	fake := &fakeS2{recreateOnDelete: true}
	url := startFakeS2(t, fake)
	start := time.Now()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps:                    []resource.TestStep{{Config: fakeStreamConfig(url, "")}},
	})
	if fake.streamDeletes != 1 {
		t.Fatalf("stream was deleted %d times, want 1", fake.streamDeletes)
	}
	if elapsed := time.Since(start); elapsed > time.Minute {
		t.Fatalf("destroy waited for the new stream: took %s", elapsed)
	}
}

func TestStreamUpdateAfterRecreation(t *testing.T) {
	fake := &fakeS2{recreateOnUpdate: true}
	url := startFakeS2(t, fake)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			{Config: fakeStreamConfig(url, "retention_policy { age = 60 }")},
			{Config: fakeStreamConfig(url, "retention_policy { age = 120 }")},
		},
	})
}

func TestStreamImportShowsUnconfiguredSettings(t *testing.T) {
	fake := &fakeS2{}
	url := startFakeS2(t, fake)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			{Config: fakeStreamConfig(url, `
				retention_policy { infinite = true }
				timestamping { mode = "arrival" }
				delete_on_empty { min_age_secs = 60 }`)},
			{
				ResourceName:                         "s2_stream.test",
				ImportState:                          true,
				ImportStateId:                        fakeBasinName + "/" + fakeStreamName,
				ImportStateVerify:                    true,
				ImportStateVerifyIdentifierAttribute: "name",
			},
		},
	})
}

func TestStreamRenameToLongNameFailsPlan(t *testing.T) {
	fake := &fakeS2{}
	url := startFakeS2(t, fake)
	valid := fakeStreamConfig(url, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			{Config: valid},
			{
				Config:      strings.Replace(valid, `"`+fakeStreamName+`"`, `"`+strings.Repeat("x", 254)+`"`, 1),
				ExpectError: regexp.MustCompile("Stream Name Too Long"),
			},
			{
				PreConfig: func() {
					if fake.streamDeletes != 0 {
						t.Error("the old stream was deleted")
					}
				},
				Config: valid,
			},
		},
	})
}

// An endpoint that is not known yet must not fall back to production, but new
// resources can still be planned.
func TestUnknownProviderConfig(t *testing.T) {
	t.Setenv("S2_ACCOUNT_ENDPOINT", "")
	t.Setenv("S2_BASIN_ENDPOINT", "")
	config := func(url, body string) string {
		return fmt.Sprintf(`
resource "terraform_data" "endpoint" { input = %q }
provider "s2" {
  access_token     = "test"
  account_endpoint = terraform_data.endpoint.output
  basin_endpoint   = terraform_data.endpoint.output
}
%s`, url, body)
	}
	t.Run("read", func(t *testing.T) {
		url := startFakeS2(t, &fakeS2{basin: map[string]any{}})
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
			Steps: []resource.TestStep{{
				Config:      config(url, fmt.Sprintf(`data "s2_basin" "test" { name = %q }`, fakeBasinName)),
				ExpectError: regexp.MustCompile(`not\s+known\s+until\s+apply`),
			}},
		})
	})
	t.Run("create", func(t *testing.T) {
		url := startFakeS2(t, &fakeS2{})
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
			Steps: []resource.TestStep{{
				Config: config(url, fmt.Sprintf(`resource "s2_basin" "test" { name = %q }`, fakeBasinName)),
			}},
		})
	})
}

func TestSingleHTTPEndpointNamesTheDefaultedOne(t *testing.T) {
	t.Setenv("S2_BASIN_ENDPOINT", "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories(),
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
provider "s2" {
  access_token     = "test"
  account_endpoint = "localhost:1"
}
data "s2_basin" "test" { name = %q }`, fakeBasinName),
			ExpectError: regexp.MustCompile(`basin_endpoint\s+is\s+not\s+set`),
		}},
	})
}

func TestAccountCallsRunOneAtATime(t *testing.T) {
	var active, maxActive atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n := active.Add(1); n > maxActive.Load() {
			maxActive.Store(n)
		}
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
		_, _ = fmt.Fprint(w, `{"basins":[],"has_more":false}`)
	}))
	defer server.Close()
	client, err := s2.New("test", &s2.ClientOptions{
		Endpoints:  &s2.Endpoints{Account: server.URL, Basin: server.URL},
		HTTPClient: &http.Client{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, _, err := findBasinByName(context.Background(), client, fakeBasinName); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("%d account calls ran at once, want 1", got)
	}
}
