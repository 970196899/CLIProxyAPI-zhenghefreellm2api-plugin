package admin

import (
	"context"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
)

// refreshingVendor 同时实现 StaticModels 与 ModelRefresher，用来验证
// 「强制刷新走 RefreshModels、常规探测走 StaticModels」这条分流。
type refreshingVendor struct {
	fakeVendor
	models       []pluginapi.ModelInfo
	staticCalls  int
	refreshCalls int
}

func (v *refreshingVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.staticCalls++
	return v.models, nil
}

func (v *refreshingVendor) RefreshModels(context.Context) ([]pluginapi.ModelInfo, error) {
	v.refreshCalls++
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
	if vendor.staticCalls != 1 || vendor.refreshCalls != 0 {
		t.Fatalf("非强制探测应走 StaticModels：static=%d refresh=%d", vendor.staticCalls, vendor.refreshCalls)
	}

	if _, err := catalog.probeModels(context.Background(), vendor, true); err != nil {
		t.Fatal(err)
	}
	if vendor.refreshCalls != 1 {
		t.Fatalf("强制探测应走 RefreshModels：static=%d refresh=%d", vendor.staticCalls, vendor.refreshCalls)
	}
}

// TestEnsureModelsAlwaysRefreshes 验证控制台清单实时性：保鲜期为 0，每次
// 打开模型页都重新向上游要一份目录（失败重试另有冷却）。
func TestEnsureModelsRefreshesStaleCache(t *testing.T) {
	vendor := &refreshingVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		models:     []pluginapi.ModelInfo{{ID: "hy4flash-free"}},
	}
	catalog := newTestCatalog(t)
	catalog.CacheProbedModels("workbuddycn", vendor.models)
	catalog.mu.Lock()
	entry := catalog.cached["workbuddycn"]
	entry.fetchedAt = time.Now().Add(-modelProbeStaleTTL - time.Minute)
	catalog.cached["workbuddycn"] = entry
	catalog.mu.Unlock()

	catalog.EnsureModels(vendor)
	deadline := time.Now().Add(2 * time.Second)
	for vendor.refreshCalls == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if vendor.refreshCalls == 0 {
		t.Fatal("缓存过期后 EnsureModels 应触发 RefreshModels")
	}

	// 保鲜期为 0：再次打开页面应再次探测。
	before := vendor.refreshCalls
	catalog.EnsureModels(vendor)
	deadline = time.Now().Add(2 * time.Second)
	for vendor.refreshCalls == before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if vendor.refreshCalls == before {
		t.Fatalf("保鲜期为 0 时应每次重新探测：before=%d after=%d", before, vendor.refreshCalls)
	}
}
