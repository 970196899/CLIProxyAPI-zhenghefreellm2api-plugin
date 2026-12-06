# Spec：同步上游 v0.1.79–v0.1.83 并发布定制版 v0.1.83.1

- 状态：用户已明确授权「不能直接裸同步就写 Spec 派发」；仓库：`D:\cliproxyapi\CLIProxyAPI-zhenghefreellm2api-plugin-main`。
- 分支基线：`main` @ `b095e3cf8533c41409d07fb6e0d2cb84daa08f89`（`v0.1.78.1`，工作树干净）。

## 目标与实证
- 上游 `https://github.com/cxy2730/CLIProxyAPI-freetier2api-plugin.git` 最新正式版与主分支均为 `v0.1.83`（`b0cb3e382444197f22e74a8e965c2667aa85370f`），相对本地上次同步基线 `c0b99c8`（`v0.1.78`）新增 7 个提交、改动 24 个文件：控制台页签筛选/英文残留/窄屏贴底横幅修复（`78b433a`、`b0cb3e3`）、模型目录全面改为上游实时拉取并移除编译期内置清单加落盘快照兜底（`a00e158`）、探测计数改 atomic 修 race（`e30cf76`）、移除插件内语言选择器并改为跟随父面板 `<html lang>` 且清理旧语言覆盖键（`c22e7af`、`2c5157b`、`5ef3895`）。
- 实证冲突点：与本地既有定制存在 8 个直接重叠文件（`README.md`、`internal/admin/catalog_refresh_test.go`、`internal/admin/page/{00-head,10-body,20-core,30-accounts,50-models}.html`、`tests/architecture_test.go`），须经三路合并冲突消解并守卫本地定制。

## 流程与兜底
- **同步分支与三路合并**：从 `main` 创建同步分支 `feat/sync-upstream-v0.1.79-83`，无标签拉取 `b0cb3e382444197f22e74a8e965c2667aa85370f` 执行保留共同祖先的三路合并；8 个重叠文件冲突一律以完整保留本地插件身份与既有定制（`zhenghefreellm` 品牌、动态管理路径、WorkBuddy 扣费倍率/「浮动倍率」/`trials.go` 白名单与试用过期/配额与转发修复、`registry.json`）为前提消解。
- **存储键与状态目录兼容**：控制台清理旧语言覆盖键 `freetier-console-language`，保留列偏好键 `freetier-model-optional-columns` 与认证存储，不因品牌更名迁移前端存储键；移除插件内手动语言选择器，父面板 `<html lang>` 优先、无法读取父面板时回退浏览器/默认语言，扫描存储时跳过本插件自有 `freetier` 前缀键。新增模型快照复用解析后的 `cfg.StateDir`（兼容自定义 `state_dir`、`FREETIER2API_PLUGIN_HOME` 与既有默认路径），落盘于其 `models/` 子目录，与 `state.json`、`trial_use.json` 共存。
- **唯一合入与发版路径**：`feat/sync-upstream-v0.1.79-83` 方案审查 PASS → 本地全量测试（含 `-race`）与代码终审全票 PASS → 开 PR 且 PR CI 全绿 → 以保留上游祖先关系的 merge 合入 `main` → `main` 合入提交 CI 全绿 → 在已审提交上打注解标签 `v0.1.83.1` 触发正式 Release 并核验产物；不触碰 `192.168.1.200` 线上 CPA。

## 硬数值（旧 → 新）
- 上游同步基线：`v0.1.78` + `main`（`c0b99c8`）→ **`v0.1.83`（`b0cb3e3`）**；定制版与发行标签：`v0.1.78.1` → **`v0.1.83.1`**。
- 编译期内置模型清单：多供应商保留内置静态清单 → **移除编译期内置清单，全面上游实时拉取 + `cfg.StateDir/models/` 落盘快照兜底**（WorkBuddy 既有定制不受损）。
- 控制台语言机制：插件内手动语言选择器 + `freetier-console-language` 覆盖 → **移除选择器、清理旧覆盖键、跟随 CPA 面板 `<html lang>`**，窄屏提示横幅改贴底。

## 不改啥与验收
- 保留 `zhenghefreellm` 插件 ID、显示名 `Zhenghe FreeLLM 2API`、作者 `970196899`、仓库与商店源 `registry.json`、内部 `freetier` 凭证标识与 `state_dir`/前端存储键兼容，以及 WorkBuddy 全部既有定制；不改 CPA 主程序、不改 `192.168.1.200` 线上配置或其他插件。
- 验收（行为与定制守卫）：通过行为测试或明确实证验证——① 父面板 `<html lang>` 优先、旧 `freetier-console-language` 覆盖值清理后不生效、插件内语言选择器已移除、无法读取父面板时回退浏览器/默认语言、扫描跳过本插件自有存储；② 默认与自定义 `state_dir` 均正确落盘 `models/` 快照，重启后上游拉取失败能回退已保存快照，无快照或快照损坏时不恢复编译期清单；③ 8 个重叠文件保留本地定制且 WorkBuddy 守卫与架构测试全过。
- 验收（交付与发布）：本地全量 Go 测试（含 `-race`）、PR CI 与 `main` 合入 CI 全绿，交付合并提交、PR、注解标签 `v0.1.83.1` 及三平台 Release 归档（`zhenghefreellm_0.1.83.1_<goos>_<goarch>.zip`、`checksums.txt`，Windows 归档内仍为 `zhenghefreellm.dll`）。
