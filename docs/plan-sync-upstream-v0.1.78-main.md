# 同步上游 v0.1.78 至最新主分支（c0b99c8）并发布定制版 v0.1.78.1 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use `superpowers:executing-plans` 按序单线挂牌推进（`TaskCreate` → `in_progress` → 红绿实证 → `completed`），并由 `tester` / `reviewer` 分别给出验证与终审实证。以下复选框仅由执行者在实证通过后勾选。

**Goal:** 在 `D:\cliproxyapi\CLIProxyAPI-zhenghefreellm2api-plugin-main` 基于 `main`（`73f005584c15da39b587479c25db34097a58bade` / `v0.1.77.1`）创建特性分支 `feat/sync-upstream-v0.1.78-main`，保留共同祖先三路合并上游固定提交 `c0b99c88d5303db69fa868edd9f2976b293c3094`，落地用户裁决（选项 A）与竞态修复，完成全量回归、CI、PR 合并、注解标签 `v0.1.78.1` 及三平台 Release 校验。
**Architecture:** 吸收上游 5 个提交（15 个变更条目）的并发模型探测、控制台勾选记忆、强制刷新接口 `core.ModelRefresher`、控制台 0s 保鲜期、WorkBuddy 试用模型计时与 11102 落盘隔离（`trial_use.json` 落于既有 `StateDir`）、以及 Qoder 移除目录外 `HungerG` 注入；按选项 A 保留 `internal/vendors/workbuddy/trials.go` 并扩充 `tests/architecture_test.go` 的 `vendorOptionalFiles` 与 `README*.md` 目录规范；修复 `internal/admin/catalog_refresh_test.go` 在 `-race` 下的数据竞争；完整守卫 `zhenghefreellm` 身份、`core.ProviderKey` `"freetier"`、`BASE + "/config"` 及 WorkBuddy 扣费倍率/浮动倍率/配额/转发定制。
**Tech Stack:** Go 1.22+（CI 为 Go 1.26，零第三方依赖）、Git 三路合并、GitHub Actions（`.github/workflows/ci.yml`）、Node.js（前端脚本单测）、WSL `AlmaLinux-8`（Linux LF + GCC CGO / `-race` 本地闭环）、PowerShell 5.1 / GitHub CLI。
**Spec:** `D:\cliproxyapi\CLIProxyAPI-zhenghefreellm2api-plugin-main\docs\spec-sync-upstream-v0.1.78-main.md`

---

## 一、裁决记录、范围对齐与边界约束

### 1.1 用户裁决记录（选项 A）与前提实证修正

1. **采用选项 A（保留 `trials.go` 并扩充架构守卫白名单）**：
   - 上游提交 `a6d53ab` 新增 `internal/vendors/workbuddy/trials.go` 后，未同步修改 `tests/architecture_test.go:351` 的 `vendorOptionalFiles`，导致上游 `a6d53ab` 与 `c0b99c8` 在远程 CI（run `46762512516`）直接于 `TestVendorDirectoryLayout/workbuddy` 失败（未走到后续 `-race` / `live` / `c-shared`）。
   - 本方案按用户裁决执行选项 A：保留 `internal/vendors/workbuddy/trials.go` 原文件；在 `tests/architecture_test.go:351-354` 将 `"trials.go"` 纳入 `vendorOptionalFiles`；遵守 `tests/architecture_test.go:340,363` 规约，同步更新 `README.md:188` 与 `README_EN.md:188` 架构目录树。
2. **修复上游新增测试与组合链路的 3 处隐性缺陷（不改外部契约）**：
   - **WorkBuddy 过期试用模型与企业目录合流漏滤、部分失败误清及并发结果配对**：`internal/vendors/workbuddy/models.go` 中 `probeV3Config` 跳过已过期试用模型后，紧接的 `mergeModelCatalogs(primaryModels, fallbackModels)` 会将企业目录同 ID 模型当作“缺失项”补回目录；若过滤后为空，`fetchModelsFromUpstream` 返回错误会触发旧缓存回退、`internal/admin/catalog.go:351-355` 的空结果保护与 `persistProbed` 的 `len(flat) == 0` 早退会保留旧缓存与 `state.json`；反之若仅凭 `sawSuccess` 整体清空又会在部分上游失败（如 v3 成功报告过期试用、企业目录 500）时误删企业目录未失效模型。本方案在 Task 3 采用**无状态原子返回值 + 精准剔除**：在 `internal/core/capabilities.go` 新增 `ModelProbeOutcome{Models, Expired}` 与 `ModelProberWithExpired` 接口（取消任何跨调用可变共享字段，彻底消除并发错配）；`fetchModelsFromUpstreamWithExpired` 经 `mergeModelCatalogs` 后通过 `excludeModels` 剔除过期试用 ID，并严格区分「全成功全过期清空」「部分失败仅从旧缓存精准剔除过期 ID、保留未失效模型」「全失败/普通空表保留旧缓存」三类结局；`Catalog` 将单次原子 `outcome` 直接送入 `cacheProbedOutcome` 与 `persistProbedState(purged)`，仅精准清除本次确认过期的 ID 并落盘。
   - **WorkBuddy 试用状态落盘静默吞错与 `.tmp` 残留**：`internal/vendors/workbuddy/trials.go` 的 `saveLocked` 静默丢弃 `os.MkdirAll`/`json.Marshal`/`os.WriteFile`/`os.Rename` 错误且失败后不清理 `.tmp`；本方案在 Task 3 将 `saveLocked`/`note`/`noteBlocked` 改为返回 `error` 并清理失败 `.tmp`，并在 `noteTrialUse` 与 `markModelBlocked` 中以 `logger.Error` 记录可见告警（合规导入 `internal/logger`，符合 `architecture_test.go:206` 白名单）。
   - **`Catalog.WaitProbes` 无结果判定及 `-race`/清理竞态**：`internal/admin/catalog_refresh_test.go` 在 `TestEnsureModelsRefreshesStaleCache` 对 `refreshingVendor.refreshCalls`（普通 `int`）并发读写且用 `Sleep` 轮询而不等待写盘收尾；同时 `internal/admin/catalog.go:487` 的 `WaitProbes` 原无返回值，且若仅依赖 `t.TempDir()` 自动清理，超时后仍会并发删除后台正在写入的目录。本方案在 Task 3 将 `WaitProbes(timeout time.Duration) bool` 改为返回完成状态（唯一生产调用 `internal/admin/models.go:56` 兼容不变）、将 `refreshingVendor` 计数改用 `atomic.Int32`、统一采用 `sync.Once` 幂等关闭阻塞通道，并由受控清理助手 `newIsolatedTestCatalog` 管理临时目录（`os.MkdirTemp` + 单一 `t.Cleanup`：先幂等 `release()` 再调 `WaitProbes(2 * time.Second)`，仅当确认全部探测及写盘已退出才 `os.RemoveAll`，超时则 `t.Errorf` 判失败并跳过删目录），彻底消除重复 `close` panic 与超时路径的目录清理竞态。
3. **文件数口径说明**：
   - Spec 简述“改动 13 个文件”，GitHub API `compare/0a718a6...c0b99c88d5303db69fa868edd9f2976b293c3094` 实证共 **5 个提交、15 个文件变更条目**（10 modified + 4 added + 1 removed，即 11 个生产文件变更 + 4 个测试文件变更）。实际全部 15 项均纳入三路合并范围。

### 1.2 全局硬约束与禁止误改清单

- **仓库与基线**：目标仓库 `D:\cliproxyapi\CLIProxyAPI-zhenghefreellm2api-plugin-main`；基线 `main` / `v0.1.77.1` / `73f005584c15da39b587479c25db34097a58bade`；新分支 `feat/sync-upstream-v0.1.78-main`；固定上游 `c0b99c88d5303db69fa868edd9f2976b293c3094`（基于 `0a718a6d463507a7fef886ee22ce61ee5a973f4f`）。
- **版本与发版链路（核查结论）**：
  - 本仓库**不存在单独的 `.github/workflows/release.yml`**，测试、三平台构建与 Release 发布全由 `.github/workflows/ci.yml` 承载（`test` → `build` → `release`）。
  - `main.go:9`（`var pluginVersion = app.DefaultVersion`）与 `internal/app/app.go:22`（`DefaultVersion = "0.1.49"`）为开发回退值；`registry.json` 无 `"version"` 键（宿主自动从最新 Release tag 推导）。`ci.yml:114,119` 在推送 `v*` tag 时自动通过 `-ldflags "-s -w -X main.pluginVersion=${VERSION}"` 将 `v0.1.78.1` 注入产物。**本次不得修改 `app.DefaultVersion`、`registry.json`、`go.mod` 或 `.github/workflows/ci.yml`**。
- **身份与配置保留**：
  - `internal/app/main.go:20-25`：`pluginID = "zhenghefreellm"`、`pluginDisplayName = "Zhenghe FreeLLM 2API"`、`pluginAuthor = "970196899"`、`pluginRepository = "https://github.com/970196899/CLIProxyAPI-zhenghefreellm2api-plugin"`、`providerKey = core.ProviderKey`（`"freetier"`）。
  - `internal/admin/config.go:56,58,110`：`.freetier-plugin`、`FREETIER2API_PLUGIN_HOME`、`filepath.Join(cpaDir, "freetier")`；WorkBuddy `trial_use.json` 复用 `r.env.Settings().StateDir`（既有插件状态目录），不新增外部目录或独立配置开关。
  - `internal/admin/page/50-models.html:324`：保留 `var configPath = hostPath(BASE + "/config");`，绝不引入 `/plugins/freetier/config`。
- **外部环境禁区**：不升级 CPA 宿主（192 现有 `8.1.8`），不改动 `192.168.1.200` 线上配置/动态库，不改动本机运行配置、其他插件或 Claude Code 设置，不在生产服务直接试装。
- **PR 文档入库惯例**：沿用 PR #6（`1d9170c`）、PR #7（`8afd8df`）、PR #8（`72be8ce`）惯例，将工作区现有未跟踪的 `docs/spec-sync-upstream-v0.1.78-main.md` 纳入 PR 提交；并可在提交阶段将本方案同步复制至 `docs/plan-sync-upstream-v0.1.78-main.md` 一并提交（确保提交后工作区零未跟踪文件，不留外部路径依赖）。

---

## 二、上游 5 提交与 15 变更条目逐一映射及重叠核查

### 2.1 上游提交链（`0a718a6..c0b99c8`，共 5 提交）

1. `f799a5f67604e0ebfc5204f359ef8a70cde49bdf`：`perf(admin): 模型清单并发探测并按短窗口复用缓存`（改 `internal/admin/catalog.go`，增 `internal/admin/catalog_sweep_test.go`）
2. `fc2635eb2ef16e278ac174df1da90c7e2056f928`：`fix(console): 模型勾选在筛选/排序/刷新后不再丢失`（改 `internal/admin/page/50-models.html`、`internal/admin/page/80-columns.html`；上游 `v0.1.78` tag 点，CI 全绿）
3. `e483a2155252eb38f813fad0ec160766dd2f9394`：`模型清单：读取按钮真正打上游，控制台缓存 10 分钟过期重拉`（改 `core/capabilities.go`、`admin/catalog.go`、`trae/adapter.go`、`trae/models.go`、`workbuddy/adapter.go`、`workbuddy/models.go`，增 `admin/catalog_refresh_test.go`）
4. `a6d53ab260633f692f5337df16853c05c8862993`：`试用/活动模型到期下架：首次使用计时 + 11102 隔离落盘`（改 `workbuddy/adapter.go`、`workbuddy/models.go`，增 `workbuddy/trials.go`、`workbuddy/trials_test.go`；上游 CI 开始在此处因白名单失败）
5. `c0b99c88d5303db69fa868edd9f2976b293c3094`：`模型清单改为实时上游：控制台保鲜期归零，删除 Qoder 目录外注入`（改 `admin/catalog.go`、`admin/catalog_refresh_test.go`、`qoder/adapter.go`、`qoder/models.go`，删 `qoder/supplemental_test.go`）

### 2.2 15 个上游变更条目与本地定制重叠核查

| # | 文件路径 | 上游变更 | 本地 `0a718a6..73f0055` 重叠区与核查标准 |
| --- | --- | --- | --- |
| 1 | `internal/admin/catalog.go` | M (+169/-34) | **无重叠**。新增 `fetchedAt`、`cacheFresh`、`modelProbeStaleTTL=0`、`EnsureModels(..., true)`、`modelSweepConcurrency=4`、`modelSweepVendorTimeout=20s`、`modelSweepTTL=3m`、`probeModels`（优先 `core.ModelProberWithExpired` / `core.ModelRefresher`）、`probeVendors`（4 路并发 + 失败回落缓存）、`sweepVendors`（传 `hostbridge.CallbackID(ctx)`）。Task 3 另将 `WaitProbes(timeout time.Duration)`（原第 487 行）改为返回 `bool`（超时前全结束为 `true`、超时为 `false`，`models.go:56` 唯一生产调用兼容不变），并通过 `cacheProbedOutcome` + `persistProbedState(allowEmpty)` 直接消费单次探测原子返回的 `core.ModelProbeOutcome{Models, Expired}`，精准剔除确认过期的试用模型并同步 `state.json`。 |
| 2 | `internal/admin/catalog_refresh_test.go` | A (+87/-0) | **无重叠**。Task 3 修 `refreshingVendor` 为 `atomic.Int32`、改用受控 `newIsolatedTestCatalog`（`os.MkdirTemp` + `sync.Once` 幂等释放 + 仅确认 `WaitProbes` 返回 `true` 才删除目录）彻底消除 `-race` 与超时清理竞态，并补 `WaitProbes` 超时判定、`modelProbeTTL=30s` 冷却与并发原子结果绑定测试。 |
| 3 | `internal/admin/catalog_sweep_test.go` | A (+184/-0) | **无重叠**。Task 3 补 4 路并发上限实证测试与 `CallbackID` 透传测试。 |
| 4 | `internal/admin/page/50-models.html` | M (+41/-7) | **有重叠（区段互错）**。本地改动在第 324 行 `var configPath = hostPath(BASE + "/config");`；上游改第 39、103、153、215、293、320、396 行（`selectedModels`、`modelCount` 唯一写入、`setAllModelsSelected`、批量操作后清勾选）。**合并后必须核实第 324 行族仍为 `hostPath(BASE + "/config")`**，且不得出现 `/plugins/freetier/config`。 |
| 5 | `internal/admin/page/80-columns.html` | M (+2/-4) | **无重叠**。`btnSelectAllModels` / `btnSelectNoneModels` 改调 `setAllModelsSelected(true/false)`。 |
| 6 | `internal/core/capabilities.go` | M (+12/-0) | **无重叠**。第 54 行起插入 `ModelRefresher` 接口；Task 3 另增无状态原子结果类型 `ModelProbeOutcome` 与可选接口 `ModelProberWithExpired`（`ProbeModelsWithExpired(ctx, force) (ModelProbeOutcome, error)`），把本次探测清单与已确认过期 ID 原子绑定返回。 |
| 7 | `internal/vendors/qoder/adapter.go` | M (+11/-4) | **无重叠**。删 `access entitlementCache`，`StaticModels`/`ModelsForAuth` 移除 `withSupplemental`，新增 `RefreshModels`。 |
| 8 | `internal/vendors/qoder/models.go` | M (+0/-141) | **无重叠**。删除 `supplementalModels`/`entitlementCache`/`withSupplemental`/`probeModelAccess` 及未用 imports。（注：`qoder/chat.go:1575` 仅剩历史注释，不动。） |
| 9 | `internal/vendors/qoder/supplemental_test.go` | D (+0/-73) | **无重叠**。直接接受删除。 |
| 10 | `internal/vendors/trae/adapter.go` | M (+16/-0) | **无重叠**。第 157 行起新增 `RefreshModels`（取原生凭证 → `v.catalog.invalidate` → `v.StaticModels`）。 |
| 11 | `internal/vendors/trae/models.go` | M (+14/-0) | **无重叠**。第 141 行起新增 `(*catalogCache).invalidate`。 |
| 12 | `internal/vendors/workbuddy/adapter.go` | M (+23/-1) | **有重叠（邻接但互错）**。本地改动在第 604 行 `displayCredits(model)` 与第 611–614 行 `ModelCredits` 注释；上游在 `Execute:211`、`ExecuteStream:239` 加 `noteTrialUse`，在 `LoadModelCache:588` 后插入 `RefreshModels`（紧邻 `ConsoleModels:590` 之前），并在 `runtime`（`743-756`）增 `blockedLoaded`/`trialModels`/`trial`。**合并后核实 `RefreshModels` 与 `ConsoleModels()`（`displayCredits`）及 `ModelCredits()` 完整并存**；Task 3 另在 `adapter` 实现 `ProbeModelsWithExpired(ctx, force)`（`core.ModelProberWithExpired`），直接透传当次探测的 `(models, expired)`，不在 `runtime` 存任何共享可变过期表。 |
| 13 | `internal/vendors/workbuddy/models.go` | M (+53/-5) | **有重叠（区段互错）**。本地改动在第 478–479 行、第 580 行 `mergeModelCatalogs`、第 766–820 行 `modelIndex`/`mergeModelCatalogs`/`displayCredits`；上游新增 `FetchModelsForce`（`258`）、`trialBlockedTTL = 30*24*time.Hour`（`287`）、`markModelBlocked` 落盘（`308`）、`filterBlockedModels` 预热与 30 天分支（`327`）、`v3ConfigResponse` 新增 `TrialDays`/`FirstUseTimeKey`（`533`）、`probeV3Config` 调用 `registerTrialModel` 与 `trialExpired`（`690`）。**合并后核实 `FetchModelsForce` 经 `fetchModelsFromUpstream` 仍调 `mergeModelCatalogs` 且 `displayCredits` 完好**；Task 3 另补三处自愈：`probeV3Config` 返回本轮过期试用 ID 并在 `mergeModelCatalogs` 后通过 `excludeModels` 剔除防止企业目录补回；区分全成功全过期清空、部分失败（如 v3 报过期 + 企业目录 500）仅精准从旧缓存移除过期 ID 保留未失效普通模型、以及全失败/普通空回包保留旧缓存；`markModelBlocked` 接收 `noteBlocked` 错误打 `logger.Error` 告警。 |
| 14 | `internal/vendors/workbuddy/trials.go` | A (+247/-0) | **无重叠（触发架构白名单）**。实现 `trial_use.json` 读写、`sharedTrial`（按路径共享避免 CN/GLOBAL 互相覆盖）、`noteTrialUse`、`trialExpired`、`registerTrialModel`、`hydrateBlockedLocked`，路径固定 `filepath.Join(r.env.Settings().StateDir, "trial_use.json")`。Task 3 将 `saveLocked`/`note`/`noteBlocked` 改为返回 `error`、写/换名失败清理 `.tmp` 并由 `noteTrialUse` 打 `logger.Error` 告警。 |
| 15 | `internal/vendors/workbuddy/trials_test.go` | A (+54/-0) | **无重叠**。Task 3 补齐 30 天 vs 24 小时 TTL、共享 `StateDir` 落盘不覆盖、`probeV3Config` 到期过滤以及不可写/换名失败错误传播与无 `.tmp` 残留测试。 |

### 2.3 本地额外必须修改的文件（选项 A + 3 处隐性缺陷修复 + 既有测试归档）

- `tests/architecture_test.go:351-354`：`vendorOptionalFiles` 追加 `"trials.go"`；补充 `TestVendorOptionalFilesWhitelist` 守卫未知文件名仍被拦截。
- `README.md:188` 与 `README_EN.md:188`：在 `internal/vendors/<name>` 架构目录树 `tasks.go` 下方追加 `trials.go` `[可选]` / `[optional]` 角色说明（仅修改目录树 1 行，不动其他内容）。
- `internal/core/capabilities.go`（合入后）：新增无状态结果类型 `ModelProbeOutcome` 与可选接口 `ModelProberWithExpired`（`ProbeModelsWithExpired(ctx, force) (ModelProbeOutcome, error)`）。
- `internal/admin/catalog.go`（合入后）：`WaitProbes(timeout time.Duration) bool` 改为返回完成状态布尔值；`probeModels` 返回 `(core.ModelProbeOutcome, error)`；`cacheProbedOutcome` 与 `persistProbedState(allowEmpty)` 直接消费当次探测原子返回的 `outcome.Expired`，在空清单但存在已确认过期 ID 时仅精准清除 `c.cached[vendorID]` 与 `state.json` 中的对应过期条目（普通空清单与网络报错仍保留旧缓存）。
- `internal/vendors/workbuddy/adapter.go`（合入后）：`adapter` 实现 `ProbeModelsWithExpired(ctx, force)`（`core.ModelProberWithExpired`），直接透传当次探测的 `(models, expired)`，不在 `runtime` 维护易错配的共享可变过期字段。
- `internal/vendors/workbuddy/models.go`（合入后）：`probeV3Config` 返回过期试用模型 ID；`fetchModelsFromUpstreamWithExpired` 在 `mergeModelCatalogs` 之后调用 `excludeModels` 剔除过期试用 ID 并标明 `partialFail`；`fetchModelsWithExpired` 在全成功全过期时清空 `rt.modelCache[region]` 返回空切片与 `expired`，在部分失败（如 v3 报过期 + 企业目录 500）时仅精准从既有 `rt.modelCache[region]` 剔除 `expired` 保留企业目录未失效普通模型，全失败/普通空表保留旧缓存；`markModelBlocked` 记录 `noteBlocked` 返回错误日志。
- `internal/vendors/workbuddy/trials.go`（合入后）：`saveLocked`、`note`、`noteBlocked` 返回 `error`，失败时清理 `path + ".tmp"`，`noteTrialUse` 记录 `logger.Error` 告警。
- 测试归档（**禁止新增碎片测试文件**，全部归入既有测试文件）：
  - `internal/admin/console_test.go`（末尾）：追加 `TestConsoleModelSelectionSurvivesFilterSortAndRefresh`；
  - `internal/vendors/qoder/models_test.go`（末尾）：追加 `TestQoderModelsExcludeRemovedSupplementalHungerG`；
  - `internal/vendors/trae/models_test.go`（末尾）：追加 `TestAdapterRefreshModelsBypassesCatalogCache`；
  - `internal/vendors/workbuddy/models_test.go`（末尾）：追加 `TestRefreshModelsCoexistsWithCustomCreditsAndAutoFloating`、`TestFetchModelsFromUpstreamDropsExpiredTrialEvenInEnterpriseFallback` 与 `TestFetchModelsPartialFailurePurgesExpiredTrialWithoutDroppingEnterpriseCache`；
  - `internal/vendors/workbuddy/trials_test.go`（末尾）：追加 30 天 TTL、既有 `StateDir` 共享不覆盖、`probeV3Config` 到期过滤、以及 `TestTrialStoreSaveLockedPropagatesErrorAndCleansTempFile`；
  - `internal/admin/catalog_refresh_test.go`：修 `atomic.Int32` 与受控 `newIsolatedTestCatalog` 安全收尾（超时跳过删除不竞态），追加 `TestWaitProbesReportsTimeoutAndCompletion`、`TestEnsureModelsFailureCooldownRespects30s` 与 `TestProbeOutcomeBindsExpiredIDsPerCallUnderConcurrency`；
  - `internal/admin/catalog_sweep_test.go`：追加 `TestProbeVendorsCapsConcurrencyAt4` 与 `TestSweepVendorsForwardsCallbackID`；
  - `tests/integration/management_resilience_test.go`（末尾）：追加 `TestModelsRefreshDropsRemovedModelsAndGetModelsReprobes` 与 `TestExpiredAllTrialModelsPurgedWithoutFallbackWhileNetworkErrorKeepsCache`。

---

## 三、执行前置条件与双环境跑测约定

1. **PowerShell 5.1 语法**：执行命令严禁使用 `&&` 或 `||`，每条命令单独检查 `$LASTEXITCODE` 后继续；操作 `gh` 时必须在同一命令进程内临时清除 `SSL_CERT_DIR` 污染以恢复系统 TLS 校验（严禁禁用证书验证）：
   ```powershell
   $savedCertDir = $env:SSL_CERT_DIR
   try { Remove-Item Env:SSL_CERT_DIR -ErrorAction SilentlyContinue; gh ... } finally { if ($null -ne $savedCertDir) { $env:SSL_CERT_DIR = $savedCertDir } }
   ```
2. **双跑测环境实证**：
   - **Windows 原生快速纯 Go 跑测**：`C:\Users\Administrator\.claude\jobs\b6c83409\tmp\go-toolchain\go\bin\go.exe`（`go1.26.11 windows/amd64`，无 gcc；用于 `internal/core`、`internal/vendors/*`、`tests`、`tests/integration`、`internal/admin -run <非页面用例>` 的快速红绿验证）。
   - **WSL `AlmaLinux-8` 完整 Linux CI 等价环境**：由于 Windows Git 检出 `core.autocrlf=true` 会导致 `console_page_test.go:53`/`console_test.go:1008`/`authfile_test.go:77` 因 `\r\n` 或路径分隔符报错，且 Windows 缺少 GCC 无法运行 `cgo_test.go`、`-race` 与 `-buildmode=c-shared`，涉及 `console_test.go`、`-race`、`gofmt`、`go vet`、`go test ./...`、live 编译与 `c-shared` 的验证须在 WSL `AlmaLinux-8`（`/root/goroot/go/bin/go` + `/usr/bin/gcc` + `/root/node-v20.18.1-linux-x64/bin/node`）通过将工作区 `tar` 导出至沙盒 `/root/src` 并转 LF 后运行（不修改目标仓库换行符）。
3. **前置检查与分支拉取（进入 Task 1 前执行）**：
   - 核查 `git -C D:\cliproxyapi\CLIProxyAPI-zhenghefreellm2api-plugin-main status --short --branch`：仅允许 `?? docs/spec-sync-upstream-v0.1.78-main.md`；核查 `git rev-parse HEAD` 与 `git ls-remote origin refs/heads/main` 均等于 `73f005584c15da39b587479c25db34097a58bade`；确认本地/远端不存在 `feat/sync-upstream-v0.1.78-main` 与 `v0.1.78.1`。若任意基线不符，立即停步回报。
   - 创建特性分支：`git switch -c feat/sync-upstream-v0.1.78-main 73f005584c15da39b587479c25db34097a58bade`。
   - 只读拉取上游对象并校验锚点：
     `git fetch --no-tags https://github.com/cxy2730/CLIProxyAPI-freetier2api-plugin.git c0b99c88d5303db69fa868edd9f2976b293c3094:refs/remotes/upstream-preview/v0.1.78-main`
     校验：`git rev-parse refs/remotes/upstream-preview/v0.1.78-main` == `c0b99c88d5303db69fa868edd9f2976b293c3094`；`git merge-base HEAD refs/remotes/upstream-preview/v0.1.78-main` == `0a718a6d463507a7fef886ee22ce61ee5a973f4f`；`git rev-list --count 0a718a6..c0b99c8` == `5`；`git diff --name-only 0a718a6 c0b99c8` 恰为上表 15 个文件。

---

## 四、可执行顺序 Task 清单（四步闭环）

### Task 1：写合并前失败测试并执行共同历史三路合并（含重叠与定制守卫）

**Files:** `internal/admin/console_test.go`、`internal/vendors/qoder/models_test.go`、`internal/vendors/trae/models_test.go`、`internal/vendors/workbuddy/models_test.go`、`tests/integration/management_resilience_test.go`；以及上表 15 个上游变更文件。

- [ ] **Step 1：写失败测试（合并前基准）。** 全部使用标准库 `testing`（`console_test.go` 沿用 `exec.LookPath("node")`）追加进上述 5 个既有测试文件：
  1. `internal/admin/console_test.go` 末尾追加 `TestConsoleModelSelectionSurvivesFilterSortAndRefresh`：
     - 静态检查 `Page("/plugins/zhenghefreellm")` 包含 `var selectedModels = {}`、`function setAllModelsSelected(selected)`、`selectedModels[key]`、`var configPath = hostPath(BASE + "/config");`，且 `setText("modelCount"` 仅出现 1 次（不得残留在 `loadModels` 内）。
     - 若 `node` 可用，抽取 `50-models.html` 中自 `var MODEL_COLUMNS` 至 `syncModelConfig` 前的筛选/勾选/排序函数与 `80-columns.html` 的按钮逻辑在 Node 沙盒运行，断言：勾选 `a` 和 `b` 后输入筛选词隐藏 `b` 并重渲染 → `selectedModelIDs()` 仍含 `a` 与 `b`；`modelCount` 筛选时含 `/`（`"（1 / 2）"`）、清空筛选后不含 `/`（`"（2）"`）；`setAllModelsSelected(true)` 只动当前可见行而不丢隐藏勾选；`allModels` 下线 `b` 后再 `renderModels()` 自动清出 `b`；`toggleModels` 成功后清空 `selectedModels`；
  2. `internal/vendors/qoder/models_test.go` 末尾追加 `TestQoderModelsExcludeRemovedSupplementalHungerG`：
     - 编译期检查 `var _ core.ModelRefresher = (*adapter)(nil)`；
     - 构造 `RegionGlobal` 适配器、安装桩宿主返回 `model/list`（仅含 `dmodel`/`DeepSeek-V4-Pro`，不含 `hungerg`），调用 `StaticModels` 与 `RefreshModels` 与 `ModelsForAuth`，断言返回模型集合均不含 `hungerg`；
  3. `internal/vendors/trae/models_test.go` 末尾追加 `TestAdapterRefreshModelsBypassesCatalogCache`：
     - 编译期检查 `var _ core.ModelRefresher = (*adapter)(nil)`；
     - 在 `v.catalog.entries` 预置未过 `catalogTTL` 的旧模型 `stale-trial`，配置带可用凭证的假宿主返回 `fresh-model`，调用 `v.RefreshModels(ctx)` 断言触发了上游请求、`fresh-model` 存在且 `stale-trial` 已移除，再调 `StaticModels` 不重复打上游；
  4. `internal/vendors/workbuddy/models_test.go` 末尾追加 `TestRefreshModelsCoexistsWithCustomCreditsAndAutoFloating`：
     - 编译期检查 `var _ core.ModelRefresher = (*adapter)(nil)`；
     - 先往 `rt.modelCache[RegionCN]` 灌入 5 分钟前的旧缓存（含 `expired-trial`、`hy4flash-free` 倍率 `x0.03`）；桩宿主 `/v3/config` 返回 `hy4flash-free`（`x0.03`）与 `auto`（空 credits），企业端点返回 `hy4flash-free`（`x0.00`）；调 `inst.RefreshModels(ctx)` 断言绕过 1 小时 `modelCacheTTL` 整体替换缓存（`expired-trial` 消失），`hy4flash-free` 仍被企业端点纠偏为 `0.00X`（`ModelCredits()["hy4flash-free"] == "0.00X"`），`ConsoleModels()` 中 `auto.Credits == "浮动倍率"` 且 `ModelCredits()` 不含 `"auto"` 键；
  5. `tests/integration/management_resilience_test.go` 末尾追加 `TestModelsRefreshDropsRemovedModelsAndGetModelsReprobes`：
     - 启动含 `workbuddycn` 账号的假宿主，第 1 轮上游返回 `trial-a` + `keep-b`，调 `POST /models/refresh` 断言两者皆在缓存；第 2 轮上游仅返回 `keep-b`：先调 `GET /models`（因 `modelProbeStaleTTL == 0` 自动在后台触发 `RefreshModels`）断言新清单不再含 `trial-a`；再切回第 3 轮上游返回 500 错误，调 `GET /models` 断言 `keep-b` 仍由缓存保留且不会在 30 秒冷却内二次打上游。
- [ ] **Step 2：验证红灯。**
  - Windows 运行：`C:\Users\Administrator\.claude\jobs\b6c83409\tmp\go-toolchain\go\bin\go.exe test ./internal/vendors/qoder ./internal/vendors/trae ./internal/vendors/workbuddy ./tests/integration -run 'Test(QoderModelsExcludeRemovedSupplementalHungerG|AdapterRefreshModelsBypassesCatalogCache|RefreshModelsCoexistsWithCustomCreditsAndAutoFloating|ModelsRefreshDropsRemovedModelsAndGetModelsReprobes)' -count=1` → 预期因缺失 `core.ModelRefresher` / `RefreshModels` 编译红灯。
  - WSL 沙盒运行 `internal/admin`：`go test ./internal/admin -run '^TestConsoleModelSelectionSurvivesFilterSortAndRefresh$' -count=1` → 预期行为红灯（缺少 `var selectedModels = {}` 等）。
- [ ] **Step 3：执行三路合并最小实现并逐行复核重叠文件。**
  - 运行：`git merge --no-ff --no-commit refs/remotes/upstream-preview/v0.1.78-main`
  - 核对：`git diff --name-only --diff-filter=U` 必须为空（若遇冲突仅逐块保留本地身份/`BASE + "/config"`/WorkBuddy 定制并合入上游改动，禁止整文件覆盖）。
  - 逐行检查 3 个重叠文件与身份守卫：
    - `internal/admin/page/50-models.html`：`selectedModels`/`setAllModelsSelected`/`modelCount` 已合入，且 `var configPath = hostPath(BASE + "/config");` 完好保留；
    - `internal/vendors/workbuddy/adapter.go`：`noteTrialUse`、`RefreshModels`、`runtime` 试用字段已合入，且 `ConsoleModels()` 仍调 `displayCredits(model)`、`ModelCredits()` 注释与逻辑完好；
    - `internal/vendors/workbuddy/models.go`：`FetchModelsForce`、`trialBlockedTTL`、`ModelTrialBanner` 试用计时已合入，且 `fetchModelsFromUpstream` 仍调 `mergeModelCatalogs`、`displayCredits` 完好；
    - `internal/app/main.go`、`internal/core/vendor.go`、`internal/admin/config.go`、`registry.json` 无上游意外改动。
- [ ] **Step 4：验证绿灯（及捕获 Task 2 预期架构红灯）。**
  - Windows 重跑 Step 2 命令 → 4 项新测试全部 PASS。
  - WSL 沙盒重跑 `go test ./internal/admin -run '^TestConsole.*' -count=1` → `TestConsoleModelSelectionSurvivesFilterSortAndRefresh` 及全部控制台测试 PASS。
  - Windows 运行 `go.exe test ./tests -run '^TestVendorDirectoryLayout$' -count=1` → 记录预期 FAIL（`trials.go：不在 vendor 文件白名单内`），直接衔接 Task 2 解决。

---

### Task 2：选项 A 落地 —— 扩充架构守卫白名单与项目架构目录规范

**Files:** `tests/architecture_test.go:351-354`、`README.md:188`、`README_EN.md:188`

- [ ] **Step 1：写失败测试。** 在 `tests/architecture_test.go` 的 `TestVendorDirectoryLayout` 下方追加 `TestVendorOptionalFilesWhitelist`：
  - 断言 `slices.Contains(vendorOptionalFiles, "trials.go")` 为 `true`（与 `tasks.go`、`clientid.go` 同列可选角色）；
  - 断言 `slices.Contains(vendorOptionalFiles, "extra.go") || slices.Contains(vendorRequiredFiles, "extra.go")` 为 `false`（反向守卫：不放宽任意文件）。
- [ ] **Step 2：验证红灯。**
  - 运行：`C:\Users\Administrator\.claude\jobs\b6c83409\tmp\go-toolchain\go\bin\go.exe test ./tests -run 'TestVendor(DirectoryLayout|OptionalFilesWhitelist)' -count=1`
  - 预期：`TestVendorDirectoryLayout/workbuddy` 与 `TestVendorOptionalFilesWhitelist` 均明确 FAIL。
- [ ] **Step 3：最小实现。**
  - 修改 `tests/architecture_test.go:351-354`：在 `vendorOptionalFiles` 中追加 `"trials.go"`。
  - 同步更新 `README.md:188` 与 `README_EN.md:188` 架构目录树：在 `tasks.go` 行下方分别追加：
    - `README.md`：`│    ├─ trials.go            [可选] 试用/活动模型首次使用计时与 11102 隔离落盘`
    - `README_EN.md`：`│    ├─ trials.go            [optional] trial/activity model first-use timing & 11102 isolation persistence`
- [ ] **Step 4：验证绿灯。**
  - 运行：`C:\Users\Administrator\.claude\jobs\b6c83409\tmp\go-toolchain\go\bin\go.exe test ./tests -count=1` → `TestVendorDirectoryLayout`（含 `workbuddy`）、`TestVendorOptionalFilesWhitelist` 及全部分层边界测试全部 PASS。

---

### Task 3：修复并发/试用合流清空/落盘吞错 3 处隐患并补齐探测定额与隔离守卫

**Files:** `internal/core/capabilities.go`、`internal/admin/catalog.go`、`internal/admin/catalog_refresh_test.go`、`internal/admin/catalog_sweep_test.go`、`internal/vendors/workbuddy/adapter.go`、`internal/vendors/workbuddy/models.go`、`internal/vendors/workbuddy/models_test.go`、`internal/vendors/workbuddy/trials.go`、`internal/vendors/workbuddy/trials_test.go`、`tests/integration/management_resilience_test.go`

- [ ] **Step 1：写失败测试与契约补全。** 在下列 5 个既有测试文件末尾补充断言（保持生产代码暂不动，以便先复现对应红灯）：
  1. `internal/admin/catalog_refresh_test.go` 补充受控测试目录助手 `newIsolatedTestCatalog(t *testing.T, release func()) *Catalog`（用 `os.MkdirTemp("", "catalog-refresh-*")` 创建目录并注册**唯一** `t.Cleanup`：先执行幂等 `release()`（若有），再调用 `if !catalog.WaitProbes(2 * time.Second)`：若返回 `true` 确认全部后台探测与写盘均已退出后再 `os.RemoveAll(dir)`，若返回 `false` 则 `t.Errorf("cleanup: 后台探测未在 2s 内结束，跳过删除临时目录 %s", dir)` 并跳过删除绝不与后台写盘并发竞态），并追加 3 个用例（暂保留原 `TestEnsureModelsRefreshesStaleCache` 的 `refreshCalls` 结构以便 Step 2 复现 `-race`）：
     - `TestWaitProbesReportsTimeoutAndCompletion`：定义 `blockCh := make(chan struct{})` 与 `var once sync.Once; release := func() { once.Do(func() { close(blockCh) }) }`，通过 `catalog := newIsolatedTestCatalog(t, release)` 创建目录并预先挂接唯一收尾清理；桩 `StaticModels` 内以 `select { case <-ctx.Done(): return nil, ctx.Err() case <-blockCh: return v.models, nil }` 保证有界；启动 `catalog.EnsureModels(blockingVendor)` 后断言 `if catalog.WaitProbes(20 * time.Millisecond)` 必须返回 **`false`**；调用 `release()` 后断言 `if !catalog.WaitProbes(2 * time.Second)` 必须返回 **`true`** 且 `catalog.ProbesRunning() == 0`；
     - `TestEnsureModelsFailureCooldownRespects30s`：断言 `modelProbeStaleTTL == 0`、`modelProbeTTL == 30*time.Second`；使用 `catalog := newIsolatedTestCatalog(t, nil)`；构造始终返回错误的 vendor，调 `EnsureModels` 并断言 `if !catalog.WaitProbes(2 * time.Second)` 为真，校验 `probeAt` 已记录且在 30 秒冷却期内再调 `EnsureModels` 不发起第 2 次探测；把 `probeAt` 回拨 `31*time.Second` 后再调 `EnsureModels` 并断言 `catalog.WaitProbes(2 * time.Second)` 返回 `true` 且重新发起探测；
     - `TestProbeOutcomeBindsExpiredIDsPerCallUnderConcurrency`：构造实现 `core.ModelProberWithExpired` 的受控并发桩（带显式 2s 有界超时栅栏）：第 1 次探测返回 `{Models: nil, Expired: ["trial-expired"]}`、第 2 次并发探测返回 `{Models: [{ID: "normal-model"}], Expired: nil}`；通过通道栅栏控制两次 `probeModels` 严格交错（探测 1 拿到结果后暂挂、等待探测 2 返回并消费完毕后，再将探测 1 的原子 `ModelProbeOutcome` 交给 `cacheProbedOutcome`）；断言 `trial-expired` 仅精准作用于自身结果而不被探测 2 覆盖或错配，且 `normal-model` 完好保留在 `catalog.Registered(...)` 中；
  2. `internal/admin/catalog_sweep_test.go` 追加 `TestProbeVendorsCapsConcurrencyAt4` 与 `TestSweepVendorsForwardsCallbackID`：
     - `TestProbeVendorsCapsConcurrencyAt4`：断言 `modelSweepConcurrency == 4`、`modelSweepVendorTimeout == 20*time.Second`、`modelSweepTTL == 3*time.Minute`；构造 8 个 `delay=80ms` 的并发统计桩（用 `atomic.Int32` 统计 `cur`/`maxInFlight`），调 `probeVendors(..., true)`，断言 `maxInFlight > 1 && maxInFlight <= 4`，且对支持 `ctx.Done()` 的超时/取消失败桩能如实记入 `errs` 并回落缓存而不阻塞其他供应商；
     - `TestSweepVendorsForwardsCallbackID`：安装 `hostbridge.Configure` 拦截 `pluginabi.MethodHostAuthList` 的 `callbackID`，用 `hostbridge.WithCallbackID(ctx, "cb-sweep-42")` 调用 `catalog.RefreshFromUpstream(ctx)`，断言 `host.auth.list` 收到的 `callbackID == "cb-sweep-42"`；
  3. `internal/vendors/workbuddy/models_test.go` 追加 2 个最终聚合与部分失败用例：
     - `TestFetchModelsFromUpstreamDropsExpiredTrialEvenInEnterpriseFallback`：构造带 `StateDir` 或内存 `first_use` 的 `runtime`，预设 `hy4-preview-f` 首次使用已超 `trialDays=14`（如 15 天前），`active-trial` 未使用；桩上游 `/v3/config` 返回 `models: [{id:"hy4flash-free",credits:"x0.03"},{id:"glm-5.3",credits:"x0.05"}]` 与 `ModelTrialBanner.banners: [{modelId:"hy4-preview-f",targetModelId:"glm-5.3",trialDays:14},{modelId:"active-trial",targetModelId:"glm-5.3",trialDays:14}]`；企业模型目录（`enterpriseModelsPathCN`）**同时返回** `hy4-preview-f`（credits `x0.10`）、`hy4flash-free`（credits `x0.00`）与 `ent-only`（credits `x0.20`）；调用完整聚合路径 `client.fetchModelsFromUpstream(RegionCN)`（以及 `client.FetchModelsForce(RegionCN)`），断言最终清单**不含** `hy4-preview-f`、**包含** `active-trial` 与 `ent-only`，且 `hy4flash-free` 的 `Credits` 仍为企业真实扣费倍率 `x0.00`；
     - `TestFetchModelsPartialFailurePurgesExpiredTrialWithoutDroppingEnterpriseCache`：先往 `rt.modelCache[RegionCN]` 预置旧缓存（含已过期 15 天的试用模型 `hy4-preview-f` 与企业目录普通模型 `ent-keep`）；桩上游 `/v3/config` 成功返回含 `hy4-preview-f`（`trialDays=14`）的横幅且无其他模型，而企业模型目录返回 HTTP 500；调用 `inst.ProbeModelsWithExpired(ctx, true)`，断言返回的 **`err != nil`**（如实透出企业目录 500 部分失败错误）、`outcome.Expired` 包含 `hy4-preview-f`、且 `outcome.Models` 与 `rt.modelCache[RegionCN]` **精准剔除了 `hy4-preview-f`** 并**完好保留 `ent-keep`**（绝不因部分失败清空缓存）；
  4. `internal/vendors/workbuddy/trials_test.go` 追加 4 个用例：
     - `TestTrialBlockedTTL30DaysVsNormal24Hours`：断言 `blockedModelTTL == 24*time.Hour` 与 `trialBlockedTTL == 30*24*time.Hour`；同一清单含已注册试用模型 `hy4-preview-f`（`rt.registerTrialModel`）与普通模型 `o4-mini`，两者同时标记隔离 25 小时后，`filterBlockedModels` 放行 `o4-mini` 而继续过滤 `hy4-preview-f`；隔离超过 30 天 + 1 分钟后，`hy4-preview-f` 到期放行；
     - `TestSharedTrialStorePersistsInExistingStateDir`：构造共享同一 `dir := t.TempDir()`（模拟既有 `Settings().StateDir`）的 CN 与 Global 两个 `runtime`，CN 调 `markModelBlocked(RegionCN, "hy4-preview-f")` 写入 `filepath.Join(dir, "trial_use.json")`，随后 Global 调 `noteTrialUse("global", "hy4-preview-f")` 与 `markModelBlocked(RegionGlobal, "other-trial")`；重新读取 `trial_use.json` 并新建 `runtime` 调用 `filterBlockedModels`，断言无额外外部目录生成，且 CN 的 `blocked` 记录未被 Global 覆盖抹除；
     - `TestNoteTrialUseAndProbeV3ConfigExcludesExpiredTrial`：验证 `noteTrialUse` 连续调用两次仅保留首次时间戳；构造带 `ModelTrialBanner`（`trialDays=7`）的假宿主（企业目录返 404，仅测 v3 路径）调用 `client.fetchModelsFromUpstream(RegionCN)`，未使用时试用模型保留在返回目录中，写入 8 天前 `first_use` 后再次探测则从目录剔除；
     - `TestTrialStoreSaveLockedPropagatesErrorAndCleansTempFile`：覆盖两类写盘失败及日志可见性：
       - ① 父路径被普通文件阻挡（`os.MkdirAll` / `WriteFile` 失败）：调用 `errNote := s.note(badPath, "cn|m1")` 与 `errBlock := s.noteBlocked(badPath, "cn|m1", time.Now())` 断言均返回非 nil `error` 且不 panic；
       - ② 目标位置预置为非空目录使 `os.Rename(tmp, target)` 失败：调用 `s.noteBlocked(dirTarget, "cn|m1", time.Now())` 与 `s.note(dirTarget, "cn|m1")` 断言返回非 nil `error`、原目录完好且 **`dirTarget + ".tmp"` 已被清理不存在**；
       - ③ 保存 `prevLvl := logger.CurrentLevel(); logger.SetLevel("error"); t.Cleanup(func() { logger.SetLevel(prevLvl) })`，先取 `_, beforeSeq := logger.Snapshot(0, 1)`，再以不可写 `StateDir` 驱动 `rt.noteTrialUse` 与 `rt.markModelBlocked`，随后通过 `logger.Snapshot(beforeSeq, 50)` 断言新增日志中含明确 `error` 告警，不崩溃、不吞错；
  5. `tests/integration/management_resilience_test.go` 末尾追加 `TestExpiredAllTrialModelsPurgedWithoutFallbackWhileNetworkErrorKeepsCache`（各子场景均使用独立全新 `t.TempDir()` 作为 `StateDir`，避免跨用例复用 `sharedTrial`；且**在启动 App / 首次访问 `trialStore` 之前**预写 `trial_use.json` 中的 8 天前 `first_use`，不依赖运行中改文件触发重读）：
     - 场景一（全部试用模型到期清空不回退旧缓存）：启动前在独立 `StateDir` 预写 `trial_use.json`（`first_use["cn|hy4-preview-f"]` = 8 天前）。安装 `workbuddycn` 账号，第 1 轮 `/v3/config` 将 `hy4-preview-f` 作为普通 `models` 条目返回、无 `ModelTrialBanner`（企业端点返回 200 空目录 `{"models":[]}`），调 `POST /models/refresh` 与 `GET /models` 验证 `hy4-preview-f` 已进入 WorkBuddy 缓存、管理页 `/models` 与 `state.json`；第 2 轮 `/v3/config` 改为下发 `ModelTrialBanner: [{modelId:"hy4-preview-f", targetModelId:"glm-5.3", trialDays:7}]`（首次触发 `trialStore` 加载预置的 8 天前记录并真实判过期），企业端点 200 返回空或同 ID；再次调 `POST /models/refresh` 与 `GET /models` 验证：`hy4-preview-f` 从 WorkBuddy `ConsoleModels()`、管理页 `/models` 响应、以及 `state.json` 中彻底清除，绝不回退展示旧缓存；
     - 场景二（部分失败只剔除过期试用、保留企业目录普通模型，并触发失败冷却与错误报告）：独立 `StateDir` 启动前预写 `first_use["cn|hy4-preview-f"]` = 8 天前；第 1 轮 `/v3/config` 无横幅返回 `hy4-preview-f`、企业端点返回 `ent-keep`，刷新预热两者进缓存与 `state.json`；第 2 轮 `/v3/config` 仅返回含 `hy4-preview-f`（`trialDays:7`）的过期横幅、企业端点返回 500 错误；调 `POST /models/refresh` 验证返回中如实记录 `workbuddycn` 部分失败错误，同时 `hy4-preview-f` 已从缓存与 `state.json` 剔除且 `ent-keep` 仍保留；随后清零上游请求计数并连续调用两次 `GET /models`（两次间等待首次后台补探测完成），验证第 1 次触发部分失败后在 `Catalog` 打点 30 秒失败冷却，第 2 次 `GET /models` **不再新增上游请求计数**且 `ent-keep` 仍完整保留；
     - 场景三（全部上游 500 网络失败保留旧缓存且触发 30 秒冷却）：独立 `StateDir` 先为 `workbuddycn` 缓存正常模型 `keep-glm`，随后所有上游均返回 500 网络故障；清零上游请求计数后连续调用两次 `GET /models`（并在两次调用间等待首次后台补探测结束），断言旧缓存 `keep-glm` 仍完整保留、第 1 次 `GET /models` 触发强制刷新并因返回 error 在 `Catalog` 打点失败冷却、第 2 次 `GET /models` 命中 30 秒失败冷却而**不再新增上游请求计数**（随后再测一次 `POST /models/refresh` 同样保留 `keep-glm`）。
- [ ] **Step 2：验证红灯。**
  - 先跑既有用例竞态复现：在 WSL 沙盒（在追加 Step 1 新增用例前）执行 `go test -race ./internal/admin -run '^TestEnsureModelsRefreshesStaleCache$' -count=1` → 实证捕获上游原有的 `WARNING: DATA RACE` 红灯；
  - 写入 Step 1 全部新增用例后：
    - Windows 运行 `C:\Users\Administrator\.claude\jobs\b6c83409\tmp\go-toolchain\go\bin\go.exe test ./internal/vendors/workbuddy ./tests/integration -run 'Test(FetchModelsFromUpstreamDropsExpiredTrialEvenInEnterpriseFallback|FetchModelsPartialFailurePurgesExpiredTrialWithoutDroppingEnterpriseCache|TrialStoreSaveLockedPropagatesErrorAndCleansTempFile|TrialBlockedTTL30DaysVsNormal24Hours|SharedTrialStorePersistsInExistingStateDir|NoteTrialUseAndProbeV3ConfigExcludesExpiredTrial|ExpiredAllTrialModelsPurgedWithoutFallbackWhileNetworkErrorKeepsCache)' -count=1` → 预期因 `ProbeModelsWithExpired`/`note`/`noteBlocked` 签名缺失与企业目录补回/全过期回退残留而失败；
    - WSL 沙盒运行 `go test ./internal/admin -run 'Test(WaitProbesReportsTimeoutAndCompletion|ProbeOutcomeBindsExpiredIDsPerCallUnderConcurrency)' -count=1` → 预期因 `WaitProbes` 原无返回值及缺少 `core.ModelProberWithExpired` 编译红灯。
- [ ] **Step 3：最小实现（修复 3 处隐患与测试竞态）。**
  1. `internal/core/capabilities.go`：
     - 新增无状态原子结果结构与可选接口（不引入跨调用可变字段）：
       ```go
       type ModelProbeOutcome struct {
           Models  []pluginapi.ModelInfo
           Expired []string
       }

       type ModelProberWithExpired interface {
           ProbeModelsWithExpired(ctx context.Context, force bool) (ModelProbeOutcome, error)
       }
       ```
  2. `internal/vendors/workbuddy/adapter.go`：
     - `adapter` 实现 `ProbeModelsWithExpired(ctx context.Context, force bool) (core.ModelProbeOutcome, error)`（调用 `client.fetchModelsWithExpired(v.region, force)` 并转为 `pluginapi.ModelInfo`，与 `expired` 原子绑定返回）；不在 `runtime` 挂接共享可变 `expiredTrials` 字段；既有 `StaticModels` / `RefreshModels` / `ConsoleModels` / `ModelCredits` 签名与行为完全保持兼容。
  3. `internal/vendors/workbuddy/models.go`：
     - `probeV3Config`（合并后第 606 行族）签名调整为 `(models []ModelInfo, expired []string, err error)`（仅同包调用）：遍历 `ModelTrialBanner.Banners` 时先对非空 `trialID` 调 `c.rt.registerTrialModel(region, trialID)`；若 `c.rt.trialExpired(string(region), trialID, banner.TrialDays)` 为真，追加 `expired = append(expired, strings.ToLower(trialID))` 并 `continue`（置于 `containsModelID` 之前，一并拦截 `models` 冗余下发）；未过期再检查 `if containsModelID(models, trialID) { continue }`；
     - 新增同包方法 `fetchModelsFromUpstreamWithExpired(region Region) (models []ModelInfo, expired []string, partialErr error, err error)`（`fetchModelsFromUpstream` 保留为薄包装）：
       - `probeResult` 增加 `expired []string`，统计 `sawSuccess`（任一路 `result.err == nil`）、`firstErr`（首个非 nil 错误，由此部分失败错误 `partialErr` 在 `sawSuccess && firstErr != nil` 时为 `fmt.Errorf("probe models for %s: %w", region, firstErr)`）与规范化去重后的 `expiredTrials`；
       - 先 `merged := mergeModelCatalogs(primaryModels, fallbackModels)`，再 `merged = excludeModels(merged, expiredTrials)`（按 `strings.ToLower(strings.TrimSpace(model.ID))` 剔除过期试用 ID，保持 `mergeModelCatalogs` 签名与纯函数规则不变），再 `merged = filterChatModels(merged)`；
       - 分流结局：
         - ① `len(merged) > 0`：经 `applyCatalogFallbacks`、`sortModels` 返回 `(merged, expiredTrials, partialErr, nil)`（若另一路失败，`partialErr` 非 nil）；
         - ② `len(merged) == 0 && len(expiredTrials) > 0 && sawSuccess && partialErr == nil`（全部上游目录均探测成功，模型全因试用期满被排除）：返回 `([]ModelInfo{}, expiredTrials, nil, nil)`；
         - ③ `len(merged) == 0 && len(expiredTrials) > 0 && partialErr != nil`（部分上游成功报告过期试用，另一路如企业目录返回 500）：返回 `(nil, expiredTrials, partialErr, partialErr)`；
         - ④ 其余全失败或普通空回包（`len(expiredTrials) == 0`）：维持原有 error 返回 `(nil, nil, nil, err)`；
     - 新增同包方法 `fetchModelsWithExpired(region Region, force bool) (models []ModelInfo, expired []string, err error)`（`FetchModels` 与 `FetchModelsForce` 薄包装转发，兼容不变）：
       - 非 force 时保留原有 `modelCacheTTL` / `modelCacheFailWindow` 快速命中路径；
       - 调用 `models, expired, partialErr, errFetch := c.fetchModelsFromUpstreamWithExpired(region)`：
         - 当 `errFetch != nil`：记 `cached.lastFail = time.Now()` 并确保 `cached.models` 保留旧缓存（`if len(cached.models) == 0 { cached.models = entry.models }`）：
           - 若 `len(expired) > 0`（部分失败但有明确过期试用 ID，如 v3 报过期 + 企业目录 500）：对 `cached.models` 仅执行 `cached.models = excludeModels(cached.models, expired)` 精准剔除过期项而**保留企业目录等未确认失效的普通模型**，写回 `rt.modelCache[region]`；过滤后的剩余清单记为 `remaining`（为空时为 `[]ModelInfo{}`）；若 **`force == true`**，如实返回 `(remaining, expired, partialErr)`（**同时携带精准剔除后的清单/过期 ID 与部分失败错误**，让 `Catalog` 既落盘过期清理又打点 30 秒失败冷却并报告部分失败）；若 `force == false` 返回 `(remaining, expired, nil)`；
           - 若 `len(expired) == 0` 且 **`force == true`**（强制刷新遭遇全部上游失败或普通空回包）：写回 `rt.modelCache[region] = cached` 保留旧缓存，但**必须向调用方返回 `(nil, nil, errFetch)`**（严禁吞错返回旧缓存 `nil`，确保 `Catalog` 感知探测失败并记录 `probeAt` 以触发 30 秒失败冷却，忠实保留上游 `FetchModelsForce` 原错误语义）；
           - 若 `len(expired) == 0` 且 **`force == false`**（普通读路径）：写回 `rt.modelCache[region] = cached`，有旧缓存返回 `(rt.filterBlockedModels(region, cached.models), nil, nil)`，无旧缓存返回 `(nil, nil, errFetch)`；
         - 当 `errFetch == nil`：
           - 若 `partialErr != nil`（例如 v3 有有效模型但企业目录 500）：先对既有 `cached.models` 执行 `excludeModels(..., expired)`，将本次新 `models` 与旧缓存中仅在旧缓存存在的非过期普通模型合并后写回 `rt.modelCache[region]`（同时记 `lastFail = time.Now()`，避免企业目录 500 导致企业独有普通模型瞬时消失）；若 **`force == true`** 则返回 `(filteredMerged, expired, partialErr)` 透出部分失败错误供 `Catalog` 打点冷却与报错，若 `force == false` 返回 `(filteredMerged, expired, nil)`；
           - 若 `partialErr == nil`（全成功）：直接以 `models` 更新 `rt.modelCache[region]`（全过期时为空切片）并返回 `(rt.filterBlockedModels(region, models), expired, nil)`；
     - `markModelBlocked`（合并后第 305–319 行）：接收 `r.trialFor().noteBlocked(...)` 返回的 `error`，非 nil 时调用 `logger.Error("workbuddy：落盘模型隔离状态失败（%s）：%v", key, errSave)`。
  4. `internal/admin/catalog.go`：
     - `WaitProbes(timeout time.Duration) bool`（第 487–505 行）：改为返回 `bool`，表示是否在 `timeout` 内全部结束；`len(pending) == 0` 返回 `true`；改用 `timer := time.NewTimer(timeout)` + `defer timer.Stop()`，任一 `<-timer.C` 分支触发返回 `false`，全部 `<-done` 收齐返回 `true`（`internal/admin/models.go:56` 唯一生产调用保持原样兼容）；
     - `probeModels(ctx context.Context, vendor core.Vendor, force bool) (core.ModelProbeOutcome, error)`：优先断言 `core.As[core.ModelProberWithExpired](vendor)` 原子获取 `(outcome, err)`（支持 Go 标准“同时返回部分结果/过期 ID 与部分失败 error”语义）；否则按原逻辑调 `ModelRefresher`（`force=true`）或 `StaticModels` 包装为 `core.ModelProbeOutcome{Models: models}`；
     - 新增 `cacheProbedOutcome(vendorID string, outcome core.ModelProbeOutcome) (wrote bool, purged bool)`（`cacheProbed` 与 `CacheProbedModels` 保持原签名并薄包装调用它，传 `Expired: nil`）：
       - `len(outcome.Models) > 0` 走原逻辑写入 `c.cached[vendorID]`（含 `credits` 与 `fetchedAt`）返回 `(true, false)`；
       - `len(outcome.Models) == 0` 时若 `len(outcome.Expired) == 0`（普通空表 / 失败空表，覆盖 `TestRefreshZeroDoesNotWipeCache` 与 `TestCacheProbedModelsKeepsPreviousOnEmpty`）保持原保护逻辑打印日志并返回 `(false, false)`；若 `len(outcome.Expired) > 0` 则执行 `purgeExpiredCachedLocked(vendorID, outcome.Expired)`，**仅精准移除 `c.cached[vendorID].models`（及 `credits`）中匹配 `outcome.Expired` 的条目**（不误删同供应商下其他模型），有变更则更新 `fetchedAt = time.Now()` 并返回 `(true, true)`；
     - `persistProbed()` 抽出内部 `persistProbedState(allowEmpty bool)`：普通路径 `allowEmpty=false` 保持 `len(flat) == 0` 早退；当本次探测存在 `purged == true` 时以 `allowEmpty=true` 调用 `persistProbedState`（若 `!equalCachedModels(...)` 则写入 `state.json`），彻底清出过期记录；
     - **跨层部分失败消费与冷却统一（`probeVendor` 与 `probeVendors`）**：
       - 在 `probeVendor`（后台补探测）：调用 `outcome, errModels := c.probeModels(ctx, vendor, true)` 后，只要 `len(outcome.Models) > 0 || len(outcome.Expired) > 0` 即先执行 `wrote, purged := c.cacheProbedOutcome(vendorID, outcome)` 并按需 `c.persistProbedState(purged)`（确保部分失败时已确认的过期清理照常生效）；随后判定失败冷却时严格要求 **`wrote && errModels == nil`** 才 `delete(c.probeAt, vendorID)`，只要 `errModels != nil`（包含全失败与部分失败）一律记录日志并写 **`c.probeAt[vendorID] = time.Now()`** 触发 30 秒失败冷却；
       - 在 `probeVendors`（`POST /models/refresh` / `StaticModels`）：同样先在 `len(outcome.Models) > 0 || len(outcome.Expired) > 0` 时应用 `cacheProbedOutcome` 并在 `purged` 时标记 `anyPurged = true` 供末尾 `persistProbedState(anyPurged)` 落盘；同时只要 `errModels != nil`（含部分失败）即记录 `errs[vendorID] = errModels`（保持 `map[string]error` 原类型）向调用方如实报告失败，并对 `result.models` 使用更新后的缓存清单（若有）或回落旧缓存。
  5. `internal/vendors/workbuddy/trials.go`：
     - 导入 `"fmt"` 与 `"freetier2api-plugin/internal/logger"`（在 `architecture_test.go:206` 白名单内）；
     - `saveLocked(path string) error`（原第 163 行）：`path == ""` 返回 `nil`；`os.MkdirAll`、`json.Marshal`、`os.WriteFile`、`os.Rename` 失败均用 `fmt.Errorf` 包装返回；`os.WriteFile` 或 `os.Rename` 失败时先执行 `_ = os.Remove(tmp)` 再返回错误，杜绝残留损坏 `.tmp` 文件；
     - `note(path, key string) error` 与 `noteBlocked(path, key string, at time.Time) error` 返回 `s.saveLocked(path)` 的错误（`note` 命中已存在键返回 `nil`）；
     - `noteTrialUse(realm, model string)`（原第 191 行）接收 `note` 返回值，非 nil 时调用 `logger.Error("workbuddy：落盘首次试用状态失败（%s）：%v", key, errSave)`（不改变 `Execute`/`ExecuteStream` 公开行为，不中断对话主链）。
  6. `internal/admin/catalog_refresh_test.go`：
     - 导入 `"os"`、`"sync"`、`"sync/atomic"`，将 `refreshingVendor.staticCalls` 与 `refreshCalls` 改为 `atomic.Int32`（`.Add(1)` / `.Load()`）；
     - 删除 `TestEnsureModelsRefreshesStaleCache` 中的 `time.Sleep` 轮询盲等，统一改用 `catalog := newIsolatedTestCatalog(t, nil)`（与 `TestWaitProbesReportsTimeoutAndCompletion`、`TestEnsureModelsFailureCooldownRespects30s` 共用同一套受控临时目录与安全收尾机制：先幂等 `release()`，再 `WaitProbes(2 * time.Second)`，仅返回 `true` 确认所有后台探测与写盘结束才 `os.RemoveAll(dir)`，超时 `t.Errorf` 且跳过删目录绝不竞态），且每次 `catalog.EnsureModels(vendor)` 后直接显式断言 `if !catalog.WaitProbes(2 * time.Second) { t.Fatal("补探测未在超时内完成") }` 再校验 `vendor.refreshCalls.Load()`。
- [ ] **Step 4：验证绿灯。**
  - 在 WSL 沙盒重跑：`go test -race ./internal/admin ./internal/vendors/workbuddy ./tests/integration -count=1` → 零竞态、全绿；
  - Windows 跑：`C:\Users\Administrator\.claude\jobs\b6c83409\tmp\go-toolchain\go\bin\go.exe test ./internal/vendors/workbuddy ./internal/admin ./tests/integration -run 'Test(FetchModels|Trial|BlockedModels|SharedTrial|NoteTrialUse|ProbeModels|EnsureModels|ProbeVendors|SweepVendors|WaitProbes|ProbeOutcome|ExpiredAllTrialModels)' -count=1` → 全部 PASS。

---

## 五、全量回归验证清单（完工终审前置）

在 WSL `AlmaLinux-8` 沙盒（导出当前工作树至 `/root/src` 并转为 LF，按 `.github/workflows/ci.yml:34-67` 完整对齐）执行全部 6 项 CI 门禁，同时在 Windows `go1.26.11` 跑通无 CGO 阻塞的全部包回归；全部须取得全新 `exit code 0` 绿灯实证：

| 验证维度 | 精确命令 / 通过条件 |
| --- | --- |
| Windows 纯 Go 目标回归 | `go.exe test ./internal/core ./internal/state ./internal/auth ./internal/tasks ./internal/hostbridge ./internal/logger ./internal/vendors/... ./tests ./tests/e2e ./tests/integration -count=1 -timeout 300s`（全 PASS） |
| WSL/CI 1：gofmt 门禁 | `gofmt -l . \| grep -v '^cpasdk/'` 输出为空（含新增/改动的 `.go` 文件格式干净，保留 `cpasdk/` 原排版） |
| WSL/CI 2：静态检查 | `go vet ./...`（退出 0） |
| WSL/CI 3：全量单元测试 | `go test ./... -count=1 -timeout 300s`（含 `cgo_test.go`、`console_test.go`、`console_page_test.go`、`tests/architecture_test.go`、`tests/integration`、`workbuddy`、`qoder`、`trae` 全 PASS） |
| WSL/CI 4：竞态检测 | `go test -race ./internal/core ./internal/state ./internal/auth ./internal/tasks ./internal/admin ./internal/vendors/workbuddy ./tests/integration -count=1`（零 `DATA RACE`、全 PASS） |
| WSL/CI 5：live 探针编译 | `go test -tags live ./tests/live -run '^$' -count=1` 与 `go test -tags live ./internal/vendors/... -run '^$' -count=1`（仅编译不运行外部探针，退出 0） |
| WSL/CI 6：c-shared 构建 | `go build -buildmode=c-shared -o /dev/null .`（退出 0）；禁止向任何本地/192 CPA 插件目录拷贝或试装 |
| 本地身份与定制无损守卫 | `git diff 73f005584c15da39b587479c25db34097a58bade -- internal/app/main.go internal/core/vendor.go internal/admin/config.go internal/app/executor.go internal/vendors/workbuddy/tasks.go internal/vendors/workbuddy/chat.go registry.json .github/workflows/ci.yml scripts/build.sh go.mod` **必须为空** |
| 关键回归点复核 | `tests/integration/registry_test.go`（`zhenghefreellm` / `freetier` / `schema_version=1`）；`tests/integration/management_resilience_test.go`（全过期试用模型清空不回退、部分失败只剔除过期保留企业普通模型、网络故障保留缓存、`TestRefreshZeroDoesNotWipeCache` 保留空回包保护）；`internal/vendors/workbuddy/tasks_test.go`（Status 0/3 过滤、500 点月度基础包回退、SubProductCode 分组、国际服不注 ProductCode）；`internal/vendors/workbuddy/models_test.go`（`hy4flash-free` `0.00X`、`default` `2.20X`、`auto` 浮动倍率、企业目录防过期试用复活、部分失败保企业缓存）；`internal/vendors/workbuddy/trials_test.go`（30 天隔离、写盘失败告警与无 `.tmp` 残留）；`internal/admin/console_test.go`（`hostPath(BASE + "/config")`、中英词典）；`internal/admin/catalog_refresh_test.go`（无状态 `ModelProbeOutcome` 并发原子绑定、`WaitProbes` 布尔判定与无目录清理竞态） |

---

## 六、项目收尾：终审、提交、PR、CI、合并与正式发布 `v0.1.78.1`

> 严格遵循主工作流阶段四顺序：**全量绿灯实证在先 → `reviewer` 对真实 `git diff`（含 `tests/` 变更）终审在后 → 合并与发版**；全程不触碰 `192.168.1.200` 或本机 CPA 配置。

- [ ] **Step 1：文档入库与三路合并提交。**
  - 按 PR #6/#7/#8 惯例，将经审定后的施工方案复制到 `docs/plan-sync-upstream-v0.1.78-main.md`（若仅入库 Spec 也可保留于任务临时目录，但 `docs/spec-sync-upstream-v0.1.78-main.md` 必须入库以保证工作区零残留）；
  - 精确暂存本次上游 15 路径变更、`tests/architecture_test.go`、`README.md`、`README_EN.md`、补充测试的既有文件与 `docs/spec-sync-upstream-v0.1.78-main.md`（及 `docs/plan-sync-upstream-v0.1.78-main.md`），不使用 `git add .`；
  - `git commit` 完成保留双亲历史的三路合并提交（信息需说明同步固定 SHA `c0b99c8`、并发探测、勾选防丢失、强制刷新、0s 保鲜期、WorkBuddy 试用与 11102 落盘、移除 Qoder 目录外注入、选项 A 白名单与 `trials.go` 规范更新、3 处隐患自愈及验证结果）；
  - 校验：`git rev-list --parents -n 1 HEAD` 恰有 2 个父提交（`73f00558...` 与 `c0b99c88...`）；`git merge-base --is-ancestor c0b99c88d5303db69fa868edd9f2976b293c3094 HEAD` 退出 0；删除临时预览 ref `git update-ref -d refs/remotes/upstream-preview/v0.1.78-main`。
- [ ] **Step 2：独立代码终审（`reviewer`）。**
  - 取得全新绿灯实证后，派发 `reviewer` 基于 `git diff 73f005584c15da39b587479c25db34097a58bade...HEAD`、双亲提交关系与实测战报进行只读终审（同步核查 `tests/` 变更防放水）。存在 REJECT 时就地修复、重跑绿灯、原班复核直至全票 PASS。
- [ ] **Step 3：推送分支、创建 PR 并绑定 CI SHA。**
  - 执行 `git push -u origin feat/sync-upstream-v0.1.78-main`（不强推）。
  - 通过进程内移除 `SSL_CERT_DIR` 的 `gh pr create --repo 970196899/CLIProxyAPI-zhenghefreellm2api-plugin --base main --head feat/sync-upstream-v0.1.78-main --title "sync: 同步上游 v0.1.78 至 c0b99c8（并发探测、实时刷新与试用模型下架）" --body-file <临时正文文件>` 创建 PR（正文需列明同步范围、选项 A 裁决与白名单更新、`-race` 修复、本地验证与发版目标）。
  - 执行 `gh pr checks <PR号> --watch` 与 `gh run view <run-id> --json headSha,status,conclusion,jobs`，确认 run 的 `headSha` 精确等于当前分支最新 `HEAD`，且 `test` job 6 项门禁全部 `success`（注：PR 阶段 `build`/`release` 为 `skipped` 属 `.github/workflows/ci.yml:72` 预期）。
- [ ] **Step 4：合并 PR 与推送注解标签 `v0.1.78.1`。**
  - 确认终审全票 PASS 且 PR checks 全绿后，执行非 squash 合并保留双亲历史：
    `gh pr merge <PR号> --repo 970196899/CLIProxyAPI-zhenghefreellm2api-plugin --merge --match-head-commit <终审HEAD>`
  - `git switch main` 后 `git pull --ff-only origin main`，核对 `merge_commit_sha` 与 `c0b99c8` 均为 `main` 祖先，等待 `main` 上该合入提交触发的 CI `test` job 通过（若期间有他人提交，严格将标签锚定在已审核的 `merge_commit_sha`）。
  - 校验 `v0.1.78.1` 本地与远端均未占用后，创建附注标签：
    `git tag -a v0.1.78.1 <merge_commit_sha> -m "<本版要点：同步上游 v0.1.78 至 c0b99c8（4路并发/20s超时/3m缓存、勾选持久、强制刷新、0s保鲜期、WorkBuddy试用计时与11102落盘、移除Qoder HungerG）；保留 zhenghefreellm 身份与 WorkBuddy 本地倍率/配额定制>"`
  - 验证 `git cat-file -t refs/tags/v0.1.78.1` 必须输出 `tag`（保证 `.github/workflows/ci.yml:217` 正确生成「本版要点」），且解引用指向 `<merge_commit_sha>`。
  - 执行 `git push origin refs/tags/v0.1.78.1` 触发正式构建与 Release 工作流。
- [ ] **Step 5：验收 GitHub Actions 三平台构建与 Release 资产完整性。**
  - 跟踪 tag workflow run（`ci.yml`）：确认 `test`、`构建 linux/amd64`、`构建 linux/arm64`、`构建 windows/amd64`、`发布 Release` **全部为 `success`**（不允许任何平台 `cancelled`/`skipped`）。
  - 执行 `gh release view v0.1.78.1 --repo 970196899/CLIProxyAPI-zhenghefreellm2api-plugin --json tagName,isDraft,isPrerelease,assets,url`，确认 `isDraft == false`、`isPrerelease == false`，且资产集合恰为 4 项：
    1. `zhenghefreellm_0.1.78.1_linux_amd64.zip`（根目录唯一文件 `zhenghefreellm.so`）
    2. `zhenghefreellm_0.1.78.1_linux_arm64.zip`（根目录唯一文件 `zhenghefreellm.so`）
    3. `zhenghefreellm_0.1.78.1_windows_amd64.zip`（根目录唯一文件 `zhenghefreellm.dll`）
    4. `checksums.txt`（恰含上述 3 个归档的 `<64位SHA256><两空格><文件名>` 记录）
  - 将 4 个资产下载至全新的空临时目录（如 `C:\Users\Administrator\.claude\jobs\b6c83409\tmp\release-v0.1.78.1-verify`，绝不在下载目录内执行脚本或构建）：
    - 用 PowerShell `Get-FileHash -Algorithm SHA256` 逐包比对 `checksums.txt`，三行完全一致；
    - 用 `.NET [System.IO.Compression.ZipFile]::OpenRead(...)` 逐包校验 `Entries.Count == 1`、`FullName` 精确等于上述文件名且 `Length > 0`（在 `finally` 中 `Dispose()`）。
  - 最后复核工作区 `git status --short --branch` 为干净状态（分支切回 `main` 或清理临时构建残留，不跑 `git gc` 等无关破坏命令），留存 PR URL、合入 SHA、tag SHA、CI run URL、Release URL 及校验和结果，禁止将产物装入 `192.168.1.200` 或本机运行目录。
