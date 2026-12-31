package tests

// 本文件锁定管理页「刷新即取数」的两条韧性约束。
//
// 真实事故：Trae 国内版的「剩余 / 总额」与模型列表时有时无。根因不是上游
// 限流（直连上游 200/0.5s），而是两处生命周期绑错了对象：
//
//  1. 额度批量查询挂在管理 RPC 的 context 上。页面刷新会让宿主取消这次 RPC，
//     整轮查询半途而废，一个账号都没写进缓存，账号表于是停在「查询中…」。
//  2. 模型清单缓存只在 static 探测与手动刷新时写入。插件重载后若探测未跑完，
//     控制台就整家供应商缺模型；而前端只在「合计为 0」时才自动刷新。
//
// 对应修复：额度查询改到后台作用域（单轮 singleflight），模型列表在缓存为
// 空时按供应商后台补探测（singleflight + 冷却），页面轮询更新结果。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/app"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

const wbMeterOK = `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"PackageName":"fixture","CapacitySize":10,"CapacityRemain":7}]}}}}`

// 返回宿主实际 HTTP 状态，或管理端结果中可观察到的业务结论。
func wbFetchQuota(t *testing.T, route string) int {
	t.Helper()
	if route == "host" {
		data, err := testApp.HandleMethod(pluginabi.MethodQuotaFetch, mustMarshal(pluginapi.QuotaFetchRequest{AuthIndex: "fixture-index"}))
		var pe *core.PluginError
		if errors.As(err, &pe) {
			return pe.HTTPStatus
		}
		var env struct {
			OK     bool
			Result pluginapi.QuotaFetchResponse
		}
		if err == nil && json.Unmarshal(data, &env) == nil && env.OK && len(env.Result.Summary) >= 2 && env.Result.Summary[0].Value == 7 {
			return 200
		}
		t.Error("宿主额度响应缺失或不完整")
		return 0
	}
	response := managementCallWithBody(t, "POST", "/quotas", map[string]any{"account_ids": []string{"fixture-index"}})
	var doc struct {
		Results []struct {
			OK, Stale bool
			Remain    float64
			Message   string
		}
	}
	if response.StatusCode != 200 || json.Unmarshal(response.Body, &doc) != nil || len(doc.Results) != 1 {
		t.Error("管理端额度响应不完整")
		return 0
	}
	res := doc.Results[0]
	if res.OK && !res.Stale && res.Remain == 7 {
		return 200
	}
	if !res.OK && !res.Stale {
		switch {
		case strings.Contains(res.Message, "[401]") || strings.Contains(res.Message, "HTTP 401 "):
			return 401
		case strings.Contains(res.Message, "hard_credit [402/14018]") || strings.Contains(res.Message, "hard_credit [200/14018]"):
			return 402
		case strings.Contains(res.Message, "Forbidden"):
			return 403
		}
	}
	return 0
}

func TestWBQuotaRPC401(t *testing.T) {
	for _, route := range []string{"host", "management"} {
		for _, tc := range []struct {
			mode                     string
			status, queries, refresh int
		}{
			{"bridge", 200, 2, 1}, {"native", 200, 2, 1}, {"sameAccess", 401, 1, 1}, {"expiryOnly", 401, 1, 1},
			{"failed", 401, 1, 1}, {"success", 200, 1, 0}, {"forbidden", 403, 1, 0}, {"credit", 402, 1, 0}, {"creditString", 402, 1, 0},
		} {
			t.Run(route+"/"+tc.mode, func(t *testing.T) {
				h, _ := wbRenewalFixture(t, personalCredentialJSON("cn", "quota"))
				var queries, refresh, saves atomic.Int32
				hostbridge.Configure(func(cb, method string, payload any) (json.RawMessage, error) {
					if method == pluginabi.MethodHostAuthSave {
						if saves.Add(1) > 1 {
							panic("重复热更新")
						}
						// 宿主未更新，get 仍是原件，磁盘单独可写。
						return nil, errors.New("模拟热更新失败")
					}
					if method != pluginabi.MethodHostHTTPDo {
						return h.call(cb, method, payload)
					}
					var req struct {
						URL     string
						Headers http.Header
					}
					if err := json.Unmarshal(mustMarshal(payload), &req); err != nil {
						return nil, err
					}
					status, body := 200, wbMeterOK
					switch {
					case strings.HasSuffix(req.URL, "/auth/token/refresh"):
						if refresh.Add(1) > 1 {
							panic("重复续期")
						}
						body = `{"accessToken":"new","refreshToken":"rn"}`
						switch tc.mode {
						case "sameAccess":
							body = `{"accessToken":"at-quota","refreshToken":"rn"}`
						case "expiryOnly":
							body = `{"accessToken":"at-quota","expiresIn":90}`
						case "failed":
							status, body = 401, `{"code":12153}`
						}
					case strings.HasSuffix(req.URL, "/get-user-resource"):
						n := queries.Add(1)
						if n > 2 {
							panic("多余重查")
						}
						if n == 1 {
							if req.Headers.Get("Authorization") != "Bearer at-quota" {
								t.Error("首次凭证错误")
							}
							switch tc.mode {
							case "success":
							case "forbidden":
								return nil, errors.New("host_call_failed: Forbidden")
							case "credit":
								body = `{"code":14018}`
							case "creditString":
								body = `{"error":{"code":"14018"}}`
							case "native":
								status, body = 401, `{}`
							default:
								return nil, errors.New("host_call_failed: Unauthorized")
							}
						} else if req.Headers.Get("Authorization") != "Bearer new" {
							t.Error("重查未用本轮新值")
						}
					default:
						panic("非预期业务请求")
					}
					return json.Marshal(map[string]any{"StatusCode": status, "Body": []byte(body)})
				})
				got := wbFetchQuota(t, route)
				wantSaves := tc.refresh
				if tc.mode == "failed" {
					wantSaves = 0
				}
				if got != tc.status || int(queries.Load()) != tc.queries || int(refresh.Load()) != tc.refresh || int(saves.Load()) != wantSaves {
					t.Errorf("结果/查询/续期/保存=%d/%d/%d/%d，期望 %d/%d/%d/%d", got, queries.Load(), refresh.Load(), saves.Load(), tc.status, tc.queries, tc.refresh, wantSaves)
				}
			})
		}
	}
}

func TestWBQuotaJoinsRefresh(t *testing.T) {
	for _, first := range []string{"host", "manual"} {
		for _, route := range []string{"host", "management"} {
			t.Run(first+"/"+route, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					raw := personalCredentialJSON("cn", "waiting")
					h, _ := wbRenewalFixture(t, raw)
					ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
					defer cancel()
					release := make(chan struct{})
					var queries, exchanges, saves atomic.Int32
					hostbridge.Configure(func(cb, method string, payload any) (json.RawMessage, error) {
						if method == pluginabi.MethodHostAuthSave {
							if saves.Add(1) > 1 {
								panic("多余保存")
							}
							return json.RawMessage(`{}`), nil
						}
						if method != pluginabi.MethodHostHTTPDo {
							return h.call(cb, method, payload)
						}
						var req struct {
							URL     string
							Headers http.Header
						}
						if err := json.Unmarshal(mustMarshal(payload), &req); err != nil {
							return nil, err
						}
						status, body := 200, wbMeterOK
						switch {
						case strings.HasSuffix(req.URL, "/auth/token/refresh"):
							if exchanges.Add(1) > 2 {
								panic("多余续期")
							}
							select {
							case <-release:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
							body = `{"accessToken":"new","refreshToken":"rn"}`
						case strings.HasSuffix(req.URL, "/get-user-resource"):
							n := queries.Add(1)
							if n > 2 {
								panic("多余查询")
							}
							want := "Bearer new"
							if n == 1 {
								status, body, want = 401, `{}`, "Bearer at-waiting"
							}
							if req.Headers.Get("Authorization") != want {
								t.Error("使用了错误的访问令牌")
							}
						default:
							panic("意外业务请求")
						}
						return json.Marshal(map[string]any{"StatusCode": status, "Body": []byte(body)})
					})
					leader, quota := make(chan bool, 1), make(chan int, 1)
					go func() {
						if first == "host" {
							_, err := testApp.HandleMethod(pluginabi.MethodAuthRefresh, mustMarshal(pluginapi.AuthRefreshRequest{AuthID: "fixture-index", StorageJSON: []byte(raw)}))
							leader <- err == nil
						} else {
							resp := managementCall(t, "POST", "/keepalive")
							var reply struct{ OK bool }
							leader <- json.Unmarshal(resp.Body, &reply) == nil && reply.OK
						}
					}()
					synctest.Wait()
					go func() { quota <- wbFetchQuota(t, route) }()
					synctest.Wait()
					if exchanges.Load() != 1 || queries.Load() != 1 || len(quota) != 0 {
						t.Error("额度未等待首发续期")
					}
					close(release)
					synctest.Wait()
					wantSaves := int32(0)
					if first == "manual" {
						wantSaves = 1
					}
					if len(leader) != 1 || !<-leader || len(quota) != 1 || <-quota != 200 || exchanges.Load() != 1 || queries.Load() != 2 || saves.Load() != wantSaves {
						t.Errorf("续期/查询/写入=%d/%d/%d", exchanges.Load(), queries.Load(), saves.Load())
					}
				})
			})
		}
	}
}

// traeQuotaFixture 是 Trae 额度接口的最小响应（product_type=2 为积分包）。
const traeQuotaFixture = `{"user_entitlement_pack_list":[
 {"entitlement_base_info":{"product_type":2,"quota":{"credits_limit":4000}},"usage":{"credits_amount":1.5}}
]}`

// addTraeAccount 注册一个 Trae 国内版账号，额度接口由假宿主应答。
func addTraeAccount(t *testing.T, host *fakeHost) {
	t.Helper()
	host.addAccount("1", "traecn-test.json",
		`{"vendor":"traecn","region":"cn","access_token":"test-access-token","uid":"2487573687317868"}`)
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "pay/ide_user_ent_usage") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Header: map[string][]string{"Content-Type": {"application/json"}},
				Body:   traeQuotaFixture,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})
}

// TestQuotaRunSurvivesManagementCancel 验证额度查询不随管理 RPC 取消而中断。
//
// 管理上下文被取消后，后台那一轮必须继续跑完并写缓存，下一次 /status 就能
// 拿到额度结果，而不是重新回到「查询中…」。
func TestQuotaRunSurvivesManagementCancel(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	addTraeAccount(t, host)

	// 被取消的 RPC：宿主取消时会直接关掉请求上下文。
	resp := managementCallWithCancel(t, "POST", "/quotas")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/quotas = %d: %s", resp.StatusCode, resp.Body)
	}

	// 后台轮次仍在跑：等缓存出现后，/status 必须带额度结果。
	if !waitFor(t, 5*time.Second, func() bool {
		accounts := statusAccounts(t)
		return len(accounts) == 1 && accounts[0].Quota != nil
	}) {
		t.Fatal("quota batch must finish in the background even when the management RPC is cancelled")
	}
	accounts := statusAccounts(t)
	if !accounts[0].Quota.OK {
		t.Fatalf("trae quota should succeed, got %+v", accounts[0].Quota)
	}
}

// TestConcurrentQuotaRequestsShareOneRun 验证 singleflight：在本轮尚未结束时
// 连续刷新页面（宿主收到多个 /quotas）不会把同一批账号重复打向上游。
func TestConcurrentQuotaRequestsShareOneRun(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	host.addAccount("1", "traecn-test.json",
		`{"vendor":"traecn","region":"cn","access_token":"test-access-token","uid":"2487573687317868"}`)
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "pay/ide_user_ent_usage") {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return fakeUpstreamResponse{Status: http.StatusOK, Body: traeQuotaFixture}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	done := make(chan struct{}, 4)
	go func() { managementCall(t, "POST", "/quotas"); done <- struct{}{} }()
	<-started // 第一轮已进入上游，后续请求应等待同一轮
	for i := 0; i < 3; i++ {
		go func() { managementCall(t, "POST", "/quotas"); done <- struct{}{} }()
	}
	time.Sleep(50 * time.Millisecond) // 让后三个请求拿到同一个进行中的轮次
	close(release)
	for i := 0; i < 4; i++ {
		<-done
	}
	if calls := host.UpstreamCalls(); calls != 1 {
		t.Fatalf("quota upstream calls = %d, want 1 (singleflight)", calls)
	}
}

// TestConsoleModelsProbeWhenCacheEmpty 验证控制台在缓存为空时补探测。
//
// 场景：插件刚重载，宿主还没跑 static 探测，但凭证已加载（active）。此时
// /models 必须主动探测一次把模型列出来，而不是整家供应商缺模型。
func TestConsoleModelsProbeWhenCacheEmpty(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "/v3/config") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"models":[{"id":"glm-5.2","name":"GLM-5.2"}]}}`,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	var payload struct {
		Models []struct {
			ID       string `json:"id"`
			VendorID string `json:"vendor_id"`
		} `json:"models"`
		PendingProbes int `json:"pending_probes"`
	}
	if !waitFor(t, 5*time.Second, func() bool {
		resp := managementCall(t, "GET", "/models")
		if resp.StatusCode != http.StatusOK || json.Unmarshal(resp.Body, &payload) != nil {
			return false
		}
		for _, model := range payload.Models {
			if model.ID == "glm-5.2" {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("console models must include the probed vendor models, got %+v (pending=%d)",
			payload.Models, payload.PendingProbes)
	}
}

// TestModelsForAuthFillsConsoleCache 验证 model.for_auth 顺手写入控制台缓存。
//
// 宿主加载凭证走的就是这条 RPC；写入后控制台即便不做补探测也能读到清单。
func TestModelsForAuthFillsConsoleCache(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "/v3/config") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"models":[{"id":"for-auth-only","name":"For Auth"}]}}`,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	callMethod(t, pluginabi.MethodModelForAuth, pluginapi.AuthModelRequest{AuthID: "1"})

	models := testApp.RegisteredModels("workbuddycn")
	var found bool
	for _, model := range models {
		if model.ID == "for-auth-only" {
			found = true
		}
	}
	if !found {
		t.Fatalf("model.for_auth must fill the console cache, got %+v", models)
	}
}

// managementCallWithCancel 发起一次管理调用，并模拟宿主在请求发出后立即取消。
func managementCallWithCancel(t *testing.T, method, path string) pluginapi.ManagementResponse {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw, errHandle := testApp.HandleMethod(pluginabi.MethodManagementHandle, mustMarshal(pluginapi.ManagementRequest{
		Method: method,
		Path:   "/v0/management/plugins/zhenghefreellm" + path,
		Headers: http.Header{
			"X-Host-Callback-Id": []string{testCallbackID},
		},
		Context: ctx,
	}))
	if errHandle != nil {
		t.Fatalf("%s %s: %v", method, path, errHandle)
	}
	var env abiEnvelope
	if errUnmarshal := json.Unmarshal(raw, &env); errUnmarshal != nil {
		t.Fatalf("decode envelope: %v", errUnmarshal)
	}
	var resp pluginapi.ManagementResponse
	if errUnmarshal := json.Unmarshal(env.Result, &resp); errUnmarshal != nil {
		t.Fatalf("decode management response: %v (raw=%s)", errUnmarshal, env.Result)
	}
	return resp
}

// TestForAuthFailureDoesNotWipeModelCache 复现模型清单偶发消失的事故。
//
// 供应商在探测失败时按契约返回空清单（让宿主淘汰坏凭证）。若这条路径把空
// 清单写进控制台缓存，一次瞬时 401 就会让整家供应商的模型消失，且要等下一轮
// 探测成功才回来。期望：宿主拿到的仍是空清单，但控制台缓存保持原样。
//
// 用 AutoClaw 国际版而非 WorkBuddy 复现：前者每次 model.for_auth 都真打上游
// （WorkBuddy 有 1 小时目录缓存，第二次不会失败）。
func TestForAuthFailureDoesNotWipeModelCache(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "autoclawglobal-oc_test.json", `{"vendor":"autoclawglobal","access_token":"sk-test-autoclaw","label":"zen-test"}`)

	failing := false
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if !strings.Contains(url, "autoclaw-model-config") {
			return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
		}
		if failing {
			return fakeUpstreamResponse{Status: http.StatusUnauthorized, Body: `{"error":{"message":"Invalid credential"}}`}
		}
		return fakeUpstreamResponse{
			Status: http.StatusOK,
			Body:   `{"data":{"models":[{"id":"kept-model-free"},{"id":"other-model"}]}}`,
		}
	})

	// 先成功一次，写入控制台缓存。
	callMethod(t, pluginabi.MethodModelForAuth, pluginapi.AuthModelRequest{AuthID: "1"})
	if len(testApp.RegisteredModels("autoclawglobal")) == 0 {
		t.Fatal("first for_auth call must populate the console cache")
	}

	// 再让上游失败：宿主响应仍为空（契约不变），但缓存不能被清空。
	failing = true
	raw := callMethod(t, pluginabi.MethodModelForAuth, pluginapi.AuthModelRequest{AuthID: "1"})
	var resp pluginapi.ModelResponse
	if errUnmarshal := json.Unmarshal(raw, &resp); errUnmarshal != nil {
		t.Fatalf("decode model response: %v", errUnmarshal)
	}
	if len(resp.Models) != 0 {
		t.Fatalf("host must still receive an empty list for a failing credential, got %d", len(resp.Models))
	}
	models := testApp.RegisteredModels("autoclawglobal")
	if len(models) == 0 || models[0].ID != "kept-model-free" {
		t.Fatalf("console cache must survive a failed probe, got %+v", models)
	}
}

// TestRefreshZeroDoesNotWipeCache 验证上游返回空清单时不清空既有缓存。
func TestRefreshZeroDoesNotWipeCache(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))

	returnEmpty := false
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if !strings.Contains(url, "/v3/config") {
			return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
		}
		if returnEmpty {
			return fakeUpstreamResponse{Status: http.StatusOK, Body: `{"code":0,"data":{"models":[]}}`}
		}
		return fakeUpstreamResponse{
			Status: http.StatusOK,
			Body:   `{"code":0,"data":{"models":[{"id":"kept-model","name":"Kept"}]}}`,
		}
	})

	managementCall(t, "POST", "/models/refresh")
	if len(testApp.RegisteredModels("workbuddycn")) == 0 {
		t.Fatal("refresh must populate the cache")
	}

	returnEmpty = true
	managementCall(t, "POST", "/models/refresh")
	if models := testApp.RegisteredModels("workbuddycn"); len(models) == 0 || models[0].ID != "kept-model" {
		t.Fatalf("an empty upstream list must not wipe the cache, got %+v", models)
	}
}

// TestModelCachePersistsToState 验证探测成功后清单落盘，插件重载可回灌。
func TestModelCachePersistsToState(t *testing.T) {
	host := installFakeHost(t)
	cfg := setupTestPlugin(t)
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "/v3/config") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"models":[{"id":"persisted-model","name":"Persisted"}]}}`,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	callMethod(t, pluginabi.MethodModelForAuth, pluginapi.AuthModelRequest{AuthID: "1"})

	statePath := filepath.Join(cfg.StateDir, "state.json")
	persisted := waitFor(t, 5*time.Second, func() bool {
		raw, errRead := os.ReadFile(statePath)
		return errRead == nil && strings.Contains(string(raw), "persisted-model")
	})
	if !persisted {
		t.Fatalf("model list must be persisted to %s after a successful probe", statePath)
	}
}

// TestUnavailableCredentialStillServesConsole 复现「模型偶发消失 + 额度永远查询中」。
//
// 事故链：上游限流（WorkBuddy code:6004）或超时后，宿主路由层把凭证标成
// unavailable（临时冷却，稍后自动恢复）。插件若把它当成「没有凭证」：
//   - 模型列表整家消失（ActiveVendorSet 不再包含该供应商）；
//   - 额度批量查询跳过该账号 → 没有结果 → 页面永远停在「查询中…」。
//
// 用 AutoClaw 国际版而非 Trae 验证模型侧：它没有 ConsoleModelProvider，
// 控制台列表直接来自 Catalog 缓存，能干净地反映「这家有没有被跳过」。
func TestUnavailableCredentialStillServesConsole(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "autoclawglobal-oc_test.json", `{"vendor":"autoclawglobal","access_token":"sk-test-autoclaw","label":"zen-test"}`)
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "autoclaw-model-config") {
			return fakeUpstreamResponse{Status: http.StatusOK, Body: `{"data":{"models":[{"id":"kept-model-free"}]}}`}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})
	// 宿主因上游限流给它打上临时冷却。
	host.MarkUnavailable("autoclawglobal-oc_test.json", true)

	var payload struct {
		Models []struct {
			VendorID string `json:"vendor_id"`
		} `json:"models"`
	}
	if !waitFor(t, 5*time.Second, func() bool {
		models := managementCall(t, "GET", "/models")
		if json.Unmarshal(models.Body, &payload) != nil {
			return false
		}
		for _, model := range payload.Models {
			if model.VendorID == "autoclawglobal" {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("a temporarily unavailable credential must not drop its vendor from the model list: %s",
			mustMarshal(payload.Models))
	}
}

// TestUnavailableCredentialStillQueried 锁定账号概览的额度列。
//
// 与模型列表同一个根因：额度批量查询复用 pool.Load 的凭证过滤，把宿主的
// 临时冷却当成「没有凭证」后整批跳过，账号行拿不到任何结果，页面于是永远
// 停在「查询中…」。凭证只是被限流，额度接口本身是能查的。
func TestUnavailableCredentialStillQueried(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	addTraeAccount(t, host)
	host.MarkUnavailable("traecn-test.json", true)

	if resp := managementCall(t, "POST", "/quotas"); resp.StatusCode != http.StatusOK {
		t.Fatalf("/quotas = %d: %s", resp.StatusCode, resp.Body)
	}
	if !waitFor(t, 5*time.Second, func() bool {
		for _, account := range statusAccounts(t) {
			if account.Quota != nil && account.Quota.OK {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("a temporarily unavailable credential must still yield quota, got %+v", statusAccounts(t))
	}
}

// TestCooldownWithFailingUpstreamKeepsConsole 覆盖冷却的真正形态。
//
// 凭证被标成 unavailable 的原因通常就是上游正在失败（限流、超时）。此时：
//   - 额度查询会失败，但**必须缓存成 ok=false**，页面显示「-- / --」而不是
//     永远停在「查询中…」——「查过但失败」与「还没查」是两种状态；
//   - 模型探测同样失败，但**已缓存的清单必须保留**，不能让整家供应商消失。
//
// 两个断言分别用两家供应商：AutoClaw 国际版有模型接口但没有额度接口，用它
// 验证缓存保留；Trae 有额度接口，用它验证失败结果被缓存（用 AutoClaw 测
// 额度会走「不支持」分支，等于没测到冷却）。
func TestCooldownWithFailingUpstreamKeepsConsole(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "autoclawglobal-oc_test.json", `{"vendor":"autoclawglobal","access_token":"sk-test-autoclaw","label":"zen-test"}`)
	host.addAccount("2", "traecn-test.json",
		`{"vendor":"traecn","region":"cn","access_token":"test-access-token","uid":"2487573687317868"}`)

	healthy := true
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if !healthy {
			return fakeUpstreamResponse{Status: http.StatusTooManyRequests, Body: `{"error":{"message":"rate limited"}}`}
		}
		if strings.Contains(url, "autoclaw-model-config") {
			return fakeUpstreamResponse{Status: http.StatusOK, Body: `{"data":{"models":[{"id":"kept-model-free"}]}}`}
		}
		if strings.Contains(url, "pay/ide_user_ent_usage") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Header: map[string][]string{"Content-Type": {"application/json"}},
				Body:   traeQuotaFixture,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	// 先成功一次，把模型清单写进缓存。
	if !waitFor(t, 5*time.Second, func() bool {
		models := managementCall(t, "GET", "/models")
		return strings.Contains(string(models.Body), "kept-model-free")
	}) {
		t.Fatal("initial model probe did not populate the catalog")
	}

	// 上游开始失败，宿主同时打上临时冷却。
	healthy = false
	host.MarkUnavailable("autoclawglobal-oc_test.json", true)
	host.MarkUnavailable("traecn-test.json", true)

	// 模型：已缓存的清单必须保留。
	models := managementCall(t, "GET", "/models")
	if !strings.Contains(string(models.Body), "kept-model-free") {
		t.Fatalf("cached models must survive a failing probe during cooldown: %s", models.Body)
	}

	// 额度：失败也必须留下一条「已确定」的结果，而不是继续「查询中」。
	managementCall(t, "POST", "/quotas")
	var traeQuota *struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}
	if !waitFor(t, 5*time.Second, func() bool {
		for _, account := range statusAccounts(t) {
			if account.VendorID == "traecn" && account.Quota != nil {
				traeQuota = account.Quota
				return true
			}
		}
		return false
	}) {
		t.Fatal("a failed quota query must still be cached; otherwise the console shows「查询中…」forever")
	}
	if traeQuota.OK {
		t.Fatalf("quota must report failure during cooldown, got %+v", traeQuota)
	}
	if traeQuota.Message == "" {
		t.Fatal("a failed quota must carry the upstream reason so the console can explain it")
	}
}

// TestDisabledCredentialSkipsQuota 锁住另一半边界：用户显式禁用仍然生效。
//
// /status 会列出禁用账号（页面要能显示并允许重新启用），所以断言落在
// 「额度没有被查询」上，而不是「账号不在列表里」。
func TestDisabledCredentialSkipsQuota(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	addTraeAccount(t, host)
	host.MarkDisabled("traecn-test.json", true)

	managementCall(t, "POST", "/quotas")
	time.Sleep(200 * time.Millisecond) // 给后台轮次一个窗口，确认它确实没有查询
	for _, account := range statusAccounts(t) {
		if account.Quota != nil {
			t.Fatalf("a disabled credential must not be queried for quota, got %+v", account.Quota)
		}
	}
}

// restartWithModelCache 先刷盘再重建实例。回灌的目录没有探测时间，首次 GET 应补探测。
func restartWithModelCache(t *testing.T, stateDir string) {
	t.Helper()
	testApp.StopBackgroundWork()
	cfg := setupTestPlugin(t, func(cfg *app.Config) { cfg.StateDir = stateDir })
	testApp.ApplyModelCatalog(cfg)
	if len(testApp.RegisteredModels("workbuddycn")) == 0 {
		t.Fatal("重启后未恢复已落盘的 WorkBuddy 目录")
	}
}

// TestModelsRefreshDropsRemovedModelsAndGetModelsReprobes 验证：
//   - POST /models/refresh 直连上游拿到最新模型；
//   - GET /models 复用新鲜目录，重启后自动补探测并移除下线模型；
//   - 上游 500 故障时旧缓存得以保留，且 30 秒冷却内不再重复请求上游。
func TestModelsRefreshDropsRemovedModelsAndGetModelsReprobes(t *testing.T) {
	host := installFakeHost(t)
	cfg := setupTestPlugin(t)
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))

	var (
		phase atomic.Int32
		hits  atomic.Int32
	)
	phase.Store(1)
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if !strings.Contains(url, "/v3/config") {
			return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
		}
		hits.Add(1)
		switch phase.Load() {
		case 1:
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"models":[{"id":"trial-a","name":"Trial A"},{"id":"keep-b","name":"Keep B"}]}}`,
			}
		case 2:
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"models":[{"id":"keep-b","name":"Keep B"}]}}`,
			}
		default:
			return fakeUpstreamResponse{Status: http.StatusInternalServerError, Body: `{"error":"boom"}`}
		}
	})

	// 第 1 轮：POST /models/refresh 缓存 trial-a 与 keep-b。
	if resp := managementCall(t, "POST", "/models/refresh"); resp.StatusCode != http.StatusOK {
		t.Fatalf("refresh = %d: %s", resp.StatusCode, resp.Body)
	}
	hasModel := func(vendorID, id string) bool {
		for _, m := range testApp.RegisteredModels(vendorID) {
			if m.ID == id {
				return true
			}
		}
		return false
	}
	if !hasModel("workbuddycn", "trial-a") || !hasModel("workbuddycn", "keep-b") {
		t.Fatalf("initial refresh missing expected models: %+v", testApp.RegisteredModels("workbuddycn"))
	}

	// 新鲜缓存不重探；重启回灌的缓存没有时间戳，首次 GET 自动清出已下线的 trial-a。
	phase.Store(2)
	before := hits.Load()
	fresh := managementCall(t, "GET", "/models")
	if fresh.StatusCode != http.StatusOK || !strings.Contains(string(fresh.Body), "trial-a") || strings.Contains(string(fresh.Body), "pending_probes") || hits.Load() != before {
		t.Fatalf("新鲜缓存不应启动探测：%s, hits=%d -> %d", fresh.Body, before, hits.Load())
	}
	restartWithModelCache(t, cfg.StateDir)
	if resp := managementCall(t, "GET", "/models"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /models phase 2 = %d: %s", resp.StatusCode, resp.Body)
	}
	if !waitFor(t, 5*time.Second, func() bool {
		return !hasModel("workbuddycn", "trial-a") && hasModel("workbuddycn", "keep-b")
	}) {
		t.Fatalf("GET /models must reprobe and drop trial-a, got %+v", testApp.RegisteredModels("workbuddycn"))
	}

	// 第 3 轮：上游 500 故障，GET /models 保留 keep-b，且 30s 冷却内二次 GET 不再打上游。
	phase.Store(3)
	restartWithModelCache(t, cfg.StateDir)
	hits.Store(0)
	resp1 := managementCall(t, "GET", "/models")
	if resp1.StatusCode != http.StatusOK || !strings.Contains(string(resp1.Body), "keep-b") {
		t.Fatalf("GET /models phase 3 first call must keep keep-b: status=%d body=%s", resp1.StatusCode, resp1.Body)
	}
	if !waitFor(t, 3*time.Second, func() bool { return hits.Load() >= 1 }) {
		t.Fatal("expected phase 3 first GET /models to trigger upstream probe")
	}
	time.Sleep(150 * time.Millisecond)
	hitsAfterFirst := hits.Load()

	resp2 := managementCall(t, "GET", "/models")
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(resp2.Body), "keep-b") {
		t.Fatalf("GET /models phase 3 second call must keep keep-b: status=%d body=%s", resp2.StatusCode, resp2.Body)
	}
	time.Sleep(150 * time.Millisecond)
	if hits.Load() != hitsAfterFirst {
		t.Fatalf("second GET /models within 30s failure cooldown must not reprobe upstream: before=%d after=%d", hitsAfterFirst, hits.Load())
	}
}

// TestExpiredAllTrialModelsPurgedWithoutFallbackWhileNetworkErrorKeepsCache 覆盖三条端到端路径：
//   - 场景一：全部模型均因试用期满被排除时，彻底从 WorkBuddy 缓存、/models 与 state.json 清除，不回退旧缓存；
//   - 场景二：部分上游失败（/v3/config 报试用过期 + 企业端点 500）时，精准剔除过期试用、保留企业目录普通模型，
//     同时向刷新接口报错并在连续 GET /models 时触发 30 秒失败冷却；
//   - 场景三：全部上游 500 故障时，保留旧缓存且连续两次 GET /models 在 30 秒冷却内不再重复打上游。
func TestExpiredAllTrialModelsPurgedWithoutFallbackWhileNetworkErrorKeepsCache(t *testing.T) {
	t.Run("all_trial_expired_purged_without_fallback", func(t *testing.T) {
		stateDir := t.TempDir()
		expiredAt := time.Now().AddDate(0, 0, -8).UTC().Format(time.RFC3339)
		trialSeed := `{"first_use":{"cn|hy4-preview-f":"` + expiredAt + `"},"blocked":{}}`
		if errWrite := os.WriteFile(filepath.Join(stateDir, "trial_use.json"), []byte(trialSeed), 0o600); errWrite != nil {
			t.Fatalf("seed trial_use.json: %v", errWrite)
		}

		host := installFakeHost(t)
		setupTestPlugin(t, func(cfg *app.Config) { cfg.StateDir = stateDir })
		host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))

		var phase atomic.Int32
		phase.Store(1)
		host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
			switch {
			case strings.Contains(url, "/v3/config"):
				if phase.Load() == 1 {
					return fakeUpstreamResponse{
						Status: http.StatusOK,
						Body:   `{"code":0,"data":{"models":[{"id":"hy4-preview-f","name":"HY4 Preview"},{"id":"expired-ordinary","name":"Expired ordinary"}]}}`,
					}
				}
				return fakeUpstreamResponse{
					Status: http.StatusOK,
					Body:   `{"code":0,"data":{"models":[],"productFeaturesConfig":{"ModelTrialBanner":{"banners":[{"modelId":"hy4-preview-f","targetModelId":"glm-5.3","trialDays":7}]}}}}`,
				}
			case strings.Contains(url, "models"):
				return fakeUpstreamResponse{Status: http.StatusOK, Body: `{"code":0,"data":{"models":[]}}`}
			default:
				return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
			}
		})

		if resp := managementCall(t, "POST", "/models/refresh"); resp.StatusCode != http.StatusOK {
			t.Fatalf("phase 1 refresh = %d: %s", resp.StatusCode, resp.Body)
		}
		if got := managementCall(t, "GET", "/models"); !strings.Contains(string(got.Body), "hy4-preview-f") || !strings.Contains(string(got.Body), "expired-ordinary") {
			t.Fatalf("phase 1 GET /models missing hy4-preview-f: %s", got.Body)
		}
		statePath := filepath.Join(stateDir, "state.json")
		if !waitFor(t, 5*time.Second, func() bool {
			raw, errRead := os.ReadFile(statePath)
			return errRead == nil && strings.Contains(string(raw), "hy4-preview-f") && strings.Contains(string(raw), "expired-ordinary")
		}) {
			t.Fatalf("phase 1 state.json did not persist hy4-preview-f: %s", statePath)
		}

		// 第 2 轮：上游改以已到期试用横幅下发 hy4-preview-f（首次加载 trialStore 并判过期），必须彻底清零。
		phase.Store(2)
		if resp := managementCall(t, "POST", "/models/refresh"); resp.StatusCode != http.StatusOK {
			t.Fatalf("phase 2 refresh = %d: %s", resp.StatusCode, resp.Body)
		}
		if regs := testApp.RegisteredModels("workbuddycn"); len(regs) != 0 {
			t.Fatalf("workbuddycn cache must be empty after all trial models expired, got %+v", regs)
		}
		got2 := managementCall(t, "GET", "/models")
		if got2.StatusCode != http.StatusOK {
			t.Fatalf("phase 2 GET /models = %d: %s", got2.StatusCode, got2.Body)
		}
		if strings.Contains(string(got2.Body), "hy4-preview-f") || strings.Contains(string(got2.Body), "expired-ordinary") {
			t.Fatalf("phase 2 GET /models must not resurrect expired hy4-preview-f: %s", got2.Body)
		}
		if !waitFor(t, 5*time.Second, func() bool {
			raw, errRead := os.ReadFile(statePath)
			return errRead == nil && !strings.Contains(string(raw), "hy4-preview-f") && !strings.Contains(string(raw), "expired-ordinary")
		}) {
			raw, _ := os.ReadFile(statePath)
			t.Fatalf("state.json must purge expired hy4-preview-f within 5s, got: %s", string(raw))
		}
	})

	t.Run("partial_failure_purges_expired_keeps_enterprise_and_cools_down", func(t *testing.T) {
		stateDir := t.TempDir()
		expiredAt := time.Now().AddDate(0, 0, -8).UTC().Format(time.RFC3339)
		trialSeed := `{"first_use":{"cn|hy4-preview-f":"` + expiredAt + `"},"blocked":{}}`
		if errWrite := os.WriteFile(filepath.Join(stateDir, "trial_use.json"), []byte(trialSeed), 0o600); errWrite != nil {
			t.Fatalf("seed trial_use.json: %v", errWrite)
		}

		host := installFakeHost(t)
		setupTestPlugin(t, func(cfg *app.Config) { cfg.StateDir = stateDir })
		host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))

		var (
			phase atomic.Int32
			hits  atomic.Int32
		)
		phase.Store(1)
		host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
			switch {
			case strings.Contains(url, "/v3/config"):
				hits.Add(1)
				if phase.Load() == 1 {
					return fakeUpstreamResponse{
						Status: http.StatusOK,
						Body:   `{"code":0,"data":{"models":[{"id":"hy4-preview-f","name":"HY4 Preview"}]}}`,
					}
				}
				return fakeUpstreamResponse{
					Status: http.StatusOK,
					Body:   `{"code":0,"data":{"models":[],"productFeaturesConfig":{"ModelTrialBanner":{"banners":[{"modelId":"hy4-preview-f","targetModelId":"glm-5.3","trialDays":7}]}}}}`,
				}
			case strings.Contains(url, "models"):
				if phase.Load() == 1 {
					return fakeUpstreamResponse{
						Status: http.StatusOK,
						Body:   `{"code":0,"data":{"models":[{"id":"ent-keep","name":"Enterprise Keep","credits":"x0.20"}]}}`,
					}
				}
				return fakeUpstreamResponse{Status: http.StatusInternalServerError, Body: `{"error":"enterprise 500"}`}
			default:
				return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
			}
		})

		if resp := managementCall(t, "POST", "/models/refresh"); resp.StatusCode != http.StatusOK {
			t.Fatalf("phase 1 refresh = %d: %s", resp.StatusCode, resp.Body)
		}
		if len(testApp.RegisteredModels("workbuddycn")) != 2 {
			t.Fatalf("phase 1 must cache both models, got %+v", testApp.RegisteredModels("workbuddycn"))
		}
		statePath := filepath.Join(stateDir, "state.json")
		if !waitFor(t, 5*time.Second, func() bool {
			raw, errRead := os.ReadFile(statePath)
			return errRead == nil && strings.Contains(string(raw), "hy4-preview-f") && strings.Contains(string(raw), "ent-keep")
		}) {
			t.Fatalf("phase 1 state.json did not persist both models: %s", statePath)
		}

		// 第 2 轮部分失败：/v3/config 报试用过期、企业端点 500。
		phase.Store(2)
		refreshResp := managementCall(t, "POST", "/models/refresh")
		if refreshResp.StatusCode == http.StatusOK {
			t.Fatalf("partial failure POST /models/refresh must report error, got 200: %s", refreshResp.Body)
		}
		regs := testApp.RegisteredModels("workbuddycn")
		if len(regs) != 1 || regs[0].ID != "ent-keep" {
			t.Fatalf("partial failure must purge hy4-preview-f and keep ent-keep, got %+v", regs)
		}
		if !waitFor(t, 5*time.Second, func() bool {
			raw, errRead := os.ReadFile(statePath)
			return errRead == nil && !strings.Contains(string(raw), "hy4-preview-f") && strings.Contains(string(raw), "ent-keep")
		}) {
			raw, _ := os.ReadFile(statePath)
			t.Fatalf("state.json must drop hy4-preview-f and keep ent-keep within 5s: %s", string(raw))
		}

		// 连续两次 GET /models：第 1 次触发部分失败后进入 30s 冷却，第 2 次不得重复请求上游。
		restartWithModelCache(t, stateDir)
		hits.Store(0)
		g1 := managementCall(t, "GET", "/models")
		if g1.StatusCode != http.StatusOK || !strings.Contains(string(g1.Body), "ent-keep") || strings.Contains(string(g1.Body), "hy4-preview-f") {
			t.Fatalf("GET /models #1 unexpected body=%s", g1.Body)
		}
		if !waitFor(t, 3*time.Second, func() bool { return hits.Load() >= 1 }) {
			t.Fatal("GET /models #1 expected to probe upstream once")
		}
		time.Sleep(150 * time.Millisecond)
		hitsAfterFirst := hits.Load()

		g2 := managementCall(t, "GET", "/models")
		if g2.StatusCode != http.StatusOK || !strings.Contains(string(g2.Body), "ent-keep") {
			t.Fatalf("GET /models #2 unexpected body=%s", g2.Body)
		}
		time.Sleep(150 * time.Millisecond)
		if hits.Load() != hitsAfterFirst {
			t.Fatalf("GET /models #2 within 30s partial-failure cooldown must not reprobe upstream: before=%d after=%d", hitsAfterFirst, hits.Load())
		}
	})

	t.Run("all_upstream_500_keeps_cache_and_cools_down", func(t *testing.T) {
		stateDir := t.TempDir()
		host := installFakeHost(t)
		setupTestPlugin(t, func(cfg *app.Config) { cfg.StateDir = stateDir })
		host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))

		var (
			failing atomic.Bool
			hits    atomic.Int32
		)
		host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
			if strings.Contains(url, "/v3/config") {
				hits.Add(1)
			}
			if failing.Load() {
				return fakeUpstreamResponse{Status: http.StatusInternalServerError, Body: `{"error":"all 500"}`}
			}
			if strings.Contains(url, "/v3/config") {
				return fakeUpstreamResponse{
					Status: http.StatusOK,
					Body:   `{"code":0,"data":{"models":[{"id":"keep-glm","name":"Keep GLM"}]}}`,
				}
			}
			return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
		})

		if resp := managementCall(t, "POST", "/models/refresh"); resp.StatusCode != http.StatusOK {
			t.Fatalf("initial refresh = %d: %s", resp.StatusCode, resp.Body)
		}

		failing.Store(true)
		restartWithModelCache(t, stateDir)
		hits.Store(0)
		g1 := managementCall(t, "GET", "/models")
		if g1.StatusCode != http.StatusOK || !strings.Contains(string(g1.Body), "keep-glm") {
			t.Fatalf("GET /models #1 must keep cached keep-glm: %s", g1.Body)
		}
		if !waitFor(t, 3*time.Second, func() bool { return hits.Load() >= 1 }) {
			t.Fatal("GET /models #1 expected to trigger one upstream probe")
		}
		time.Sleep(150 * time.Millisecond)
		hitsAfterFirst := hits.Load()

		g2 := managementCall(t, "GET", "/models")
		if g2.StatusCode != http.StatusOK || !strings.Contains(string(g2.Body), "keep-glm") {
			t.Fatalf("GET /models #2 must keep cached keep-glm: %s", g2.Body)
		}
		time.Sleep(150 * time.Millisecond)
		if hits.Load() != hitsAfterFirst {
			t.Fatalf("GET /models #2 within 30s failure cooldown must not reprobe upstream: before=%d after=%d", hitsAfterFirst, hits.Load())
		}

		// 手动刷新全失败时也必须保留旧缓存。
		if resp := managementCall(t, "POST", "/models/refresh"); resp.StatusCode == http.StatusOK {
			t.Fatalf("all-500 POST /models/refresh must return error, got 200: %s", resp.Body)
		}
		if regs := testApp.RegisteredModels("workbuddycn"); len(regs) != 1 || regs[0].ID != "keep-glm" {
			t.Fatalf("cached keep-glm must survive failed manual refresh, got %+v", regs)
		}
	})
}

// TestWorkBuddyConcurrentRefreshPreservesNewerCatalogConsoleAndState 端到端锁定真实 WorkBuddy
// 适配器 + Catalog + 控制台 GET /models + state.json + model.for_auth：
// 先发起的旧刷新（返回 stale-model）晚于后发起的新刷新（返回 fresh-model）完成时，
// WorkBuddy 展示快照、Catalog、GET /models、model.for_auth 及 state.json 均须保持 fresh-model。
func TestWorkBuddyConcurrentRefreshPreservesNewerCatalogConsoleAndState(t *testing.T) {
	stateDir := t.TempDir()
	host := installFakeHost(t)
	setupTestPlugin(t, func(cfg *app.Config) { cfg.StateDir = stateDir })
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)

	var v3Calls atomic.Int32
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if !strings.Contains(url, "/v3/config") {
			return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
		}
		if v3Calls.Add(1) == 1 {
			close(firstEntered)
			select {
			case <-releaseFirst:
			case <-time.After(2 * time.Second):
				return fakeUpstreamResponse{Status: http.StatusGatewayTimeout, Body: `{"error":"first refresh not released"}`}
			}
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"models":[{"id":"stale-model","name":"Stale Model"}]}}`,
			}
		}
		return fakeUpstreamResponse{
			Status: http.StatusOK,
			Body:   `{"code":0,"data":{"models":[{"id":"fresh-model","name":"Fresh Model"}]}}`,
		}
	})

	done1 := make(chan int, 1)
	go func() {
		resp := managementCall(t, "POST", "/models/refresh")
		done1 <- resp.StatusCode
	}()

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh #1 did not reach upstream /v3/config")
	}

	// 同一回调的请求合并为一轮。这里要交错两轮独立探测，使用不同的宿主回调 ID。
	raw := callMethod(t, pluginabi.MethodManagementHandle, pluginapi.ManagementRequest{
		Method: "POST", Path: "/v0/management/plugins/zhenghefreellm/models/refresh",
		Headers: http.Header{"X-Host-Callback-Id": []string{testCallbackID + "-second"}},
	})
	var resp2 pluginapi.ManagementResponse
	if err := json.Unmarshal(raw, &resp2); err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("refresh #2 = %s, err=%v", raw, err)
	}
	calls := v3Calls.Load()
	if regs := testApp.RegisteredModels("workbuddycn"); calls != 2 || len(regs) != 1 || regs[0].ID != "fresh-model" {
		t.Fatalf("旧刷新释放前，新刷新必须已提交：calls=%d, models=%+v", calls, testApp.RegisteredModels("workbuddycn"))
	}

	release()
	select {
	case status1 := <-done1:
		if status1 != http.StatusOK {
			t.Fatalf("refresh #1 status = %d; want 200", status1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("refresh #1 did not complete after release")
	}

	// 验证 Catalog 与控制台展示、model.for_auth 及 state.json 均保持 fresh-model，绝不回退 stale-model。
	if regs := testApp.RegisteredModels("workbuddycn"); len(regs) != 1 || regs[0].ID != "fresh-model" {
		t.Fatalf("Catalog RegisteredModels regressed: %+v", regs)
	}
	rawForAuth := callMethod(t, pluginabi.MethodModelForAuth, pluginapi.AuthModelRequest{AuthID: "1"})
	if !strings.Contains(string(rawForAuth), "fresh-model") || strings.Contains(string(rawForAuth), "stale-model") {
		t.Fatalf("model.for_auth regressed to stale model: %s", string(rawForAuth))
	}
	got := managementCall(t, "GET", "/models")
	if got.StatusCode != http.StatusOK || !strings.Contains(string(got.Body), "fresh-model") || strings.Contains(string(got.Body), "stale-model") {
		t.Fatalf("GET /models regressed to stale model: status=%d body=%s", got.StatusCode, got.Body)
	}
	statePath := filepath.Join(stateDir, "state.json")
	if !waitFor(t, 5*time.Second, func() bool {
		raw, errRead := os.ReadFile(statePath)
		return errRead == nil && strings.Contains(string(raw), "fresh-model")
	}) {
		t.Fatalf("state.json did not persist fresh-model within 5s: %s", statePath)
	}
	stateRaw, errState := os.ReadFile(statePath)
	if errState != nil {
		t.Fatalf("read state.json: %v", errState)
	}
	if !strings.Contains(string(stateRaw), "fresh-model") || strings.Contains(string(stateRaw), "stale-model") {
		t.Fatalf("state.json regressed to stale model: %s", string(stateRaw))
	}
}
