# Antigravity Ecosystem Switcher (`agys`)

[![Go Version](https://img.shields.io/badge/Go-1.22+-00ADD8?style=flat&logo=go)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Platform-macOS%20%7C%20Linux-black?style=flat&logo=apple)](https://github.com/quaywin/agys)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Herdr](https://img.shields.io/badge/Herdr-Native%20Integration-8b5cf6?style=flat)](https://herdr.dev)

> **Zero-Collision Multi-Account Orchestration for Antigravity & Herdr — Powered by Dynamic `$HOME` Sandboxing.**

`agys` (Antigravity Switcher) is a pure Go CLI utility that isolates and orchestrates multi-account profiles across the entire Google Antigravity ecosystem — supporting **Herdr Multi-Agent Workspaces**, **Antigravity CLI (`agy`)**, **Antigravity IDE**, **ACP Editors (Zed, JetBrains, Neovim)**, **Antigravity 2.0 Desktop App (GUI)**, and **Antigravity Remote Control**.

> [!NOTE]
> Each profile is strictly sandboxed under `~/.agys/profiles/<profile_name>/`. Dynamic `$HOME` routing guarantees zero auth token bleed, separate configs, isolated quota tracking, and conflict-free multi-pane agent swarms.

---

## ⚡ Herdr Multi-Agent Workspace Spotlight

`agys` provides first-class, zero-dependency integration and an official [Herdr Plugin](https://herdr.dev/docs/plugins/) designed for power developers running parallel agent swarms.

<p align="center">
  <img src="assets/herdr_sidebar.png" alt="Herdr Multi-Agent Sidebar with agys 3-Row Telemetry" width="360" />
</p>

```text
┌─────────────────────────────────────────────────────────────┐
│ ● agys · davidnguyen                                        │ ◄── Workspace & Active Profile
│   5% ctx · gemini-3.8-flash                                 │ ◄── Context Window % & Active Model
│   95% 1h26m · 79% 6h35m                                     │ ◄── High-Contrast 5H & Weekly Quotas
└─────────────────────────────────────────────────────────────┘
```

### 🎯 Why Herdr Users Love `agys`
- 🛡️ **Per-Pane Sandboxing**: Run 10+ Herdr panes with different Google accounts simultaneously without session collision or auth token bleed.
- 🎨 **3-Row High-Contrast Sidebar**: Real-time project name, active profile (cyan bold), live context window % + full model ID (light blue), and dual 5H & Weekly quotas (green/purple).
- ⚡ **Hybrid Telemetry (0ms + 60s Watcher)**:
  - **Turn-by-Turn Push (0ms)**: Captures context window usage and model switches instantly via Antigravity `statusLine` hook streaming.
  - **Passive Polling Watcher (60s)**: Background single-leader file-locked goroutine auto-updates reset countdowns and auto-recovers quotas upon 5h reset.
- 🏷️ **Rich Window & Tab Titles**: Shows live model abbreviation, context %, and dual reset countdown timers:
  `agys: <profile> [<model_abbr>] Ctx: <pct>% • 5H: <pct>% (<eta>) • Wk: <pct>% (<eta>)`
- 🚀 **100% Pure Go**: Native binary execution — zero Python, pip, shims, or wrapper overhead.

### 🔌 Quick Herdr Setup

Install the Herdr Plugin (the 3-row sidebar layout and telemetry are configured **100% automatically**):

```bash
# Install Herdr Plugin from Marketplace (or link locally)
herdr plugin install quaywin/agys
# or: herdr plugin link /path/to/agys
```

> [!TIP]
> **Zero Manual Configuration**: Even without installing the plugin, simply launching `agys run <profile>` in any Herdr pane will automatically detect the environment and configure the 3-row sidebar layout on the fly!

---

## 🌐 Supported Antigravity Surfaces

| Surface | Command | Mechanism | Highlights |
| :--- | :--- | :--- | :--- |
| **Herdr Multi-Agent** | `agys run <profile>` | Socket RPC & Lifecycle Hooks | 3-row sidebar telemetry, rich title countdowns, 0ms context tracking, per-pane isolation |
| **Antigravity CLI (`agy`)** | `agys run <profile>` | `$HOME` Override | Isolated terminal sessions, real-time 5h/weekly quota tracking, auto-failover, session resume |
| **Antigravity IDE** | `agys ide <profile>` | `--user-data-dir` | Parallel multi-window IDE sessions, independent logged-in accounts, smart auto-selection |
| **ACP Editors (Zed / JetBrains / Neovim)** | `agys acp [auto\|profile]` | Locked Proxy (`<profile>`) / Multiplexing Proxy (`auto`) | Locked `<profile>` prevents IDE override & hibernates idle backends (30m); `auto` adds Profile/Quota dropdown & Quota Fallback |
| **Antigravity 2.0 GUI** | `agys gui <profile>` | macOS Keychain Sync | macOS Keychain OAuth sync, process cleanup, confirmation prompts, auto-seeding |
| **Antigravity Remote** | `agys remote <profile>` | Detached Daemon / Cloud Relay | Headless daemon, auto-port collision resolution, web UI & Cloud portal (`antigravity.google`) |
| **Remote Server (SSH)** | `agys ssh <host>` | SSH API Reverse Tunnel | 0.1s token sync, remote agent auto-bootstrap, datacenter IP geo-block bypass |

---

## ✨ Features

- **Dynamic `$HOME` Sandboxing**: Complete environment isolation per profile (`~/.agys/profiles/<profile>/`) with automatic Keychain token protection.
- **Real-Time 5H & Weekly Quota HUD**: Parallel model quota & plan tier (`Free`, `Pro`, `Pro Trial`, `Ultra`) tracking across all configured accounts powered by the `daily-cloudcode-pa` endpoint.
- **Profile Enable / Disable (`agys disable` / `agys enable`)**: Temporarily pause accounts from `auto` selection, `agys run -a`, `agys quota`, background keepalive, and direct launches without deleting credentials.
- **Smart Auto Profile Selection**: Automatically routes commands to the profile with the best 5-hour Gemini quota, respecting custom priority weights (`agys priority set`).
- **System Health Doctor (`agys doctor`)**: Diagnostic audit of `agy` binaries, OAuth tokens, expiry, Keychain isolation, model discovery, and Herdr socket RPC.
- **Multi-Profile MCP Management (`agys mcp`)**: Inspect and synchronize Model Context Protocol servers across profiles (`agys mcp sync`).
- **Session History & Resume (`agys resume`)**: Search, inspect, and resume past conversation sessions with real-time prompt search (`/`), workspace grouping (`Ctrl+F`), and workspace-aware fallback.
- **Cross-Platform Native (macOS & Linux)**: 100% pure Go static binary with zero CGO dependencies; safe token file sandboxing on Linux and seamless Keychain synchronization on macOS.
- **Robust Path & Environment Preservation**: Bulletproof `$HOME` and `$PATH` routing (`~/.local/bin`, `~/go/bin`, Homebrew) guaranteeing child hooks and tools run without `command not found` or config shadowing.
- **Herdr Multi-Agent Integration**: Native 3-row sidebar telemetry, rich terminal tab titles, and live reset countdowns.
- **Fast Plugin Management (`agys plugin`)**: Install, list, and uninstall plugins across single or all profiles (`--all`) without session overhead.
- **Parallel Antigravity IDE (`agys ide`)**: Launch multiple independent IDE windows simultaneously logged into different Google accounts.
- **Multiplexing ACP Proxy (`agys acp`)**: Native JSON-RPC 2.0 proxy for Zed, JetBrains, and Neovim with an inline Profile + Quota/Reset dropdown, thread-level Auto-Approve & Quota Fallback, cross-profile `session/list`/`session/load`/`session/fork`, lazy async switching, crash recovery, and instant cached `initialize` startup.
- **Desktop App GUI Switcher (`agys gui`)**: Seamless macOS Keychain OAuth synchronization and profile switching for the Antigravity 2.0 GUI.
- **Remote SSH Execution (`agys ssh`)**: Run `agy` on any remote Linux server with instant 0.1s credential sync and reverse-tunneled API calls to bypass datacenter geo-blocking.
- **Headless Remote Control Daemon (`agys remote`)**: Background daemon management with dynamic port allocation and Google Cloud Relay access.
- **AI-Powered Staged Commit (`agys commit`)**: Reviews staged git changes using the best-quota profile and generates conventional commit messages.
- **Backup & Migration**: Instant profile cloning (`agys clone`), bulk export/import (`agys export` / `agys import`) with path-traversal safety checks.
- **Shell Completions & Aliases**: Built-in tab-completion for `zsh`, `bash`, `fish`, `powershell` and alias generation (`agys alias`).
- **In-Place Atomic Upgrades**: Safe self-upgrades with ad-hoc code signing (`agys upgrade`).

---

## Installation

### One-Liner Shell Installer

Install the latest release automatically:

```bash
curl -fsSL https://raw.githubusercontent.com/quaywin/agys/main/install.sh | bash
```

The script detects your OS and CPU architecture, fetches the latest GitHub release, and installs `agys` to `$HOME/.local/bin` or `/usr/local/bin`.

### From Source

If you have Go 1.22+ installed:

```bash
git clone https://github.com/quaywin/agys.git
cd agys
go build -o agys main.go
mv agys ~/.local/bin/
```

---

## 🚀 Quick Start & Core Workflows

### 1. Add & Authenticate a Profile
Create a new isolated sandbox and authenticate via `agy`:

```bash
agys add work
agys add personal
```

### 2. List Profiles, Status & Plan Tiers (`agys list`)
Display all configured profiles in a compact table showing their active/disabled status, subscription tier (`Free`, `Pro`, `Pro Trial`, `Ultra`), priority weights, Google Account email, and CLI/IDE config state:

```bash
agys list
# Profiles:
# PROFILE   STATUS            TIER       PRIO  EMAIL                 CONFIG
# personal  active            Free       5     user.personal@gmail   CLI
# work      active (default)  Pro Trial  10    user.work@company     CLI, IDE
# backup    disabled          Pro        0     user.backup@gmail     CLI

# Or show a compact quota summary directly in list view (skips API calls for disabled profiles):
agys list -q
# or: agys ls --quota
```

### 2b. Enable / Disable Profiles (`agys disable` / `agys enable`)
Temporarily exclude one or more profiles from `auto` selection, `agys run -a`, `agys quota`, token keepalive, and direct execution (`run`, `ide`, `gui`, `acp`, `remote`, `ssh`, `commit`) without deleting credentials or history:

```bash
# Disable one or more profiles (also clears default if disabling the current default)
agys disable backup legacy

# Re-enable profile(s)
agys enable backup
```

### 3. Check Quota HUD (`agys quota`)
Display remaining 5-hour and weekly model quotas with reset countdown timers across all accounts in parallel:

```bash
# Check detailed quota for all profiles in parallel
agys quota
# or shorthand:
agys q

# Check quota for a specific profile
agys quota work

# Output structured JSON for scripts or automation
agys quota --json
```

### 4. Set Default Profile & Auto Selection
Set a default active profile or enable intelligent quota-based auto selection:

```bash
# Set a fixed default profile
agys use work

# Enable auto mode (dynamically picks profile with best 5h Gemini quota)
agys use auto

# View current default setting
agys use

# Clear default profile
agys use --unset

# Configure custom profile priorities (higher number = higher priority)
agys priority set work 10
agys priority set personal 5
agys priority list
```

> **How Auto Selection Works**: `agys` evaluates profiles starting from the highest priority. If a high-priority profile has **>= 50% 5h quota**, it is selected. If its quota drops below 50%, `agys` falls back to a lower-priority profile that has >= 50% quota. If all profiles are below 50%, `agys` selects the profile with the highest remaining 5h quota overall.

### 5. Run Commands Under a Profile
Execute any `agy` command isolated to a specific profile, your default profile, or sequentially across all profiles:

```bash
# Run command with an explicit profile
agys run work -- status

# Run command using default profile (or auto mode if set via `agys use auto`)
agys run -- status

# Execute using auto profile directly
agys auto -- status

# Execute sequentially across ALL active profiles
agys run --all -- status
# or using shorthand (-a):
agys run -a -- status
```

> **Smart Model & Effort Defaults**: `agys run` automatically defaults to `--model gemini-3.8-flash --effort high` when no model or reasoning effort is set, while preserving explicit or saved selections such as **Gemini 4 Hydrogen (`gemini-4-hydrogen`)** and **`--effort xhigh`**. You can override at any time with `-m / --model` or `--effort` (`low|medium|high|xhigh|max`), or use aliases (`latest`, `auto`, `flash`, `hydrogen`, `pro`).

### 6. Search & Resume Conversation Sessions (`agys resume`)
List and resume previous conversation sessions by project and profile with interactive prompt search (`/`), workspace grouping (`Ctrl+F`), preserved CLI flags, and workspace-aware fallback:

```bash
# List recent sessions for current project and prompt to choose interactively
# (Press '/' in the menu to filter by keyword, or 'Ctrl+F' to toggle grouped workspace view)
agys resume

# Resume a specific session directly by index number
agys resume 1

# List sessions across ALL projects and profiles
agys resume --all
# or shorthand:
agys resume -a

# Filter sessions by project name or profile
agys resume --project my-project
agys resume --profile work

# Output sessions as JSON
agys resume --json
```

> [!TIP]
> **Workspace-Aware Continue**: When executing `agys run -c`, `agys` automatically prioritizes the latest conversation belonging to the **current directory / workspace** before falling back to globally active sessions, matching Antigravity CLI 1.2.1 parity.

---

## 🖥️ Ecosystem Surfaces & Integrations

### 7. Standalone Antigravity IDE (`agys ide`)
Launch the standalone Antigravity IDE isolated to any profile with dedicated `--user-data-dir` storage. Run **multiple IDE windows in parallel** logged into different Google accounts simultaneously:

```bash
# Launch Antigravity IDE using default or auto profile
agys ide

# Launch Antigravity IDE for a specific profile
agys ide work

# Open a specific project directory in Antigravity IDE
agys ide work /path/to/my-project

# Auto-select profile with best quota and launch IDE
agys ide auto /path/to/my-project
```

> **Cross-Platform Support**: On macOS, `agys ide` launches `/Applications/Antigravity IDE.app`. On Linux, it automatically detects `antigravity`, `antigravity-ide`, or `code` binaries from `$PATH` and launches with profile `--user-data-dir`.

> **First-Time Setup**: When launching `agys ide <profile>` for the first time, log in once via the IDE prompt. The IDE permanently saves that profile's session in `~/.agys/profiles/<profile>/ide-data/`, enabling instant multi-window launches.

### 8. Agent Client Protocol Server (`agys acp`)
Start the **Agent Client Protocol (ACP)** stdio JSON-RPC multiplexing proxy to integrate Antigravity directly into modern code editors and IDEs (such as **Zed**, **JetBrains AI Assistant**, **Neovim** via `avante.nvim` / `CodeCompanion.nvim`, etc.).

#### Key ACP Proxy Capabilities
* **Inline Profile & Live Quota Selector (`agys_profile`)**: Promotes the active profile selector directly to an inline composer slot (demoting backend `thought_level` to `_thought_level` in Agent Options) with live **5H & Weekly quota percentages and compact reset countdowns** (including `agy usage` fallback for Pro accounts).
* **Dynamic Auto Selection & Fast Startup**: `agys acp auto` resolves the best-quota profile via fresh local cache (`SelectBestProfileFast`) with a 30s auto-resolve cache and persists static `initialize` responses in `~/.agys/acp_init_cache.json` for instant editor startup.
* **Thread-Level Agent Options**:
  * **Auto-Approve (`agys_auto_approve`)**: Toggle automatic approval of `session/request_permission` tool prompts per thread (`on`/`off`).
  * **Quota Fallback (`agys_quota_fallback`)**: Automatically migrate the conversation to the highest-quota profile and retry once when a turn hits a quota or rate-limit error.
* **Lazy Async Switching & Crash Recovery**: Profile switches return immediately (`⏳` / `⚠️` indicators) while the target backend initializes and migrates history in the background; crashed backend processes auto-recover and resume the active session.
* **Cross-Profile Thread History & Cleanup**: Aggregates `session/list` across all enabled profiles, supports `session/load`, `session/resume`, and `session/fork` (automatically migrating conversations on mid-thread profile switches), and prunes empty draft threads.
* **Locked Explicit Profile & Idle Hibernation**: Running `agys acp <profile>` (or bare `agys acp` when `agys use <profile>` is set) locks the proxy to that single profile—omitting `agys_profile`/`agys_quota_fallback` so editors cannot override it—while keeping cached `initialize`, disk `session/list`, and **automatic idle backend hibernation** after 30 minutes of inactivity (configurable via `AGYS_ACP_IDLE_TIMEOUT`, or `0` to disable), transparently resuming via `session/resume` on the next prompt.
* **Direct Bypass**: Pass `--direct` or `--no-proxy` to bypass the proxy completely and talk directly to `agy acp`.

```bash
# Start ACP stdio server with auto quota profile selection + Profile/Quota dropdown (recommended for IDEs)
agys acp auto

# Start ACP server locked to a specific profile (cached startup + 30m idle hibernation, no profile switching)
agys acp work

# Pass ACP flags directly (e.g. auto-approve tool execution permissions)
agys acp auto --dangerously-skip-permissions

# Bypass the ACP proxy completely and connect directly to agy acp
agys acp work --direct
```

#### Editor Configuration Examples

##### Zed (`~/.config/zed/settings.json`)
```json
{
  "agent_servers": {
    "antigravity": {
      "type": "custom",
      "command": "agys",
      "args": ["acp", "auto"]
    }
  }
}
```

##### JetBrains IDEs (IntelliJ, WebStorm, PyCharm, GoLand)
Go to `Settings | Tools | AI Assistant | Agents` -> Add External ACP Agent:
* **Command**: `agys`
* **Arguments**: `acp auto`

---

### 9. Antigravity Desktop App GUI (`agys gui`)
Launch the Antigravity 2.0 Desktop App GUI with isolated profile settings and automatic macOS Keychain OAuth token synchronization:

```bash
# Launch GUI for default or auto profile
agys gui

# Launch GUI for a specific profile
agys gui work

# Force restart GUI without interactive confirmation prompt
agys gui work --force
```

### 10. Headless Remote Control Daemon (`agys remote`)
Launch and manage background Antigravity Remote Control daemons across profiles without occupying your terminal. Supports auto-port collision resolution, credential sync, and web/cloud portal access (`antigravity.google`):

```bash
# Start background Remote Control daemon for default or auto profile
agys remote

# Start daemon for a specific profile on custom port
agys remote start work --port 4400 --name "my-macbook"

# View all active daemons, ports, URLs, and uptime
agys remote status
# or: agys remote ls

# Follow daemon output logs
agys remote logs work -f

# Restart or stop daemons
agys remote restart work
agys remote stop work
agys remote stop --all
```

### 11. Remote SSH Execution & Geo-Bypass (`agys ssh`)
Run `agy` natively on any remote Linux server over SSH using local profile credentials:

```bash
# Connect to remote server using default or auto profile
agys ssh user@remote-server

# Connect to a remote project folder using a specific profile
agys ssh user@remote-server /var/www/myproject work

# Pass extra agy flags directly
agys ssh user@remote-server /var/www/myproject work -- --dangerously-skip-permissions
```

* **Instant Credential Sync**: Syncs local OAuth tokens in 0.1s without remote login.
* **Geo-Block Bypass**: Tunnels Gemini API calls through an SSH reverse tunnel (`-R <port>`) back to your local machine, allowing full access from datacenter IPs.
* **Zero Orphan Processes**: Direct process replacement (`exec`) cleanly terminates remote processes upon SSH disconnect.

### 12. AI-Powered Staged Git Commit (`agys commit`)
Inspect staged git changes with AI (auto-selecting the best-quota profile), perform code review checks, and commit with an AI-generated conventional commit message:

```bash
# Auto-select best profile, review staged code, generate commit message, and prompt for confirmation
agys commit

# Use a specific profile to check staged code and commit
agys commit work

# Automatically stage all modified tracked files (-a) and commit with auto-confirmation (-y)
agys commit -a -y

# Provide custom message while running AI code review check
agys commit -m "feat(auth): support multi-account token refresh"

# Dry run mode (generates commit message without executing git commit)
agys commit --dry-run
```

> **Automatic Capacity & Effort Fallback**: When `--effort` is not pinned, `agys commit` defaults to `low` for speed and automatically falls back across supported effort levels (`medium` -> `high`) or to the latest discovered Gemini model if a model pool hits `503 No capacity available` or times out.

---

## ⚙️ Profile & Ecosystem Management

### 13. Fast Plugin Management (`agys plugin`)
Install, list, or uninstall `agy` plugins directly with optional `--all` (`-a`) support across all profiles without session overhead:

```bash
# Install plugin for a specific profile (or current default profile)
agys plugin install https://github.com/obra/superpowers work

# Install plugin for ALL active profiles simultaneously
agys plugin install https://github.com/obra/superpowers --all
# or shorthand (-a):
agys plugin install https://github.com/obra/superpowers -a

# List installed plugins across ALL active profiles
agys plugin list --all

# Uninstall plugin from ALL active profiles
agys plugin uninstall superpowers --all
```

### 14. Multi-Profile MCP Management (`agys mcp`)
Inspect configured Model Context Protocol servers and synchronize `mcp_config.json` definitions across profiles or swarms:

```bash
# List MCP servers configured for default or auto profile
agys mcp list

# List MCP servers across ALL profiles
agys mcp list --all

# Synchronize MCP configuration from one profile to another
agys mcp sync work personal

# Synchronize MCP configuration from a master profile to ALL profiles
agys mcp sync work --all
```

### 15. System Environment Health Check (`agys doctor`)
Perform a comprehensive diagnostic audit of the entire Antigravity & Herdr environment:

```bash
# Run full environment health check
agys doctor
# or alias:
agys health
```

* 🩺 **Binary Audit**: Detects `agy` installation path, reports installed version, and compares against the latest GitHub release.
* 🔑 **Credential & Token Health**: Checks OAuth token validity, remaining lifetime, and auto-refresh readiness for all profiles.
* 🛡️ **macOS Keychain & Sandboxing**: Verifies that profile Keychain symlinks and token isolation are intact.
* ⚡ **Model Discovery**: Validates cached Flash, Gemini 4 Flagship (`gemini-4-hydrogen`), Pro models, and supported effort levels.
* 📡 **Herdr Connectivity**: Verifies active pane context and test-pings UNIX domain socket RPC when running inside Herdr.

### 16. Profile Utilities: Clone, Export, Import, Rename, Delete

```bash
# Duplicate an existing profile (credentials and config)
agys clone work work-copy
# or alias: agys cp work work-copy

# Export profile(s) to a compressed archive
agys export work -o work_profile.tar.gz
agys export --all -o all_profiles.tar.gz

# Import profile(s) from an archive
agys import work_profile.tar.gz
agys import all_profiles.tar.gz --all --force

# Rename a profile directory
agys rename work company
# or alias: agys mv work company

# Delete a profile directory
agys delete work --force
# or alias: agys rm work --force
```

### 17. Shell Aliases & Auto-Completions

```bash
# Generate shell aliases for configured profiles (e.g. alias agy-work="agys run work --")
eval "$(agys alias)"

# Enable tab-completions in Zsh / Bash / Fish
source <(agys completion zsh)
source <(agys completion bash)
```

### 18. Self-Upgrade & Background Auto-Updater (`agys upgrade`)

`agys` includes an **automatic silent background updater** modeled directly after `agy`'s internal architecture:
- **Fast-Path Throttling**: Checks `last_check.timestamp` (<0.1ms overhead) on everyday commands with a 6-hour interval.
- **Detached Worker**: Runs asynchronously in the background (`Setsid`) with zero blocking or delay to user commands.
- **Atomic POSIX Swap & Code Signing**: Safely installs new releases on macOS/Linux using atomic rename and pre-swap `codesign`, preventing kernel SIGKILL on active sessions.
- **Notification**: When an update completes in the background, a subtle message is displayed once on the next terminal command.
- **Safety Guards**: Automatically disabled in CI environments (`CI=true`), when local dev builds (`-dev`) are detected, and during sensitive loops like `agys herdr-hook` or tab completion.

```bash
# Upgrade agys CLI to latest release manually
agys upgrade
# or alias: agys update

# Check if an update is available without installing
agys upgrade --check

# Reinstall or force upgrade to latest release
agys upgrade --force
```

#### Environment Variables for Auto-Updater:
- `AGYS_NO_AUTO_UPDATE=1` or `AGYS_AUTO_UPDATE=off`: Disable background auto-updates completely.
- `AGYS_UPDATE_INTERVAL=12h`: Override default check interval (default: `6h`).
- `AGYS_DEBUG=1`: Log background updater activity to `~/.agys/updater/updater.log`.

### 19. AI Model Discovery & Auto-Detection (`agys models`)

`agys` automatically discovers available models and supported reasoning effort levels (`low`, `medium`, `high`, `xhigh`, `max`) directly from `agy` — including **Gemini 4 Hydrogen (`gemini-4-hydrogen`)** and the Gemini Flash series — without requiring code updates when Google releases new versions:

```bash
# Display detected highest Flash & Flagship/Hydrogen models, supported efforts, and cached models
agys models

# Force an immediate refresh from agy CLI
agys models --refresh # or -r
```

---

## 📁 Directory & Configuration Layout

`agys` stores all data under `~/.agys/` by default (configurable via the `AGYS_DIR` environment variable):

```text
~/.agys/
├── acp_init_cache.json      # Cached static ACP initialize responses across proxy startups
├── current                  # Active default profile setting (created by `agys use`)
├── disabled.json            # Disabled profile states (managed by `agys disable` / `agys enable`)
├── mcp_shared.json          # Shared MCP server registry synced across profiles
├── models_cache.json        # Cached discovered AI models and supported efforts
├── priorities.json          # Configured profile priorities (created by `agys priority set`)
└── profiles/                # Base directory storing isolated sandboxes
    ├── work/                # Isolated HOME directory for profile "work"
    │   ├── .gemini/         # Antigravity CLI credentials, config, transcript
    │   ├── tier_cache.json  # Cached subscription tier metadata (6h TTL)
    │   └── ide-data/        # Antigravity IDE isolated user-data-dir
    └── personal/            # Isolated HOME directory for profile "personal"
```

---

## 📖 Complete CLI Reference

```text
agys isolates multi-account profiles across the Google Antigravity ecosystem (CLI, IDE, GUI, Remote)
and provides native, real-time profile quota tracking (5H & Weekly) and lifecycle hooks for Herdr multi-agent workspaces.

Usage:
  agys [command]

Available Commands:
  acp              Start the Agent Client Protocol (ACP) server with profile isolation
  add              Create a new profile and authenticate via agy
  alias            Generate shell aliases for configured profiles
  auto             Execute agy command automatically using profile with the best 5h Gemini quota
  clone            Clone an existing profile to a new profile (alias: cp)
  commit           Check staged git files with AI and commit using auto-selected or specified profile
  completion       Generate shell completion scripts (bash, zsh, fish, powershell)
  delete           Delete a profile directory (alias: rm)
  disable          Disable one or more profiles from selection and execution
  doctor           Perform diagnostic health checks on agys, agy CLI, profiles, and Herdr integration (alias: health)
  enable           Re-enable one or more disabled profiles
  export           Export a profile to a gzipped tar archive
  gui              Launch Antigravity 2.0 Desktop App GUI with isolated profile settings
  herdr            Manage Herdr multi-agent workspace integration (configure, status, uninstall)
  herdr-hook       Handle Herdr multi-agent lifecycle integration hooks (Internal / Automatic)
  ide              Launch standalone Antigravity IDE isolated to a profile
  import           Import a profile from a gzipped tar archive
  list             List all configured profiles and their status (alias: ls)
  mcp              Manage and synchronize MCP (Model Context Protocol) servers across profiles
  models           List and auto-detect available AI models from agy
  plugin           Manage plugins across isolated profiles (install, list, uninstall)
  priority         Manage profile priorities for auto profile selection (alias: prio, p)
  quota            Check model quota and usage for profile(s) (alias: q)
  remote           Manage background Antigravity Remote Control daemons (start, stop, logs, status)
  rename           Rename an existing profile directory (alias: mv)
  resume           List and resume previous conversation sessions by project and profile (alias: r)
  run              Execute agy command with specified profile, auto quota selection, or default profile
  ssh              Execute agys/agy natively on a remote server over SSH
  statusline-hook  Handle Antigravity statusLine context window hook (Internal / Automatic)
  upgrade          Upgrade agys CLI to the latest version (alias: update)
  use              Set or display the default active profile
  version          Display version information for agys CLI

Flags:
  -h, --help      help for agys
  -v, --version   version for agys
```

---

## 🏗️ Architecture

```mermaid
graph TD
    UserShell["User Shell / Herdr Pane"] -->|agys run work| AGYS["agys CLI Engine"]

    subgraph Sandboxing ["Dynamic $HOME Sandboxing"]
        AGYS -->|Route $HOME| ProfWork["~/.agys/profiles/work/"]
        AGYS -->|Route $HOME| ProfPersonal["~/.agys/profiles/personal/"]
    end

    subgraph Ecosystem ["Antigravity Ecosystem Surfaces"]
        AGYS -->|Launch CLI| AGYCLI["agy CLI Process"]
        AGYS -->|JSON-RPC Proxy| AGYACP["ACP Editors (Zed / JetBrains / Neovim)"]
        AGYS -->|--user-data-dir| AGYIDE["Antigravity IDE"]
        AGYS -->|Keychain Sync| AGYGUI["Antigravity 2.0 GUI"]
        AGYS -->|Daemon Manager| AGYRemote["Remote Control Daemon"]
        AGYS -->|SSH Reverse Tunnel| RemoteHost["Remote Linux Server"]
    end

    subgraph HerdrIntegration ["Herdr Multi-Agent Integration"]
        AGYCLI -->|statusLine Hook 0ms| HerdrSocket["Herdr UNIX Socket"]
        AGYS -->|Quota Watcher 60s| HerdrSocket
        HerdrSocket -->|3-Row Telemetry & Titles| HerdrSidebar["Herdr UI & Terminal Panes"]
    end
```

---

## 📄 License

This project is licensed under the MIT License — see the [LICENSE](LICENSE) file for details.
