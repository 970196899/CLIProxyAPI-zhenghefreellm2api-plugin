package admin

import (
	"context"
	"encoding/json"
	"testing"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
)

func TestWBQuotaViewAt(t *testing.T) {
	for _, tc := range []struct {
		name, raw     string
		remain, total float64
		numbers       bool
	}{
		{"enterprise", `{"ok":true,"credit_available":true,"remain":1995,"total":2000,"metrics":[{"key":"credit_remain","value":1995.89},{"key":"credit_total","value":2000}]}`, 1995.89, 2000, true},
		{"unknown", `{"credit_available":false}`, 0, 0, false},
		{"exhausted", `{"ok":true,"credit_available":true,"metrics":[{"key":"credit_remain","value":0},{"key":"credit_total","value":500}]}`, 0, 500, true},
		{"legacy", `{"ok":true,"remain":42,"total":55,"metrics":[{"key":"credit_remain","value":99}]}`, 42, 55, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var q quotaResult
			if err := json.Unmarshal([]byte(tc.raw), &q); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(q)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err = json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if tc.numbers {
				if got["remain"] != tc.remain || got["total"] != tc.total {
					t.Errorf("数值失真 %s", raw)
				}
			} else if got["credit_available"] != false || got["remain"] != nil || got["total"] != nil {
				t.Errorf("无依据不能显示零值 %s", raw)
			}
			if tc.name == "legacy" && got["credit_available"] != nil {
				t.Error("影响未参与的供应商")
			}
		})
	}
}

// quotaVendor / plainVendor 用于验证「能力标志」与「查询结果」是两件事。
type quotaCapableVendor struct{ fakeVendor }

func (v *quotaCapableVendor) Quota(context.Context, *core.Credential) (*pluginapi.QuotaFetchResponse, error) {
	return &pluginapi.QuotaFetchResponse{}, nil
}

// TestSupportsQuotaComesFromCapability 锁定额度列的状态判定来源。
//
// 页面过去靠「结果里有没有这条」反推状态，于是「上游没有额度接口」（Cline
// ZEN）与「还没查」无法区分，账号会永久停在「查询中…」。能力必须来自接口断言。
func TestSupportsQuotaComesFromCapability(t *testing.T) {
	plain := &fakeVendor{Meta: core.Meta{VendorID: "plain"}}
	if supportsQuota(plain) {
		t.Fatal("vendor without QuotaProvider must report supports_quota=false")
	}
	capable := &quotaCapableVendor{fakeVendor{Meta: core.Meta{VendorID: "capable"}}}
	if !supportsQuota(capable) {
		t.Fatal("vendor implementing QuotaProvider must report supports_quota=true")
	}
}

// TestQuotaCacheKeyIsolatedByVendorAndAccount 锁定额度缓存键的唯一性。
//
// 键里必须同时含供应商与账号身份：过去把 Name / Label / AuthIndex 也当键，
// 跨供应商同名就会互相串值（Cline 账号显示 WorkBuddy 额度的事故）。
func TestQuotaCacheKeyIsolatedByVendorAndAccount(t *testing.T) {
	if quotaCacheKey("workbuddycn", "a", "") == quotaCacheKey("cline", "a", "") {
		t.Fatal("cache key must include vendor: same account id across vendors must not collide")
	}
	if quotaCacheKey("workbuddycn", "a", "") == quotaCacheKey("workbuddycn", "b", "") {
		t.Fatal("cache key must include account identity")
	}
	if quotaCacheKey("", "a", "") != "" || quotaCacheKey("v", "", "") != "" {
		t.Fatal("incomplete identity must produce no key")
	}
	if quotaCacheKey("v", "", "auth-1") == "" {
		t.Fatal("AuthID must serve as a fallback identity when FileID is empty")
	}
}

// TestQuotaCacheIsolatedByVendor 锁定读取侧：同名账号跨供应商不共享额度。
func TestQuotaCacheIsolatedByVendor(t *testing.T) {
	s := &Service{quotaCache: map[string]quotaResult{}}
	s.cacheQuotaResult(quotaResult{VendorID: "workbuddycn", UID: "acc-1", Remain: 10, Total: 20})
	if q := s.getCachedQuota("cline", "acc-1", "auth-1"); q != nil {
		t.Fatalf("must not read another vendor's quota: %+v", q)
	}
	if q := s.getCachedQuota("workbuddycn", "acc-1", "auth-1"); q == nil || q.Remain != 10 {
		t.Fatalf("own quota must be readable, got %+v", q)
	}
}
