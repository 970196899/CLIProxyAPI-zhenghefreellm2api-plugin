package admin

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/state"
)

// refreshingVendor 同时实现 StaticModels 与 ModelRefresher，用来验证
// 「强制刷新走 RefreshModels、常规探测走 StaticModels」这条分流。
//
// 计数用 atomic：探测在后台 goroutine 里跑（EnsureModels），测试在主 goroutine
// 读计数，普通 int 会被 -race 判成数据竞争（CI 的 race 门禁会挂）。
type refreshingVendor struct {
	fakeVendor
	models       []pluginapi.ModelInfo
	staticCalls  atomic.Int32
	refreshCalls atomic.Int32
}

func (v *refreshingVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.staticCalls.Add(1)
	return v.models, nil
}

func (v *refreshingVendor) RefreshModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.refreshCalls.Add(1)
	return v.models, nil
}

func TestProbeModelsForcePrefersRefresher(t *testing.T) {
	vendor := &refreshingVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		models:     []pluginapi.ModelInfo{{ID: "glm-5.4"}},
	}
	catalog := newTestCatalog(t)

	if _, err := catalog.probeModels(context.Background(), vendor, false); err != nil {
		t.Fatal(err)
	}
	if vendor.staticCalls.Load() != 1 || vendor.refreshCalls.Load() != 0 {
		t.Fatalf("非强制探测应走 StaticModels：static=%d refresh=%d", vendor.staticCalls.Load(), vendor.refreshCalls.Load())
	}

	if _, err := catalog.probeModels(context.Background(), vendor, true); err != nil {
		t.Fatal(err)
	}
	if vendor.refreshCalls.Load() != 1 {
		t.Fatalf("强制探测应走 RefreshModels：static=%d refresh=%d", vendor.staticCalls.Load(), vendor.refreshCalls.Load())
	}
}

// TestEnsureModelsRespectsFreshnessTTL verifies that the page reuses a fresh
// catalog and refreshes it once the cache has expired.
func TestEnsureModelsRespectsFreshnessTTL(t *testing.T) {
	vendor := &refreshingVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		models:     []pluginapi.ModelInfo{{ID: "hy4flash-free"}},
	}
	catalog := newIsolatedTestCatalog(t, nil)
	catalog.CacheProbedModels("workbuddycn", vendor.models)

	catalog.EnsureModels(vendor)
	if got := vendor.refreshCalls.Load(); got != 0 {
		t.Fatalf("fresh cache should not refresh upstream, got %d calls", got)
	}

	catalog.mu.Lock()
	entry := catalog.cached["workbuddycn"]
	entry.fetchedAt = time.Now().Add(-modelProbeStaleTTL - time.Minute)
	catalog.cached["workbuddycn"] = entry
	catalog.mu.Unlock()

	catalog.EnsureModels(vendor)
	if !catalog.WaitProbes(2 * time.Second) {
		t.Fatal("缓存过期后补探测未在超时内完成")
	}
	if vendor.refreshCalls.Load() == 0 {
		t.Fatal("缓存过期后 EnsureModels 应触发 RefreshModels")
	}
	before := vendor.refreshCalls.Load()
	catalog.EnsureModels(vendor)
	if !catalog.WaitProbes(2 * time.Second) {
		t.Fatal("二次补探测未在超时内完成")
	}
	if got := vendor.refreshCalls.Load(); got != before {
		t.Fatalf("3-minute fresh cache should reuse the last refresh, before=%d after=%d", before, got)
	}
}

// newIsolatedTestCatalog 创建带受控临时目录的 Catalog，注册唯一清理回调：
// 先执行幂等 release() 解除测试桩阻塞，再调用 catalog.WaitProbes(2s)；
// 仅确认所有后台探测与 persistProbed 写盘已退出才删除临时目录，超时明确报错并跳过删目录，
// 彻底避免后台写盘与目录清理并发竞态。
func newIsolatedTestCatalog(t *testing.T, release func(), extraVendors ...core.Vendor) *Catalog {
	t.Helper()
	dir, errDir := os.MkdirTemp("", "catalog-refresh-*")
	if errDir != nil {
		t.Fatalf("mkdirtemp: %v", errDir)
	}
	store := state.NewStore()
	store.Configure(dir)
	if _, err := store.Load(); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("load store: %v", err)
	}
	registry := core.NewRegistry()
	base := []core.Vendor{
		&fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB CN", VendorRegion: "cn"}},
		&fakeVendor{Meta: core.Meta{VendorID: "workbuddyglobal", VendorName: "WB Global", VendorRegion: "global"}},
		&fakeVendor{Meta: core.Meta{VendorID: "codearts", VendorName: "CodeArts", VendorRegion: "cn"}},
	}
	for _, v := range append(base, extraVendors...) {
		if err := registry.Register(v); err != nil {
			_ = os.RemoveAll(dir)
			t.Fatalf("register %s: %v", v.ID(), err)
		}
	}
	catalog := NewCatalog(store, registry)
	t.Cleanup(func() {
		if release != nil {
			release()
		}
		if !catalog.WaitProbes(2 * time.Second) {
			t.Errorf("cleanup: 后台探测未在 2s 内结束，跳过删除临时目录 %s 以避免并发竞态", dir)
			return
		}
		if errRm := os.RemoveAll(dir); errRm != nil {
			t.Errorf("cleanup remove dir %s: %v", dir, errRm)
		}
	})
	return catalog
}

type blockingRefreshVendor struct {
	fakeVendor
	blockCh <-chan struct{}
	models  []pluginapi.ModelInfo
}

func (v *blockingRefreshVendor) StaticModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-v.blockCh:
		return v.models, nil
	}
}

func (v *blockingRefreshVendor) RefreshModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	return v.StaticModels(ctx)
}

// TestWaitProbesReportsTimeoutAndCompletion 锁定 WaitProbes 返回布尔完成态：
// 阻塞超时返回 false，解除阻塞完成后返回 true 且 ProbesRunning 归零。
func TestWaitProbesReportsTimeoutAndCompletion(t *testing.T) {
	blockCh := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(blockCh) }) }

	catalog := newIsolatedTestCatalog(t, release)
	vendor := &blockingRefreshVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		blockCh:    blockCh,
		models:     []pluginapi.ModelInfo{{ID: "glm-5.4"}},
	}

	catalog.EnsureModels(vendor)
	if catalog.WaitProbes(20 * time.Millisecond) {
		t.Fatal("探测仍在阻塞时 WaitProbes(20ms) 必须返回 false")
	}

	release()
	if !catalog.WaitProbes(2 * time.Second) {
		t.Fatal("解除阻塞后 WaitProbes(2s) 必须返回 true")
	}
	if running := catalog.ProbesRunning(); running != 0 {
		t.Fatalf("ProbesRunning = %d; want 0", running)
	}
}

type failingRefreshVendor struct {
	fakeVendor
	calls atomic.Int32
}

func (v *failingRefreshVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.calls.Add(1)
	return nil, errors.New("upstream 500")
}

func (v *failingRefreshVendor) RefreshModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	return v.StaticModels(ctx)
}

// TestEnsureModelsFailureCooldownRespects30s 锁定成功缓存 3m 与失败冷却 30s 硬数值。
func TestEnsureModelsFailureCooldownRespects30s(t *testing.T) {
	if modelProbeStaleTTL != 3*time.Minute {
		t.Fatalf("modelProbeStaleTTL = %v; want 3m", modelProbeStaleTTL)
	}
	if modelProbeTTL != 30*time.Second {
		t.Fatalf("modelProbeTTL = %v; want 30s", modelProbeTTL)
	}

	catalog := newIsolatedTestCatalog(t, nil)
	vendor := &failingRefreshVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
	}

	catalog.EnsureModels(vendor)
	if !catalog.WaitProbes(2 * time.Second) {
		t.Fatal("首次失败探测未在 2s 内结束")
	}
	if got := vendor.calls.Load(); got != 1 {
		t.Fatalf("calls after first probe = %d; want 1", got)
	}

	// 30s 冷却期内再次触发不得重复打上游。
	catalog.EnsureModels(vendor)
	if !catalog.WaitProbes(2 * time.Second) {
		t.Fatal("冷却期内 WaitProbes 应立即返回 true")
	}
	if got := vendor.calls.Load(); got != 1 {
		t.Fatalf("calls within 30s cooldown = %d; want 1", got)
	}

	// 回拨 probeAt 超过 30s 后允许再次探测。
	catalog.probeMu.Lock()
	catalog.probeAt["workbuddycn"] = time.Now().Add(-31 * time.Second)
	catalog.probeMu.Unlock()

	catalog.EnsureModels(vendor)
	if !catalog.WaitProbes(2 * time.Second) {
		t.Fatal("冷却过期后的补探测未在 2s 内结束")
	}
	if got := vendor.calls.Load(); got != 2 {
		t.Fatalf("calls after cooldown expired = %d; want 2", got)
	}
}

type scriptedExpiredVendor struct {
	fakeVendor
	step      atomic.Int32
	step1Held chan struct{}
	step1Go   chan struct{}
}

func (v *scriptedExpiredVendor) ProbeModelsWithExpired(ctx context.Context, _ bool) (core.ModelProbeOutcome, error) {
	n := v.step.Add(1)
	if n == 1 {
		close(v.step1Held)
		select {
		case <-v.step1Go:
		case <-ctx.Done():
			return core.ModelProbeOutcome{}, ctx.Err()
		}
		return core.ModelProbeOutcome{
			Models:  nil,
			Expired: []string{"trial-expired"},
		}, nil
	}
	return core.ModelProbeOutcome{
		Models: []pluginapi.ModelInfo{
			{ID: "trial-expired"},
			{ID: "normal-model"},
		},
		Expired: nil,
	}, nil
}

// TestProbeOutcomeBindsExpiredIDsPerCallUnderConcurrency 锁定无状态原子结果绑定：
// 两个并发探测交错完成时，各自的 ModelProbeOutcome 绝不会互相覆盖或串用过期列表，
// 且 cacheProbedOutcome 仅精准剔除 trial-expired、保留 normal-model。
func TestProbeOutcomeBindsExpiredIDsPerCallUnderConcurrency(t *testing.T) {
	var _ core.ModelProberWithExpired = (*scriptedExpiredVendor)(nil)

	vendor := &scriptedExpiredVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		step1Held:  make(chan struct{}),
		step1Go:    make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(vendor.step1Go) }) }
	catalog := newIsolatedTestCatalog(t, release)

	type callRes struct {
		out core.ModelProbeOutcome
		err error
	}
	ch1 := make(chan callRes, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	go func() {
		out, err := catalog.probeModels(ctx, vendor, true)
		ch1 <- callRes{out: out, err: err}
	}()

	select {
	case <-vendor.step1Held:
	case <-ctx.Done():
		t.Fatal("probe 1 did not enter barrier")
	}

	// 在探测 1 挂起期间完成探测 2 并写入缓存（含 trial-expired 与 normal-model）。
	out2, err2 := catalog.probeModels(ctx, vendor, true)
	if err2 != nil {
		t.Fatalf("probe 2 error = %v", err2)
	}
	if len(out2.Expired) != 0 || len(out2.Models) != 2 {
		t.Fatalf("probe 2 outcome = %+v; want 2 models and no expired", out2)
	}
	catalog.cacheProbedOutcome("workbuddycn", out2)

	// 放行探测 1，验证其原子返回的 Expired 仍精准为 ["trial-expired"]，且仅删 trial-expired 保留 normal-model。
	release()
	var res1 callRes
	select {
	case res1 = <-ch1:
	case <-ctx.Done():
		t.Fatal("probe 1 did not return after release")
	}
	if res1.err != nil {
		t.Fatalf("probe 1 error = %v", res1.err)
	}
	if len(res1.out.Expired) != 1 || res1.out.Expired[0] != "trial-expired" {
		t.Fatalf("probe 1 expired = %v; want [trial-expired]", res1.out.Expired)
	}
	wrote, purged := catalog.cacheProbedOutcome("workbuddycn", res1.out)
	if !wrote || !purged {
		t.Fatalf("cacheProbedOutcome(probe1) = (%v, %v); want (true, true)", wrote, purged)
	}
	got := catalog.Registered("workbuddycn")
	if len(got) != 1 || got[0].ID != "normal-model" {
		t.Fatalf("Registered after purging trial-expired = %+v; want [normal-model]", got)
	}
}

type orderedConcurrentVendor struct {
	fakeVendor
	callNum    atomic.Int32
	firstStart chan struct{}
	firstGo    chan struct{}
}

func (v *orderedConcurrentVendor) StaticModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	return v.RefreshModels(ctx)
}

func (v *orderedConcurrentVendor) RefreshModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	n := v.callNum.Add(1)
	if n == 1 {
		close(v.firstStart)
		select {
		case <-v.firstGo:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return []pluginapi.ModelInfo{{ID: "stale-model"}}, nil
	}
	return []pluginapi.ModelInfo{{ID: "fresh-model"}}, nil
}

// TestStaleConcurrentProbeDoesNotOverwriteNewerResult 锁定探测代次守卫：
// EnsureModels 先发起探测 1（返回旧模型 stale-model），期间 probeVendors 发起探测 2
// 并先完成（写入 fresh-model）；随后较晚返回的探测 1 必须被代次守卫丢弃，绝不得用旧结果
// 覆盖内存缓存或 state.json。
func TestStaleConcurrentProbeDoesNotOverwriteNewerResult(t *testing.T) {
	vendor := &orderedConcurrentVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		firstStart: make(chan struct{}),
		firstGo:    make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(vendor.firstGo) }) }
	catalog := newIsolatedTestCatalog(t, release)

	// 1. 先通过 EnsureModels 启动早发起的探测 1，并等待其进入阻塞栅栏。
	catalog.EnsureModels(vendor)
	select {
	case <-vendor.firstStart:
	case <-time.After(2 * time.Second):
		t.Fatal("probe 1 did not start within 2s")
	}

	// 2. 随后由 probeVendors 发起更晚的探测 2 并立即完成提交 fresh-model。
	res2, errs2 := catalog.probeVendors(context.Background(), []core.Vendor{vendor}, true)
	if len(errs2) != 0 {
		t.Fatalf("probe 2 errors = %v", errs2)
	}
	if len(res2["workbuddycn"]) != 1 || res2["workbuddycn"][0].ID != "fresh-model" {
		t.Fatalf("probe 2 result = %+v; want [fresh-model]", res2["workbuddycn"])
	}
	catalog.persistProbed()

	// 3. 放行早发起的探测 1 并等待结束：其旧结果 stale-model 绝不得覆盖 fresh-model。
	release()
	if !catalog.WaitProbes(2 * time.Second) {
		t.Fatal("probe 1 did not finish within 2s after release")
	}
	got := catalog.Registered("workbuddycn")
	if len(got) != 1 || got[0].ID != "fresh-model" {
		t.Fatalf("stale probe 1 overwrote newer cache: got %+v; want [fresh-model]", got)
	}
	persisted := catalog.store.Snapshot().Models
	if len(persisted) != 1 || persisted[0].ID != "fresh-model" {
		t.Fatalf("stale probe 1 overwrote persisted state.json: got %+v; want [fresh-model]", persisted)
	}
}

// TestStaleExpiredOutcomeDoesNotRaceWithConcurrentCacheWrite 锁定陈旧仅过期结果分支无数据竞争：
// 高频并发写入缓存的同时提交陈旧代次的仅 Expired 结果，-race 下绝不得出现共享 map 无锁读写。
func TestStaleExpiredOutcomeDoesNotRaceWithConcurrentCacheWrite(t *testing.T) {
	catalog := newIsolatedTestCatalog(t, nil)
	gen1 := catalog.nextProbeGen("workbuddycn")
	gen2 := catalog.nextProbeGen("workbuddycn")
	catalog.cacheProbedOutcomeWithGen("workbuddycn", core.ModelProbeOutcome{
		Models: []pluginapi.ModelInfo{{ID: "fresh-model"}},
	}, gen2)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			g := catalog.nextProbeGen("workbuddycn")
			catalog.cacheProbedOutcomeWithGen("workbuddycn", core.ModelProbeOutcome{
				Models: []pluginapi.ModelInfo{{ID: "fresh-model"}},
			}, g)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			wrote, purged, stale := catalog.cacheProbedOutcomeWithGen("workbuddycn", core.ModelProbeOutcome{
				Expired: []string{"trial-expired"},
			}, gen1)
			if wrote || purged || !stale {
				t.Errorf("stale expired outcome = (%v, %v, %v); want (false, false, true)", wrote, purged, stale)
				return
			}
		}
	}()
	wg.Wait()
}
