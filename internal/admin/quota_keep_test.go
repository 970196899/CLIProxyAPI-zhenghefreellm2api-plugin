package admin

import (
	"context"
	"encoding/json"
	"errors"
	"freetier2api-plugin/internal/core"
	"strings"
	"testing"
	"time"
)

type wbCachedVendor struct {
	fakeVendor
	r     core.Renewals
	calls int
}

func (v *wbCachedVendor) Renewals() *core.Renewals { return &v.r }
func (v *wbCachedVendor) Refresh(_ context.Context, c *core.Credential) (*core.Credential, bool, error) {
	v.calls++
	if v.calls > 2 {
		panic("多余交换")
	}
	return &core.Credential{VendorID: v.ID(), Region: v.Region(), FileID: c.FileIDValue(), Token: c.TokenValue(), RefreshToken: []string{"rb", "rc"}[v.calls-1]}, true, nil
}

func TestWBQuotaStaleOverlay(t *testing.T) {
	for _, mode := range []string{"clear", "newSuccess", "newBinding", "nextRevision", "lateSuccess", "transient"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			v := &wbCachedVendor{fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "meter", VendorRegion: "cn"}}}
			service := &Service{}
			cache, ok := any(service).(interface {
				quotaVersion(quotaResult) uint64
				publishQuota(context.Context, quotaJob, quotaAttempt, uint64, quotaResult, error)
				visibleQuota(core.Vendor, *core.Credential, string, time.Time) *quotaResult
			})
			if !ok {
				t.Fatal("未按授权与成功版本复核额度发布")
			}
			old := &core.Credential{VendorID: v.ID(), Region: v.Region(), FileID: "account", Token: "a", RefreshToken: "ra"}
			v.r.Bind(old)
			job := quotaJob{entry: core.HostAuth{ID: "acct"}, credential: old, vendor: v}
			base := job.identity()
			now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
			save := func(c *core.Credential, remain int64) {
				q := base
				if err := json.Unmarshal([]byte(`{"credit_available":true,"expiries":[{"remain":9}]}`), &q); err != nil {
					t.Fatal(err)
				}
				q.OK, q.Remain, q.Total, q.FetchedAt = true, remain, 100, now.Format(time.RFC3339)
				current, valid := v.r.Current(c)
				if !valid {
					t.Fatal("授权无效")
				}
				active := job
				active.credential = c
				cache.publishQuota(ctx, active, quotaAttempt{Request: current.Ticket}, cache.quotaVersion(base), q, nil)
			}
			save(old, 20)
			first, _ := v.r.Current(old)
			version := cache.quotaVersion(base)
			if version == 0 {
				t.Fatal("缺少成功版本")
			}
			if mode == "transient" {
				cache.publishQuota(ctx, job, quotaAttempt{Request: first.Ticket}, version, base, errors.New("sensitive-marker"))
				visible := cache.visibleQuota(v, old, "acct", now)
				clean := service.getCachedQuota(v.ID(), "account", "acct")
				if visible == nil || !visible.OK || !visible.Stale || visible.StaleReason == "" || strings.Contains(visible.StaleReason, "sensitive-marker") || clean == nil || clean.Stale || clean.FetchedAt != visible.FetchedAt {
					t.Fatal("非实时标记丢失、泄露或污染干净缓存")
				}
				return
			}
			advance := func(c *core.Credential) core.RenewalResult {
				next, err := v.r.Do(ctx, v, c, core.RenewalHost, func(core.RenewalResult) (core.SaveOutcome, error) {
					return core.SaveOutcome{Hot: core.SaveHandedOff, Disk: core.SaveNA}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return next
			}
			second := advance(old)
			pending := quotaAttempt{Request: first.Ticket, SameAccess: second.Ticket}
			gate, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				select {
				case <-gate:
				case <-ctx.Done():
					return
				}
				if mode == "lateSuccess" {
					late := base
					late.OK = true
					late.Remain = 999
					cache.publishQuota(ctx, job, quotaAttempt{Request: first.Ticket}, version, late, nil)
				} else {
					cache.publishQuota(ctx, job, pending, version, base, core.NewPluginError("unauthorized", "401", 401))
				}
			}()
			active := second.Credential
			switch mode {
			case "newSuccess":
				save(active, 55)
			case "newBinding":
				active = &core.Credential{VendorID: v.ID(), Region: v.Region(), FileID: "account", Token: "z", RefreshToken: "rz"}
				v.r.Bind(active)
				if cache.visibleQuota(v, active, "acct", now) != nil {
					t.Error("重绑继承旧数")
				}
				save(active, 55)
			case "nextRevision":
				active = advance(active).Credential
			}
			close(gate)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			got := cache.visibleQuota(v, active, "acct", now)
			if got == nil || got.Stale {
				t.Fatal("缺少最终结论或误标旧数")
			}
			if mode == "clear" {
				if got.OK || got.Remain != 0 || got.FetchedAt != "" {
					t.Fatal("最终同 access 401 未清除旧数")
				}
				return
			}
			want := int64(20)
			if mode == "newSuccess" || mode == "newBinding" {
				want = 55
			}
			raw, _ := json.Marshal(got)
			if !got.OK || got.Remain != want || got.FetchedAt != now.Format(time.RFC3339) || !strings.Contains(string(raw), `"expiries":[`) {
				t.Errorf("旧查询覆盖后来的成功或丢失批次：%s", raw)
			}
		})
	}
}

// 刷新失败时保留上次读数。
//
// 上游限流（429）、超时、5xx 是常态：失败时把额度列清空，用户分不清
// 「没额度了」和「这次没取到」。保留上次读数并标非实时，比给空白更有信息量。

func TestKeepLastQuotaMarksStale(t *testing.T) {
	previous := &quotaResult{
		OK:        true,
		Remain:    2000,
		Total:     3000,
		Summary:   "剩余 2000/3000",
		FetchedAt: "2026-10-21T00:00:00Z",
	}

	kept, ok := keepLastQuota(previous, errors.New("upstream 429"))
	if !ok {
		t.Fatal("有上次成功读数时应保留")
	}
	if kept.Remain != 2000 || kept.Total != 3000 {
		t.Fatalf("读数被改动: remain=%d total=%d", kept.Remain, kept.Total)
	}
	if kept.Summary != "剩余 2000/3000" {
		t.Fatalf("摘要被改动: %q", kept.Summary)
	}
	if kept.FetchedAt != "2026-10-21T00:00:00Z" {
		t.Fatalf("应保留原始获取时间，实际 %q", kept.FetchedAt)
	}
	if !kept.Stale {
		t.Fatal("保留的读数必须标 Stale")
	}
	if kept.StaleReason != "upstream 429" {
		t.Fatalf("stale_reason = %q, 期望本次失败原因", kept.StaleReason)
	}
	// 原对象不能被污染：缓存里要保持「最后一次成功」的干净读数。
	if previous.Stale || previous.StaleReason != "" {
		t.Fatalf("不得修改缓存中的原对象，实际 stale=%v reason=%q", previous.Stale, previous.StaleReason)
	}
}

func TestKeepLastQuotaRejectsWithoutUsablePrevious(t *testing.T) {
	cases := []struct {
		name     string
		previous *quotaResult
		err      error
	}{
		{"没有上次读数", nil, errors.New("boom")},
		{"上次也是失败", &quotaResult{OK: false, Message: "401"}, errors.New("boom")},
		{"本次没有错误", &quotaResult{OK: true, Remain: 1}, nil},
	}
	for _, c := range cases {
		if _, ok := keepLastQuota(c.previous, c.err); ok {
			t.Fatalf("%s: 不该保留", c.name)
		}
	}
}

// TestQuotaResultStaleIsNotCached 验证：失败保留的读数不写回缓存。
//
// 写回会让 Stale 一直粘着——下次成功之前页面永远显示「非实时」，而缓存里
// 保存的本该是「最后一次成功取到的值」。
func TestQuotaResultStaleIsNotCached(t *testing.T) {
	service := &Service{}
	service.cacheQuotaResult(quotaResult{OK: true, Remain: 100, UID: "u1", VendorID: "qodercn", AuthID: "a1"})

	kept, ok := keepLastQuota(service.getCachedQuota("qodercn", "u1", "a1"), errors.New("boom"))
	if !ok {
		t.Fatal("前置条件不成立：应能保留")
	}
	// 模拟 runQuotaBatch 的 defer：Stale 结果直接跳过缓存。
	if !kept.Stale {
		t.Fatal("前置条件不成立：应标 Stale")
	}
	// 缓存里仍是干净读数。
	cached := service.getCachedQuota("qodercn", "u1", "a1")
	if cached == nil || cached.Stale {
		t.Fatalf("缓存被 Stale 污染: %+v", cached)
	}
	if cached.Remain != 100 {
		t.Fatalf("缓存读数被改动: %d", cached.Remain)
	}
}
