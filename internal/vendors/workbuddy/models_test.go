package workbuddy

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"freetier2api-plugin/internal/core"
)

// TestMergeModelCatalogsCorrectsFreeModelCredits 锁定免费模型倍率纠偏：
// v3 目录把 hy4flash-free 标成 x0.03，企业计费端点给的才是真实扣费口径 x0.00。
func TestMergeModelCatalogsCorrectsFreeModelCredits(t *testing.T) {
	primary := []ModelInfo{{ID: "hy4flash-free", Name: "HY4 Flash Free", Credits: "x0.03"}}
	fallback := []ModelInfo{{ID: "hy4flash-free", Name: "企业侧名字", Credits: "x0.00"}}

	merged := mergeModelCatalogs(primary, fallback)
	if len(merged) != 1 {
		t.Fatalf("merged = %d, want 1（不得因覆盖倍率而新增条目）", len(merged))
	}
	if merged[0].Credits != "x0.00" {
		t.Fatalf("credits = %q, want x0.00（免费模型的真实倍率以企业端点为准）", merged[0].Credits)
	}
	if merged[0].Name != "HY4 Flash Free" {
		t.Fatalf("name = %q, want v3 骨架值（只允许改 Credits）", merged[0].Name)
	}
}

// TestMergeModelCatalogsFillsMissingCredits 锁定 v3 缺倍率时用企业端点补齐。
func TestMergeModelCatalogsFillsMissingCredits(t *testing.T) {
	primary := []ModelInfo{{ID: "default", Name: "Default"}}
	fallback := []ModelInfo{{ID: "default", Credits: "x2.20"}}

	merged := mergeModelCatalogs(primary, fallback)
	if len(merged) != 1 || merged[0].Credits != "x2.20" {
		t.Fatalf("merged = %+v, want single entry with x2.20", merged)
	}
}

// TestMergeModelCatalogsKeepsPrimaryWhenFallbackHasNoCredits 锁定「企业端点没给
// 明确倍率时不得清空 v3 值」：空倍率是「未知」，不是「免费」。
func TestMergeModelCatalogsKeepsPrimaryWhenFallbackHasNoCredits(t *testing.T) {
	primary := []ModelInfo{{ID: "glm-5.3", Name: "GLM", Credits: "x0.71"}}
	fallback := []ModelInfo{{ID: "glm-5.3", Name: "另一名字"}}

	merged := mergeModelCatalogs(primary, fallback)
	if merged[0].Credits != "x0.71" {
		t.Fatalf("credits = %q, want x0.71", merged[0].Credits)
	}
	if merged[0].Name != "GLM" {
		t.Fatalf("name = %q, want 骨架值", merged[0].Name)
	}
}

// TestMergeModelCatalogsAppendsFallbackOnlyIDs 锁定企业独有模型仍然补齐。
func TestMergeModelCatalogsAppendsFallbackOnlyIDs(t *testing.T) {
	primary := []ModelInfo{{ID: "glm-5.3"}}
	fallback := []ModelInfo{{ID: "deepseek-v4", Credits: "x0.10"}}

	merged := mergeModelCatalogs(primary, fallback)
	if len(merged) != 2 || merged[1].ID != "deepseek-v4" {
		t.Fatalf("merged = %+v, want appended deepseek-v4", merged)
	}
}

// TestMergeModelCatalogsTreatsEquivalentCreditsAsEqual 锁定归一化比较：
// "x0.05" 与 "x0.05 credits" 是同一倍率，不该触发无意义覆盖。
func TestMergeModelCatalogsTreatsEquivalentCreditsAsEqual(t *testing.T) {
	primary := []ModelInfo{{ID: "kimi-k3.1-pro", Credits: "x0.05"}}
	fallback := []ModelInfo{{ID: "kimi-k3.1-pro", Credits: "x0.05 credits"}}

	merged := mergeModelCatalogs(primary, fallback)
	if merged[0].Credits != "x0.05" {
		t.Fatalf("credits = %q, want 保留骨架原串 x0.05", merged[0].Credits)
	}
}

// TestDisplayCreditsMarksAutoAsFloating 锁定 auto 的空白倍率不再呈现为空白。
func TestDisplayCreditsMarksAutoAsFloating(t *testing.T) {
	if got := displayCredits(ModelInfo{ID: "auto"}); got != "浮动倍率" {
		t.Fatalf("auto credits = %q, want 浮动倍率", got)
	}
	if got := displayCredits(ModelInfo{ID: "auto", Credits: "x1.00"}); got != "1.00X" {
		t.Fatalf("auto with explicit credits = %q, want 1.00X（有值时不覆盖）", got)
	}
	if got := displayCredits(ModelInfo{ID: "glm-5.3", Credits: "x0.05"}); got != "0.05X" {
		t.Fatalf("numeric credits = %q, want 0.05X", got)
	}
	if got := displayCredits(ModelInfo{ID: "glm-5.3"}); got != "" {
		t.Fatalf("unknown credits = %q, want empty", got)
	}
}

// TestModelCreditsExcludesDisplaySentinel 锁定接线：
// ModelCredits 的返回值会被 admin 落盘进 state.json、重启后回灌成
// ModelInfo.Credits，因此绝不能带上 displayCredits 的「浮动倍率」哨兵；
// 只有 ConsoleModels 这一条展示路径才允许出现它。
func TestModelCreditsExcludesDisplaySentinel(t *testing.T) {
	rt := newRuntime(core.Env{})
	rt.loadCachedModels([]ModelInfo{
		{ID: "auto"},
		{ID: "glm-5.3", Credits: "x0.05"},
	}, RegionCN)
	inst := &adapter{rt: rt, region: RegionCN}

	credits := inst.ModelCredits()
	if _, present := credits["auto"]; present {
		t.Fatalf("ModelCredits 不得含 auto 键（哨兵会污染持久化），got %q", credits["auto"])
	}
	if credits["glm-5.3"] != "0.05X" {
		t.Fatalf("glm-5.3 credits = %q, want 0.05X", credits["glm-5.3"])
	}

	// 展示路径必须仍然给 auto 标注浮动倍率。
	var autoCredits string
	for _, model := range inst.ConsoleModels() {
		if model.ID == "auto" {
			autoCredits = model.Credits
		}
	}
	if autoCredits != "浮动倍率" {
		t.Fatalf("ConsoleModels 的 auto credits = %q, want 浮动倍率", autoCredits)
	}
}

// TestNonChatModelFiltersVideoFamilies 锁住视频/音频模型过滤。
//
// 回归点：上游目录把 kling-video-v3、seedance-2.5 当普通模型下发，但调用
// 必报 400 "Backend [maas] is not supported"；列表里出现它们会让客户端选到
// 必失败的模型。
func TestNonChatModelFiltersVideoFamilies(t *testing.T) {
	cases := []struct {
		name  string
		entry dynModelEntry
		want  bool
	}{
		{"kling 视频", dynModelEntry{ID: "kling-video-v3"}, true},
		{"seedance 视频", dynModelEntry{ID: "seedance-2.5"}, true},
		{"sora 视频", dynModelEntry{ID: "sora-2"}, true},
		{"veo 视频", dynModelEntry{ID: "veo-3.1"}, true},
		{"视频标签", dynModelEntry{ID: "mystery-model", Tags: []string{"text-to-video"}}, true},
		{"音频标签", dynModelEntry{ID: "mystery-voice", Tags: []string{"Text-To-Speech"}}, true},
		{"文生图标签", dynModelEntry{ID: "mystery-image", Tags: []string{"text-to-image"}}, true},
		{"普通对话模型", dynModelEntry{ID: "deepseek-v4-flash", MaxOutputTokens: 50000}, false},
		{"带视频理解能力的对话模型", dynModelEntry{ID: "gemini-3.5-pro", Tags: []string{"vision"}, MaxOutputTokens: 64000}, false},
	}
	for _, tc := range cases {
		if got := nonChatModel(tc.entry); got != tc.want {
			t.Fatalf("%s: nonChatModel = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFetchModelsForceRefreshesAndReplacesEachRegion(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	installHostHTTP(t, func(method, rawURL string) (int, string) {
		if method != http.MethodGet {
			return http.StatusMethodNotAllowed, `{}`
		}
		mu.Lock()
		calls[rawURL]++
		mu.Unlock()
		id := "cn-live"
		if strings.Contains(rawURL, ".workbuddy.ai/") {
			id = "global-live"
		}
		if strings.HasSuffix(rawURL, v3ConfigPath) {
			return http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"models":[{"id":%q,"name":%q,"maxInputTokens":100,"maxOutputTokens":2048}]}}`, id, id)
		}
		return http.StatusOK, `{"code":0,"data":{"agents":[],"models":[]}}`
	})

	rt := newRuntime(core.Env{})
	now := time.Now()
	for _, region := range []Region{RegionCN, RegionGlobal} {
		rt.modelCache[region] = modelCacheEntry{
			models:    []ModelInfo{{ID: "stale-" + string(region)}},
			fetchedAt: now,
		}
	}
	client := NewClient(rt, rt.options(context.Background()))

	for _, region := range []Region{RegionCN, RegionGlobal} {
		got, errFetch := client.FetchModelsForce(region)
		if errFetch != nil {
			t.Fatalf("%s forced refresh failed: %v", region, errFetch)
		}
		wantID := "cn-live"
		if region.IsGlobal() {
			wantID = "global-live"
		}
		if len(got) != 1 || got[0].ID != wantID {
			t.Fatalf("%s returned models = %#v, want only %q", region, got, wantID)
		}
		rt.modelMu.Lock()
		cached := rt.modelCache[region]
		rt.modelMu.Unlock()
		if len(cached.models) != 1 || cached.models[0].ID != wantID || cached.fetchedAt.IsZero() {
			t.Fatalf("%s cache was not replaced: %#v", region, cached)
		}
	}

	for _, region := range []Region{RegionCN, RegionGlobal} {
		base := GetEndpoints(region).ChatBase
		mu.Lock()
		configCalls := calls[base+v3ConfigPath]
		mu.Unlock()
		wantCalls := 1
		if region.IsGlobal() {
			wantCalls = 2
		}
		if configCalls != wantCalls {
			t.Fatalf("%s upstream config calls = %d, want %d", region, configCalls, wantCalls)
		}
	}
}

func TestFetchModelsFallsBackOnFailureButForceDoesNotReturnStaleCatalog(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	installHostHTTP(t, func(_, rawURL string) (int, string) {
		if strings.HasSuffix(rawURL, v3ConfigPath) || strings.Contains(rawURL, "/enterprises/") {
			mu.Lock()
			calls++
			mu.Unlock()
		}
		return http.StatusServiceUnavailable, `{"message":"upstream unavailable"}`
	})

	rt := newRuntime(core.Env{})
	rt.modelCache[RegionCN] = modelCacheEntry{
		models:    []ModelInfo{{ID: "stale-model"}},
		fetchedAt: time.Now().Add(-modelCacheTTL - time.Minute),
	}
	client := NewClient(rt, rt.options(context.Background()))

	got, errFetch := client.FetchModels(RegionCN)
	if errFetch != nil || len(got) != 1 || got[0].ID != "stale-model" {
		t.Fatalf("普通读取应保留旧目录：%#v, %v", got, errFetch)
	}
	mu.Lock()
	firstCalls := calls
	mu.Unlock()
	if firstCalls == 0 {
		t.Fatal("expected an upstream refresh attempt")
	}

	got, retryErr := client.FetchModels(RegionCN)
	if retryErr != nil || len(got) != 1 || got[0].ID != "stale-model" {
		t.Fatalf("冷却期应沿用旧目录：%#v, %v", got, retryErr)
	}
	mu.Lock()
	secondCalls := calls
	mu.Unlock()
	if secondCalls != firstCalls {
		t.Fatalf("cooldown made extra upstream requests: before=%d after=%d", firstCalls, secondCalls)
	}
	if got, err := client.FetchModelsForce(RegionCN); err == nil || len(got) != 0 {
		t.Fatalf("强刷不能把旧目录当成功结果：%#v, %v", got, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls <= secondCalls {
		t.Fatal("强刷必须绕过失败冷却")
	}
}

// TestFilterBlockedModels 锁住 11102 隔离：观察到的坏模型从清单里摘掉，
// 另一个域不受影响，过期后自动回归，全被隔离时不清空清单。
func TestFilterBlockedModels(t *testing.T) {
	rt := newRuntime(core.Env{})
	models := []ModelInfo{{ID: "o4-mini"}, {ID: "deepseek-v4-flash"}}

	rt.markModelBlocked(RegionGlobal, "o4-mini")

	global := rt.filterBlockedModels(RegionGlobal, models)
	if len(global) != 1 || global[0].ID != "deepseek-v4-flash" {
		t.Fatalf("global 过滤后 = %#v", global)
	}
	if cn := rt.filterBlockedModels(RegionCN, models); len(cn) != 2 {
		t.Fatalf("cn 不应被 global 的隔离影响，得到 %#v", cn)
	}

	// 过期后自动放行。
	rt.modelMu.Lock()
	rt.blockedModels[blockedKey(RegionGlobal, "o4-mini")] = time.Now().Add(-blockedModelTTL - time.Minute)
	rt.modelMu.Unlock()
	if got := rt.filterBlockedModels(RegionGlobal, models); len(got) != 2 {
		t.Fatalf("过期后应全部回归，得到 %#v", got)
	}

	// 全部被隔离时不清空清单。
	rt.markModelBlocked(RegionGlobal, "o4-mini")
	rt.markModelBlocked(RegionGlobal, "deepseek-v4-flash")
	if got := rt.filterBlockedModels(RegionGlobal, models); len(got) != 2 {
		t.Fatalf("全隔离时应原样返回，得到 %#v", got)
	}
}

// TestRefreshModelsCoexistsWithCustomCreditsAndAutoFloating 锁定 WorkBuddy 强制刷新绕过
// 1 小时 modelCacheTTL，且仍完整保留企业端点扣费倍率纠偏（hy4flash-free → 0.00X）与
// auto 的「浮动倍率」展示（同时 ModelCredits 不带 auto 哨兵）。
func TestRefreshModelsCoexistsWithCustomCreditsAndAutoFloating(t *testing.T) {
	var _ core.ModelRefresher = (*adapter)(nil)

	rt := newRuntime(core.Env{})
	rt.modelMu.Lock()
	rt.modelCache[RegionCN] = modelCacheEntry{
		models: []ModelInfo{
			{ID: "expired-trial", Name: "Expired Trial", Credits: "x0.01"},
			{ID: "hy4flash-free", Name: "HY4 Flash Free", Credits: "x0.03"},
		},
		fetchedAt: time.Now().Add(-5 * time.Minute),
	}
	rt.modelMu.Unlock()
	inst := &adapter{rt: rt, region: RegionCN}

	installHostHTTP(t, func(_, rawURL string) (int, string) {
		switch {
		case strings.Contains(rawURL, v3ConfigPath):
			return http.StatusOK, `{"code":0,"data":{"models":[{"id":"hy4flash-free","name":"HY4 Flash Free","credits":"x0.03"},{"id":"auto","name":"Auto"}]}}`
		case strings.Contains(rawURL, enterpriseModelsPathCN):
			return http.StatusOK, `{"code":0,"data":{"models":[{"id":"hy4flash-free","name":"企业名","credits":"x0.00"}]}}`
		default:
			return http.StatusNotFound, `{"code":404}`
		}
	})

	refreshed, errRefresh := inst.RefreshModels(context.Background())
	if errRefresh != nil {
		t.Fatalf("RefreshModels error = %v", errRefresh)
	}
	var hasExpired, hasFree bool
	for _, m := range refreshed {
		if m.ID == "expired-trial" {
			hasExpired = true
		}
		if m.ID == "hy4flash-free" {
			hasFree = true
		}
	}
	if hasExpired || !hasFree {
		t.Fatalf("RefreshModels must drop expired-trial and include hy4flash-free, got %+v", refreshed)
	}

	credits := inst.ModelCredits()
	if got := credits["hy4flash-free"]; got != "0.00X" {
		t.Fatalf("ModelCredits[hy4flash-free] = %q; want 0.00X (enterprise override)", got)
	}
	if _, hasAuto := credits["auto"]; hasAuto {
		t.Fatalf("ModelCredits must not include auto sentinel, got %q", credits["auto"])
	}

	var autoDisplay string
	for _, cm := range inst.ConsoleModels() {
		if cm.ID == "auto" {
			autoDisplay = cm.Credits
		}
	}
	if autoDisplay != "浮动倍率" {
		t.Fatalf("ConsoleModels auto credits = %q; want 浮动倍率", autoDisplay)
	}
}

// TestFetchModelsFromUpstreamDropsExpiredTrialEvenInEnterpriseFallback 锁定最终聚合路径：
// 即使企业模型目录与 /v3/config 同时返回已过期的试用模型 ID，合并与剔除后仍必须排除该过期试用模型，
// 且不破坏未过期试用模型与企业真实扣费倍率纠偏。
func TestFetchModelsFromUpstreamDropsExpiredTrialEvenInEnterpriseFallback(t *testing.T) {
	rt := newRuntime(core.Env{})
	rt.trial.mu.Lock()
	rt.trial.loadLocked("")
	rt.trial.state.FirstUse[trialKey("cn", "hy4-preview-f")] = time.Now().AddDate(0, 0, -15).UTC().Format(time.RFC3339)
	rt.trial.mu.Unlock()

	installHostHTTP(t, func(_, rawURL string) (int, string) {
		switch {
		case strings.Contains(rawURL, v3ConfigPath):
			return http.StatusOK, `{"code":0,"data":{"models":[{"id":"hy4flash-free","name":"HY4 Flash Free","credits":"x0.03"},{"id":"glm-5.3","name":"GLM 5.3","credits":"x0.05"}],"productFeaturesConfig":{"ModelTrialBanner":{"banners":[{"modelId":"hy4-preview-f","targetModelId":"glm-5.3","trialDays":14},{"modelId":"active-trial","targetModelId":"glm-5.3","trialDays":14}]}}}}`
		case strings.Contains(rawURL, enterpriseModelsPathCN):
			return http.StatusOK, `{"code":0,"data":{"models":[{"id":"hy4-preview-f","name":"HY4 Preview Ent","credits":"x0.10"},{"id":"hy4flash-free","name":"企业名","credits":"x0.00"},{"id":"ent-only","name":"Ent Only","credits":"x0.20"}]}}`
		default:
			return http.StatusNotFound, `{"code":404}`
		}
	})

	client := NewClient(rt, Options{Context: context.Background()})
	models, errFetch := client.FetchModelsForce(RegionCN)
	if errFetch != nil {
		t.Fatalf("FetchModelsForce error = %v", errFetch)
	}
	byID := make(map[string]ModelInfo, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}
	if _, leaked := byID["hy4-preview-f"]; leaked {
		t.Fatalf("expired trial model hy4-preview-f must not resurrect via enterprise catalog: %+v", models)
	}
	if _, okActive := byID["active-trial"]; !okActive {
		t.Fatalf("active-trial must be present: %+v", models)
	}
	if _, okEnt := byID["ent-only"]; !okEnt {
		t.Fatalf("ent-only must be present: %+v", models)
	}
	if got := byID["hy4flash-free"].Credits; got != "x0.00" {
		t.Fatalf("hy4flash-free credits = %q; want x0.00", got)
	}
}

// TestFetchModelsPartialFailurePurgesExpiredTrialWithoutDroppingEnterpriseCache 锁定部分上游失败：
// /v3/config 成功报告 hy4-preview-f 试用过期且无其他有效模型，而企业目录返回 500 时：
//   - 必须从缓存精准剔除 hy4-preview-f，并完好保留企业目录原缓存的 ent-keep；
//   - ProbeModelsWithExpired(ctx, true) 必须同时返回非 nil error、保留后的清单与 Expired=["hy4-preview-f"]。
func TestFetchModelsPartialFailurePurgesExpiredTrialWithoutDroppingEnterpriseCache(t *testing.T) {
	var _ core.ModelProberWithExpired = (*adapter)(nil)

	rt := newRuntime(core.Env{})
	rt.trial.mu.Lock()
	rt.trial.loadLocked("")
	rt.trial.state.FirstUse[trialKey("cn", "hy4-preview-f")] = time.Now().AddDate(0, 0, -15).UTC().Format(time.RFC3339)
	rt.trial.mu.Unlock()

	rt.modelMu.Lock()
	rt.modelCache[RegionCN] = modelCacheEntry{
		models: []ModelInfo{
			{ID: "hy4-preview-f", Name: "HY4 Preview"},
			{ID: "ent-keep", Name: "Enterprise Keep", Credits: "x0.20"},
		},
		fetchedAt: time.Now().Add(-5 * time.Minute),
	}
	rt.modelMu.Unlock()
	inst := &adapter{rt: rt, region: RegionCN}

	installHostHTTP(t, func(_, rawURL string) (int, string) {
		switch {
		case strings.Contains(rawURL, v3ConfigPath):
			return http.StatusOK, `{"code":0,"data":{"models":[],"productFeaturesConfig":{"ModelTrialBanner":{"banners":[{"modelId":"hy4-preview-f","targetModelId":"glm-5.3","trialDays":14}]}}}}`
		case strings.Contains(rawURL, enterpriseModelsPathCN):
			return http.StatusInternalServerError, `{"error":"enterprise 500"}`
		default:
			return http.StatusNotFound, `{"code":404}`
		}
	})

	outcome, errProbe := inst.ProbeModelsWithExpired(context.Background(), true)
	if errProbe == nil {
		t.Fatal("partial failure (enterprise 500) must return non-nil error so Catalog triggers cooldown")
	}
	if len(outcome.Expired) != 1 || outcome.Expired[0] != "hy4-preview-f" {
		t.Fatalf("outcome.Expired = %v; want [hy4-preview-f]", outcome.Expired)
	}
	if len(outcome.Models) != 1 || outcome.Models[0].ID != "ent-keep" {
		t.Fatalf("outcome.Models = %+v; want [ent-keep] without hy4-preview-f", outcome.Models)
	}

	cached := rt.cachedModels()[RegionCN]
	if len(cached) != 1 || cached[0].ID != "ent-keep" {
		t.Fatalf("rt.modelCache[CN] after partial failure = %+v; want [ent-keep]", cached)
	}
}

// TestWorkBuddyStaleConcurrentProbeDoesNotOverwriteNewerCacheAndConsole 锁定 WorkBuddy 自身
// rt.modelCache 的代次守卫：先发起的旧探测（返回 stale-model）晚于后发起的新探测（返回 fresh-model）
// 到达时，绝不得覆盖 rt.modelCache 或让 ConsoleModels 回退显示旧模型。
func TestWorkBuddyStaleConcurrentProbeDoesNotOverwriteNewerCacheAndConsole(t *testing.T) {
	rt := newRuntime(core.Env{})
	inst := &adapter{rt: rt, region: RegionCN}

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)

	var v3Calls atomic.Int32
	installHostHTTP(t, func(_, rawURL string) (int, string) {
		if !strings.Contains(rawURL, v3ConfigPath) {
			return http.StatusNotFound, `{"code":404}`
		}
		if v3Calls.Add(1) == 1 {
			close(firstEntered)
			select {
			case <-releaseFirst:
			case <-time.After(2 * time.Second):
			}
			return http.StatusOK, `{"code":0,"data":{"models":[{"id":"stale-model","name":"Stale Model"}]}}`
		}
		return http.StatusOK, `{"code":0,"data":{"models":[{"id":"fresh-model","name":"Fresh Model"}]}}`
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := inst.ProbeModelsWithExpired(context.Background(), true)
		errCh <- err
	}()

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("probe 1 did not enter upstream handler")
	}

	out2, err2 := inst.ProbeModelsWithExpired(context.Background(), true)
	if err2 != nil {
		t.Fatalf("probe 2 error = %v", err2)
	}
	if len(out2.Models) != 1 || out2.Models[0].ID != "fresh-model" {
		t.Fatalf("probe 2 models = %+v; want [fresh-model]", out2.Models)
	}

	release()
	select {
	case err1 := <-errCh:
		if err1 != nil {
			t.Fatalf("probe 1 error = %v", err1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe 1 did not return after release")
	}

	cached := rt.cachedModels()[RegionCN]
	if len(cached) != 1 || cached[0].ID != "fresh-model" {
		t.Fatalf("rt.modelCache[CN] was overwritten by stale probe: got %+v; want [fresh-model]", cached)
	}
	console := inst.ConsoleModels()
	if len(console) != 1 || console[0].ID != "fresh-model" {
		t.Fatalf("ConsoleModels() regressed to stale model: got %+v; want [fresh-model]", console)
	}
}
