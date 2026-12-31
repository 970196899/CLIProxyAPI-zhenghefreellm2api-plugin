package app

// 本文件锁住「宿主额度面板的重试语义」。
//
// handleQuotaFetch 与宿主的 QuotaFetcher 契约直接对接：查不到额度就返回错误，
// 宿主据此决定面板显示真数字还是错误。401 换凭证重试、刷新拿不到新凭证时
// 保留 401、无错时只查一次——这三种结局决定用户看到什么，之前只有 core 层
// 单测，app 层接线没人守（#71 第二轮复审 P2-5）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/auth"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

type quotaRenewalService interface {
	RefreshForQuota(context.Context, string, auth.Account, *core.Credential) (core.RenewalResult, error)
	UseQuotaRenewal(context.Context, core.Vendor, core.RenewalResult, *core.Credential, func(*core.Credential) error) error
}

func wbQuotaService(t *testing.T) (*App, quotaRenewalService, auth.Account, *core.Renewals) {
	t.Helper()
	a, err := New(Options{Factories: BuiltinFactories()})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := any(a.tasks).(quotaRenewalService)
	if !ok {
		t.Fatal("额度入口不能直接接收、复核续期结果")
	}
	v, _ := a.registry.ByID("workbuddycn")
	item := auth.Account{Vendor: v, Entry: core.HostAuth{Provider: core.ProviderKey, Name: "workbuddycn-quota.json", AuthIndex: "idx"}, RawJSON: []byte(`{"vendor":"workbuddycn","uid":"u","accessToken":"a","refreshToken":"ra"}`)}
	item.Credential, err = v.Parse(item.RawJSON, item.Entry.Name)
	if err != nil {
		t.Fatal(err)
	}
	r := v.(core.RenewalProvider).Renewals()
	r.Bind(item.Credential)
	return a, s, item, r
}

func TestWBQuotaRefreshResult(t *testing.T) {
	for _, mode := range []string{"partial", "sameAccess", "failure", "canceled", "rebound", "alreadyNew"} {
		t.Run(mode, func(t *testing.T) {
			_, s, item, r := wbQuotaService(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			calls, saves := 0, 0
			hostbridge.Configure(func(_ string, method string, _ any) (json.RawMessage, error) {
				switch method {
				case pluginabi.MethodHostAuthList:
					return json.Marshal([]core.HostAuth{item.Entry})
				case pluginabi.MethodHostAuthGet:
					return json.Marshal(pluginapi.HostAuthGetResponse{JSON: item.RawJSON})
				case pluginabi.MethodHostAuthSave:
					saves++
					if saves > 1 {
						panic("重复提交")
					}
					return json.RawMessage(`{}`), nil
				case pluginabi.MethodHostHTTPDo:
					calls++
					if calls > 1 {
						panic("二次刷新")
					}
					status, body := 200, `{"accessToken":"b","refreshToken":"rb"}`
					switch mode {
					case "failure":
						status, body = 401, `{"code":12153}`
					case "sameAccess":
						body = `{"accessToken":"a","refreshToken":"rb"}`
					case "alreadyNew":
						body = `{"accessToken":"b"}`
					}
					return json.Marshal(map[string]any{"StatusCode": status, "Body": []byte(body)})
				}
				panic("意外请求")
			})
			defer hostbridge.Configure(nil)
			old := item.Credential
			switch mode {
			case "canceled":
				cancel()
			case "rebound":
				other, _ := item.Vendor.Parse([]byte(`{"accessToken":"z","refreshToken":"rz"}`), item.Entry.Name)
				r.Bind(other)
			case "alreadyNew":
				_, err := r.Do(ctx, item.Vendor, old, core.RenewalHost, func(core.RenewalResult) (core.SaveOutcome, error) {
					return core.SaveOutcome{Hot: core.SaveHandedOff, Disk: core.SaveNA}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.RefreshForQuota(ctx, "", item, old)
			if mode == "canceled" || mode == "rebound" || mode == "failure" {
				want := 0
				if mode == "failure" {
					want = 1
				}
				if err == nil || got.Credential != nil || calls != want || saves != 0 {
					t.Fatal("失败、取消或跨绑定后仍取得了凭证或多发请求")
				}
				return
			}
			if calls != 1 || got.Credential == nil || got.Ticket.Binding == 0 {
				t.Fatal("未取得本轮已提交的结果")
			}
			if mode == "alreadyNew" {
				if err != nil || saves != 0 || got.Source != core.RenewalHost || !got.Reused {
					t.Fatal("未复用已完成的同链更新")
				}
			} else if !errors.Is(err, core.ErrRenewalSave) || got.Save.Hot != core.SaveOK || got.Save.Disk != core.SaveFailed || got.Source != core.RenewalQuota || saves != 1 {
				t.Fatal("无路径应如实保留热更新单成功")
			}
			n := 0
			err = s.UseQuotaRenewal(ctx, item.Vendor, got, old, func(c *core.Credential) error {
				n++
				if c.TokenValue() != "b" || n > 1 {
					t.Fatal("使用了旧的访问令牌或重复调用")
				}
				return nil
			})
			if mode == "sameAccess" {
				if n != 0 || err == nil {
					t.Fatal("只轮换 refresh 不应重查")
				}
			} else if n != 1 || err != nil {
				t.Fatal("已确认的新凭证应可重查")
			}
		})
	}
}

func TestWBQuotaRetryFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, s, item, r := wbQuotaService(t)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		old, v := item.Credential, item.Vendor
		var headers []string
		exchanges := 0
		hostbridge.Configure(func(_ string, method string, payload any) (json.RawMessage, error) {
			if method != pluginabi.MethodHostHTTPDo {
				panic("不应重新取原件或保存")
			}
			var req struct {
				URL     string
				Headers http.Header
			}
			raw, _ := json.Marshal(payload)
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			status, body := 200, `{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`
			if strings.HasSuffix(req.URL, "/auth/token/refresh") {
				exchanges++
				if exchanges > 2 {
					panic("多余交换")
				}
				body = []string{`{"accessToken":"b","refreshToken":"rb"}`, `{"accessToken":"c","refreshToken":"rc"}`}[exchanges-1]
			} else if strings.HasSuffix(req.URL, "/get-user-resource") {
				headers = append(headers, req.Headers.Get("Authorization"))
				if len(headers) > 2 {
					panic("多余查询")
				}
				if len(headers) == 1 {
					status, body = 401, `{}`
				}
			} else {
				panic("未知端点")
			}
			return json.Marshal(map[string]any{"StatusCode": status, "Body": []byte(body)})
		})
		defer hostbridge.Configure(nil)
		query := func(c *core.Credential) error { _, err := v.(core.QuotaProvider).Quota(ctx, c); return err }
		if !core.IsAuthExpired(query(old)) {
			t.Fatal("首次请求没有收到 401")
		}
		handoff := func(core.RenewalResult) (core.SaveOutcome, error) {
			return core.SaveOutcome{Hot: core.SaveHandedOff, Disk: core.SaveNA}, nil
		}
		if _, err := r.Do(ctx, v, old, core.RenewalHost, handoff); err != nil {
			t.Fatal(err)
		}
		b, err := s.RefreshForQuota(ctx, "", item, old)
		if err != nil || b.Credential.TokenValue() != "b" {
			t.Fatal("未复用第二代")
		}
		release := make(chan struct{})
		committed, retried := make(chan error, 1), make(chan error, 1)
		go func() {
			_, e := r.Do(ctx, v, b.Credential, core.RenewalHost, func(next core.RenewalResult) (core.SaveOutcome, error) {
				select {
				case <-release:
					return handoff(next)
				case <-ctx.Done():
					return core.SaveOutcome{}, ctx.Err()
				}
			})
			committed <- e
		}()
		synctest.Wait()
		go func() { retried <- s.UseQuotaRenewal(ctx, v, b, old, query) }()
		synctest.Wait()
		if len(headers) != 1 || len(retried) != 0 {
			t.Error("第三代正在提交时提前重查")
		}
		close(release)
		synctest.Wait()
		if len(committed) != 1 || len(retried) != 1 || <-committed != nil || <-retried != nil || strings.Join(headers, ",") != "Bearer a,Bearer c" {
			t.Fatal("实际重查没有使用第三代")
		}
		if c, err := a.currentForUse(ctx, old); err != nil || c.TokenValue() != "c" {
			t.Fatal("下一次查询读回旧代")
		}
		z, _ := v.Parse([]byte(`{"accessToken":"z","refreshToken":"rz"}`), item.Entry.Name)
		r.Bind(z)
		if err := s.UseQuotaRenewal(ctx, v, b, old, query); err == nil || len(headers) != 2 {
			t.Fatal("重绑后仍然交付旧凭证")
		}
	})
}

// fakeQuotaProvider 记录每次调用实际用的凭证，并按序号返回预置结果。
type fakeQuotaProvider struct {
	calls []string
	reply func(call int, credential *core.Credential) (*pluginapi.QuotaFetchResponse, error)
}

func (f *fakeQuotaProvider) Quota(_ context.Context, credential *core.Credential) (*pluginapi.QuotaFetchResponse, error) {
	f.calls = append(f.calls, credential.FileID)
	return f.reply(len(f.calls), credential)
}

// TestQueryVendorQuotaRetriesWithRefreshedCredential 锁住「401 换新凭证重查」。
func TestQueryVendorQuotaRetriesWithRefreshedCredential(t *testing.T) {
	provider := &fakeQuotaProvider{reply: func(call int, credential *core.Credential) (*pluginapi.QuotaFetchResponse, error) {
		if call == 1 {
			return nil, core.NewPluginError("unauthorized", "access token expired", 401)
		}
		if credential.FileID != "new" {
			t.Fatalf("第 %d 次调用用的还是旧凭证 %q", call, credential.FileID)
		}
		return &pluginapi.QuotaFetchResponse{Claim: &pluginapi.ClaimStatus{Available: 1}}, nil
	}}
	response, errQuery := queryVendorQuota(context.Background(),
		&core.Credential{FileID: "old"}, provider,
		func() *core.Credential { return &core.Credential{FileID: "new"} })
	if errQuery != nil {
		t.Fatalf("换凭证后应当成功，得到错误 %v", errQuery)
	}
	if response == nil || response.Claim == nil {
		t.Fatalf("应当拿到刷新后的响应，得到 %#v", response)
	}
	if len(provider.calls) != 2 || provider.calls[0] != "old" || provider.calls[1] != "new" {
		t.Fatalf("调用序列应为 [old new]，实际 %v", provider.calls)
	}
}

// TestQueryVendorQuotaKeeps401WhenRefreshFails 锁住「刷新拿不到凭证时不重试」。
//
// 拿旧凭证再打一次只会得到同一个 401，还会白耗一次上游配额；错误必须原样
// 上抛，宿主才能把「凭证失效」如实显示出来。
func TestQueryVendorQuotaKeeps401WhenRefreshFails(t *testing.T) {
	provider := &fakeQuotaProvider{reply: func(int, *core.Credential) (*pluginapi.QuotaFetchResponse, error) {
		return nil, core.NewPluginError("unauthorized", "access token expired", 401)
	}}
	_, errQuery := queryVendorQuota(context.Background(),
		&core.Credential{FileID: "old"}, provider,
		func() *core.Credential { return nil })
	if errQuery == nil {
		t.Fatal("刷新失败时应当把 401 抛出去")
	}
	var pluginErr *core.PluginError
	if !errors.As(errQuery, &pluginErr) || pluginErr.HTTPStatus != 401 {
		t.Fatalf("应当保留原始 401，得到 %#v", errQuery)
	}
	if len(provider.calls) != 1 {
		t.Fatalf("刷新失败时不应重试，实际调用 %v", provider.calls)
	}
}

// TestQueryVendorQuotaCallsOnceOnSuccess 锁住「成功路径不做多余请求」。
func TestQueryVendorQuotaCallsOnceOnSuccess(t *testing.T) {
	provider := &fakeQuotaProvider{reply: func(int, *core.Credential) (*pluginapi.QuotaFetchResponse, error) {
		return &pluginapi.QuotaFetchResponse{}, nil
	}}
	refreshed := 0
	if _, errQuery := queryVendorQuota(context.Background(),
		&core.Credential{FileID: "old"}, provider,
		func() *core.Credential {
			refreshed++
			return &core.Credential{FileID: "new"}
		}); errQuery != nil {
		t.Fatalf("正常路径不应报错: %v", errQuery)
	}
	if len(provider.calls) != 1 || refreshed != 0 {
		t.Fatalf("正常路径应当只查一次且不刷新，调用 %v，刷新 %d 次", provider.calls, refreshed)
	}
}

// TestQueryVendorQuotaDoesNotRefreshOn403 锁住「403 不触发保活」。
//
// 403 通常是账号没权限或上游改版，刷新换不来权限，只会多打一次上游。
func TestQueryVendorQuotaDoesNotRefreshOn403(t *testing.T) {
	provider := &fakeQuotaProvider{reply: func(int, *core.Credential) (*pluginapi.QuotaFetchResponse, error) {
		return nil, core.NewPluginError("forbidden", "no permission", 403)
	}}
	refreshed := 0
	_, errQuery := queryVendorQuota(context.Background(),
		&core.Credential{FileID: "old"}, provider,
		func() *core.Credential {
			refreshed++
			return &core.Credential{FileID: "new"}
		})
	if errQuery == nil {
		t.Fatal("403 应当原样上抛")
	}
	if refreshed != 0 || len(provider.calls) != 1 {
		t.Fatalf("403 不应触发刷新/重试，刷新 %d 次、调用 %v", refreshed, provider.calls)
	}
}
