# Antigravity Ecosystem Switcher (`agys`)

[![Go Version](https://img.shields.io/badge/Go-1.25+-00ADD8?style=flat&logo=go)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Platform-macOS%20%7C%20Linux-black?style=flat&logo=apple)](https://github.com/quaywin/agys)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Herdr](https://img.shields.io/badge/Herdr-Native%20Integration-8b5cf6?style=flat)](https://herdr.dev)

> **Zero-Collision Multi-Account Orchestration for Antigravity & Herdr — Powered by Dynamic `$HOME` Sandboxing.**

`agys` is a pure Go CLI utility that isolates and orchestrates multi-account profiles across the Google Antigravity ecosystem — **Herdr**, **Antigravity CLI (`agy`)**, **Antigravity IDE**, **ACP Editors (Zed, JetBrains, Neovim)**, **Antigravity 2.0 Desktop App (GUI)**, **Remote Control**, and **SSH**.

Each profile is strictly sandboxed under `~/.agys/profiles/<profile_name>/`, guaranteeing zero auth token bleed, separate configs, isolated quota tracking, and conflict-free multi-pane agent swarms.

**Contents:** [Herdr Spotlight](#-herdr-multi-agent-workspace-spotlight) · [Surfaces](#-supported-surfaces) · [Install](#installation) · [Core CLI](#-core-cli-workflow) · [Ecosystem Surfaces](#-ecosystem-surfaces) · [Management](#-management--utilities) · [Layout](#-directory--configuration-layout) · [CLI Reference](#-complete-cli-reference) · [Architecture](#-architecture)

---

## ⚡ Herdr Multi-Agent Workspace Spotlight

`agys` ships first-class, zero-dependency integration and an official [Herdr Plugin](https://herdr.dev/docs/plugins/) for parallel agent swarms.

<p align="center">
  <img src="assets/herdr_sidebar.png" alt="Herdr Multi-Agent Sidebar with agys 3-Row Telemetry" width="360" />
</p>

```text
┌─────────────────────────────────────────────────────────────┐
│ ● agys · davidnguyen                                        │ ◄── Workspace & Active Profile
│   refactor auth token sync                                  │ ◄── Active Conversation Title
│   5h 95% 1h26m · 7d 79% 6h35m                               │ ◄── High-Contrast 5H & Weekly Quotas
└─────────────────────────────────────────────────────────────┘
```

- **Per-Pane Sandboxing**: Run 10+ Herdr panes with different Google accounts simultaneously without session collisions.
- **3-Row Sidebar & Live Titles**: Displays project, active profile, conversation title, and dual 5H & Weekly quotas with reset ETAs (`agys: <conversation_title>` on pane/tab titles).
- **Hybrid Telemetry (0ms + 60s)**: Turn-by-turn push via `statusLine` hook plus a single-leader file-locked 60s polling watcher for countdowns and quota recovery.

```bash
herdr plugin install quaywin/agys
# or: herdr plugin link /path/to/agys
```

> [!TIP]
> **Zero Manual Setup**: Launching `agys run <profile>` inside any Herdr pane automatically detects the environment and configures the 3-row sidebar layout on the fly.

---

## 🌐 Supported Surfaces

| Surface | Command | Isolation | Highlights |
| :--- | :--- | :--- | :--- |
| **Herdr Multi-Agent** | `agys run <profile>` | Socket RPC & Hooks | 3-row sidebar telemetry, conversation titles, 0ms `statusLine` hook |
| **Antigravity CLI (`agy`)** | `agys run <profile>` | `$HOME` override | Mid-session `/profile-<name>` switching, 5h/weekly quota tracking, auto-failover |
| **Antigravity IDE** | `agys ide <profile>` | `--user-data-dir` | Parallel multi-window sessions, independent accounts, smart auto-selection |
| **ACP Editors (Zed / JetBrains / Neovim)** | `agys acp [auto\|profile]` | JSON-RPC Proxy | Locked `<profile>` with 30m idle hibernation; `auto` adds inline Profile/Quota dropdown & fallback |
| **Antigravity 2.0 GUI** | `agys gui <profile>` | macOS Keychain sync | Keychain OAuth sync, clean restart prompts, auto-seeding |
| **Antigravity Remote** | `agys remote <profile>` | Detached Daemon | Auto-port collision resolution, web UI & Cloud portal (`antigravity.google`) |
| **Remote Server (SSH)** | `agys ssh <host>` | Built-in MCP SSH (`ControlMaster`) | Zero remote install, zero token sync, zero `-R` tunnel; keeps Herdr & `/profile-*` local |

**Core differentiators:** dynamic `$HOME` sandboxing · in-session CLI switching (`agy 1.6.1+`) · priority-aware `auto` routing · real-time 5H/Weekly quota HUD · pure Go binary (zero Python/CGO) with atomic self-upgrades and shell completions.

---

## Installation

### One-Liner Installer

```bash
curl -fsSL https://raw.githubusercontent.com/quaywin/agys/main/install.sh | bash
```

Detects OS/architecture, downloads the latest release, and installs `agys` to `$HOME/.local/bin` or `/usr/local/bin`.

### From Source (Go 1.25+)

```bash
git clone https://github.com/quaywin/agys.git
cd agys
go build -o agys .
mv agys ~/.local/bin/
```

---

## 🚀 Core CLI Workflow

### 1. Add, List & Toggle Profiles

```bash
# Create & authenticate isolated sandboxes
agys add work
agys add personal

# List profiles with status, tier, priority, email, and config state
agys list
agys list -q        # include compact 5H/Weekly quota summary (skips disabled profiles)

# Pause/resume profiles without deleting credentials or history
agys disable backup legacy
agys enable backup
```

### 2. Check Quotas (`agys quota`)

```bash
agys quota          # all profiles in parallel (shorthand: agys q)
agys quota work     # single profile
agys quota --json   # structured JSON output
```

### 3. Default Profile, Auto Routing & Priorities

```bash
agys use work                  # fixed default profile
agys use auto                  # pick best 5h Gemini quota dynamically
agys use                       # show current default
agys use --unset               # clear default

agys priority set work 10      # higher number = higher priority
agys priority set personal 5
agys priority list
```

> **Auto Selection**: Evaluates enabled profiles with usable quota (**> 2%** on 5h and weekly windows), skipping profiles below **20% weekly quota** unless all usable profiles are below 20%. Picks from the highest priority tier with **>= 50% 5h quota** (prioritizing higher **weekly** quota when multiple candidates are at **>= 90%** 5h, otherwise higher 5h quota); falls back to the highest remaining quota overall if none reach 50%. To avoid launch delays, per-profile caches newer than **2m** (aligned with the 60s Herdr watcher) are reused immediately, stale `< 20%` weekly profiles with a future reset time refresh asynchronously unless needed as fallback, and remaining stale profiles fetch in parallel (up to 20 workers) with a **2s** wait budget (comparing `<= 15m` fallback caches on timeout while slow fetches continue warming disk caches in the background).

### 4. Run & Switch Mid-Session (`agys run` / `agys switch`)

```bash
agys run work -- status               # explicit profile
agys run -- status                    # default profile (or auto if `agys use auto`)
agys auto -- status                   # force auto selection
agys run -a -- status                 # run sequentially across all enabled profiles (`--all`)
agys run work --no-statusline -- status
agys run work --no-profile-switch     # disable auto-injected /profile* switcher for this session
```

> **Model Aliases**: `agys run` resolves explicit aliases (`auto`, `latest`, `flash`, `hydrogen`, `pro`) and normalizes `-m` to `--model` without force-injecting defaults, letting `agy` use its own settings/server defaults unless overridden (`-m/--model`, `--effort`).

#### In-Session Profile Switching (CLI-only, `agy 1.6.1+`)

Inside an active interactive `agys run` session:
- **`/profile`** — list enabled profiles (with `(current)` marker).
- **`/profile <name>`** or **`/profile-<name>`** (autocompleted in `/`) — switch directly.
- **`!agys switch <name>`** — shell-mode fallback.

`agys` blocks the prompt before calling the model (**0 tokens**), cleanly exits the old `agy` process, migrates the conversation (brain, SQLite DB, annotations, summary, history), and resumes `--conversation=<id>` in the same pane and working directory while dropping `-i`/positional prompts so nothing is re-sent.

- **CLI-only isolation**: The managed plugin (`~/.gemini/config/plugins/agys-profile-switch/`) is hooks-only (no skills). `/profile` and `/profile-<name>` skills live in `~/.gemini/antigravity-cli/skills/`, which Antigravity GUI and IDE do not read. Matching `/profile*` prompts outside `agys run` (GUI, ACP, plain `agy`) are safely denied instead of sent to the model.
- **Opt-out**: Pass `--no-profile-switch` or set `AGYS_NO_PROFILE_SWITCH=1`.
- **Caveat**: Switching restarts the `agy` process, so any active background commands, subagents, or timers in the old process stop.

### 5. Search & Resume Sessions (`agys resume`)

```bash
agys resume                      # interactive picker for current project ('/' search, Ctrl+F group)
agys resume 1                    # resume directly by index
agys resume --all                # across all projects and profiles (`-a`)
agys resume --project my-app --profile work
agys resume --json
```

> [!TIP]
> **Workspace-Aware Continue**: `agys run -c` prioritizes the latest conversation for the **current working directory** before falling back to globally active sessions.

---

## 🖥️ Ecosystem Surfaces

### Antigravity IDE (`agys ide`)

Launch parallel IDE windows isolated via `--user-data-dir` (`~/.agys/profiles/<profile>/ide-data/`). On macOS it opens `/Applications/Antigravity IDE.app`; on Linux it detects `antigravity`, `antigravity-ide`, or `code` in `$PATH`.

```bash
agys ide
agys ide work /path/to/project
agys ide auto /path/to/project
```

Log in once per profile on first launch; sessions persist independently across windows.

### ACP Editors (`agys acp`)

Stdio JSON-RPC multiplexing proxy for **Zed**, **JetBrains AI Assistant**, **Neovim** (`avante.nvim`, `CodeCompanion.nvim`), and other ACP clients:

- **Inline Profile & Quota Selector (`agys_profile`)**: Live 5H/Weekly quota percentages and reset countdowns (with `agy usage` fallback); demotes `thought_level` to `_thought_level`.
- **Fast Startup & Auto Mode**: `agys acp auto` picks the best profile from fresh local cache (`30s` resolve cache) and caches static `initialize` responses in `~/.agys/acp_init_cache.json`.
- **Per-Thread Options**: `agys_auto_approve` (`on`/`off`) and `agys_quota_fallback` (auto-migrate to highest-quota profile and retry once on quota/rate-limit errors).
- **Async Switching & History**: Instant lazy switches (`⏳`/`⚠️`), crash auto-recovery, cross-profile `session/list` / `load` / `resume` / `fork`, and empty-draft pruning.
- **Locked Profile & Hibernation**: `agys acp <profile>` locks to that profile (no switcher UI) and hibernates idle backends after 30 minutes (`AGYS_ACP_IDLE_TIMEOUT`, `0` to disable). Pass `--direct` or `--no-proxy` to bypass the proxy.

```bash
agys acp auto
agys acp work
agys acp auto --dangerously-skip-permissions
agys acp work --direct
```

<details>
<summary>Editor configuration examples (Zed / JetBrains)</summary>

**Zed** (`~/.config/zed/settings.json`):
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

**JetBrains IDEs**: `Settings | Tools | AI Assistant | Agents` → Add External ACP Agent with command `agys` and arguments `acp auto`.

</details>

### Antigravity 2.0 GUI (`agys gui`, macOS)

Syncs the profile's OAuth token into macOS Keychain, restarts Antigravity Desktop App cleanly, and isolates `HOME=<profileDir>`:

```bash
agys gui
agys gui work
agys gui work --force   # skip restart confirmation
```

### Remote Control Daemon (`agys remote`)

Manage detached background Remote Control daemons with automatic port collision resolution and cloud portal access (`antigravity.google`):

```bash
agys remote
agys remote start work --port 4400 --name "my-macbook"
agys remote status      # alias: ls
agys remote logs work -f
agys remote restart work
agys remote stop work   # or --all
```

### Remote SSH Execution (`agys ssh`)

Run `agy` locally while operating on a remote host via the built-in pure Go MCP SSH server (`agys mcp-ssh`) over system OpenSSH `ControlMaster` multiplexing. Nothing is installed on the remote host, no OAuth tokens leave your machine, and no reverse proxy tunnel is opened back to localhost/LAN (keeping Herdr sidebar, quota tracking, and `/profile-*` switching locally).

Exposes `ssh_exec`, `ssh_read_file`, `ssh_edit_file`, `ssh_write_file`, `ssh_list_dir`, and `ssh_search` scoped to the session (automatically passing `--no-server` to isolate concurrent sessions and cleaning up the ephemeral MCP entry on exit):

```bash
agys ssh user@remote-server
agys ssh user@remote-server work
agys ssh user@remote-server /var/www/myproject work
agys ssh user@remote-server /var/www/myproject work -- --dangerously-skip-permissions
```

### AI Staged Git Commit (`agys commit`)

Reviews staged diffs using the best-quota profile (or an explicit one) and drafts a conventional commit message. Defaults to `--effort low` and automatically falls back across efforts/models on `503 No capacity available` or timeout:

```bash
agys commit
agys commit work
agys commit -a -y
agys commit -m "feat(auth): support multi-account token refresh"
agys commit --dry-run
```

---

## ⚙️ Management & Utilities

### Plugins (`agys plugin`) & MCP (`agys mcp`)

```bash
# Plugins (supports --all / -a)
agys plugin install https://github.com/obra/superpowers work
agys plugin install https://github.com/obra/superpowers --all
agys plugin list --all
agys plugin uninstall superpowers --all

# Shared (~/.agys/mcp_shared.json) & per-profile MCP servers
agys mcp add chrome-devtools -- npx -y chrome-devtools-mcp@latest
agys mcp add linear --url https://mcp.linear.app/sse --header "Authorization: Bearer TOKEN"
agys mcp add sqlite -p work -- uvx mcp-server-sqlite --db-path ./data.db
agys mcp list --all
agys mcp doctor --all    # real initialize + tools/list handshake probe
agys mcp sync work --all
agys mcp remove chrome-devtools
```

### Health Doctor (`agys doctor`), Cleanup (`agys clean`), Storage (`agys storage`) & Model Discovery (`agys models`)

```bash
agys doctor              # alias: health — audits agy binary, tokens, Keychain, models, Herdr RPC, and storage
agys models              # show detected Flash, Pro, and Gemini 4+ (Hydrogen/Carbon/Neon/Argon) models
agys models --refresh    # force refresh (`-r`)

# Reclaim caches, duplicated toolchains/runtime managers, stale scratch, and old history
agys clean --dry-run
agys clean --include-toolchains --include-scratch --older-than 14d
agys clean --include-history --older-than 90d

# Shared conversation storage (enabled by default for new profiles; opt out via AGYS_ISOLATED_HISTORY=1)
agys storage status
agys storage share --dry-run && agys storage share
agys storage move /path/to/external-drive/agys-shared
agys storage isolate
```

> **Shared History & Caches**: New profiles symlink UUID-scoped history directories (`conversations`, `brain`, `annotations`, `presence`, `media_cas`) to `~/.agys/shared/antigravity-cli/` (or custom `shared_dir` in `~/.agys/storage.json`), while OAuth tokens, `settings.json`, daemon sockets, and `conversation_summaries.db` remain isolated per profile. Heavy tool caches and runtime managers (`rustup`, `cargo`, `go`, `mise`, `uv`, `npm`, `node-gyp`, `Homebrew`, `rbenv`, `gradle`, `deno`, `pub-cache`, `composer`, `hex`, `mix`, `playwright`, etc.) are automatically redirected to the real `$HOME` across `agys run`, `acp`, `remote`, and `gui`.


### Clone, Export, Import/SSH Mirror, Rename & Delete

```bash
agys clone work work-copy                          # alias: cp
agys export work -o work_profile.tar.gz
agys export --all -o all_profiles.tar.gz
agys import work_profile.tar.gz
agys import all_profiles.tar.gz --all --force

# Pull & sync profiles + global configs over SSH (excludes caches/lockfiles/host symlinks)
agys import --ssh user@remote-host --all --force
agys import --ssh user@remote-host --all --force --mirror --no-history
agys import --ssh user@remote-host work local-work --remote-dir ~/.agys

agys rename work company                           # alias: mv
agys delete work --force                           # alias: rm
```

### Aliases, Completions & Self-Upgrade

```bash
eval "$(agys alias)"                  # generates aliases like agy-work="agys run work --"
source <(agys completion zsh)         # bash | zsh | fish | powershell

agys upgrade                          # alias: update
agys upgrade --check
agys upgrade --force
```

Background auto-updates check every 6 hours asynchronously (disabled in CI, `-dev` builds, hooks, and completions) using atomic POSIX swap and `codesign`. Env overrides: `AGYS_NO_AUTO_UPDATE=1` / `AGYS_AUTO_UPDATE=off`, `AGYS_UPDATE_INTERVAL=12h`, `AGYS_DEBUG=1`.

---

## 📁 Directory & Configuration Layout

Stored under `~/.agys/` by default (override with `AGYS_DIR`):

```text
~/.agys/
├── acp_init_cache.json          # Cached static ACP initialize responses
├── current                      # Active default profile (`agys use`)
├── disabled.json                # Disabled profile states (`agys disable` / `agys enable`)
├── mcp_shared.json              # Shared MCP server registry
├── models_cache.json            # Cached discovered models & supported efforts
├── priorities.json              # Profile priorities (`agys priority set`)
├── storage.json                 # Shared history preference & optional custom `shared_dir` (`agys storage`)
├── shared/
│   └── antigravity-cli/         # Default shared conversations, brain, annotations, presence, media_cas
├── run/                         # Transient per-session switch request files (auto-cleaned)
└── profiles/
    └── work/                    # Isolated HOME for profile "work"
        ├── .gemini/
        │   ├── antigravity-cli/skills/            # CLI-only /profile* switcher skills
        │   └── config/plugins/agys-profile-switch/# Hooks-only UserPromptSubmit plugin
        ├── tier_cache.json      # Cached subscription tier metadata (6h TTL)
        └── ide-data/            # Antigravity IDE isolated user-data-dir
```

---

## 📖 Complete CLI Reference

```text
Usage:
  agys [command]

Available Commands:
  acp             Start the Agent Client Protocol (ACP) server with profile isolation
  add             Create a new profile and authenticate via agy
  alias           Generate shell aliases for configured profiles
  auto            Execute agy command automatically using profile with the best 5h Gemini quota
  clean           Clean per-profile tool caches, duplicated toolchains, stale scratch/history, and temp files
  clone           Clone an existing profile to a new profile
  commit          Check staged git files with AI and commit using auto-selected or specified profile
  completion      Generate shell completion scripts
  delete          Delete a profile directory
  disable         Disable one or more profiles from selection and execution
  doctor          Perform diagnostic health checks on agys, agy CLI, profiles, and Herdr integration
  enable          Re-enable one or more disabled profiles
  export          Export a profile (or all profiles) to a gzipped tar archive
  gui             Launch Antigravity 2.0 Desktop App (GUI) with a specified profile or default active profile
  help            Help about any command
  herdr           Manage Herdr multi-agent workspace integration and sidebar layout
  ide             Launch Antigravity IDE isolated to a specific profile
  import          Import a profile (or all profiles) from an archive or remote SSH host
  list            List all configured profiles and their status
  mcp             Manage and synchronize MCP (Model Context Protocol) servers across profiles
  models          List and auto-detect available AI models from agy
  plugin          Manage agy plugins across profiles
  priority        Manage profile priorities for auto profile selection
  quota           Check model quota and usage for profile(s)
  remote          Manage background Antigravity Remote Control daemons
  rename          Rename an existing profile directory
  resume          List and resume previous conversation sessions by project and profile
  run             Execute agy command with specified profile, auto quota selection, or default profile
  ssh             Execute agys/agy natively on a remote server over SSH at a specific path
  storage         Manage shared conversation storage and relocate history to another directory or drive
  switch          Switch the active agys session to another profile (run inside agy via !agys switch <profile>)
  upgrade         Upgrade agys CLI to the latest version
  use             Set or display the default active profile
  version         Display version information for agys CLI

Flags:
  -h, --help      help for agys
  -v, --version   version for agys
```

---

## 🏗️ Architecture

```mermaid
graph TD
    UserShell["User Shell / Herdr Pane"] -->|"agys run work"| AGYS["agys CLI Engine"]

    subgraph Sandboxing ["Dynamic $HOME Sandboxing"]
        AGYS -->|"Route $HOME"| ProfWork["~/.agys/profiles/work/"]
        AGYS -->|"Route $HOME"| ProfPersonal["~/.agys/profiles/personal/"]
    end

    subgraph Ecosystem ["Antigravity Ecosystem Surfaces"]
        AGYS -->|"Launch + restart loop"| AGYCLI["agy CLI Process"]
        AGYS -->|"JSON-RPC Proxy"| AGYACP["ACP Editors (Zed / JetBrains / Neovim)"]
        AGYS -->|"--user-data-dir"| AGYIDE["Antigravity IDE"]
        AGYS -->|"Keychain Sync"| AGYGUI["Antigravity 2.0 GUI"]
        AGYS -->|"Daemon Manager"| AGYRemote["Remote Control Daemon"]
        AGYS -->|"SSH Reverse Tunnel"| RemoteHost["Remote Linux Server"]
    end

    subgraph MidSession ["CLI Mid-Session Switch"]
        AGYCLI -->|"UserPromptSubmit hook"| SwitchHook["agys profile-switch-hook"]
        SwitchHook -->|"AGYS_SWITCH_FILE"| AGYS
        AGYS -->|"Migrate + resume"| AGYCLI
    end

    subgraph HerdrIntegration ["Herdr Multi-Agent Integration"]
        AGYCLI -->|"statusLine Hook 0ms"| HerdrSocket["Herdr UNIX Socket"]
        AGYS -->|"Quota Watcher 60s"| HerdrSocket
        HerdrSocket -->|"3-Row Telemetry & Titles"| HerdrSidebar["Herdr UI & Terminal Panes"]
    end
```

---

## 📄 License

This project is licensed under the MIT License — see the [LICENSE](LICENSE) file for details.
