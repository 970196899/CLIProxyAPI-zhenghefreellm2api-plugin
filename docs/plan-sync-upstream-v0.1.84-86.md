# 同步上游 v0.1.84–v0.1.86 并发布 v0.1.86.1 实施方案

这是审定方案的仓库归档版，省略本机路径、临时工具链安装脚本和作业调度信息。

## 目标与约束

- 从 `main@599f5d1129b7a19283b852be21509a57283021f0` 建 `feat/sync-upstream-v0.1.84-86`，以 `b0cb3e3` 为共同祖先，三路合并上游 `08eefde8122e038af46566ffab09cc0285d05e20`。禁止整文件覆盖、压平或改写上游历史。
- 本地定制与上游冲突时以定制为准。保持 `zhenghefreellm`、`Zhenghe FreeLLM 2API`、作者 `970196899`、商店源、`freetier` 凭证标识、状态目录与前端存储键；不改宿主、线上部署或其他插件。
- 运行环境：Go 1.26.10、CGO、GCC、Node.js。测试在独立状态目录和仅回环网络的临时副本运行，不调用真实账号或服务。

## 上游 17 个冲突文件逐项裁决

1. `internal/admin/catalog.go`：吸收 `probeSweep`/并发信号、模型元数据比较、三分钟成功缓存与强刷；保留本地失败冷却、空回包保护、别名/禁用、state 落盘，并将探测值改为一次性 `core.ModelProbeOutcome`，过期 ID 只精准剔除。
2. `internal/admin/catalog_refresh_test.go`：保留既有空结果、缓存和失败回退边界；把过时的 0 秒断言改为三分钟 TTL，加入 `WaitProbes` 布尔结果、显式释放通道、代次防覆盖及 `-race` 安全清理测试。
3. `internal/admin/catalog_sweep_test.go`：吸收供应商并发、共享四路上限、强制刷新及 callback ID 断言；保留失败供应商回退缓存和未缓存失败不伪造结果。
4. `internal/admin/page/20-core.html`：吸收 pending 文案；保留父文档 `lang` 优先、旧存储键只读兼容及清除旧本地语言覆盖，不新增插件语言选择器。
5. `internal/app/schema_negotiation_test.go`：期望上限从 11 更新为 13，同时保留 Schema 1/6/8/10/11 降级和本地自管凭证/能力禁止字段断言。
6. `internal/vendors/autoclaw/models.go`：吸收 CN/Global 均实时拉取与空响应报错；保留按 `StateDir` 的瞬时失败快照兜底，确定性认证失败不得回退，并保留模型倍率/元数据解析。
7. `internal/vendors/cline/adapter.go`：吸收 `RefreshModels`；保留本地状态目录快照回退与 401/403 等确定性失败返回空清单的旧语义。
8. `internal/vendors/cline/models.go`：吸收实时目录不编译静态表；保留 `catalog.WithStore` 上下文、有效响应写入快照及瞬时失败读取既有快照。
9. `internal/vendors/codearts/models.go`：吸收内置/福利目录并行请求和 `builtinModels` 解析；保留 `catalog.Store` 隔离快照、非确定性失败回退、本地倍率与福利合并，返回签名按本地调用链兼容。
10. `internal/vendors/codearts/models_test.go`：保留快照回退、福利合并、确定性失败边界；加入并行两路请求、最新响应解析与空/坏响应错误断言，不删除既有边界用例。
11. `internal/vendors/minimaxcode/adapter.go`：吸收 `RefreshModels` 及工作区成功后整体替换；保留本地冷启动 Agent/快照兼容和按账号 workspace key 隔离，强刷不可读旧缓存。
12. `internal/vendors/minimaxcode/chat.go`：吸收当前 workspace 模型必须可用、thinking variant 解析和错误返回；保留本地快照在上游暂时不可达时的请求兼容，且不把未知模型静默替换成别的官方 ID。
13. `internal/vendors/minimaxcode/models.go`：吸收 workspace 解析的当前上游权威结果与默认元数据；保留本地 `catalog.Store` 读写、协议 Agent 冷启动和完整 thinking 变体信息。
14. `internal/vendors/minimaxcode/models_test.go`：将“实时成功只返回当前 workspace”与“离线快照可恢复”分别断言；保留旧快照重启、TTL、失败冷却与请求选择断言，补 `RefreshModels` 替换旧模型和未知模型拒绝。
15. `internal/vendors/workbuddy/models.go`：吸收三分钟供应商缓存、实时强刷、并行 v3/企业目录；保留倍率纠偏、普通失败缓存和 11102 隔离，并按全成功/全部过期/部分失败/全失败四分支返回 `(models, expired, error, complete)`；只有完整成功且目录为空才清除所有旧普通模型，部分失败仍只精准移除已确认过期项。
16. `internal/vendors/workbuddy/models_test.go`：保留倍率/浮动倍率与现有配额相关测试；加入过期试用不被企业目录补回、部分失败只删过期 ID、并发较新探测不被覆盖的断言。
17. `internal/vendors/zcode/models.go`：吸收完整上游响应的实时目录和 partial discovery 标记；保留 `catalog.Store` 快照回退，仅完整成功才覆盖快照，第二跳失败保留当前可用子集且不误报完整成功。

## 实施顺序与验收

1. 合并前在旧版验证宿主版本 13 只能协商到 11，核对商店条目的精确身份；保留测试补丁后在干净分支合并，逐块恢复守卫。未提交时核对 `HEAD` 与 `MERGE_HEAD`。
2. 模型目录：普通读取允许在瞬时故障时沿用成功快照，但强刷必须返回实际错误，认证失败不能恢复旧清单。用假宿主验证 200 → 503 → 401，核对 MiniMax 离线同 ID 映射、Trae 请求兼容和 Qoder 新旧字段 `0..2147483647` 整数边界。
3. 控制台：成功缓存 3 分钟、失败冷却 30 秒、强刷绕过缓存。保留同回调合并与不同回调交错两种测试；检查重启后首次补探测、过期试用精准移除、扣费倍率、配额及请求转发。读取目录前记录进度，避免探测在响应组装期间结束时页面停在旧列表。检查 `pending_probes` 为正整数、完成后字段消失；用页面脚本验证 2 → 2 → 1 → 缺省时持续轮询并最终隐藏提示。
4. CPA v8.1.27：验证宿主缺字段→1、11→11、13→13、99→13，ABI 1、本地 Claim、Context、标准库 JSON 和自管凭证能力不变。验收凭证并发上限 6、输入顺序、缓存失效及跨夏令时调度。
5. 版本由 CI 通过 `main.pluginVersion` 注入，商店清单不写死版本。核对 README、SDK、Go 模块及 Docker 构建版本，验证 Linux amd64 原生 c-shared 构建。
6. 在仓库根目录检查 `gofmt -l .`（按 CI 排除 `cpasdk/`），依次执行 `go vet ./...`、`go test ./... -count=1 -timeout 300s`、`go test -race ./... -count=1`。两组 live 测试仅作编译检查：`go test -tags live ./tests/live ./internal/vendors/... -run '^$' -count=1`。检查非空动态库、无冲突和无意外文件后独立终审；失败则修复并重跑。

## 发布门槛

终审通过后提交双父合并，核验父提交及共同祖先。PR CI 通过后普通合并到 `main`，重新获取远端，确认合入提交的两个父节点、目录树和上游祖先关系。仅在该提交 CI 成功后创建并推送注解标签 `v0.1.86.1`。

标签 CI 的测试、三个构建和发布任务均须成功。核对 `zhenghefreellm_0.1.86.1_{linux_amd64,linux_arm64,windows_amd64}.zip` 和 `checksums.txt`，逐包复算 SHA-256；每个归档的根目录仅含一个非空的 `zhenghefreellm.so` 或 `zhenghefreellm.dll`。不强推、不改分支保护、不部署线上。
