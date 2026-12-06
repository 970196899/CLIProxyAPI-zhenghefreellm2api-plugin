package zcode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/internal/catalog"
	"freetier2api-plugin/internal/hostbridge"
)

func TestPartialDiscoveryPreservesCompleteSnapshot(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = catalog.WithStore(ctx, catalog.ForStateDir(dir))
	phase := 0
	var configHits, providerHits atomic.Int32
	hostbridge.Configure(func(_ string, method string, payload any) (json.RawMessage, error) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		var req struct {
			Method string `json:"method"`
			URL    string `json:"url"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		if method != pluginabi.MethodHostHTTPDo || req.Method != "GET" {
			return nil, fmt.Errorf("unexpected request %s %s", method, raw)
		}
		status, body := 200, ""
		switch req.URL {
		case ZCodeOrigin + PathClientConfigs + "?app_version=" + ClientAppVersion:
			configHits.Add(1)
			body = `{"data":{"builtinModels":[{"modelId":"GLM-5.3","name":"GLM-5.3"}],"configs":{"builtin_provider_config_json":"https://cdn-fixture.invalid/models.json"}}}`
			if phase == 4 {
				status, body = 503, `{}`
			}
		case "https://cdn-fixture.invalid/models.json":
			providerHits.Add(1)
			body = `{"config":{"providerConfigRules":{"templateRules":[{"config":{"access":{"type":"zhipu-coding-plan-api-key"},"builtinModelIds":["GLM-5.4"]}}]}}}`
			if phase == 1 {
				status, body = 503, `{}`
			}
			if phase == 2 {
				body = `{broken`
			}
			if phase == 3 {
				body = `{"config":{"providerConfigRules":{"templateRules":"unavailable"}}}`
			}
		default:
			return nil, fmt.Errorf("unexpected URL %s", req.URL)
		}
		return json.Marshal(map[string]any{"StatusCode": status, "Body": []byte(body)})
	})
	t.Cleanup(func() { hostbridge.Configure(nil) })
	models, err := FetchModels(ctx)
	if err != nil || len(models) != 2 {
		t.Fatalf("complete catalog = %+v / %v", models, err)
	}
	path := filepath.Join(dir, "models", "zcode.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	phase = 1
	models, err = FetchModels(ctx)
	if err != nil || len(models) != 1 || models[0].ID != "GLM-5.3" {
		t.Fatalf("partial live catalog = %+v / %v", models, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(original) {
		t.Error("partial failure replaced complete snapshot")
	}
	phase = 2
	models, err = FetchModels(ctx)
	if err != nil || len(models) != 1 {
		t.Fatalf("malformed provider catalog = %+v / %v", models, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(original) {
		t.Error("malformed provider replaced complete snapshot")
	}
	phase = 3
	models, err = FetchModels(ctx)
	if err != nil || len(models) != 1 {
		t.Fatalf("type-mismatched provider catalog = %+v / %v", models, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(original) {
		t.Error("type-mismatched provider replaced complete snapshot")
	}
	phase = 4
	models, err = FetchModels(ctx)
	if err != nil || len(models) != 2 {
		t.Fatalf("offline catalog = %+v / %v; want complete snapshot", models, err)
	}
	if configHits.Load() != 5 || providerHits.Load() != 4 {
		t.Fatalf("request hits config=%d provider=%d", configHits.Load(), providerHits.Load())
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(original) {
		t.Fatal("offline discovery changed snapshot")
	}
}

func TestParseConfigModels(t *testing.T) {
	body := []byte(`{"code":0,"data":{"builtinModels":[
		{"modelId":"GLM-5.3","name":"GLM-5.3","contextWindow":1000000,"maxCompletionTokens":128000,
		 "reasoning":{"levels":{"low":{},"high":{}}}},
		{"modelId":"GLM-5.3-Flash","name":"GLM-5.3-Flash","contextWindow":1000000,"maxCompletionTokens":128000,
		 "capabilities":{"vision":true}}
	]}}`)
	models := parseConfigModels(body)
	if len(models) != 2 {
		t.Fatalf("models = %d, want 2", len(models))
	}
	if models[0].ID != "GLM-5.3" || !models[0].IsReasoning {
		t.Fatalf("unexpected first model: %+v", models[0])
	}
	if !models[1].SupportsImages {
		t.Fatalf("GLM-5.3-Flash 应支持图片: %+v", models[1])
	}
	if models[0].ContextWindow != 1000000 || models[0].MaxTokens != 128000 {
		t.Fatalf("元数据未解析: %+v", models[0])
	}
}

// TestMergeProviderModelsAddsNewIDs 锁定「两处清单取并集」：
// client/configs 没列的 ID 要从 CDN provider 配置里补进来。
func TestMergeProviderModelsAddsNewIDs(t *testing.T) {
	base := []Model{{ID: "GLM-5.3", Name: "GLM-5.3", ContextWindow: 1000000, MaxTokens: 128000, SupportsTools: true}}
	provider := []byte(`{"config":{
		"providerConfigRules":{
			"templateRules":[
				{"config":{"access":{"type":"zhipu-coding-plan-api-key"},"builtinModelIds":["GLM-5.4","GLM-5.3"]}},
				{"config":{"access":{"type":"api-key"},"builtinModelIds":["openai/gpt-6-astra"]}}
			],
			"providerRules":[{"config":{"access":{"type":"zhipu-coding-plan-api-key"},"builtinModelIds":["GLM-5.4","GLM-5.3-Flash"]}}]
		},
		"modelConfigRules":{"modelRules":[{"config":{
			"properties":{"contextWindow":1000000},
			"optionSpecs":{"maxOutputTokens":{"max":128000}}
		}}]}
	}}`)
	models, complete := mergeProviderModels(base, provider)
	if !complete {
		t.Fatal("valid provider catalog must decode completely")
	}
	ids := map[string]Model{}
	for _, model := range models {
		ids[model.ID] = model
	}
	// 非本渠道套餐模板（api-key 那条）必须被跳过，否则会注册出调不通的模型。
	if len(models) != 3 {
		t.Fatalf("models = %+v, want 3（去重后、仅套餐模板）", models)
	}
	for _, model := range models {
		if model.ID == "openai/gpt-6-astra" {
			t.Fatalf("非套餐模板的模型不该并入: %+v", models)
		}
	}
	glm54, ok := ids["GLM-5.4"]
	if !ok {
		t.Fatalf("GLM-5.4 未并入: %+v", models)
	}
	if glm54.ContextWindow != 1000000 || glm54.MaxTokens != 128000 || !glm54.SupportsTools {
		t.Fatalf("通用规则元数据未应用: %+v", glm54)
	}
	// 已存在的条目保留 client/configs 的元数据，不被覆盖。
	if ids["GLM-5.3"].Name != "GLM-5.3" {
		t.Fatalf("已有条目被覆盖: %+v", ids["GLM-5.3"])
	}
}

// TestParseProviderConfigURL 验证能从 configs 里取出 provider 配置地址。
func TestParseProviderConfigURL(t *testing.T) {
	body := []byte(`{"data":{"configs":{"builtin_provider_config_json":"https://cdn.example/p.json"}}}`)
	if got := parseProviderConfigURL(body); got != "https://cdn.example/p.json" {
		t.Fatalf("url = %q", got)
	}
	if got := parseProviderConfigURL([]byte(`{}`)); got != "" {
		t.Fatalf("缺失时应为空，实际 %q", got)
	}
}
