package trae

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

// TestConsumptionRateParsesVariants 锁定计费倍率的解析。
//
// 上游把倍率藏在 display_contact_config.consumption_rate 里，键名在
// snake_case / camelCase 两态之间摇摆；enable=false 表示不参与计费
// （等价于「没有倍率」），rate=0 是合法的限免档，必须保留。
func TestConsumptionRateParsesVariants(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"snake", `{"consumption_rate":{"enable":true,"data":{"rate":0.94}}}`, "0.94"},
		{"camel", `{"consumptionRate":{"Enable":true,"Data":{"Rate":"0.7"}}}`, "0.7"},
		{"zero is legal", `{"consumption_rate":{"data":{"rate":0}}}`, "0"},
		{"disabled at rate", `{"consumption_rate":{"enable":false,"data":{"rate":0.9}}}`, ""},
		{"disabled at data", `{"consumption_rate":{"data":{"enable":false,"rate":0.9}}}`, ""},
		// 上游会把内层对象序列化成字符串再下发：整条倍率链不能因此静默变空。
		{"rate as string", `{"consumption_rate":"{\"enable\":true,\"data\":{\"rate\":0.94}}"}`, "0.94"},
		{"data as string", `{"consumption_rate":{"enable":true,"data":"{\"rate\":0.88}"}}`, "0.88"},
		{"plain text", `{"consumption_rate":"n/a"}`, ""},
		{"empty string", `{"consumption_rate":""}`, ""},
		{"missing", `{}`, ""},
		{"null", ``, ""},
	}
	for _, tc := range cases {
		if got := consumptionRate(json.RawMessage(tc.raw)); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestAdapterModelCredits 锁定倍率表与清单同源。
func TestAdapterModelCredits(t *testing.T) {
	v := &adapter{}
	v.modelsToPluginAPI([]Model{
		{ID: "glm-5.3", Credits: "0.94"},
		{ID: "plain"},
	})
	credits := v.ModelCredits()
	if got := credits["glm-5.3"]; got != "0.94X" {
		t.Fatalf("倍率 = %q, want 0.94X", got)
	}
	if _, exists := credits["plain"]; exists {
		t.Fatal("没有倍率的模型不应进表")
	}
}

// TestCatalogEntriesParsesCamelCaseOuter 锁定外层键名两态的端到端解析。
//
// 上游新一代响应把 display_contact_config / extra_config 换成了 camelCase。
// 只认 snake_case 时不会报错，只会让倍率与工具能力静默变成「未知」，所以
// 这里从 JSON 原文一路断言到 catalogEntries 的产出。
func TestCatalogEntriesParsesCamelCaseOuter(t *testing.T) {
	const body = `{"config_info_list":[
	 {"config_name":"glm-5.3","config_switch":true,"usage":"chat_completion",
	  "context_window_tokens":{"dev":200000},
	  "display_config":{"display_name":"GLM-5.3","model_capability":"reasoning_model"},
	  "extraConfig":"{\"native_function_call\":true}",
	  "displayContactConfig":{"consumptionRate":{"enable":true,"data":{"rate":0.94}}},
	  "model_detail_list":[{"model_name":"glm-5.3__dev","max_tokens":32000}]},
	 {"config_name":"legacy","config_switch":true,"usage":"chat_completion",
	  "display_config":{"display_name":"Legacy"},
	  "extra_config":"{\"native_function_call\":false}",
	  "display_contact_config":{"consumption_rate":{"data":{"rate":0}}},
	  "model_detail_list":[{"model_name":"legacy__dev","max_tokens":8192}]}]}`

	var parsed catalogResponse
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	wireModels, metadata := catalogEntries(parsed.ConfigInfoList)
	if got := wireModels["glm-5.3"].WireName; got != "glm-5.3__dev" {
		t.Fatalf("wire = %q, want glm-5.3__dev", got)
	}
	model := metadata["glm-5.3"]
	if model.Credits != "0.94" {
		t.Fatalf("camelCase 外层倍率 = %q, want 0.94", model.Credits)
	}
	if !model.SupportsTools {
		t.Fatal("extraConfig 的 native_function_call 应为 true")
	}
	if model.ContextWindow != 200000 || model.MaxTokens != 32000 {
		t.Fatalf("上下文/输出 = %d/%d", model.ContextWindow, model.MaxTokens)
	}
	if !model.IsReasoning {
		t.Fatal("reasoning_model 应标记为推理模型")
	}

	legacy := metadata["legacy"]
	if legacy.Credits != "0" {
		t.Fatalf("snake_case 外层 rate=0 应保留，实际 %q", legacy.Credits)
	}
	if legacy.SupportsTools {
		t.Fatal("native_function_call=false 不应声明工具能力")
	}
}

// TestSelectWireModelPrefersMaxOverDev 锁定 1M 上下文与 64K 输出档位优先。
// 当同时存在 __max 与 __dev 时，优先选取 __max 并将 ContextWindow 提升到 1,000,000。
func TestSelectWireModelPrefersMaxOverDev(t *testing.T) {
	const body = `{"config_info_list":[
	 {"config_name":"glm-5.3","config_switch":true,"usage":"chat_completion",
	  "context_window_tokens":{"dev":116000,"max":1000000},
	  "display_config":{"display_name":"GLM-5.3","model_capability":"reasoning_model"},
	  "extra_config":"{\"native_function_call\":true}",
	  "model_detail_list":[
	    {"model_name":"glm-5.3__dev","max_tokens":16000},
	    {"model_name":"glm-5.3__max","max_tokens":64000}
	  ]}]}`

	var parsed catalogResponse
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	wireModels, metadata := catalogEntries(parsed.ConfigInfoList)
	if got := wireModels["glm-5.3"].WireName; got != "glm-5.3__max" {
		t.Fatalf("wire = %q, want glm-5.3__max", got)
	}
	model := metadata["glm-5.3"]
	if model.ContextWindow != 1000000 {
		t.Fatalf("ContextWindow = %d, want 1000000", model.ContextWindow)
	}
	if model.MaxTokens != 64000 {
		t.Fatalf("MaxTokens = %d, want 64000", model.MaxTokens)
	}
}

type fakeTraeHost struct {
	authRaw []byte
}

func (h *fakeTraeHost) ListAuths(context.Context) ([]core.HostAuth, error) {
	return []core.HostAuth{{AuthIndex: "1", Name: "traecn-test.json", Status: "active"}}, nil
}

func (h *fakeTraeHost) AuthJSON(_ context.Context, authIndex string) ([]byte, bool) {
	if authIndex == "1" {
		return h.authRaw, true
	}
	return nil, false
}

func (h *fakeTraeHost) Settings() core.Settings { return core.Settings{} }

// TestAdapterRefreshModelsBypassesCatalogCache 锁定 Trae 强制刷新绕过 10 分钟目录缓存直连上游，
// 而刷新后再调 StaticModels 仍命中新缓存。
func TestAdapterRefreshModelsBypassesCatalogCache(t *testing.T) {
	var _ core.ModelRefresher = (*adapter)(nil)

	rawCred := []byte(`{"vendor":"traecn","region":"cn","access_token":"tok-trae","uid":"uid-trae-1"}`)
	reg := core.NewRegistry()
	env := core.Env{Host: &fakeTraeHost{authRaw: rawCred}, Registry: reg}
	var inst *adapter
	for _, v := range Instances(env) {
		if v.ID() == "traecn" {
			inst = v.(*adapter)
		}
		if errReg := reg.Register(v); errReg != nil {
			t.Fatalf("register %s: %v", v.ID(), errReg)
		}
	}
	if inst == nil {
		t.Fatal("traecn instance not found")
	}

	cfg := inst.profile()
	cacheKey := strings.Join([]string{cfg.VendorID, "uid-trae-1", cfg.Function, cfg.IDEVersionCode}, "|")
	inst.catalog.mu.Lock()
	inst.catalog.entries = map[string]catalogEntry{
		cacheKey: {
			models:    map[string]ResolvedModel{"stale-trial": {ConfigName: "stale-trial", WireName: "stale-trial__dev"}},
			metadata:  map[string]Model{"stale-trial": {ID: "stale-trial", Name: "Stale Trial"}},
			fetchedAt: time.Now(),
		},
	}
	inst.catalog.mu.Unlock()

	var upstreamHits atomic.Int32
	hostbridge.Configure(func(_, method string, payload any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return nil, fmt.Errorf("unexpected method %s", method)
		}
		upstreamHits.Add(1)
		body := `{"config_info_list":[{"config_name":"fresh-model","config_switch":true,"usage":"chat_completion","display_config":{"display_name":"Fresh Model"},"model_detail_list":[{"model_name":"fresh-model__dev","max_tokens":16384}]}]}`
		return json.Marshal(map[string]any{
			"StatusCode": http.StatusOK,
			"Headers":    map[string][]string{"Content-Type": {"application/json"}},
			"Body":       []byte(body),
		})
	})
	t.Cleanup(func() { hostbridge.Configure(nil) })

	refreshed, errRefresh := inst.RefreshModels(context.Background())
	if errRefresh != nil {
		t.Fatalf("RefreshModels error = %v", errRefresh)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("RefreshModels upstream hits = %d; want 1", upstreamHits.Load())
	}
	var hasFresh, hasStale bool
	for _, m := range refreshed {
		if m.ID == "fresh-model" {
			hasFresh = true
		}
		if m.ID == "stale-trial" {
			hasStale = true
		}
	}
	if !hasFresh || hasStale {
		t.Fatalf("RefreshModels = %+v; want fresh-model without stale-trial", refreshed)
	}

	// 再次调 StaticModels 应复用刚刷新出的缓存，不重复打上游。
	cached, errStatic := inst.StaticModels(context.Background())
	if errStatic != nil {
		t.Fatalf("StaticModels error = %v", errStatic)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("StaticModels after refresh should use cache; hits = %d, want 1", upstreamHits.Load())
	}
	if len(cached) != 1 || cached[0].ID != "fresh-model" {
		t.Fatalf("StaticModels = %+v; want fresh-model", cached)
	}
}
