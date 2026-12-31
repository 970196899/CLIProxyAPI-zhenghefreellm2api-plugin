package tests

// 本文件锁定额度缓存的账号隔离。
//
// 真实事故：Cline 账号在概览里显示出了 WorkBuddy 的「剩余 / 总额」。
// 根因不在 UI，而在额度缓存的键：缓存同时按 Name / Label / AuthIndex 落库，
// 这些字段跨供应商并不唯一（两个账号同昵称即可命中），于是一个账号会读到
// 别家账号的结果。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type wbQuotaView struct {
	OK, Stale        bool
	FetchedAt        string `json:"fetched_at"`
	StaleReason      string `json:"stale_reason"`
	Available        *bool  `json:"credit_available"`
	Remain, Total    *float64
	Summary, Message string
	Metrics          []struct {
		Key   string
		Value float64
	}
	Expiries []struct {
		Day, At  string
		Remain   float64
		DayTotal float64 `json:"day_total"`
	}
}

func wbReadQuota(t *testing.T, refresh bool) wbQuotaView {
	t.Helper()
	if refresh {
		response := managementCall(t, "POST", "/quotas")
		var doc struct{ Results []wbQuotaView }
		if response.StatusCode != 200 || json.Unmarshal(response.Body, &doc) != nil || len(doc.Results) != 1 {
			t.Fatal("额度入口缺少账号")
		}
		return doc.Results[0]
	}
	response := managementCall(t, "GET", "/status")
	var doc struct {
		Accounts []struct{ Quota *wbQuotaView }
	}
	if response.StatusCode != 200 || json.Unmarshal(response.Body, &doc) != nil || len(doc.Accounts) != 1 || doc.Accounts[0].Quota == nil {
		t.Fatal("状态入口缺少额度")
	}
	return *doc.Accounts[0].Quota
}

func wbBothQuotas(t *testing.T) wbQuotaView {
	t.Helper()
	fresh, shown := wbReadQuota(t, true), wbReadQuota(t, false)
	if !reflect.DeepEqual(fresh, shown) {
		t.Fatalf("两出口不一致：%+v / %+v", fresh, shown)
	}
	return fresh
}

func TestWBQuotaStatusRoundTrip(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, _ := wbRenewalFixture(t, personalCredentialJSON("cn", "view"))
			t1 := time.Now().Add(time.Hour)
			t2 := t1.Add(24 * time.Hour)
			calls := 0
			h.setUpstream(func(_, url, _ string) fakeUpstreamResponse {
				calls++
				if calls != 1 || !strings.HasSuffix(url, "/get-user-resource") {
					panic("读取快照不应补发业务请求")
				}
				return fakeUpstreamResponse{Status: 200, Body: fmt.Sprintf(`{"code":0,"data":{"Response":{"Data":{"Accounts":[
            {"PackageName":"礼","CapacityUnit":"credit","CapacitySize":100,"CapacityRemain":40,"DeductionEndTime":%d},
            {"PackageName":"礼","CapacitySize":50,"CapacityRemain":20,"DeductionEndTime":%d},
            {"PackageName":"加","CapacitySize":30,"CapacityRemain":10,"DeductionEndTime":%d},
            {"CapacitySize":10,"CapacityRemain":5,"CycleEndTime":"1998-01-01 00:00:00"},
            {"CapacitySize":500,"CapacityRemain":0,"DeductionEndTime":%d},
            {"CapacityUnit":"point","CapacityRemain":99,"CapacitySize":99}]}}}}`, t1.UnixMilli(), t2.UnixMilli(), t1.UnixMilli(), t2.Add(time.Hour).UnixMilli())}
			})
			success := wbBothQuotas(t)
			if !success.OK || success.Remain == nil || *success.Remain != 75 || success.Total == nil || *success.Total != 690 || len(success.Metrics) != 3 || success.Metrics[2].Value != 615 || len(success.Expiries) != 3 || success.Expiries[0].Remain != 50 || success.Expiries[0].DayTotal != 50 || success.Expiries[1].Remain != 20 || success.Expiries[2].Remain != 5 || success.Expiries[2].At != "" || success.FetchedAt == "" {
				t.Fatalf("初始批次错误 %+v", success)
			}
			<-time.After(time.Hour)
			after := wbReadQuota(t, false)
			if !after.OK || after.Remain == nil || *after.Remain != 25 || after.Total == nil || *after.Total != 560 || len(after.Metrics) != 3 || after.Metrics[2].Value != 535 || len(after.Expiries) != 2 || after.Expiries[0].Remain != 20 || after.FetchedAt != success.FetchedAt || calls != 1 {
				t.Errorf("过期后读数错误 %+v", after)
			}
		})
	})
	t.Run("sameDay", func(t *testing.T) {
		h, _ := wbRenewalFixture(t, personalCredentialJSON("cn", "day"))
		h.setUpstream(func(_, _, _ string) fakeUpstreamResponse {
			if h.UpstreamCalls() > 1 {
				panic("重复取数")
			}
			return fakeUpstreamResponse{Status: 200, Body: `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CapacityRemain":2,"CapacitySize":3,"ExpiredTime":"2099-03-01 23:59:59"},{"CapacityRemain":1,"CapacitySize":2,"ExpiredTime":"2099-03-01 00:00:00"}]}}}}`}
		})
		q := wbBothQuotas(t)
		if len(q.Expiries) != 2 || q.Expiries[0].Day != "2099-03-01" || q.Expiries[1].Day != q.Expiries[0].Day || q.Expiries[0].Remain != 1 || q.Expiries[1].Remain != 2 || q.Expiries[0].DayTotal != 3 || q.Expiries[0].At >= q.Expiries[1].At {
			t.Fatal("同日排序或分日小计错误")
		}
	})
	t.Run("enterprise", func(t *testing.T) {
		h, _ := wbRenewalFixture(t, sampleCredentialJSON("cn", "enterprise"))
		h.setUpstream(func(_, url, _ string) fakeUpstreamResponse {
			if h.UpstreamCalls() > 2 {
				panic("重复查企业余额")
			}
			if strings.HasSuffix(url, "/get-user-resource") {
				return fakeUpstreamResponse{Status: 200, Body: `{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`}
			}
			if !strings.HasSuffix(url, "/get-enterprise-user-usage") {
				panic("意外请求")
			}
			return fakeUpstreamResponse{Status: 200, Body: `{"code":0,"data":{"credit":4.11,"limitNum":2000,"cycleResetTime":"2099-03-01 00:00:00"}}`}
		})
		q := wbBothQuotas(t)
		if !q.OK || q.Remain == nil || *q.Remain != 1995.89 || q.Total == nil || *q.Total != 2000 || len(q.Expiries) != 0 || h.UpstreamCalls() != 2 {
			t.Fatal("企业精度或重置语义错误")
		}
	})
}

func TestWBQuotaWireDefinitive(t *testing.T) {
	for _, mode := range []string{"credit", "failed", "sameAccess", "expiryOnly", "points", "rate", "server", "eof", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _ := wbRenewalFixture(t, personalCredentialJSON("cn", "wire"))
				queries, renewals := 0, 0
				transient := mode == "rate" || mode == "server" || mode == "eof" || mode == "timeout"
				hostbridge.Configure(func(cb, method string, payload any) (json.RawMessage, error) {
					if method != pluginabi.MethodHostHTTPDo {
						return h.call(cb, method, payload)
					}
					var req struct{ URL string }
					if err := json.Unmarshal(mustMarshal(payload), &req); err != nil {
						return nil, err
					}
					status, body := 200, wbMeterOK
					switch {
					case strings.HasSuffix(req.URL, "/auth/token/refresh"):
						renewals++
						if renewals > 1 {
							panic("重复续期")
						}
						switch mode {
						case "sameAccess":
							body = `{"accessToken":"at-wire","refreshToken":"renewed"}`
						case "expiryOnly":
							body = `{"accessToken":"at-wire","expiresIn":60}`
						default:
							status, body = 401, `{"code":12153}`
						}
					case strings.HasSuffix(req.URL, "/get-user-resource"):
						queries++
						if queries > 4 {
							panic("多余请求")
						}
						if queries == 2 || queries == 3 {
							switch mode {
							case "rate":
								status, body = 429, `{"code":6004,"msg":"private-marker"}`
							case "server":
								status, body = 503, `{"msg":"private-marker"}`
							case "timeout":
								return nil, context.DeadlineExceeded
							case "eof":
								return nil, io.EOF
							case "credit":
								body = `{"code":14018}`
							case "points":
								body = `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CapacityUnit":"point","CapacitySize":90,"CapacityRemain":45}]}}}}`
							default:
								return nil, errors.New("host_call_failed: Unauthorized")
							}
						}
					default:
						panic("意外请求")
					}
					return json.Marshal(map[string]any{"StatusCode": status, "Body": []byte(body)})
				})
				first := wbBothQuotas(t)
				if !first.OK || first.FetchedAt == "" || first.Remain == nil || *first.Remain != 7 || queries != 1 || renewals != 0 {
					t.Fatal("成功读数未预热")
				}
				<-time.After(time.Second)
				second := wbBothQuotas(t)
				want := 0
				if mode == "failed" || mode == "sameAccess" || mode == "expiryOnly" {
					want = 1
				}
				if queries != 2 || renewals != want {
					t.Fatalf("查询/续期次数 %d/%d", queries, renewals)
				}
				if transient {
					for _, q := range []wbQuotaView{second, wbBothQuotas(t)} {
						if !q.OK || !q.Stale || q.StaleReason == "" || strings.Contains(q.StaleReason, "private-marker") || q.FetchedAt != first.FetchedAt || q.Remain == nil || *q.Remain != 7 || len(q.Expiries) != 1 {
							t.Errorf("瞬时失败未保留原始快照 %+v", q)
						}
					}
					recovered := wbBothQuotas(t)
					if !recovered.OK || recovered.Stale || recovered.StaleReason != "" || recovered.FetchedAt == first.FetchedAt || queries != 4 || renewals != 0 {
						t.Fatal("恢复后状态错误")
					}
					return
				}
				if second.OK || second.Stale || second.Remain != nil || second.Total != nil || second.FetchedAt != "" || len(second.Metrics) != 0 || second.Summary != "" || len(second.Expiries) != 0 || second.Available == nil || *second.Available {
					t.Errorf("失效后仍显示历史数字或假零值 %+v", second)
				}
				if mode == "points" && !strings.Contains(second.Message, "未提供模型积分") {
					t.Error("非积分没有独立提示")
				}
			})
		})
	}
}

// TestQuotaCacheIsolatedPerAccount 复现并锁定「跨账号串额度」。
//
// 两个账号故意使用同一个展示名：旧实现会把 Trae 的额度串给 Cline 账号。
func TestQuotaCacheIsolatedPerAccount(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "traecn-shared.json", "{\"vendor\":\"traecn\",\"region\":\"cn\",\"access_token\":\"test-access-token\",\"uid\":\"2487573687317868\",\"label\":\"shared-account\"}")
	host.addAccount("2", "cline-shared.json", "{\"type\":\"cline\",\"refreshToken\":\"workos:rt-test\",\"label\":\"shared-account\"}")
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "pay/ide_user_ent_usage") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Header: map[string][]string{"Content-Type": {"application/json"}},
				Body:   traeQuotaFixture,
			}
		}
		// Cline 的账号接口：余额 1.23 美元，故意与 Trae 的数值不同。
		if strings.HasSuffix(url, "/users/me") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Header: map[string][]string{"Content-Type": {"application/json"}},
				Body:   `{"id":"user-cline-1","email":"cline@example.com"}`,
			}
		}
		if strings.Contains(url, "/users/user-cline-1/balance") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Header: map[string][]string{"Content-Type": {"application/json"}},
				Body:   `{"balance":1.23,"userId":"user-cline-1"}`,
			}
		}
		if strings.HasSuffix(url, "/users/me/plan") {
			return fakeUpstreamResponse{Status: http.StatusOK, Body: `{}`}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: "{\"code\":404}"}
	})

	if resp := managementCall(t, "POST", "/quotas"); resp.StatusCode != http.StatusOK {
		t.Fatalf("/quotas = %d: %s", resp.StatusCode, resp.Body)
	}
	if !waitFor(t, 5*time.Second, func() bool {
		for _, account := range statusAccounts(t) {
			if account.VendorID == "traecn" && account.Quota != nil && account.Quota.OK {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("trae quota should be cached, got %+v", statusAccounts(t))
	}

	if !waitFor(t, 5*time.Second, func() bool {
		for _, account := range statusAccounts(t) {
			if account.VendorID == "cline" && account.Quota != nil && account.Quota.OK {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("cline quota should be cached on its own key, got %+v", statusAccounts(t))
	}

	for _, account := range statusAccounts(t) {
		if account.VendorID != "cline" {
			continue
		}
		if !account.SupportsQuota {
			t.Fatal("cline must report supports_quota=true")
		}
		if account.Quota == nil {
			continue // 还没查到，下面的断言等结果
		}
		if !account.Quota.OK {
			t.Fatalf("cline quota query failed: %+v", account.Quota)
		}
	}
}

func TestWBPanelWireIsolation(t *testing.T) {
	h := installFakeHost(t)
	setupTestPlugin(t)
	for i, region := range []string{"cn", "cn", "global"} {
		name := fmt.Sprintf("workbuddy%s-panel%d.json", region, i)
		h.addAccount(fmt.Sprint(i+1), name, personalCredentialJSON(region, "PRIVATE-WB"))
	}
	h.addAccount("4", "cline-shared.json", `{"type":"cline","refreshToken":"workos:rt-test","label":"shared-account"}`)
	read := func() map[string]map[string]any {
		resp := managementCall(t, "GET", "/status")
		var doc struct {
			Accounts []struct {
				File        string         `json:"file_id"`
				Diagnostics map[string]any `json:"diagnostics"`
			}
		}
		if resp.StatusCode != 200 || json.Unmarshal(resp.Body, &doc) != nil || len(doc.Accounts) != 4 {
			t.Fatalf("未返回四个账号：%d", len(doc.Accounts))
		}
		out := map[string]map[string]any{}
		for _, a := range doc.Accounts {
			if strings.HasPrefix(a.File, "cline") {
				if a.Diagnostics != nil {
					t.Error("其他供应商收到诊断")
				}
				continue
			}
			if a.Diagnostics == nil {
				t.Fatal("缺少本账号诊断")
			}
			if strings.Contains(string(mustMarshal(a.Diagnostics)), "PRIVATE-WB") {
				t.Fatal("泄露原始身份或错误")
			}
			out[a.File] = a.Diagnostics
		}
		return out
	}
	first := read()
	if len(first) != 3 {
		t.Fatal("跨区同名账号未正确读取")
	}
	v, _ := testApp.Registry().ByID("workbuddycn")
	r := v.(core.RenewalProvider).Renewals()
	c, err := v.Parse([]byte(personalCredentialJSON("cn", "PRIVATE-WB")), "workbuddycn-panel0.json")
	if err != nil || r.Events(c) == nil {
		t.Fatal("账号未绑定")
	}
	r.Events(c).Record(core.SafeEvent{Stage: "renewal", Reason: "revoked", Code: "12153", Source: core.RenewalManual})
	d := read()
	if d["workbuddycn-panel0"]["health"] != "reauthorize" || d["workbuddycn-panel1"]["health"] != "unverified" || d["workbuddyglobal-panel2"]["health"] != "unverified" {
		t.Fatal("诊断串号")
	}
	if string(mustMarshal(read())) != string(mustMarshal(d)) {
		t.Fatal("刷新重复记账")
	}
	if d["workbuddycn-panel0"]["account"] == d["workbuddycn-panel1"]["account"] {
		t.Fatal("同名账号共用脱敏代号")
	}
}
