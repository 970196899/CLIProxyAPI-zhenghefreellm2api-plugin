package workbuddy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/logger"
)

func TestWBChatBlockPolicy(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			block  bool
		}{
			{"badRequest", 400, `{"code":11102}`, true}, {"notFound", 404, `{"error":{"code":"11102"}}`, true},
			{"frame", 200, `data: {"error":{"code":11102}}`, false}, {"code", 200, `data: {"code":"11102"}`, false},
		} {
			t.Run(fmt.Sprintf("%t/%s", stream, tc.name), func(t *testing.T) {
				dir := t.TempDir()
				env := core.Env{Host: staticStateDirHost{stateDir: dir}}
				v := newInstance(env, RegionCN).(*adapter)
				v.rt.markModelBlocked(RegionCN, "other")
				path := filepath.Join(dir, trialStateFile)
				disk := func() map[string]time.Time { var store trialStore; return store.snapshotBlocked(path) }
				other, key := blockedKey(RegionCN, "other"), blockedKey(RegionCN, "glm-5.2")
				before, old := disk()[other], v.rt.blockedModels[other]
				if before.IsZero() || old.IsZero() {
					t.Fatal("对照模型未预置")
				}
				err, _ := wbPolicyCall(t, v, stream, tc.status, tc.body, nil)
				var failure *core.Failure
				if !errors.As(err, &failure) || (failure.Kind == core.FailureKindModelBlocked) != tc.block || !tc.block && (failure.Code != "11102" || failure.HTTPStatus() != 502) {
					t.Errorf("模型失败映射错误 %v", err)
				}
				persisted := disk()
				want := 1
				if tc.block {
					want = 2
				}
				if len(persisted) != want || persisted[key].IsZero() == tc.block || !persisted[other].Equal(before) || !v.rt.blockedModels[other].Equal(old) {
					t.Error("隔离内容或时间被意外更改")
				}
				for _, rt := range []*runtime{v.rt, newRuntime(env)} {
					got := rt.filterBlockedModels(RegionCN, []ModelInfo{{ID: "glm-5.2"}, {ID: "keep"}, {ID: "other"}})
					if len(got) != 3-want || got[len(got)-1].ID != "keep" || !tc.block && got[0].ID != "glm-5.2" || len(rt.blockedModels) != want {
						t.Errorf("隔离表或清单错误：%+v", got)
					}
				}
			})
		}
	}
}

// TestTrialExpiryUsesFirstUse 验证试用期从首次使用起算，且没有使用记录时
// 不设时钟（试用期尚未开始，模型应当继续可见）。
func TestTrialExpiryUsesFirstUse(t *testing.T) {
	rt := newRuntime(core.Env{})
	const model = "hy4-preview-f"

	if rt.trialExpired("cn", model, 14) {
		t.Fatal("从未使用过的试用模型不应被判过期")
	}

	rt.trial.mu.Lock()
	rt.trial.loadLocked("")
	rt.trial.state.FirstUse[trialKey("cn", model)] = time.Now().AddDate(0, 0, -15).UTC().Format(time.RFC3339)
	rt.trial.mu.Unlock()

	if !rt.trialExpired("cn", model, 14) {
		t.Fatal("首次使用超过 14 天应判过期")
	}
	if rt.trialExpired("global", model, 14) {
		t.Fatal("两个域的试用记录必须独立")
	}
}

// TestBlockedModelsPersistAcrossRestart 验证 11102 隔离落盘：重启后已确认
// 下线的试用模型不会重新出现在清单里。
func TestBlockedModelsPersistAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	rt := newRuntime(core.Env{})
	path := dir + "/" + trialStateFile
	key := blockedKey(Region("cn"), "hy4-preview-f")
	rt.trial.noteBlocked(path, key, time.Now())

	restarted := newRuntime(core.Env{})
	restarted.blockedLoaded = true
	restarted.blockedModels = restarted.trial.snapshotBlocked(path)
	if _, ok := restarted.blockedModels[key]; !ok {
		t.Fatal("隔离记录应从磁盘恢复")
	}

	models := []ModelInfo{{ID: "hy4-preview-f"}, {ID: "hy4flash"}}
	kept := restarted.filterBlockedModels(Region("cn"), models)
	if len(kept) != 1 || kept[0].ID != "hy4flash" {
		t.Fatalf("被隔离的模型应被摘掉，实际 %#v", kept)
	}
}

type staticStateDirHost struct {
	stateDir string
}

func (h staticStateDirHost) ListAuths(context.Context) ([]core.HostAuth, error) { return nil, nil }
func (h staticStateDirHost) AuthJSON(context.Context, string) ([]byte, bool)    { return nil, false }
func (h staticStateDirHost) Settings() core.Settings                            { return core.Settings{StateDir: h.stateDir} }

// TestTrialBlockedTTL30DaysVsNormal24Hours 锁定 11102 隔离硬数值：普通模型 24 小时、试用模型 30 天。
func TestTrialBlockedTTL30DaysVsNormal24Hours(t *testing.T) {
	if blockedModelTTL != 24*time.Hour {
		t.Fatalf("blockedModelTTL = %v; want 24h", blockedModelTTL)
	}
	if trialBlockedTTL != 30*24*time.Hour {
		t.Fatalf("trialBlockedTTL = %v; want 30d", trialBlockedTTL)
	}

	rt := newRuntime(core.Env{})
	rt.registerTrialModel(RegionCN, "hy4-preview-f")
	rt.markModelBlocked(RegionCN, "hy4-preview-f")
	rt.markModelBlocked(RegionCN, "o4-mini")

	models := []ModelInfo{{ID: "hy4-preview-f"}, {ID: "o4-mini"}, {ID: "keep-model"}}

	// 刚标记隔离时两者均应被摘除（同时触发首次 hydrateBlockedLocked）。
	initial := rt.filterBlockedModels(RegionCN, models)
	if len(initial) != 1 || initial[0].ID != "keep-model" {
		t.Fatalf("initial kept = %+v; want only keep-model", initial)
	}

	// 25 小时后：普通模型 o4-mini 放行，试用模型 hy4-preview-f 仍在 30 天隔离期内。
	at25h := time.Now().Add(-25 * time.Hour)
	rt.modelMu.Lock()
	rt.blockedModels[blockedKey(RegionCN, "hy4-preview-f")] = at25h
	rt.blockedModels[blockedKey(RegionCN, "o4-mini")] = at25h
	rt.modelMu.Unlock()

	kept := rt.filterBlockedModels(RegionCN, models)
	if len(kept) != 2 {
		t.Fatalf("after 25h kept = %+v; want o4-mini & keep-model", kept)
	}
	for _, m := range kept {
		if m.ID == "hy4-preview-f" {
			t.Fatal("trial model must stay blocked after 25h (30d TTL)")
		}
	}

	// 超过 30 天 + 1 分钟后：试用模型放行。
	rt.modelMu.Lock()
	rt.blockedModels[blockedKey(RegionCN, "hy4-preview-f")] = time.Now().Add(-trialBlockedTTL - time.Minute)
	rt.modelMu.Unlock()
	keptAfter30d := rt.filterBlockedModels(RegionCN, models)
	if len(keptAfter30d) != 3 {
		t.Fatalf("after 30d+1m kept = %+v; want all 3 models", keptAfter30d)
	}
}

// TestSharedTrialStorePersistsInExistingStateDir 锁定 CN 与 Global 复用既有 StateDir 的同一份
// trial_use.json，互不覆盖且不新增外部目录。
func TestSharedTrialStorePersistsInExistingStateDir(t *testing.T) {
	dir := t.TempDir()
	host := staticStateDirHost{stateDir: dir}
	rtCN := newRuntime(core.Env{Host: host})
	rtGlobal := newRuntime(core.Env{Host: host})

	rtCN.markModelBlocked(RegionCN, "hy4-preview-f")
	rtGlobal.noteTrialUse("global", "hy4-preview-f")
	rtGlobal.markModelBlocked(RegionGlobal, "other-trial")

	entries, errDir := os.ReadDir(dir)
	if errDir != nil {
		t.Fatalf("readdir %s: %v", dir, errDir)
	}
	if len(entries) != 1 || entries[0].Name() != trialStateFile {
		t.Fatalf("state dir entries = %v; want only %s", entries, trialStateFile)
	}

	// 模拟重启新建 runtime，确认 CN 的 blocked 记录未被 Global 写入覆盖。
	restarted := newRuntime(core.Env{Host: host})
	keptCN := restarted.filterBlockedModels(RegionCN, []ModelInfo{{ID: "hy4-preview-f"}, {ID: "keep"}})
	if len(keptCN) != 1 || keptCN[0].ID != "keep" {
		t.Fatalf("CN blocked record was lost or overwritten: %+v", keptCN)
	}
	keptGlobal := restarted.filterBlockedModels(RegionGlobal, []ModelInfo{{ID: "other-trial"}, {ID: "keep"}})
	if len(keptGlobal) != 1 || keptGlobal[0].ID != "keep" {
		t.Fatalf("Global blocked record missing: %+v", keptGlobal)
	}
}

// TestNoteTrialUseAndProbeV3ConfigExcludesExpiredTrial 锁定 noteTrialUse 保持首次时间戳，
// 且 /v3/config 路径在未使用时保留试用模型、过期后剔除。
func TestNoteTrialUseAndProbeV3ConfigExcludesExpiredTrial(t *testing.T) {
	rt := newRuntime(core.Env{})
	rt.noteTrialUse("cn", "hy4-preview-f")
	first1, ok1 := rt.trialFor().firstUse("", trialKey("cn", "hy4-preview-f"))
	if !ok1 {
		t.Fatal("first_use must be recorded after noteTrialUse")
	}
	// 回拨时间后再调一次 noteTrialUse，必须保持最早时间戳。
	earlier := time.Now().AddDate(0, 0, -2).UTC().Truncate(time.Second)
	rt.trial.mu.Lock()
	rt.trial.state.FirstUse[trialKey("cn", "hy4-preview-f")] = earlier.Format(time.RFC3339)
	rt.trial.mu.Unlock()
	rt.noteTrialUse("cn", "hy4-preview-f")
	first2, ok2 := rt.trialFor().firstUse("", trialKey("cn", "hy4-preview-f"))
	if !ok2 || !first2.Equal(earlier) || first1.IsZero() {
		t.Fatalf("noteTrialUse must keep earliest timestamp: got %v, want %v", first2, earlier)
	}

	installHostHTTP(t, func(_, rawURL string) (int, string) {
		if strings.Contains(rawURL, v3ConfigPath) {
			return http.StatusOK, `{"code":0,"data":{"models":[{"id":"glm-5.3","name":"GLM 5.3"}],"productFeaturesConfig":{"ModelTrialBanner":{"banners":[{"modelId":"trial-7d","targetModelId":"glm-5.3","trialDays":7}]}}}}`
		}
		return http.StatusNotFound, `{"code":404}`
	})

	client := NewClient(rt, Options{Context: context.Background()})
	beforeExpiry, err1 := client.fetchModelsFromUpstream(RegionCN)
	if err1 != nil {
		t.Fatalf("beforeExpiry error = %v", err1)
	}
	var hasTrial bool
	for _, m := range beforeExpiry {
		if m.ID == "trial-7d" {
			hasTrial = true
		}
	}
	if !hasTrial {
		t.Fatalf("unused trial model must remain visible: %+v", beforeExpiry)
	}

	rt.trial.mu.Lock()
	rt.trial.state.FirstUse[trialKey("cn", "trial-7d")] = time.Now().AddDate(0, 0, -8).UTC().Format(time.RFC3339)
	rt.trial.mu.Unlock()

	afterExpiry, err2 := client.fetchModelsFromUpstream(RegionCN)
	if err2 != nil {
		t.Fatalf("afterExpiry error = %v", err2)
	}
	for _, m := range afterExpiry {
		if m.ID == "trial-7d" {
			t.Fatalf("expired trial model must be excluded from catalog: %+v", afterExpiry)
		}
	}
}

// TestTrialStoreSaveLockedPropagatesErrorAndCleansTempFile 锁定写盘失败传播、.tmp 清理与 error 日志告警。
func TestTrialStoreSaveLockedPropagatesErrorAndCleansTempFile(t *testing.T) {
	// 1. 父路径被普通文件阻挡（MkdirAll / WriteFile 失败）。
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if errWrite := os.WriteFile(blocker, []byte("x"), 0o600); errWrite != nil {
		t.Fatalf("write blocker file: %v", errWrite)
	}
	badPath := filepath.Join(blocker, trialStateFile)
	s1 := &trialStore{}
	if errNote := s1.note(badPath, "cn|m1"); errNote == nil {
		t.Fatal("note on blocked parent path must return non-nil error")
	}
	if errBlock := s1.noteBlocked(badPath, "cn|m1", time.Now()); errBlock == nil {
		t.Fatal("noteBlocked on blocked parent path must return non-nil error")
	}

	// 2. 目标路径被非空目录占用（os.Rename 失败）且不得残留 .tmp 文件。
	parent := t.TempDir()
	dirTarget := filepath.Join(parent, trialStateFile)
	if errMkdir := os.MkdirAll(filepath.Join(dirTarget, "nested"), 0o700); errMkdir != nil {
		t.Fatalf("mkdir dirTarget: %v", errMkdir)
	}
	s2 := &trialStore{}
	if errBlock := s2.noteBlocked(dirTarget, "cn|m1", time.Now()); errBlock == nil {
		t.Fatal("noteBlocked over non-empty dir target must return non-nil error")
	}
	if _, errStat := os.Stat(dirTarget + ".tmp"); !os.IsNotExist(errStat) {
		t.Fatalf("failed rename must clean up .tmp file, stat err = %v", errStat)
	}
	s3 := &trialStore{}
	if errNote := s3.note(dirTarget, "cn|m2"); errNote == nil {
		t.Fatal("note over non-empty dir target must return non-nil error")
	}
	if _, errStat := os.Stat(dirTarget + ".tmp"); !os.IsNotExist(errStat) {
		t.Fatalf("failed note rename must clean up .tmp file, stat err = %v", errStat)
	}

	// 3. runtime 入口调用在写盘失败时必须打 logger.Error，不吞错、不崩溃。
	prevLevel := logger.CurrentLevel()
	logger.SetLevel("error")
	t.Cleanup(func() { logger.SetLevel(prevLevel) })
	_, beforeSeq := logger.Snapshot(0, 1)

	rt := newRuntime(core.Env{Host: staticStateDirHost{stateDir: blocker}})
	rt.noteTrialUse("cn", "hy4-preview-f")
	rt.markModelBlocked(RegionCN, "hy4-preview-f")

	entries, _ := logger.Snapshot(beforeSeq, 50)
	var noteErrLogged, blockErrLogged bool
	for _, entry := range entries {
		if entry.Level != "error" {
			continue
		}
		if strings.Contains(entry.Message, "首次试用") {
			noteErrLogged = true
		}
		if strings.Contains(entry.Message, "模型隔离") {
			blockErrLogged = true
		}
	}
	if !noteErrLogged || !blockErrLogged {
		t.Fatalf("expected error logs for trial/block save failures, got entries=%+v", entries)
	}
}

// TestTrialClassificationPersistsAcrossRestartFor30DayBlock 锁定试用模型分类落盘：
// 重启后即使尚未完成任何上游探测（未调用 registerTrialModel），首次 filterBlockedModels
// 仍须从磁盘恢复试用分类，对 25 小时前被 11102 隔离的试用模型应用 30 天隔离期（不得按 24h 误放行），
// 超过 30 天 + 1 分钟后才到期放行。
func TestTrialClassificationPersistsAcrossRestartFor30DayBlock(t *testing.T) {
	dir := t.TempDir()
	host := staticStateDirHost{stateDir: dir}
	rt := newRuntime(core.Env{Host: host})

	rt.registerTrialModel(RegionCN, "hy4-preview-f")
	rt.markModelBlocked(RegionCN, "hy4-preview-f")

	// 将磁盘上的隔离时间回拨到 25 小时前（超过 24h 普通隔离，但仍在 30d 试用隔离期内）。
	at25h := time.Now().Add(-25 * time.Hour)
	if errSave := rt.trialFor().noteBlocked(rt.trialStatePath(), blockedKey(RegionCN, "hy4-preview-f"), at25h); errSave != nil {
		t.Fatalf("noteBlocked at25h: %v", errSave)
	}

	// 清除 sharedTrial 中该路径的内存缓存以真实模拟全新进程重启。
	sharedTrial.Delete(rt.trialStatePath())
	restarted := newRuntime(core.Env{Host: host})

	models := []ModelInfo{{ID: "hy4-preview-f"}, {ID: "keep-model"}}
	kept := restarted.filterBlockedModels(RegionCN, models)
	if len(kept) != 1 || kept[0].ID != "keep-model" {
		t.Fatalf("after restart (25h blocked), trial model must stay isolated under 30d TTL: got %+v", kept)
	}

	// 超过 30 天 + 1 分钟后应到期放行。
	restarted.modelMu.Lock()
	restarted.blockedModels[blockedKey(RegionCN, "hy4-preview-f")] = time.Now().Add(-trialBlockedTTL - time.Minute)
	restarted.modelMu.Unlock()
	keptAfter30d := restarted.filterBlockedModels(RegionCN, models)
	if len(keptAfter30d) != 2 {
		t.Fatalf("after 30d+1m trial model must expire and return: got %+v", keptAfter30d)
	}
}

// TestTrialStoreRetriesSaveAfterDirectoryBecomesWritable 锁定首次使用落盘失败后的脏状态重试：
// 首次 note 写盘失败时内存保留首次时间戳并标记 dirty；目录恢复可写后再次调用 note
// 必须补写落盘成功且保持首次时间戳，重启后可读回。
func TestTrialStoreRetriesSaveAfterDirectoryBecomesWritable(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "state-dir")
	if errWrite := os.WriteFile(blocker, []byte("block"), 0o600); errWrite != nil {
		t.Fatalf("create blocker file: %v", errWrite)
	}
	target := filepath.Join(blocker, trialStateFile)

	store := &trialStore{}
	if errFirst := store.note(target, "cn|hy4-preview-f"); errFirst == nil {
		t.Fatal("first note on blocked path must fail")
	}
	firstTS, okFirst := store.firstUse(target, "cn|hy4-preview-f")
	if !okFirst {
		t.Fatal("in-memory first_use timestamp must be retained after failed save")
	}

	// 移除阻挡文件使目标目录可创建与写入。
	if errRm := os.Remove(blocker); errRm != nil {
		t.Fatalf("remove blocker: %v", errRm)
	}

	// 再次调用 note（键已存在，但上次保存失败留有 dirty）：必须补写落盘成功。
	if errRetry := store.note(target, "cn|hy4-preview-f"); errRetry != nil {
		t.Fatalf("retry note after dir became writable must succeed, got: %v", errRetry)
	}
	if _, errStat := os.Stat(target); errStat != nil {
		t.Fatalf("trial_use.json must exist on disk after retry save: %v", errStat)
	}

	// 模拟全新进程从磁盘读取，确认首次时间戳已持久化且保持最早值。
	reloaded := &trialStore{}
	gotTS, okReload := reloaded.firstUse(target, "cn|hy4-preview-f")
	if !okReload || !gotTS.Equal(firstTS) {
		t.Fatalf("reloaded first_use = (%v, %v); want (%v, true)", gotTS, okReload, firstTS)
	}
}
