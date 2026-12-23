package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/app"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
	"freetier2api-plugin/internal/state"
	"freetier2api-plugin/internal/vendors/cline"
)

// TestAppsHaveIsolatedRegistryAndState 验证 App 实例之间不共享注册表与状态。
func TestAppsHaveIsolatedRegistryAndState(t *testing.T) {
	first, errFirst := app.New(app.Options{Version: "a"})
	if errFirst != nil {
		t.Fatalf("new first: %v", errFirst)
	}
	second, errSecond := app.New(app.Options{Version: "b", Factories: app.BuiltinFactories()})
	if errSecond != nil {
		t.Fatalf("new second: %v", errSecond)
	}
	if len(first.Registry().Vendors()) != 0 {
		t.Fatalf("first app registry should be empty")
	}
	if len(second.Registry().Vendors()) == 0 {
		t.Fatalf("second app registry should contain builtins")
	}

	cfgFirst := app.DefaultConfig()
	cfgFirst.StateDir = t.TempDir()
	if errApply := first.ApplyConfig(cfgFirst); errApply != nil {
		t.Fatalf("apply first: %v", errApply)
	}
	cfgSecond := app.DefaultConfig()
	cfgSecond.StateDir = t.TempDir()
	if errApply := second.ApplyConfig(cfgSecond); errApply != nil {
		t.Fatalf("apply second: %v", errApply)
	}
	first.MutateState(func(state *state.State) {
		state.DisabledModels = []string{"vendor:model"}
	})
	if got := second.SnapshotState().DisabledModels; len(got) != 0 {
		t.Fatalf("second app saw first app state: %#v", got)
	}
}

// TestAppsIsolateLoginSessions 验证两个 App 的登录会话互不可见。
func TestAppsIsolateLoginSessions(t *testing.T) {
	first, errFirst := app.New(app.Options{Version: "a", Factories: app.BuiltinFactories()})
	if errFirst != nil {
		t.Fatalf("new first: %v", errFirst)
	}
	second, errSecond := app.New(app.Options{Version: "b", Factories: app.BuiltinFactories()})
	if errSecond != nil {
		t.Fatalf("new second: %v", errSecond)
	}
	for _, instance := range []*app.App{first, second} {
		cfg := app.DefaultConfig()
		cfg.StateDir = t.TempDir()
		if errApply := instance.ApplyConfig(cfg); errApply != nil {
			t.Fatalf("apply config: %v", errApply)
		}
	}
	// 通过真实的 codearts 登录（纯本地构造）在第一个 App 上登记会话。
	rawStart, errStart := first.HandleMethod(pluginabi.MethodAuthLoginStart, mustMarshal(map[string]any{
		"metadata": map[string]any{"vendor": "codearts"},
	}))
	if errStart != nil {
		t.Fatalf("first app login start: %v", errStart)
	}
	payload := decodeEnvelopeResultForTest(t, rawStart)
	var started struct {
		State string `json:"state"`
	}
	if errUnmarshal := json.Unmarshal(payload, &started); errUnmarshal != nil {
		t.Fatalf("decode login start: %v", errUnmarshal)
	}
	if started.State == "" {
		t.Fatal("login session state is empty")
	}

	// 第二个 App 看不到第一个 App 的会话：按 state 轮询必须返回 session_not_found。
	raw, errPoll := second.HandleMethod(pluginabi.MethodAuthLoginPoll, mustMarshal(map[string]any{"state": started.State}))
	if errPoll == nil {
		t.Fatalf("second app should not own first app session, got %s", raw)
	}
}

// TestAppsKeepVendorSnapshotsInResolvedStateDir 验证真实供应商发现按实例落盘与重启恢复。
func TestAppsKeepVendorSnapshotsInResolvedStateDir(t *testing.T) {
	for _, mode := range []string{"default", "env", "yaml"} {
		t.Run(mode, func(t *testing.T) {
			host := installFakeHost(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("FREETIER2API_PLUGIN_HOME", "")
			if err := os.MkdirAll(filepath.Join(home, ".cli-proxy-api"), 0700); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(home, ".cli-proxy-api", "freetier")
			yaml := ""
			if mode != "default" {
				dir = filepath.Join(home, "env-state")
				t.Setenv("FREETIER2API_PLUGIN_HOME", dir)
			}
			if mode == "yaml" {
				dir = filepath.Join(home, "yaml-state")
				yaml = fmt.Sprintf("state_dir: %q\n", dir)
			}
			first := newSnapshotTestApp(t, yaml)
			if first.Config().StateDir != dir {
				t.Fatalf("resolved state dir = %q; want %q", first.Config().StateDir, dir)
			}
			otherDir := filepath.Join(home, "other-state")
			second := newSnapshotTestApp(t, fmt.Sprintf("state_dir: %q\n", otherDir))
			first.MutateState(func(s *state.State) { s.DisabledModels = []string{"fixture/disabled"} })
			first.StopBackgroundWork()
			statePath := filepath.Join(dir, "state.json")
			stateBefore := readSnapshotTestFile(t, statePath)
			path := filepath.Join(dir, "models", "cline.json")
			otherPath := filepath.Join(otherDir, "models", "cline.json")
			models := discoverSnapshotTestModels(t, host, first, 200, "fixture/fresh")
			if len(models) != 1 || models[0].ID != "fixture/fresh" || models[0].DisplayName != "Fresh" || models[0].ContextLength != 12345 {
				t.Fatalf("live models = %+v", models)
			}
			if _, err := os.Stat(path); err != nil {
				_, otherErr := os.Stat(otherPath)
				t.Fatalf("A snapshot missing: %v; B snapshot status: %v (B must not receive A models)", err, otherErr)
			}
			if _, err := os.Stat(otherPath); !os.IsNotExist(err) {
				t.Fatalf("B snapshot before B discovery: %v", err)
			}
			original := readSnapshotTestFile(t, path)
			if !strings.Contains(string(original), `"fixture/fresh"`) || strings.Contains(string(original), "fixture/second") {
				t.Fatalf("snapshot = %s", original)
			}
			discoverSnapshotTestModels(t, host, second, 200, "fixture/second")
			if got := readSnapshotTestFile(t, path); string(got) != string(original) {
				t.Fatal("B discovery overwrote A snapshot")
			}
			if got := readSnapshotTestFile(t, statePath); string(got) != string(stateBefore) {
				t.Fatal("model snapshot overwrote state.json")
			}
			first.StopBackgroundWork()
			restarted := newSnapshotTestApp(t, fmt.Sprintf("state_dir: %q\n", dir))
			models = discoverSnapshotTestModels(t, host, restarted, 503, "")
			if len(models) != 1 || models[0].ID != "fixture/fresh" || models[0].DisplayName != "Fresh" || models[0].ContextLength != 12345 {
				t.Fatalf("offline restart models = %+v", models)
			}
			if got := readSnapshotTestFile(t, path); string(got) != string(original) {
				t.Fatal("offline fallback rewrote successful snapshot")
			}
			models = discoverSnapshotTestModels(t, host, restarted, 401, "")
			if len(models) != 0 {
				t.Fatalf("definitive auth failure restored models: %+v", models)
			}
			if got := readSnapshotTestFile(t, path); string(got) != string(original) {
				t.Fatal("401 rewrote successful snapshot")
			}
			for _, broken := range []string{"", "{bad", `{"vendor":"cline","models":[{"ID":"fixture/partial"},{"ID":123}]}`} {
				if broken == "" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, []byte(broken), 0600); err != nil {
					t.Fatal(err)
				}
				models = discoverSnapshotTestModels(t, host, restarted, 503, "")
				if len(models) != 0 {
					t.Fatalf("missing/broken snapshot restored models: %q => %+v", broken, models)
				}
				if broken == "" {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatalf("offline discovery created snapshot: %v", err)
					}
				} else if string(readSnapshotTestFile(t, path)) != broken {
					t.Fatal("failed discovery replaced broken snapshot")
				}
			}
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			newDir := filepath.Join(home, "reconfigured")
			raw, err := restarted.HandleMethod(pluginabi.MethodPluginReconfigure, mustMarshal(app.LifecycleRequest{ConfigYAML: []byte(fmt.Sprintf("state_dir: %q\ncline_base_url: https://catalog-fixture.invalid\n", newDir))}))
			if err != nil {
				t.Fatal(err)
			}
			var envelope abiEnvelope
			if err := json.Unmarshal(raw, &envelope); err != nil || !envelope.OK {
				t.Fatalf("reconfigure: %s / %v", raw, err)
			}
			discoverSnapshotTestModels(t, host, restarted, 200, "fixture/reconfigured")
			if got := readSnapshotTestFile(t, path); string(got) != string(original) {
				t.Fatal("new config wrote old snapshot directory")
			}
			if got := readSnapshotTestFile(t, filepath.Join(newDir, "models", "cline.json")); !strings.Contains(string(got), "fixture/reconfigured") {
				t.Fatalf("new directory snapshot = %s", got)
			}
		})
	}
}

// 强刷必须尝试上游，失败时报告错误，但不抹掉供普通读取使用的快照。
func TestRefreshModelsNeverReportsSnapshotAsLive(t *testing.T) {
	for _, tc := range []struct{ vendor, file, credential, body string }{
		{"cline", "", "", `{"free":[{"id":"fixture","displayName":"Fresh"}]}`},
		{"zcodecn", "", "", `{"data":{"builtinModels":[{"modelId":"fixture","name":"Fresh"}]}}`},
		{"autoclawglobal", "autoclawglobal-oc_test.json", `{"vendor":"autoclawglobal","access_token":"sk-test-autoclaw"}`, `{"models":[{"id":"fixture","name":"Fresh"}]}`},
		{"codearts", "codearts-user-1.json", codeartsCredentialJSON, `{"builtinModels":[{"model_id":"fixture","model_name":"Fresh"}]}`},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			host := installFakeHost(t)
			setupTestPlugin(t)
			if tc.file != "" {
				host.addAccount("1", tc.file, tc.credential)
			}
			vendor, ok := testApp.Registry().ByID(tc.vendor)
			if !ok {
				t.Fatal("vendor missing")
			}
			refresher, ok := core.As[core.ModelRefresher](vendor)
			if !ok {
				t.Fatal("refresh capability missing")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			host.setUpstream(func(_, _, _ string) fakeUpstreamResponse {
				return fakeUpstreamResponse{Status: http.StatusOK, Body: tc.body}
			})
			if got, err := refresher.RefreshModels(ctx); err != nil || len(got) != 1 || got[0].ID != "fixture" {
				t.Fatalf("live refresh = %+v / %v", got, err)
			}
			host.setUpstream(func(_, _, _ string) fakeUpstreamResponse {
				return fakeUpstreamResponse{Status: http.StatusServiceUnavailable, Body: `{}`}
			})
			before := host.UpstreamCalls()
			if got, err := refresher.RefreshModels(ctx); err == nil || len(got) != 0 || host.UpstreamCalls() == before {
				t.Errorf("503 时强刷必须报错且不返回旧目录：%+v / %v", got, err)
			}
			if got, err := vendor.StaticModels(ctx); err != nil || len(got) != 1 || got[0].ID != "fixture" {
				t.Fatalf("503 后普通查询未恢复快照：%+v / %v", got, err)
			}
			host.setUpstream(func(_, _, _ string) fakeUpstreamResponse {
				return fakeUpstreamResponse{Status: http.StatusUnauthorized, Body: `{}`}
			})
			if got, _ := vendor.StaticModels(ctx); len(got) != 0 {
				t.Fatalf("401 不得回退快照：%+v", got)
			}
		})
	}
}

func TestSnapshotWriteFailureKeepsLiveResult(t *testing.T) {
	host := installFakeHost(t)
	dir := t.TempDir()
	instance := newSnapshotTestApp(t, fmt.Sprintf("state_dir: %q\n", dir))
	path := filepath.Join(dir, "models")
	if err := os.WriteFile(path, []byte("existing-file"), 0600); err != nil {
		t.Fatal(err)
	}
	models := discoverSnapshotTestModels(t, host, instance, 200, "fixture/fresh")
	if len(models) != 1 || models[0].ID != "fixture/fresh" {
		t.Fatalf("write failure lost live models: %+v", models)
	}
	if string(readSnapshotTestFile(t, path)) != "existing-file" {
		t.Fatal("write failure modified existing file")
	}
}

func TestSnapshotRejectsHostRPCDefinitiveFailure(t *testing.T) {
	for _, status := range []int{401, 403, 402, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			host := installFakeHost(t)
			dir := t.TempDir()
			instance := newSnapshotTestApp(t, fmt.Sprintf("state_dir: %q\n", dir))
			if got := discoverSnapshotTestModels(t, host, instance, 200, "fixture/fresh"); len(got) != 1 {
				t.Fatalf("seed models = %+v", got)
			}
			path := filepath.Join(dir, "models", "cline.json")
			before := readSnapshotTestFile(t, path)
			var calls atomic.Int32
			hostbridge.Configure(func(_ string, method string, payload any) (json.RawMessage, error) {
				raw, err := json.Marshal(payload)
				if err != nil {
					return nil, err
				}
				var request struct {
					Method string `json:"method"`
					URL    string `json:"url"`
				}
				if err := json.Unmarshal(raw, &request); err != nil {
					return nil, err
				}
				if method != pluginabi.MethodHostHTTPDo || request.Method != "GET" || request.URL != "https://catalog-fixture.invalid"+cline.ModelsPath {
					return nil, fmt.Errorf("unexpected bridge request: %s %s", method, raw)
				}
				calls.Add(1)
				return nil, fmt.Errorf("host.http.do: host_call_failed: %s", http.StatusText(status))
			})
			vendor, _ := instance.Registry().ByID("cline")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			got, err := vendor.StaticModels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 {
				t.Fatalf("RPC requests = %d", calls.Load())
			}
			want := 0
			if status == 503 {
				want = 1
			}
			if len(got) != want {
				t.Fatalf("RPC status %d restored %d models; want %d", status, len(got), want)
			}
			if string(readSnapshotTestFile(t, path)) != string(before) {
				t.Fatal("RPC failure changed snapshot")
			}
		})
	}
}

func newSnapshotTestApp(t *testing.T, yaml string) *app.App {
	t.Helper()
	instance, err := app.New(app.Options{Factories: []core.VendorFactory{{Instances: cline.Instances}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(instance.StopBackgroundWork)
	cfg, err := instance.DecodeConfig([]byte(yaml + "cline_base_url: https://catalog-fixture.invalid\nlog_level: error\nlog_to_host: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := instance.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.LoadState(cfg); err != nil {
		t.Fatal(err)
	}
	return instance
}

func discoverSnapshotTestModels(t *testing.T, host *fakeHost, instance *app.App, status int, id string) []pluginapi.ModelInfo {
	t.Helper()
	var matched atomic.Int32
	body := `{"error":"fixture failure"}`
	if status == 200 {
		body = fmt.Sprintf(`{"free":[{"id":%q,"displayName":"Fresh","contextWindow":12345}]}`, id)
	}
	host.setUpstream(func(method, url, _ string) fakeUpstreamResponse {
		if method == "GET" && url == "https://catalog-fixture.invalid"+cline.ModelsPath {
			matched.Add(1)
			return fakeUpstreamResponse{Status: status, Body: body}
		}
		return fakeUpstreamResponse{Status: 404, Body: `{}`}
	})
	before := host.UpstreamCalls()
	vendor, ok := instance.Registry().ByID("cline")
	if !ok {
		t.Fatal("cline not registered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	models, err := vendor.StaticModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := host.UpstreamCalls() - before; got != 1 || matched.Load() != 1 {
		t.Fatalf("fixture status %d requests: total=%d matched=%d", status, got, matched.Load())
	}
	return models
}

func readSnapshotTestFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// recordingVendor 是一个只记录 Configure 输入的供应商桩，用于验证
// 每个 App 的供应商实例各自收到自己的配置。
type recordingVendor struct {
	env     core.Env
	region  string
	baseURL string
	ua      string
	prompt  string
}

func (v *recordingVendor) ID() string                                { return "recording-" + v.region }
func (v *recordingVendor) Name() string                              { return "Recording " + v.region }
func (v *recordingVendor) Region() string                            { return v.region }
func (v *recordingVendor) ModelPrefix() string                       { return "" }
func (v *recordingVendor) Match(string, string, map[string]any) bool { return false }
func (v *recordingVendor) Parse([]byte, string) (*core.Credential, error) {
	return nil, nil
}
func (v *recordingVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) {
	return nil, nil
}
func (v *recordingVendor) Execute(context.Context, *core.Credential, *core.ExecuteRequest) (*pluginapi.ExecutorResponse, error) {
	return nil, nil
}
func (v *recordingVendor) ExecuteStream(context.Context, *core.Credential, *core.ExecuteRequest, core.StreamSink) error {
	return nil
}
func (v *recordingVendor) Configure(_ core.Settings, raw map[string]string) {
	v.baseURL = raw["vendor_base_url"]
	v.ua = raw["vendor_ua"]
	v.prompt = raw["prompt_mode"]
}

// TestAppsIsolateVendorConfig 验证两个 App 的供应商实例各自持有自己的配置。
func TestAppsIsolateVendorConfig(t *testing.T) {
	var firstVendor, secondVendor *recordingVendor
	first, errFirst := app.New(app.Options{Version: "a", Factories: []core.VendorFactory{{
		Instances: func(env core.Env) []core.Vendor {
			firstVendor = &recordingVendor{env: env, region: "cn"}
			return []core.Vendor{firstVendor}
		},
	}}})
	if errFirst != nil {
		t.Fatalf("new first: %v", errFirst)
	}
	second, errSecond := app.New(app.Options{Version: "b", Factories: []core.VendorFactory{{
		Instances: func(env core.Env) []core.Vendor {
			secondVendor = &recordingVendor{env: env, region: "cn"}
			return []core.Vendor{secondVendor}
		},
	}}})
	if errSecond != nil {
		t.Fatalf("new second: %v", errSecond)
	}

	firstCfg := app.DefaultConfig()
	firstCfg.StateDir = t.TempDir()
	firstCfg.Raw = map[string]string{
		"vendor_base_url": "http://first.test",
		"vendor_ua":       "UA-First/1.0",
	}
	secondCfg := app.DefaultConfig()
	secondCfg.StateDir = t.TempDir()
	secondCfg.Raw = map[string]string{
		"vendor_base_url": "http://second.test",
		"vendor_ua":       "UA-Second/2.0",
	}
	if errApply := first.ApplyConfig(firstCfg); errApply != nil {
		t.Fatalf("apply first: %v", errApply)
	}
	if errApply := second.ApplyConfig(secondCfg); errApply != nil {
		t.Fatalf("apply second: %v", errApply)
	}

	if firstVendor.baseURL != "http://first.test" || firstVendor.ua != "UA-First/1.0" {
		t.Fatalf("first vendor config = %+v", firstVendor)
	}
	if secondVendor.baseURL != "http://second.test" || secondVendor.ua != "UA-Second/2.0" {
		t.Fatalf("second vendor config = %+v", secondVendor)
	}
	if firstVendor == secondVendor {
		t.Fatal("apps share the same vendor instance")
	}
}
