# Zhenghe FreeLLM 2API Plugin

[![Go Version](https://img.shields.io/badge/Go-1.26.10-00ADD8?style=flat&logo=go)](https://go.dev/)
[![CLIProxyAPI](https://img.shields.io/badge/CLIProxyAPI-Plugin-2496ED?style=flat)](https://github.com/router-for-me/CLIProxyAPI)
[![License](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

A native dynamic library plugin that connects multiple free-tier AI providers to [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI), reusing the host's OpenAI / Anthropic / Responses compatible routing, authentication, proxy, and load balancing.

[中文](README.md) | English

If this project helps you, a Star would mean a lot.

> **About this repository**: the original repository `jiandanc/CLIProxyAPI-freetier2api-plugin` disappeared from GitHub together with its owner's account (both the account and the repository return 404). It was maintained by `cxy2730` through `v0.1.62`, during which the plugin ID was `freetier`. **From `v0.1.63` this repository is independently maintained by `970196899`; the plugin ID is now `zhenghefreellm` and the display name is `Zhenghe FreeLLM 2API`, with the build output and store archive renamed accordingly.** The ID change makes this a **replacement install**: swap the old `freetier` shared library for the new `zhenghefreellm` one, and rename the config section from `plugins.configs.freetier` to `plugins.configs.zhenghefreellm`. **Credentials and state need no migration** — the internal `ProviderKey` is still `freetier` and the state directory is still `~/.freetier-plugin`, so existing accounts carry over. History and all tags up to `v0.1.44` are preserved in the archive repository `cxy2730/CLIProxyAPI-freetier2api-plugin-legacy`.

## Compatibility (x86-64)

Root-cause analysis (see upstream PR #2): linux/amd64 builds from **v0.1.60–v0.1.65** crash with `SIGILL` upon `dlopen` on older x86-64 CPUs without AVX (such as Intel J4125, Goldmont Plus) — `gdb` pinpoints `x_cgo_sigaction` in `runtime/cgo`, where `gcc` vectorized a 152-byte `struct sigaction` zeroing into `vmovdqu %ymm0` (an AVX instruction). Cause: GitHub Actions migrated `ubuntu-latest` to Ubuntu 26.04 starting 2026-10-19, whose `gcc` enables AVX by default when compiling `runtime/cgo` C code; neither `CC` nor `CGO_CFLAGS` can override Go's internal `runtime/cgo` flags, so the build must pin the Linux runner to `ubuntu-24.04` (applied in this release) or build inside a container (such as `golang:bookworm`).

## Features

- Native integration with CLIProxyAPI's Anthropic `/v1/messages`, OpenAI `/v1/chat/completions`, and OpenAI `/v1/responses` endpoints without running a separate gateway service
- CPA plugin ABI/API contract synced to v8.1.27 (Schema 13), with registration negotiation for older host schemas
- Supports 15 free-tier provider instances across 9 vendor families (AutoClaw CN/Global and Raccoon included) with strict per-vendor credential isolation and no account cap
- Providers discover models upstream. On a temporary failure, normal reads can use the last successful snapshot where supported. Manual refresh never presents a previous snapshot as a new result. The console shows how many providers are still loading and updates the list when they finish. Custom aliases and cross-provider load balancing / failover are supported.
- The console shows only billing rates/tiers reported by each provider's model catalog; a zero rate is Free and missing data is Unknown. Catalogs are reused for three minutes, while manual refresh fetches upstream directly. Quota endpoints are never used to infer prices.
- Built-in single-page Web console for OAuth device login, localhost callback paste, API Key import, account aliases, batch enable/disable/delete, quota tracking, check-in, model toggling, and settings (the task center and log page were removed; logs live in the host UI)
- Console account view is paged by provider (All / each vendor, with counts); rows are compact (~34px) so 11 accounts fit on one screen without scrolling. Actions are grouped by purpose, and buttons never shrink below their label on narrow screens
- Request bodies pass through untouched: no prompt injection, replacement, or appending, and no rewriting of `system` / `tools` / sampling parameters
- Automated daily check-in, automated daily tasks, and token keepalive refresh (check-in history keeps today only and is cleared on day change)
- Batch tasks stop at the first upstream 429: remaining tasks are marked skipped instead of failing one by one, and the account gets a 10-minute cooldown honored by later runs
- No OAuth login entry in the host panel: the plugin is intentionally absent from CLIProxyAPI’s "OAuth login" list, so accounts are added from the plugin console only
- Pure Go standard library implementation with zero third-party runtime dependencies

## Supported Providers

| Vendor ID | Display Name | Realm | Auth Mode | Credential File Prefix |
| --- | --- | --- | --- | --- |
| `workbuddycn` | WorkBuddy CN | `cn` | OAuth Device Flow | `workbuddycn-*.json` |
| `workbuddyglobal` | WorkBuddy Global | `global` | OAuth Device Flow | `workbuddyglobal-*.json` |
| `autoclawcn` | AutoClaw CN | `cn` | API Key | `autoclawcn-*.json` |
| `autoclawglobal` | AutoClaw Global | `global` | API Key | `autoclawglobal-*.json` |
| `qodercn` | Qoder CN | `cn` | OAuth Device Flow | `qodercn-*.json` |
| `qoderglobal` | Qoder Global | `global` | OAuth Device Flow | `qoderglobal-*.json` |
| `raccoon` | Raccoon (XiaoHuanXiong) | — | API Key | `raccoon-*.json` |
| `cline` | Cline | `global` | WorkOS Device Flow | `cline-*.json` |
| `zcodecn` | ZCode CN | `cn` | OAuth CLI Flow (BigModel) | `zcodecn-*.json` |
| `zcodeglobal` | ZCode Global | `global` | OAuth CLI Flow (z.ai) | `zcodeglobal-*.json` |
| `traecn` | Trae CN | `cn` | OAuth Flow | `traecn-*.json` |
| `traeglobal` | Trae Global | `global` | OAuth Flow | `traeglobal-*.json` |
| `codearts` | CodeArts | `cn` | OAuth Flow | `codearts-*.json` |
| `minimaxcodecn` | MiniMax Code CN | `cn` | OAuth Device Flow | `minimaxcodecn-*.json` |
| `minimaxcodeglobal` | MiniMax Code Global | `global` | OAuth Device Flow | `minimaxcodeglobal-*.json` |

## Quick Start

> **Upgrading from `freetier`**: **delete the old `freetier.so` / `freetier.dll` from `plugins/` first, then install the new build, then rename the config section to `plugins.configs.zhenghefreellm`.**
>
> Why: the old and new plugins **can run side by side in the same process** (observed logs show both loaded concurrently), and `plugins.configs.<id>.enabled` is what controls loading and unloading — as long as both sections are enabled, both instances stay live. They also share the same credential provider and state directory (`state_dir` defaults to a fixed `~/.cli-proxy-api/freetier` and does not vary by plugin ID, which is exactly why your accounts need no migration), so running both makes two instances write the same `state.json` and run the check-in tasks twice.

### Option 1: Install via CPA Plugin Store

This repository ships its own `registry.json`, usable as a third-party plugin source. Add it in the CPA plugin-source settings:

```text
https://raw.githubusercontent.com/970196899/CLIProxyAPI-zhenghefreellm2api-plugin/main/registry.json
```

1. Open the CLIProxyAPI Admin Panel → **Plugin Store**.
2. Search for **Zhenghe FreeLLM 2API** and click Install.

After installing, rename the config section in `config.yaml` from `plugins.configs.freetier` to `plugins.configs.zhenghefreellm` (see the upgrade note below).

### Option 2: Manual Installation from Releases

Download the archive for your platform from [Releases](https://github.com/970196899/CLIProxyAPI-zhenghefreellm2api-plugin/releases), extract the shared library (`zhenghefreellm.so` / `zhenghefreellm.dylib` / `zhenghefreellm.dll`) into your CPA plugins directory, and enable it in `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "/path/to/cpa/plugins"
  configs:
    zhenghefreellm:
      enabled: true
      enabled_realms: "cn,global"
```

> Upgrading from the `freetier` version: rename the whole `plugins.configs.freetier` section to `plugins.configs.zhenghefreellm` and remove the old `freetier` shared library. Accounts and the state directory need no migration.
>
> **If you had customized `state_dir`** in that section, carry it over too. Omitting it makes the plugin fall back to the default state directory and show zero accounts — the account files are still there, but it looks like the upgrade wiped them.

### Option 3: Build from Source

CPA v8.1.27's plugin host uses Go 1.26.10; Go dynamic plugins must be built with a matching toolchain. Use Go 1.26.10 and a C compiler (`CGO_ENABLED=1`), or the bundled Docker build script (`golang:1.26.10` Debian glibc image):

```bash
git clone https://github.com/970196899/CLIProxyAPI-zhenghefreellm2api-plugin.git
cd CLIProxyAPI-zhenghefreellm2api-plugin
./scripts/build.sh
```

The compiled shared library is written to `dist/zhenghefreellm.<so|dylib|dll>`.

## Usage

### 1. Open Console & Add Accounts

Once CLIProxyAPI is running, open the embedded console:

```text
http://<CPA-HOST>:8317/v0/resource/plugins/zhenghefreellm/console
```

- Click **"添加账号 ▾" (Add Account)**, choose a provider, and complete the browser OAuth flow or enter an API Key (no account cap).
- When running on a remote host, Docker, or WSL where `127.0.0.1` callbacks (such as Trae or CodeArts) cannot reach the container directly, expand **"回调没到插件？粘贴回调链接"** in the login box and paste the full localhost callback URL from your browser's address bar.

### 2. Call the API

Call standard CLIProxyAPI endpoints using bare model names or `<vendor>:<model>` prefixes:

```bash
# OpenAI Chat Completions
curl http://localhost:8317/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <CPA_API_KEY>" \
  -d '{"model":"qodercn-GLM-5.3","messages":[{"role":"user","content":"Hello!"}]}'

# Anthropic Messages
curl http://localhost:8317/v1/messages \
  -H "Content-Type: application/json" \
  -H "anthropic-version: 2023-06-01" \
  -H "x-api-key: <CPA_API_KEY>" \
  -d '{"model":"qodercn-GLM-5.3-Flash","max_tokens":1024,"messages":[{"role":"user","content":"Hello!"}]}'
```

### 3. Model Aliases & Cross-Provider Routing

In the Models table of the console, click any model ID or its `✎` icon to assign an external alias. Assigning the same alias to models across different providers merges them into a single logical model ID in CLIProxyAPI for automatic cross-provider load balancing and failover.

### 4. Account Aliases

The Accounts table shows whatever nickname or email the upstream returns, and some platforms only hand out a default nickname that cannot be changed — with several accounts it becomes impossible to tell them apart. Click the account name or its `✎` icon to set a custom alias; the editor is prefilled with the current name, and the display order becomes **alias → upstream nickname/email → file name → account ID**. Saving an empty value, or typing the original name back, means "no alias" — the record is cleared and the upstream name is used, so behavior is unchanged when no alias is set.

Aliases are stored in `state.json` under `account_aliases`, keyed by account identity (the credential file name, i.e. `core.Credential.FileID`) rather than by nickname or token, so they survive token refresh and re-login into the same credential file.

### 5. Batch Tasks & Rate Limits

The console's **Run all tasks** button walks through check-in, growth tasks and activity perks for the selected accounts. Behaviour worth knowing:

- **Already-claimed items are not errors**: when a vendor answers "already claimed / already checked in / no such task", the task is reported as skipped, not failed, and stays out of the summary details.
- **The first 429 ends that account's round**: after one upstream rate-limit response the remaining tasks are not attempted (limits are judged per account, so retrying harder only extends the window). They are marked "rate limited, remaining tasks skipped", leaving a single real error in the summary.
- **Per-account cooldown**: a rate-limited account is parked for 10 minutes (`rate_limited_until` in `state.json`). Re-running inside that window skips it with "cooldown until HH:MM" and resumes automatically afterwards.
- The summary lists only actionable problems; benign skips are counted but not spelled out.

## Configuration

Configure under `plugins.configs.zhenghefreellm` in `config.yaml` (runtime settings can also be toggled live in the web console):

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `enabled_realms` | string | `cn,global` | Enabled regions (`cn` / `global`) |
| `auto_checkin` | bool | `true` | Enable automated daily check-in |
| `auto_checkin_at` | string | `10:00` | Daily check-in time (`HH:MM`, local time). Scheduling is hourly, so any minute above 0 rounds up to the next hour and the run never fires before the configured time |
| `auto_tasks` | bool | `true` | Enable automated daily tasks |
| `auto_raccoon_daily_grant` | bool | `true` | Enable the raccoon daily-points task: calls the web `setting_info` endpoint once a day to have the server grant that day's points (idempotent; runs at 08:00 by default) |
| `codearts_credit_enabled` | bool | `false` | Explicitly enable credit-billed CodeArts inference; no automatic channel fallback. Refresh models after changing |
| `disabled_models` | string / list | empty | Disabled models (`vendor:model` or bare name) |
| `extra_models` | string | empty | Additional model IDs to register (comma-separated) |
| `state_dir` | string | `~/.freetier-plugin` | State and cache directory |
| `log_level` | string | `info` | Log level: `debug` / `info` / `error` |
| `log_to_file` | bool | `false` | Also write logs to `<state_dir>/logs/`, one file per day |
| `log_to_host` | bool | `true` | Mirror plugin logs into the host `main.log` so they show up in the CLIProxyAPI panel log page |
| `host_log_file` | string | auto-detect | Host log path. Empty means derive `<base>/auths/logs/main.log` or `<base>/logs/main.log` from `state_dir`; disabled when neither exists |
| `host_log_level` | string | `info` | Minimum level mirrored to the host log: `debug` / `info` / `error` |

Supported providers save successful catalog snapshots in `<state_dir>/models/<vendor>.json`. The resolved directory respects `FREETIER2API_PLUGIN_HOME` and the explicit `state_dir` setting. Missing or corrupt snapshots do not restore a hard-coded catalog.

## Project Architecture

```text
package main / cgo        C ABI entry (main.go / cgo.go)
  └─ internal/app         composition root and ABI adapter
       ├─ internal/admin    management HTTP API + config + model catalog + console
       ├─ internal/catalog  per-instance model catalog snapshots and offline recovery
       ├─ internal/tasks    vendor-neutral task catalog/scheduler/queue/engine
       ├─ internal/auth     account enumeration/batch/quota formatting + login sessions
       ├─ internal/vendors/<name>   provider protocol and adapter layer (single package, closed filename whitelist)
       │    ├─ adapter.go           [required] core.Vendor implementation + Instances/Configure/Match + ConfigFields
       │    ├─ chat.go              [required] protocol endpoints, signing/headers, payload transforms, Chat/ChatStream, SSE
       │    ├─ credential.go        [required] credential parsing/ownership/storage, device identity, helpers
       │    ├─ models.go            [required] model discovery and snapshot fallback where supported
       │    ├─ errors.go            [required] upstream error classification and retryability
       │    ├─ login.go             [required] AuthMode + login flows + refresh (exactly one)
       │    ├─ tasks.go             [optional] quota/check-in/plans/tasks/daily rewards/account profile
       │    ├─ trials.go            [optional] trial/activity model first-use timing & 11102 isolation persistence
       │    ├─ *_test.go            [as needed] beside the source; live tests use *_live_test.go
       │    └─ assets/              [as needed] go:embed resources
       └─ internal/core            vendor-neutral contracts
```

- Vendor packages may depend only on `catalog` + `core` + `hostbridge` + `logger`.
- `internal/core` depends only on the standard library; only `internal/app/vendors.go` may import concrete vendors.
- Every new internal package must declare its layer boundary (`layerRules` / `internalPackages`).
- Root-package (C ABI) tests live beside the source (`cgo_test.go`; host-buffer and read-only-page cases in `cgo_hostbuffer_test.go` on POSIX), not under `tests/`.

## Acknowledgments & Third-Party Notices

This project references or adapts protocol designs, ABI contracts, and metadata from the following open-source projects:

- **[router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)** (MIT): Host plugin ABI/API contracts (`cpasdk/`) and HTTP/SSE bridge design.
- **[Sliverkiss/workbuddy2api](https://github.com/Sliverkiss/workbuddy2api)** & **[linguo2625469/workbuddy2api-panel](https://github.com/linguo2625469/workbuddy2api-panel)** (MIT): WorkBuddy protocol adaptation, prompt sanitization, and task system reference.
- **[aimod-cc/Agent2API](https://github.com/aimod-cc/Agent2API)**: AutoClaw and Raccoon protocol adaptation (header set/signing, proxy channel, authorize login, model catalog, points & check-in semantics) reference.

## Contributing

Friendly discussion is welcome. If you run into issues, try asking Claude Code, Codex, or similar tools for help first — most problems can be solved that way. PRs are even better.

## License

[MIT](LICENSE)
