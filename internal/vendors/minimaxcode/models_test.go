package minimaxcode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/catalog"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

const workspaceConfigBody = `{"models":[
 {"model_id":"MiniMax-M3.1-Flash","display_name":"M3.1-Flash","context_limit":512000,"supported_variants":["thinking"]},
 {"model_id":"MiniMax-M4","display_name":"M4","context_limit":1000000,"supported_variants":["thinking"]},
 {"model_id":"   "}
]}`

type refreshCredentialHost struct {
	raw []byte
}

func (h refreshCredentialHost) ListAuths(context.Context) ([]core.HostAuth, error) {
	return []core.HostAuth{{AuthIndex: "refresh-auth", Name: "minimaxcodecn-refresh.json"}}, nil
}

func (h refreshCredentialHost) AuthJSON(context.Context, string) ([]byte, bool) {
	return h.raw, true
}

func (refreshCredentialHost) Settings() core.Settings { return core.Settings{} }

// stubWorkspaceHost 把宿主 HTTP 桥换成固定响应，并记录 /config 命中次数。
// 返回可传给各函数的 baseURL 覆盖值。
func stubWorkspaceHost(t *testing.T, status int, body string) (string, *int32) {
	t.Helper()
	var hits int32
	hostbridge.Configure(func(callbackID, method string, payload any) (json.RawMessage, error) {
		raw, errMarshal := json.Marshal(payload)
		if errMarshal != nil {
			return nil, errMarshal
		}
		var req struct {
			Method string `json:"method"`
			URL    string `json:"url"`
		}
		if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		parsed, errParse := url.Parse(req.URL)
		if errParse != nil {
			return nil, errParse
		}
		if parsed.Path != EpConfig {
			return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
		}
		atomic.AddInt32(&hits, 1)
		return json.Marshal(map[string]any{
			"StatusCode": status,
			"Headers":    map[string][]string{"Content-Type": {"application/json"}},
			"Body":       []byte(body),
		})
	})
	t.Cleanup(func() { hostbridge.Configure(nil) })
	return "https://workspace.test", &hits
}

func TestFetchWorkspaceModels(t *testing.T) {
	base, _ := stubWorkspaceHost(t, http.StatusOK, workspaceConfigBody)
	models, err := fetchWorkspaceModels(context.Background(), &Credential{Region: RegionCN, AccessToken: "t"}, base)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("models = %+v, want 2 non-empty entries", models)
	}
	if models[0].ModelID != "MiniMax-M3.1-Flash" || models[0].ContextLimit != 512000 {
		t.Fatalf("first = %+v", models[0])
	}
	if len(models[0].Variants) != 1 || models[0].Variants[0] != "thinking" {
		t.Fatalf("variants = %+v", models[0].Variants)
	}
}

func TestSnapshotRestartPreservesModelSelection(t *testing.T) {
	dir := t.TempDir()
	var offline atomic.Bool
	var configCalls, messageCalls atomic.Int32
	var selections []map[string]any
	hostbridge.Configure(func(_ string, method string, payload any) (json.RawMessage, error) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		var req struct {
			Method string `json:"method"`
			URL    string `json:"url"`
			Body   []byte `json:"body"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		parsed, err := url.Parse(req.URL)
		if err != nil {
			return nil, err
		}
		if parsed.Host != "workspace.test" && !(parsed.Host == "agent-stream.minimaxi.com" && parsed.Path == fmt.Sprintf(EpMessage, "fixture-session")) {
			return nil, fmt.Errorf("unexpected host: %s", req.URL)
		}
		status, body := 200, ""
		switch {
		case req.Method == "GET" && parsed.Path == EpConfig:
			configCalls.Add(1)
			if offline.Load() {
				status, body = 503, `{}`
			} else {
				body = workspaceConfigBody
			}
		case req.Method == "POST" && parsed.Path == fmt.Sprintf(EpSession, "fixture-agent"):
			body = `{"session_id":"fixture-session"}`
		case req.Method == "POST" && parsed.Path == fmt.Sprintf(EpMessage, "fixture-session"):
			var sent map[string]any
			if err := json.Unmarshal(req.Body, &sent); err != nil {
				return nil, err
			}
			selection, _ := sent["model"].(map[string]any)
			selections = append(selections, selection)
			messageCalls.Add(1)
			body = "fixture response"
		default:
			return nil, fmt.Errorf("unexpected %s %s %s", method, req.Method, req.URL)
		}
		return json.Marshal(map[string]any{"StatusCode": status, "Body": []byte(body)})
	})
	t.Cleanup(func() { hostbridge.Configure(nil) })
	env := core.Env{ConfigStateDir: func() string { return dir }}
	first := newInstance(env, RegionCN).(*adapter)
	first.baseURL = "https://workspace.test"
	cred := &core.Credential{Native: &Credential{Region: RegionCN, AccessToken: "fixture", UserID: "fixture-user", AgentID: "fixture-agent"}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got, err := first.ModelsForAuth(ctx, cred); err != nil || !hasModelID(got, "minimax-m3.1-flash-thinking") {
		t.Fatalf("live discovery = %+v / %v", got, err)
	}
	path := filepath.Join(dir, "models", "minimaxcode.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if configCalls.Load() != 1 {
		t.Fatalf("live config calls = %d", configCalls.Load())
	}
	offline.Store(true)
	restarted := newInstance(env, RegionCN).(*adapter)
	restarted.baseURL = "https://workspace.test"
	ctx = catalog.WithStore(ctx, catalog.ForStateDir(dir))
	for _, id := range []string{"minimax-m3.1-flash", "minimax-m3.1-flash-thinking"} {
		body, _, _, err := doMessageRequest(ctx, cred.Native.(*Credential), &core.ExecuteRequest{Model: id, Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}, restarted.baseURL, &restarted.workspace)
		if err != nil {
			t.Fatal(err)
		}
		if err := body.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if configCalls.Load() != 2 || messageCalls.Load() != 2 {
		t.Fatalf("calls config=%d message=%d", configCalls.Load(), messageCalls.Load())
	}
	for i, sent := range selections {
		if sent["model_id"] != "MiniMax-M3.1-Flash" || sent["provider_id"] != "minimax" {
			t.Errorf("outbound selection %d = %+v", i, sent)
		}
		if i == 1 && sent["variant"] != "thinking" {
			t.Errorf("thinking selection = %+v", sent)
		}
		if i == 0 && sent["variant"] != nil {
			t.Errorf("normal selection = %+v", sent)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(original) {
		t.Fatalf("offline request changed snapshot: %v", err)
	}
}

func TestFetchWorkspaceModelsRejectsUpstreamError(t *testing.T) {
	base, _ := stubWorkspaceHost(t, http.StatusInternalServerError, `{}`)
	if _, err := fetchWorkspaceModels(context.Background(), &Credential{Region: RegionCN, AccessToken: "t"}, base); err == nil {
		t.Fatal("non-200 config must be an error")
	}
}

// TestResolveWorkspaceModel 验证大小写不敏感匹配、-thinking 后缀映射与未命中回落。
func TestResolveWorkspaceModel(t *testing.T) {
	base, _ := stubWorkspaceHost(t, http.StatusOK, workspaceConfigBody)
	cache := &workspaceCache{}
	cred := &Credential{Region: RegionCN, AccessToken: "t", UserID: "u1"}

	id, variant, ok := resolveWorkspaceModel(context.Background(), cache, cred, base, "minimax-m3.1-flash")
	if !ok || id != "MiniMax-M3.1-Flash" || variant != "" {
		t.Fatalf("resolve = %q %q %v", id, variant, ok)
	}

	id, variant, ok = resolveWorkspaceModel(context.Background(), cache, cred, base, "minimax-m3.1-flash-thinking")
	if !ok || id != "MiniMax-M3.1-Flash" || variant != "thinking" {
		t.Fatalf("thinking resolve = %q %q %v", id, variant, ok)
	}

	if _, _, ok = resolveWorkspaceModel(context.Background(), cache, cred, base, "minimax-agent"); ok {
		t.Fatal("workspace must not match minimax-agent")
	}
}

func TestDoMessageRequestRejectsUnknownWorkspaceModel(t *testing.T) {
	base, _ := stubWorkspaceHost(t, http.StatusOK, workspaceConfigBody)
	req := &core.ExecuteRequest{
		Model:   "minimax-retired",
		Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
	}
	// 即使旧快照仍有该 ID，成功取得的实时工作区也必须优先。
	store := catalog.ForStateDir(t.TempDir())
	store.Save(catalogVendor, []Model{{ID: req.Model, UpstreamModel: "MiniMax-Retired"}})
	_, _, _, err := doMessageRequest(catalog.WithStore(context.Background(), store),
		&Credential{Region: RegionCN, AccessToken: "t", UserID: "unknown-model-user"},
		req, base, &workspaceCache{},
	)
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("doMessageRequest error = %v; want unavailable model error", err)
	}
}

// TestWorkspaceCacheTTLAndFailureWindow 验证 TTL 命中、失败冷却与旧结果保留。
func TestWorkspaceCacheTTLAndFailureWindow(t *testing.T) {
	base, hits := stubWorkspaceHost(t, http.StatusOK, workspaceConfigBody)
	cache := &workspaceCache{}
	cred := &Credential{Region: RegionCN, AccessToken: "t", UserID: "u2"}
	ctx := context.Background()

	if models := cache.models(ctx, cred, base); len(models) != 2 {
		t.Fatalf("first load = %+v", models)
	}
	if models := cache.models(ctx, cred, base); len(models) != 2 {
		t.Fatalf("cached load = %+v", models)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits = %d, want 1 (TTL cache)", got)
	}

	key := workspaceAccountKey(cred, base)
	cache.mu.Lock()
	entry := cache.entries[key]
	entry.fetchedAt = time.Now().Add(-workspaceModelsTTL - time.Second)
	entry.lastFail = time.Now()
	cache.entries[key] = entry
	cache.mu.Unlock()

	if models := cache.models(ctx, cred, base); len(models) != 2 {
		t.Fatalf("stale fallback = %+v", models)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits = %d, want 1 (failure window)", got)
	}
}

// TestPrepareReusesWorkspaceCatalog 验证握手与目录拉取共用同一个 /config：
// 缓存已热时 prepare 不再重复请求；没有实例缓存时仍执行一次握手。
func TestPrepareReusesWorkspaceCatalog(t *testing.T) {
	base, hits := stubWorkspaceHost(t, http.StatusOK, workspaceConfigBody)
	cache := &workspaceCache{}
	cred := &Credential{Region: RegionCN, AccessToken: "t", UserID: "u5"}
	ctx := context.Background()

	if models := cache.models(ctx, cred, base); len(models) != 2 {
		t.Fatalf("priming load = %+v", models)
	}
	if err := prepare(ctx, cred, base, cache); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream /config hits = %d, want 1 (warm cache)", got)
	}

	if err := prepare(ctx, cred, base, nil); err != nil {
		t.Fatalf("prepare without cache: %v", err)
	}
	if got := atomic.LoadInt32(hits); got != 2 {
		t.Fatalf("upstream /config hits = %d, want 2 (handshake only)", got)
	}
}

// TestModelsForAuthMergesStaticAndWorkspace 验证实时工作区清单并保留快照隔离。
func TestModelsForAuthMergesStaticAndWorkspace(t *testing.T) {
	dir := t.TempDir()
	catalog.ForStateDir(dir).Save(catalogVendor, []Model{
		{ID: "minimax-m3", Name: "MiniMax M3", ContextWindow: 1000000, MaxOutput: 16384, SupportsTools: true, UpstreamModel: "MiniMax-M3"},
		{ID: "minimax-m3-thinking", Name: "MiniMax M3 Thinking", ContextWindow: 1000000, MaxOutput: 16384, SupportsTools: true, IsReasoning: true, UpstreamModel: "MiniMax-M3"},
	})
	base, _ := stubWorkspaceHost(t, http.StatusOK, workspaceConfigBody)
	v := newInstance(core.Env{ConfigStateDir: func() string { return dir }}, RegionCN).(*adapter)
	v.baseURL = base
	cred := &core.Credential{Native: &Credential{Region: RegionCN, AccessToken: "t", UserID: "u3"}}

	models, err := v.ModelsForAuth(context.Background(), cred)
	if err != nil {
		t.Fatalf("ModelsForAuth: %v", err)
	}
	seen := map[string]int{}
	for _, model := range models {
		seen[model.ID]++
	}
	for _, want := range []string{
		"minimax-m3.1-flash", "minimax-m3.1-flash-thinking", "minimax-m4", "minimax-m4-thinking",
	} {
		if seen[want] != 1 {
			t.Fatalf("model %q count = %d (models = %+v)", want, seen[want], models)
		}
	}
	if len(models) != 4 {
		t.Fatalf("models = %+v; expected only current upstream models", models)
	}
	// 工作区新增模型要带完整元数据：输出上限/工具能力不能是 0/false。
	for _, model := range models {
		if model.ID != "minimax-m4" {
			continue
		}
		if model.MaxCompletionTokens != core.DefaultMaxOutputTokens || model.ContextLength != 1000000 {
			t.Fatalf("workspace model metadata = %+v", model)
		}
		if !core.ModelSupportsTools(model) {
			t.Fatalf("workspace model must keep tool support: %+v", model)
		}
		return
	}
	t.Fatal("minimax-m4 missing from merged catalog")
}

func hasModelID(models []pluginapi.ModelInfo, id string) bool {
	for _, model := range models {
		if model.ID == id {
			return true
		}
	}
	return false
}

// 普通读取支持协议默认入口和离线快照，强制刷新另测。
func TestModelsForAuthFallsBackToStatic(t *testing.T) {
	dir := t.TempDir()
	base, _ := stubWorkspaceHost(t, http.StatusInternalServerError, `{}`)
	v := newInstance(core.Env{ConfigStateDir: func() string { return dir }}, RegionCN).(*adapter)
	v.baseURL = base
	cred := &core.Credential{Native: &Credential{Region: RegionCN, AccessToken: "t", UserID: "u4"}}
	for _, c := range []*core.Credential{cred, {}} {
		models, err := v.ModelsForAuth(context.Background(), c)
		if err != nil || len(models) != 1 || !hasModelID(models, "minimax-agent") {
			t.Errorf("无快照时只应返回协议默认入口：%+v, %v", models, err)
		}
	}
	catalog.ForStateDir(dir).Save(catalogVendor, []Model{{ID: "cached", UpstreamModel: "Cached"}})
	models, err := v.ModelsForAuth(context.Background(), cred)
	if err != nil || !hasModelID(models, "cached") || !hasModelID(models, "minimax-agent") {
		t.Fatalf("未回退到账号目录快照：%+v, %v", models, err)
	}
	models, err = v.StaticModels(context.Background())
	if err != nil || !hasModelID(models, "cached") {
		t.Fatalf("静态注册未恢复快照：%+v, %v", models, err)
	}
}

func TestRefreshModelsFetchesLiveWorkspaceAndReplacesAccountCache(t *testing.T) {
	base, hits := stubWorkspaceHost(t, http.StatusOK, workspaceConfigBody)
	dir := t.TempDir()
	v := newRefreshAdapter(t, base, dir)
	native := &Credential{Region: RegionCN, AccessToken: "token", UserID: "refresh-user"}
	v.workspace.replace(native, base, []workspaceModel{{ModelID: "minimax-retired"}})
	models, err := v.RefreshModels(context.Background())
	if err != nil {
		t.Fatalf("RefreshModels: %v", err)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream /config hits = %d, want 1", got)
	}
	byID := make(map[string]pluginapi.ModelInfo, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}
	if _, ok := byID["minimax-retired"]; ok {
		t.Fatalf("retired model retained: %+v", byID)
	}
	for _, id := range []string{"minimax-m3.1-flash", "minimax-m3.1-flash-thinking", "minimax-m4", "minimax-m4-thinking"} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("refreshed model %q missing", id)
		}
	}
	if len(models) != 4 {
		t.Fatalf("refreshed models = %+v", models)
	}
	if models := v.workspace.models(context.Background(), native, base); len(models) != 2 || models[0].ModelID == "minimax-retired" {
		t.Fatalf("forced refresh did not warm account workspace cache: %+v", models)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream /config hits after cached read = %d, want 1", got)
	}
	if model, found := findModel(catalog.ForStateDir(dir), "minimax-m4-thinking"); !found || model.UpstreamModel != "MiniMax-M4" || model.Variant != "thinking" {
		t.Fatalf("强刷后未保存最新工作区的思考变体：%+v", model)
	}
}

func newRefreshAdapter(t *testing.T, base, dir string) *adapter {
	t.Helper()
	env := core.Env{
		Host:           refreshCredentialHost{raw: []byte(`{"access_token":"token","refresh_token":"refresh","user_id":"refresh-user","region":"cn"}`)},
		Registry:       core.NewRegistry(),
		ConfigStateDir: func() string { return dir },
	}
	v := newInstance(env, RegionCN).(*adapter)
	v.baseURL = base
	if err := env.Registry.Register(v); err != nil {
		t.Fatalf("register vendor: %v", err)
	}
	return v
}

func TestRefreshModelsRejectsUnavailableUpstreamAndMissingCredentials(t *testing.T) {
	base, hits := stubWorkspaceHost(t, http.StatusInternalServerError, `{}`)
	dir := t.TempDir()
	catalog.ForStateDir(dir).Save(catalogVendor, []Model{{ID: "cached", UpstreamModel: "Cached"}})
	v := newRefreshAdapter(t, base, dir)
	models, err := v.RefreshModels(context.Background())
	if err == nil || len(models) != 0 || atomic.LoadInt32(hits) != 1 {
		t.Fatalf("RefreshModels = %+v, %v; want upstream error and no fallback catalog", models, err)
	}
	v2 := newInstance(core.Env{}, RegionCN).(*adapter)
	models, err = v2.RefreshModels(context.Background())
	if err == nil || len(models) != 0 {
		t.Fatalf("RefreshModels without native = %+v, %v; want error and no fallback catalog", models, err)
	}
}
