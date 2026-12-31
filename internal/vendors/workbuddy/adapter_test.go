package workbuddy

import (
	"context"
	"encoding/json"
	"fmt"
	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/internal/hostbridge"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"freetier2api-plugin/internal/core"
)

func TestWBRenewalScope(t *testing.T) {
	seen := make(map[*core.Renewals]bool)
	for _, region := range []Region{RegionCN, RegionGlobal, RegionCN} {
		v := newInstance(core.Env{}, region)
		provider, ok := core.As[core.RenewalProvider](v)
		if !ok {
			t.Fatal("供应商实例未提供续期协调器")
		}
		first := provider.Renewals()
		if first == nil || first != provider.Renewals() || seen[first] {
			t.Fatal("续期协调器必须在同实例复用、跨区域和跨实例隔离")
		}
		seen[first] = true
	}
}

func TestWBRefreshSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, body, access, refresh, domain string
		changed, expiry, failed             bool
	}{
		{"refresh", `{"accessToken":"a","refreshToken":"r2"}`, "a", "r2", "old.cn", true, false, false},
		{"access", `{"accessToken":"b","refreshToken":""}`, "b", "r", "old.cn", true, false, false},
		{"both", `{"code":0,"data":{"accessToken":"b","refreshToken":"r2"}}`, "b", "r2", "old.cn", true, false, false},
		{"expiry", `{"accessToken":"a","expiresIn":60}`, "a", "r", "old.cn", true, true, false},
		{"domain", `{"accessToken":"a","domain":"new.cn"}`, "a", "r", "new.cn", true, false, false},
		{"same", `{"accessToken":"a","refreshToken":"r"}`, "a", "r", "old.cn", false, false, false},
		{"missingAccess", `{"refreshToken":"r2"}`, "", "", "", false, false, true},
		{"rejected", `{"code":12153}`, "", "", "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newInstance(core.Env{}, RegionCN).(*adapter)
			const raw = `{"auth":{"accessToken":"a","refreshToken":"r","expiresAt":12,"domain":"old.cn"},"account":{"uid":"u","enterpriseId":"org","nickname":"n"},"device_token":"d"}`
			before, err := v.Parse([]byte(raw), "workbuddycn-sample.json")
			if err != nil {
				t.Fatal(err)
			}
			old := before.Native.(*Credential)
			old.FilePath = filepath.Join(t.TempDir(), "sample.json")
			if err := os.WriteFile(old.FilePath, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			calls := 0
			installHostHTTP(t, func(method, url string) (int, string) {
				calls++
				if calls > 1 || method != "POST" || !strings.HasSuffix(url, tokenRefreshPath) {
					t.Fatal("意外的宿主请求")
				}
				if tc.name == "rejected" {
					return 401, tc.body
				}
				return 200, tc.body
			})
			start := time.Now().Unix()
			after, changed, err := core.RefreshVendor(v, t.Context(), before)
			if calls != 1 || changed != tc.changed || (err != nil) != tc.failed {
				t.Errorf("调用=%d，变化=%t，错误=%v", calls, changed, err)
			}
			if data, readErr := os.ReadFile(old.FilePath); readErr != nil || string(data) != raw {
				t.Error("交换阶段提前写了原文件")
			}
			if !old.UnchangedSince("a", "r") || old.ExpiresAt != 12 || old.Domain != "old.cn" || before.Token != "a" || before.RefreshToken != "r" || before.ExpiresAt != 12 {
				t.Error("原凭证被原地修改")
			}
			if tc.failed {
				if after != nil {
					t.Fatal("失败不得发布新凭证")
				}
				return
			}
			if after == nil || after == before || after.Native == old {
				t.Fatal("续期未生成独立快照")
			}
			n := after.Native.(*Credential)
			if after.Token != tc.access || after.RefreshToken != tc.refresh || !n.UnchangedSince(tc.access, tc.refresh) || n.Domain != tc.domain || after.ExpiresAt != n.ExpiresAt {
				t.Fatal("归一凭证、原生凭证与响应不一致")
			}
			if tc.expiry && (n.ExpiresAt < start+60 || n.ExpiresAt > time.Now().Unix()+60) || !tc.expiry && n.ExpiresAt != 12 {
				t.Fatalf("有效期=%d", n.ExpiresAt)
			}
			if after.Label != "n" || after.FileID != before.FileID || after.VendorID != v.ID() || after.Region != "cn" || after.UID != "u" || after.AuthMode != "oauth" || n.Realm() != RegionCN || n.UID != "u" || n.Nickname != "n" || n.DeviceToken != "d" || n.EnterpriseID != "org" {
				t.Fatal("续期丢失账号属性")
			}
		})
	}
}

func TestConfigureAppliesUADefaults(t *testing.T) {
	dir := t.TempDir()
	rt := newRuntime(core.Env{})
	rt.configure(core.Settings{
		EnabledRealms: []string{"cn"},
		MachineSalt:   "salt-1",
		StateDir:      dir,
	}, map[string]string{
		"workbuddy_client_version": "9.9.9",
	})

	cfg := *rt.cfg.Load()
	if cfg.clientVersion != "9.9.9" {
		t.Fatalf("client version = %q", cfg.clientVersion)
	}
	if *rt.salt.Load() != "salt-1" {
		t.Fatalf("install salt = %q", *rt.salt.Load())
	}
	if len(cfg.enabledRealms) != 1 || cfg.enabledRealms[0] != "cn" {
		t.Fatalf("realms = %#v", cfg.enabledRealms)
	}

}

// TestWorkBuddyRuntimeIsolated 验证两个运行时的提示词、档位表与机器盐互不污染。
func TestWorkBuddyRuntimeIsolated(t *testing.T) {
	first := newRuntime(core.Env{})
	second := newRuntime(core.Env{})

	first.configure(core.Settings{MachineSalt: "salt-first"}, map[string]string{
		"workbuddy_client_version": "9.9.9",
	})
	second.configure(core.Settings{MachineSalt: "salt-second"}, map[string]string{
		"workbuddy_client_version": "8.8.8",
	})
	first.setEffortTables(
		map[string]string{"glm-5.2": "high"},
		map[string][]string{"glm-5.2": {"low", "high"}},
	)
	second.setEffortTables(
		map[string]string{"glm-5.2": "low"},
		map[string][]string{"glm-5.2": {"low"}},
	)

	if got := *first.salt.Load(); got != "salt-first" {
		t.Fatalf("first salt = %q", got)
	}
	if got := *second.salt.Load(); got != "salt-second" {
		t.Fatalf("second salt = %q", got)
	}
	if got := first.cfg.Load().clientVersion; got != "9.9.9" {
		t.Fatalf("first client version = %q", got)
	}
	if got := second.cfg.Load().clientVersion; got != "8.8.8" {
		t.Fatalf("second client version = %q", got)
	}
	defaults, supported := first.effortTables()
	if defaults["glm-5.2"] != "high" || len(supported["glm-5.2"]) != 2 {
		t.Fatalf("first effort tables = %#v / %#v", defaults, supported)
	}
	defaults, supported = second.effortTables()
	if defaults["glm-5.2"] != "low" || len(supported["glm-5.2"]) != 1 {
		t.Fatalf("second effort tables = %#v / %#v", defaults, supported)
	}
}

// TestDeriveIDStabilityAndIsolation 验证设备指纹的稳定性与隔离性。
func TestDeriveIDStabilityAndIsolation(t *testing.T) {
	rt := newRuntime(core.Env{})
	setSalt := func(s string) { value := s; rt.salt.Store(&value) }
	setSalt("salt-a")
	first := rt.deriveID("uid-1", "machine")
	second := rt.deriveID("uid-1", "machine")
	if first != second {
		t.Fatal("deriveID must be stable for the same input")
	}
	if len(first) != 36 {
		t.Fatalf("deriveID length = %d, want 36 (official device id shape)", len(first))
	}
	if rt.deriveID("uid-2", "machine") == first {
		t.Fatal("different accounts must get different fingerprints")
	}
	// 换机器盐 = 换设备：指纹必须整体漂移。
	setSalt("salt-b")
	if rt.deriveID("uid-1", "machine") == first {
		t.Fatal("changing the install salt must change fingerprints")
	}
}

// TestBuildCacheKeyIsolatesAccounts 验证缓存键的账号隔离。
//
// uid 前缀是硬隔离因子：跨账号复用同一 cache key 会让上游命中
// 错账号的前缀缓存，泄露对方对话内容。
func TestBuildCacheKeyIsolatesAccounts(t *testing.T) {
	keyA := buildCacheKey("account-aaaa1111", "conv-1")
	keyB := buildCacheKey("account-bbbb2222", "conv-1")
	if keyA == keyB {
		t.Fatal("different accounts must produce different cache keys")
	}
	if !strings.HasPrefix(keyA, "wb2a-account-") {
		t.Fatalf("cache key should carry the uid prefix: %q", keyA)
	}
	if buildCacheKey("account-aaaa1111", "conv-1") != keyA {
		t.Fatal("cache key must be deterministic")
	}
}

// TestCheckinUnsupportedReasonEnterprise 企业账号没有签到活动。
//
// 企业账号打 daily-checkin 恒得到 400 code 10001；如果仍按「支持签到」处理，
// 自动任务每天会给它记一条失败日志。判据是凭证里的企业租户 id。
func TestCheckinUnsupportedReasonEnterprise(t *testing.T) {
	personal := testTaskCredential("uid-personal")
	if reason := checkinUnsupportedReason(personal); reason != "" {
		t.Fatalf("个人账号应支持签到，得到 reason=%q", reason)
	}

	enterprise := testTaskCredential("uid-enterprise")
	enterprise.EnterpriseID = "fysxmvfpz6dc"
	reason := checkinUnsupportedReason(enterprise)
	if !strings.Contains(reason, "企业账号") {
		t.Fatalf("企业账号的不可签到原因必须可读，得到 %q", reason)
	}

	// 国际版走每日活跃奖励，与国内版签到端点无关。
	global := testGlobalCredential("uid-global-enterprise")
	global.EnterpriseID = "ent-global"
	if reason := checkinUnsupportedReason(global); reason != "" {
		t.Fatalf("国际版活跃奖励不受国内企业判定影响，得到 reason=%q", reason)
	}
}

func TestWBEvidenceHealth(t *testing.T) {
	v := newInstance(core.Env{}, RegionCN).(*adapter)
	g := newInstance(core.Env{}, RegionGlobal).(*adapter)
	c := &core.Credential{FileID: "same", UID: "marker", Region: "cn", VendorID: v.ID(), RefreshToken: "r"}
	v.renewals.Bind(c)
	global := &core.Credential{FileID: "same", Region: "global", VendorID: g.ID(), RefreshToken: "r"}
	g.renewals.Bind(global)
	x := v.renewals.Events(c)
	for _, tc := range []struct{ stage, reason, health string }{
		{"authorization", "success", "unverified"}, {"quota", "success", "unverified"}, {"renewal", "network", "network"}, {"quota", "success", "network"},
		{"renewal", "invalid_response", "renewal_error"}, {"chat", "success", "healthy"}, {"chat", "canceled", "healthy"}, {"renewal", "rejected", "renewal_error"},
		{"renewal", "success", "healthy"}, {"renewal", "save_error", "save_error"}, {"chat", "success", "save_error"}, {"renewal", "revoked", "reauthorize"}, {"quota", "success", "reauthorize"}, {"renewal", "network", "reauthorize"},
	} {
		x.Record(core.SafeEvent{Stage: tc.stage, Reason: tc.reason})
		if d := x.Snapshot(); d.Health != tc.health {
			t.Errorf("%s/%s：%s", tc.stage, tc.reason, d.Health)
		}
	}
	if d, ok := g.renewals.Diagnostics("same"); !ok || d.Region != "global" || len(d.Events) > 0 || d.Health != "unverified" {
		t.Error("同名跨区污染")
	}
	for name := range loadSeed().Context {
		b, _ := json.Marshal(v.renewals.SafeModel(name))
		if string(b) != `"`+name+`"` {
			t.Error("官方模型未原样显示")
		}
		break
	}
}

func TestWBEvidenceChat(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, body, want string
			err              error
		}{
			{"ok", `data: {"choices":[{"delta":{"content":"SECRET-WB"},"finish_reason":"stop"}]}`, "success", nil},
			{"tool", `data: {"choices":[{"delta":{"tool_calls":[{"function":{"name":"lookup","arguments":"{\"q\":\"SECRET-WB\"}"}}]},"finish_reason":"tool_calls"}]}`, "success", nil},
			{"length", `data: {"choices":[{"delta":{"content":"part"},"finish_reason":"length"}]}`, "length", nil},
			{"empty", "data: [DONE]\n\n", "empty", nil}, {"abort", `data: {"choices":[{"finish_reason":"abort"}]}` + "\n\ndata: [DONE]\n\n", "aborted", nil},
			{"eof", `data: {"choices":[{"delta":{"content":"part"}}]}`, "interrupted", nil}, {"broken", "", "interrupted", io.ErrUnexpectedEOF},
			{"cancel", "", "canceled", context.Canceled}, {"business", `data: {"error":{"code":"SECRET-WB","message":"SECRET-WB"}}`, "business", nil},
		} {
			t.Run(fmt.Sprintf("%t/%s", stream, tc.name), func(t *testing.T) {
				v := newInstance(core.Env{Host: staticStateDirHost{stateDir: t.TempDir()}}, RegionCN).(*adapter)
				c := &core.Credential{FileID: "SECRET-WB", UID: "uid", Region: "cn", VendorID: v.ID(), Token: "SECRET-WB", RefreshToken: "rt", Native: testTaskCredential("uid")}
				v.renewals.Bind(c)
				reads := 0
				hostbridge.Configure(func(_ string, method string, _ any) (json.RawMessage, error) {
					switch method {
					case pluginabi.MethodHostHTTPDoStream:
						return json.RawMessage(`{"status_code":200,"stream_id":"mock"}`), nil
					case pluginabi.MethodHostHTTPStreamRead:
						reads++
						if reads > 2 {
							panic("多余读取")
						}
						if tc.err != nil {
							return nil, tc.err
						}
						if reads == 1 {
							return json.Marshal(map[string]any{"payload": []byte(tc.body)})
						}
						return json.RawMessage(`{"done":true}`), nil
					case pluginabi.MethodHostHTTPStreamClose:
						return json.RawMessage(`{}`), nil
					}
					panic("意外回调")
				})
				t.Cleanup(func() { hostbridge.Configure(nil) })
				req := &core.ExecuteRequest{Model: "SECRET-WB", Payload: []byte(`{"messages":[{"role":"user","content":"SECRET-WB"}]}`)}
				if stream {
					_ = v.ExecuteStream(t.Context(), c, req, &wbPolicySink{})
				} else {
					_, _ = v.Execute(t.Context(), c, req)
				}
				d, ok := v.renewals.Diagnostics(c.FileID)
				if !ok {
					t.Fatal("缺账号诊断")
				}
				raw, _ := json.Marshal(d)
				if strings.Contains(string(raw), "SECRET-WB") {
					t.Fatal("对话或账号标记泄露")
				}
				if tc.want == "success" || tc.want == "length" {
					if d.Success["chat"].IsZero() || d.Health != "healthy" || d.LastChat != tc.want || len(d.Events) != 0 {
						t.Errorf("未记录正常终态 %s", raw)
					}
					return
				}
				if tc.want == "canceled" {
					if len(d.Events) != 0 || d.Health != "unverified" {
						t.Error("取消计为上游故障")
					}
					return
				}
				if len(d.Events) != 1 || d.Events[0].Count != 1 || d.Events[0].Reason != tc.want || d.Events[0].Stage != "chat" || d.Events[0].Model == v.renewals.SafeModel("") {
					t.Errorf("对话未单次归因 %s", raw)
				}
			})
		}
	}
}
