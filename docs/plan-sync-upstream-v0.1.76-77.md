# 同步上游 v0.1.76～v0.1.77 并发布 v0.1.77.1 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development（推荐）或 superpowers:executing-plans，逐项执行并由 tester / reviewer 分别提供验证与终审证据。以下复选框仅由执行者完成后勾选。

**Goal:** 将固定上游提交 `0a718a6d463507a7fef886ee22ce61ee5a973f4f` 三路合入本地定制，保留全部业务与身份，完成 PR、CI、合入与正式发布 `v0.1.77.1`。
**Architecture:** 只同步上游四个契约/注册文件；继续使用现有 `min(宿主版本, SDK 上限)` 协商和插件自管凭证。新增 SDK 契约仅提供类型与常量，不实现调度器或宿主回调运行时；测试归入现有模块文件。
**Tech Stack:** Go 标准库、C ABI / cgo、Git 三路合并、GitHub Actions、PowerShell 5.1 / GitHub CLI。
**Spec:** `D:\cliproxyapi\CLIProxyAPI-zhenghefreellm2api-plugin-main\docs\spec-sync-upstream-v0.1.76-77.md`。

## Global Constraints

- 仓库根目录 `D:\cliproxyapi\CLIProxyAPI-zhenghefreellm2api-plugin-main`；以下文件名和行号均相对该根目录、对应 `84d6ae979bed196f594628863e4f6d71da886967`，实施后按符号定位。
- 分支 `feat/sync-upstream-v0.1.76-77`；原基线 `main` / `v0.1.75.1` / `84d6ae979bed196f594628863e4f6d71da886967`；上次同步上游 `ce26d57a76a91d4897bf67527a194a050fdbe904`。
- 作者版本 `v0.1.75 → v0.1.77`，定制版与发行标签 `v0.1.75.1 → v0.1.77.1`；最高 `SchemaVersion 10 → 11`，`ABIVersion = 1`。
- 保留 `zhenghefreellm`、`Zhenghe FreeLLM 2API`、作者/仓库/插件源、内部 `freetier`、账号、别名、配置、状态目录和全部既有修复。
- 插件自管凭证；`ExecutorAuthProviders` 必须为空，注册 JSON 省略 `executor_auth_providers`；不参与 Home 凭证分发，不声明未实现的调度能力。
- 严禁修改 `192.168.1.200` 的配置/动态库，严禁升级 CPA 宿主，严禁修改本机运行配置、其他插件、其他供应商业务或 Claude Code 设置；不新增页面、配置开关、后台任务或第三方依赖。
- 必须保留上游共同祖先链：同步提交保留双亲，PR 使用 merge commit，禁止 squash/rebase 合入；正式标签使用附注标签，不覆盖既有标签。
- 本文仅为施工契约；编制阶段没有修改源码/测试/CI，没有 fetch/merge/commit/push，没有执行 Go 测试。测试和发布成功须以执行阶段的新鲜证据为准。

## Review Focus

1. 宿主缺字段、版本 10、11、未来版本以及重配置降级，必须分别得到 1、10、11、11 与新协商值；由 Task 1 的显式数值单测和生命周期集成测试锁定。
2. SDK 字段存在不等于启用能力：空凭证列表不得加入 Home 分发，调度相关能力不得出现在注册 JSON；由 Task 1 的类型、JSON 和未知方法三层断言锁定。
3. SDK 覆盖可能丢失 `Claim`、测试上下文及 JSON 解析差异；由 Task 1 的扩展往返、取消/超时传播、严格解析守卫锁定。
4. 新增取消/等待类型必须保留 `selection_id`、`host_callback_id`、毫秒数和 `timed_out` 线格式；由 Task 1 的值往返及省略规则测试锁定，不引入实际等待或后台 goroutine。
5. PR 检查对应旧 SHA、构建取消或资产缺失均不能算交付成功；由交付阶段的 SHA 绑定、三个平台成功状态、四资产集合和逐文件 SHA256/ZIP 断言锁定。

## 已核实的边界与文件地图

### 上游与合并事实

- 工作区未发现 `AGENTS.md`、`CLAUDE.md` 或 `.codegraph/` 索引；按现有文档、测试布局与工作流勘察。历史方案均位于 `docs/plan-sync-upstream-*.md`，本方案沿用指定路径。
- 只读 `git ls-remote origin refs/heads/main` 返回 `84d6ae979bed196f594628863e4f6d71da886967`，与 HEAD / 本地 `origin/main` 一致；当前只有未跟踪的本次 Spec（本方案写入后另加本方案）。未设置 upstream remote。
- 上游仓库 `https://github.com/cxy2730/CLIProxyAPI-freetier2api-plugin.git`；GitHub compare 正常 TLS 返回 `ahead_by=3`、`behind_by=0`、共同基线 `ce26d57...`：`d2f2bc2c4e7ca01067312caf86c7c631de75d70b`（v8.1.5 SDK/Home 字段）、`742d666364671980b4cc714442fae6575f3140dc`（v8.1.7 文档）、`0a718a6d463507a7fef886ee22ce61ee5a973f4f`（v8.1.8/schema 11）。
- `git ls-remote` 证实 `v0.1.77` 为附注标签对象 `ef846d7e2e56b85900d5bbc28e0abf3e1d3505e3`，`v0.1.77^{}` 才是目标 `0a718a6d...`；目标提交当前不在本地对象库，规划阶段未 fetch。目标本地/远端发行标签与目标特性分支均尚不存在。
- `git diff ce26d57 HEAD -- cpasdk internal/app/main.go` 证实：`cpasdk/` 与共同祖先完全相同，`main.go` 本地只改身份常量及相应注释。上游注册结构修改与身份区不重叠，**预计零文本冲突**；这是补丁交叉核查结论，未声称已运行合并预演。
- 历史同步提交 `8afd8dfd5fb41f18a60896de13d9a616d295c185` 双亲为 `f615801` 与 `ce26d57`，同时提交 Spec/Plan；`84d6ae9` 是 PR #7 的 merge commit。本次同样提交两份文档并保留双亲历史。

| 文件与当前起始行 | 精确采纳内容 | 本地保护/处理 |
| --- | --- | --- |
| `cpasdk/README.md:8` | 对齐宿主 v8.1.8、schema 11、ABI 1；新增调度取消、上下文观察、空 Home 分发说明（上游 +16/-1） | 保留 :13 起扩展说明、:22 起标准库替代说明、:28 起协商说明、:42 起请求缓冲区契约 |
| `cpasdk/pluginabi/types.go:40,67,90,152` | schema 11；`SchemaVersionSchedulerPickCancel=11`；`MethodSchedulerPickCancel="scheduler.pick.cancel"`；`MethodHostContextDone="host.context.done"`、`MethodHostContextWait="host.context.wait"`（+12/-1） | :10 ABI 仍为 1；:4 使用 `encoding/json`，其余常量/错误信封不变 |
| `cpasdk/pluginapi/types.go:103,117,589,1187` | `Capabilities.SchedulerPickCancel bool`、`ExecutorAuthProviders []string`；新增 `SchedulerPickCancelRequest` 与 `HostContextDoneRequest/Response`、`HostContextWaitRequest/Response`（+53/-0） | 保留全部下列本地扩展。上游并未给 `SchedulerPickRequest` 类型新增 HostCallbackID 字段；文档所述 ID 是 RPC 注入字段，不自行补运行时 |
| `internal/app/main.go:43` | `registrationCapabilities.ExecutorAuthProviders []string`，tag **恰为** `json:"executor_auth_providers,omitempty"`，同步解释注释（+10/-6，含排版） | 不向 :234 的注册字面量填任何 provider；:20～26 身份、:74～80 凭证认领、:178/:193/:202 协商与 :247 的 oauth scope 保留 |

SDK 扩展均在双方共同历史中存在，本次无需删掉再补：`cpasdk/pluginapi/types.go:6` 的 `encoding/json`；:653 的 `SchedulerPickResponse.UnmarshalJSON`、:720 的 `parseExcludeCandidatesJSON`（`null` / 字符串数组严格解析）；:1835 的 `ManagementRequest`、:1850 的 `Context context.Context json:"-"`、:1856 的 `RequestContext() context.Context`；:2151 的 `QuotaFetchResponse.Claim *ClaimStatus` 与 :2157 的 `ClaimStatus{Available,Claimable,Error}`。`cpasdk/pluginabi/types.go:4` 同样使用标准库 JSON。

### 影响半径与测试归档

- 生产代码实际修改严格为上表四个文件；新增测试仅修改 `internal/app/schema_negotiation_test.go` 和 `tests/integration/plugin_register_test.go`，另提交本次 Spec/Plan，共八个预期变更路径。`exports.go:12` 是注册类型别名，新字段自动可见，无需重复声明。
- `registry.json:2` 的 `schema_version=1` 是商店清单版本，**不是** RPC schema，不改为 11；其 `version` 缺省由最新 Release 推导，无需填版本。未发现独立 `plugin_capabilities` 文件。
- `internal/app/app.go:22` 的 `DefaultVersion="0.1.49"` 是既有开发回退，不将它误认为当前发行版；根 `main.go:9` 接收 CI 注入的 `pluginVersion`，CI :114/:119 使用标签及 `-X main.pluginVersion=${VERSION}`。正式版本使用 `v0.1.77.1`，本次不改回退值、根 README 或 `go.mod`。
- 已枚举全部 **168** 个 `*_test.go`：根目录 2；`internal/admin` 27、`app` 8、`auth` 3、`core` 12、`hostbridge` 4、`logger` 2、`state` 1、`tasks` 11；vendor `autoclaw` 5、`cline` 3、`codearts` 7、`minimaxcode` 7、`qoder` 9、`raccoon` 4、`trae` 8、`workbuddy` 14、`zcode` 8；`tests/architecture_test.go` 1、`tests/e2e` 1、`tests/integration` 28、`tests/live` 3。`cpasdk/` 当前没有测试文件；不在其中散建测试。
- `internal/app` 现有八文件：`schema_negotiation_test.go`、`auth_identifier_test.go`、`authprovider_login_test.go`、`authprovider_write_test.go`、`executor_bench_test.go`、`quota_refresh_cache_test.go`、`quota_retry_test.go`、`stream_error_test.go`。契约与 SDK 守卫归入第一份；其余只回归。
- 现有关键集成守卫：`tests/integration/plugin_register_test.go:13`（注册）、:49（重配置/后台清理）、:72（未知方法）；`registry_test.go:50`（manifest）、:94（构建身份）、:137（管理线格式）、:188（能力/方法）；`identity_test.go` 守的是账号 FileID，**不将其误用为插件 metadata 身份测试**。架构布局由 `tests/architecture_test.go:146` 守卫。
- 本地修复回归重点：`internal/app/executor_bench_test.go`（截断/重复键/模型替换），`internal/vendors/workbuddy/models_test.go`、`tasks_test.go`、`credit_cooldown_test.go`，`internal/admin/console_test.go`（显示身份/翻译）。实现锚点分别是 `executor.go:152/:261`，WorkBuddy `models.go:788/:812`、`tasks.go:2857/:3229`、`adapter.go:590/:615`，本次均不在上游变更集内。

## 执行前置与证据环境

- 执行者先复核 `git status --short --branch`、`git rev-parse HEAD`、`git ls-remote origin refs/heads/main`、目标分支/标签占用。仅允许两份本次文档未跟踪；若存在其他本地改动或远端 main 已移动，保留现场并向 team-lead 报告新 SHA/路径，由其修订基线后继续，禁止 reset、覆盖、暗中丢弃并发业务。
- 创建分支：`git switch -c feat/sync-upstream-v0.1.76-77 84d6ae979bed196f594628863e4f6d71da886967`。所有后续 Git 命令在本仓库运行，PowerShell 5.1 不使用 `&&`；每个命令独立执行、检查 `$LASTEXITCODE` 后继续。
- 当前可用 Git/Node/gh，PATH 中没有 Go/GCC/Docker。**不能把静态扫描当作红绿测试证据**。tester 应先准备不触及生产/全局设置的临时 Go 1.26 + C 编译器环境，或使用已有合规测试执行环境；工具仅加入执行进程 PATH，不改仓库/CI/本机运行配置。记录 `go version`、`go env CGO_ENABLED` 和 C 编译器版本，红灯与靶向绿灯使用同一环境。
- 若工具链无法准备，本地测试标记 BLOCKED；可先交付分支 PR 给既有 CI 执行，但红灯仍须在同一新增测试对应的合并前源码上取得失败证据，不能跳过后宣称完成 TDD。正式合入/发版必须待 tester 和 CI 门禁补齐。
- 改动前先由 tester 跑 `go test ./internal/app ./tests/integration -count=1 -timeout 300s` 取得基线。失败须分类为既有问题或新增问题，不放宽断言绕过。

## Task 1：通过既有模块测试同步完整 SDK 与注册契约

**Files:** 修改上表四文件、`internal/app/schema_negotiation_test.go:18`、`tests/integration/plugin_register_test.go:13`；纳入本次 Spec/Plan。其余文件只读。
**Interfaces:** 保留 `negotiatedSchemaVersion(host uint32) uint32`、`hostSchemaFrom(raw []byte) uint32`、`(*App).Registration() registration` 与 `(*App).HandleMethod(string, []byte) ([]byte,error)` 签名；产出 schema 11 类型/常量及空的注册能力字段，供生命周期集成与发布消费。

- [ ] **Step 1：写失败测试和既有扩展守卫。** 在上述两份既有测试文件内完成下列断言，全部使用标准库 `testing`，不引入断言库、不新增碎片文件。
  - `TestNegotiatedSchemaVersion` 使用**字面量**表 `(host,want)={(0,1),(1,1),(6,6),(8,8),(10,10),(11,11),(99,11)}`，失败条件 `negotiatedSchemaVersion(host) != want`。`TestRegistrationNegotiatesDown` 对相同版本取完整注册响应，避免只用 SDK 常量自证上限。
  - 新增 `TestSDKSchema11Contract`：明确断言 `pluginabi.SchemaVersion==11`、`ABIVersion==1`、`SchemaVersionSchedulerPickCancel==11` 以及三条新增方法字符串与上表逐字相等。构造 `pluginapi.Capabilities{SchedulerPickCancel:true,ExecutorAuthProviders:[]string{"freetier"}}` 只作 SDK 字段存在性/值保存断言，**不传给生产注册**。
  - 新增 `TestSDKSchema11WireContracts`：`SchedulerPickCancelRequest` 的 `SelectionID="s1"`、`Reason` 分别为 `canceled/deadline_exceeded/done`，marshal/unmarshal 后值相同且键为 `selection_id/reason`；`HostContextDoneRequest{HostCallbackID:"cb1"}` 与 `HostContextWaitRequest{HostCallbackID:"cb1",TimeoutMS:25}` 分别有 `host_callback_id`、`timeout_ms:25`。等待零值须省略 `timeout_ms`。`HostContextDoneResponse{Done:true,Reason:"canceled",Error:"context canceled"}` 及 Wait 响应中的 `deadline_exceeded/closed/done` 均值往返不丢失；`HostContextWaitResponse{Done:false,TimedOut:true}` 必须有 `"done":false` 与 `"timed_out":true`，`TimedOut:false` 省略对应键。只验证 DTO 线格式，不模拟本插件不存在的调度器或宿主运行时。
  - 新增 `TestSDKLocalExtensionsSurviveSync`：`QuotaFetchResponse{Claim:&ClaimStatus{Available:2,Claimable:1,Error:"probe failed"}}` 往返后 Claim 非 nil、三字段不变且 JSON 含小写 `claim/available/claimable/error`；空 Claim 省略。`ManagementRequest{}.RequestContext()` 非 nil；注入取消上下文后 `errors.Is(req.RequestContext().Err(),context.Canceled)`；注入已过期 deadline 后对应 `context.DeadlineExceeded`；`t.Cleanup(cancel)` 清理；Context 不序列化，JSON 中 `Context/context` 两键均不存在。
  - 同一扩展测试经 `json.Unmarshal` 调用公开 `SchedulerPickResponse`：`exclude_candidates:null` 得 nil、`[]` 得空列表、`["a","b"]` 保持两元素；字符串、对象、数字元素数组、畸形 JSON 均返回 error；同时出现 `AuthID/auth_id`、`ExcludeCandidates/exclude_candidates` 时保留现有 Go 字段名优先规则。不要为调用私有解析函数增加生产导出。
  - 新增 `TestRegistrationKeepsSelfManagedCredentials`：取 `New(Options{Version:"v0.1.77.1"})` 的注册；`len(Capabilities.ExecutorAuthProviders)==0`，JSON `capabilities` 对象不存在 `executor_auth_providers`、`scheduler`、`scheduler_across_priorities`、`scheduler_pick_cancel`、`scheduler_continuity`；保持五项能力、ResponseBeforeTranslator、oauth scope、输入/输出各仅 `chat-completions`。metadata Name/Author/GitHubRepository 必须为本地常量的**字面量值**，Version 恰为 `v0.1.77.1`，无 `config_fields`。
  - 新增 `TestSchedulerMethodsRemainUndeclared`：用无后台工作的 App 对 `scheduler.pick`、`scheduler.pick.cancel`、`scheduler.continuity` 调 `HandleMethod`，每次 Go error 为 nil，decode `pluginabi.Envelope` 后 `OK==false && Error!=nil && Error.Code=="unknown_method"`。不沿用把 Error 解成 string 的旧断言辅助结构。
  - 扩展 `TestHostSchemaFromRegisterRequest`：nil、`{}`、畸形 JSON 返回 0，10/11/99 返回对应值。`plugin_register_test.go` 新增 `TestRegisterAndReconfigureNegotiatesSchema`：复用 `installFakeHost/setupTestPlugin/buildConfigYAML`，在同一实例按 register 11、reconfigure 10→6→字段缺失→99 顺序断言 11→10→6→1→11，每次都检查原始 capabilities JSON 无上述启用字段、metadata 本地身份不变、后台仍运行。缺字段请求用仅含 `config_yaml` 的 map，避免把“缺失”偷换成显式 0；沿用现有 t.Cleanup 停后台与等待流，不访问真实宿主，不用 t.Parallel。
  - 扩展现有 `TestRegisterReturnsFullContract`：断言完整自管能力、输出格式和本地 metadata 字面量，版本仍等于该治具注入的 `test`。
- [ ] **Step 2：由 tester 验证红灯。** 运行 `go test ./internal/app ./tests/integration -run 'Test(NegotiatedSchemaVersion|RegistrationNegotiatesDown|SDKSchema11|SDKLocalExtensions|RegistrationKeepsSelfManagedCredentials|SchedulerMethodsRemainUndeclared|HostSchemaFromRegisterRequest|RegisterAndReconfigureNegotiatesSchema|RegisterReturnsFullContract)' -count=1 -timeout 300s`。合并前预期首先编译失败，列出缺失的新常量/DTO/ExecutorAuthProviders 字段；先只加入显式数值表再跑 `go test ./internal/app -run '^TestNegotiatedSchemaVersion$' -count=1` 可得到 host=11/99 仍返回 10 的行为红灯。记录实际输出；扩展守卫针对既有行为原本应为绿灯，不为造红灯破坏源码。
- [ ] **Step 3：三路同步最小实现。** 执行 `git fetch --no-tags https://github.com/cxy2730/CLIProxyAPI-freetier2api-plugin.git refs/tags/v0.1.77:refs/remotes/upstream-preview/v0.1.77`；`git rev-parse 'refs/remotes/upstream-preview/v0.1.77^{commit}'` 必须为固定目标 SHA，`git merge-base HEAD 'refs/remotes/upstream-preview/v0.1.77^{commit}'` 必须为 `ce26d57...`，`git rev-list --count 'ce26d57a76a91d4897bf67527a194a050fdbe904..refs/remotes/upstream-preview/v0.1.77^{commit}'` 必须为 3，`git diff --name-only 'ce26d57a76a91d4897bf67527a194a050fdbe904' 'refs/remotes/upstream-preview/v0.1.77^{commit}'` 必须只含上表四路径。执行 `git merge --no-ff --no-commit 'refs/remotes/upstream-preview/v0.1.77^{commit}'`。预计 `git diff --name-only --diff-filter=U` 为空。若实际冲突，逐块保留本地身份/扩展/业务，采纳上表 SDK 增量；禁止文件级 `--ours/--theirs` 或从 CPA 宿主整文件覆盖。出现四路径外冲突或与前述事实不符立即停在当前现场回报，不靠猜测继续。协商函数、注册字面量保持原实现，不增加 Home providers、scheduler handler 或 host.context 调用；只 gofmt 两份测试与 `internal/app/main.go`，保留 vendored SDK 排版。
- [ ] **Step 4：由 tester 验证绿灯。** 重跑 Step 2 完整靶向命令，所有用例 PASS，接着执行下表回归。检查 `git diff HEAD --stat` 的已跟踪变更只在预期八路径内，尚未暂存的两份文档用 `git status --short` 补核；`git diff --check` 与 `git diff --cached --check` 均退出 0；`git diff --name-only --diff-filter=U` 为空。SDK 相对目标上游应零差异；`main.go` 相对目标上游只剩既有本地身份/注释差异，新增注册字段一致。

### tester 全量验证与保留边界

| 验证 | 精确命令 / 通过条件 |
| --- | --- |
| 定向生命周期/SDK/自管能力 | Task 1 Step 2 命令，全 PASS |
| 身份/商店/既有业务 | `go test ./tests/integration -run 'Test(RegistryManifestIsValid|PluginIDMatchesLibraryName|CapabilitiesMatchImplementedHandlers|VendorRegistryCompatibility|VendorCapabilities|ManagementResponseUsesHostWireFormat)' -count=1`；`go test ./internal/vendors/workbuddy ./internal/app ./internal/admin ./internal/hostbridge -count=1 -timeout 300s` |
| 完整回归与静态分析 | `go vet ./...`；`go test ./... -count=1 -timeout 300s` |
| 竞态 | `go test -race ./internal/core ./internal/state ./internal/auth ./internal/tasks ./internal/admin -count=1` |
| live 只编译 | `go test -tags live ./tests/live -run '^$' -count=1`；`go test -tags live ./internal/vendors/... -run '^$' -count=1`，不执行任何外部探针 |
| c-shared | Linux 按 CI `go build -buildmode=c-shared -o /dev/null .`；Windows tester 在任务临时目录输出同类型 DLL，退出 0，禁止拷入任何 CPA 插件目录 |
| 格式与依赖 | CI gofmt 检查排除 `cpasdk/`，其余零未格式化文件；`go.mod` 无 diff、无新增 go.sum/依赖 |
| 本地配置/业务无损 | `git diff 84d6ae979bed196f594628863e4f6d71da886967 -- internal/core/vendor.go internal/admin/config.go internal/app/executor.go internal/vendors internal/admin/page registry.json README.md README_EN.md .github/workflows/ci.yml scripts/build.sh go.mod` 为空 |

保留值：`core.ProviderKey="freetier"`；`internal/admin/config.go:56/:58/:110` 的 `.freetier-plugin`、`FREETIER2API_PLUGIN_HOME`、`filepath.Join(cpaDir,"freetier")`；宿主 `/freetier-auth-url`、模型配置 `hostPath(BASE + "/config")`；本地插件源 URL 与已有账号/别名配置。静态无差异守卫与上述业务回归共同证明未损伤定制，不能只检查身份字符串。

## 项目收尾：提交、PR、终审、合入与正式发布

此阶段是交付门禁，不伪造代码 TDD；顺序固定，Task 1 绿灯和方案审查通过后执行。Spec 已记载用户对本次同步、PR 合入和正式发布的授权，不将部署生产服务扩入授权范围。

- [ ] **提交与可复审推送。** 精确暂存四个同步文件、两份既有测试文件与本次 Spec/Plan；`git commit` 完成合并（消息说明同步固定 SHA、schema 11、空 Home 字段、定制保留及验证结果；按执行会话要求保留归属尾注）。`git rev-list --parents -n 1 HEAD` 必须有两父提交，分别是本地基线与固定上游目标；`git merge-base --is-ancestor 0a718a6d463507a7fef886ee22ce61ee5a973f4f HEAD` 成功。不使用 `git add .` 纳入临时文件。执行 `git push -u origin feat/sync-upstream-v0.1.76-77`，不强推。
- [ ] **创建 PR 并绑定检查 SHA。** PR 标题说明同步 v0.1.76～77，正文说明新旧宿主协商、Home/scheduler 不启用、本地扩展、实际验证与发行目标。将正文写入任务专用临时文件，`gh pr create --repo 970196899/CLIProxyAPI-zhenghefreellm2api-plugin --base main --head feat/sync-upstream-v0.1.76-77 --body-file <临时正文文件>`。`gh pr checks <PR号> --watch` 及 `gh run view <run-id>` 核对 run 的 head SHA 等于最新分支 HEAD，test job 六门禁全部成功：gofmt、vet、全量 test、race、live 编译、c-shared。PR/普通 main push 不运行 build/release 属工作流预期，不将 skipped build 误认为已验证三平台产物。
- [ ] **终审与合入。** reviewer 对 `git diff 84d6ae979bed196f594628863e4f6d71da886967...HEAD`、双亲历史和上述 tester/CI 证据只读终审；修复意见在原分支处理，更新后重新取得对应 SHA 的 CI 成功证据。审查 PASS 后 `gh pr merge <PR号> --merge --match-head-commit <审查通过的HEAD>`。如果 base 在此期间前移，将最新 `origin/main` 非 squash 合入特性分支、重新测试/审查，不越过保护强制合入；保持前述上游祖先可达。
- [ ] **正式标签。** 取得 PR 的 `merge_commit_sha`，`git switch main`、`git pull --ff-only origin main`；校验该合入 SHA 与 `0a718a6d...` 都是 main 祖先，main CI 对本次合入提交为成功。记录发行所用确切 main SHA；标签创建前若 main 又出现未审核业务提交，标签锚定本 PR 已审核合入 SHA，不将并发改动悄悄带入发行。确认 `v0.1.77.1` 本地/远端均未占用，`git tag -a v0.1.77.1 <发行SHA> -m <发行注解>`，注解概括 SDK v8.1.8/schema 11、旧宿主降级、空 Home 字段及定制守卫；`git cat-file -t refs/tags/v0.1.77.1` 必须为 `tag`，解引用等于发行 SHA。`git push origin refs/tags/v0.1.77.1` 触发现有 CI，禁止强推或重新指向标签。
- [ ] **等待并验收 Release。** `.github/workflows/ci.yml:5` 的 `v*` push 触发 test→build→release；build :84～86 仅 **linux/amd64、linux/arm64、windows/amd64** 三项（文件顶部“5 平台”注释过时，服从实际 matrix），Linux 保持 ubuntu-24.04、Go 1.26。手动 workflow_dispatch 可构建但不会发布正式 Release。即使 release job :156 对 cancelled 使用容错条件，验收仍要求三个 build 实际全部 success、release success，不能把 skipped/cancelled 当成功。
- [ ] **校验资产与完结。** `gh release view v0.1.77.1 --json tagName,isDraft,isPrerelease,assets,url`，必须为非 draft、非 prerelease，且资产集合恰为下表四项。下载到任务专用全新空目录，不在下载目录执行解释器或构建；用 PowerShell `Get-FileHash -Algorithm SHA256` 逐 zip 对比 `checksums.txt` 的 `<64位SHA256><两个空格><文件名>`，三行无缺失/重复。使用 `.NET System.IO.Compression.ZipFile.OpenRead` 逐包检查 `Entries.Count==1`、FullName 等于下表且 Length>0，finally Dispose，不必执行或安装动态库。保存 PR URL、合入 SHA、附注 tag 对象/commit SHA、CI run URL、Release URL、四资产名/大小/三校验结果与 tester/reviewer 结论；`git status --short --branch` 干净，保留证据，不执行 `git gc --prune=now` 等无关清理。

| Release 资产 | ZIP 根目录唯一文件 |
| --- | --- |
| `zhenghefreellm_0.1.77.1_linux_amd64.zip` | `zhenghefreellm.so` |
| `zhenghefreellm_0.1.77.1_linux_arm64.zip` | `zhenghefreellm.so` |
| `zhenghefreellm_0.1.77.1_windows_amd64.zip` | `zhenghefreellm.dll` |
| `checksums.txt` | 恰有上述三个 ZIP 的 SHA256 记录 |

### GitHub CLI / TLS 正常通道与故障处理

- 已复现 `gh api rate_limit` 的 `x509: certificate signed by unknown authority`；`SSL_CERT_DIR=C:\Users\Administrator\Miniforge3\Library\ssl\certs`，Git 使用 schannel；Git HTTPS 与 PowerShell `Invoke-RestMethod https://api.github.com/...` 的正常 TLS 均可用。
- 已实测修复：在**每个需要 gh 的同一 PowerShell 调用内**保存 `$savedCertDir=$env:SSL_CERT_DIR`，`try { Remove-Item Env:SSL_CERT_DIR; <gh命令> } finally { $env:SSL_CERT_DIR=$savedCertDir }`。移除后 `gh api rate_limit` 成功返回已鉴权 limit=5000，`gh auth status` 现有 keyring 登录正常。环境不跨工具调用持久化，因此每次 gh 都包同样的进程内处理；不改系统变量、证书信任或 Claude 设置。
- 若清除后 gh 再失败，用 PowerShell `Invoke-RestMethod` 和 **Authorization Bearer** 经正常 TLS 访问 GitHub REST API；token 优先来自现有 `GH_TOKEN`，否则在内存捕获 `gh auth token`（同样先解除本进程证书目录污染），禁止将 token 输出、写文件或放入 URL。匿名 REST 已在勘察中出现 API rate limit exceeded，不能作为交付写操作的可靠通道。
- REST 对应动作：`POST /repos/{owner}/{repo}/pulls`（title/head/base/body）；`GET /pulls/{n}`、`GET /commits/{sha}/check-runs` 与 `GET /actions/runs`/`GET /actions/runs/{run_id}/jobs`（匹配 SHA 与各 job/step 结果）；`PUT /pulls/{n}/merge`，请求 `merge_method="merge"` 且 `sha=<终审HEAD>`；`GET /releases/tags/v0.1.77.1` 与资产下载。请求体使用 `ConvertTo-Json`，不手工转义多行文本；私有资产下载需保留 API 鉴权头。
- API/网络短暂失败保持当前分支与 run，不重复创建 PR/标签/Release；先查询既有结果再恢复。无可用鉴权或工具链时明确回报具体阻塞，不能标记发版完成。严禁 `http.sslVerify=false`、`GIT_SSL_NO_VERIFY`、`curl -k` 或跳过检查绕过门禁。

## Spec 覆盖与停止条件

- 流程/版本与 SDK 扩展：Task 1；全部定制、身份与供应商无损：定向回归、全量验证与路径守卫；测试组织：仅补两份既有模块文件；PR/CI/合入/发行/资产：项目收尾各门禁；全部禁改项：Global Constraints 与保留边界。
- 当前未发现与 Spec 矛盾的源码前提。预计零冲突尚待实施时 Git 确认；本机无编译工具链是执行依赖，gh TLS 已有实测可行解法。若实际目标、父提交、变化路径、远端基线或未实现能力与上述证据不符，保持现场并停止相应后续操作，将离散差异回传 team-lead 修订方案后再执行。
