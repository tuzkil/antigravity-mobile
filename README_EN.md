# Multigravity Hub Enhanced (`mgy-hub` Enhanced)

<p align="center">
  <a href="README.md">简体中文</a> &nbsp;|&nbsp; <a href="README_ZH_HANT.md">繁體中文</a> &nbsp;|&nbsp; <b>English</b> &nbsp;|&nbsp; <a href="README_JA.md">日本語</a>
</p>

> **Cross-Internet Multi-Node Hub Enhanced Fork of Multigravity (`mgy`).**  
> Built on top of [**GHSaiMo/antigravity-mobile**](https://github.com/GHSaiMo/antigravity-mobile) (MIT License, `v1.3.0+` baseline `c3ffb91b`) using a **low-intrusion plugin architecture**. Preserves 100% compatibility with standalone `mgy` and **unmodified official iOS App Store / Android / Web PWA clients**, while adding **cross-internet WSS/`yamux` reverse tunnels**, **full Layer-2 multi-node aggregation**, **offline snapshots**, **`read_only` / `deny_paths` safety policies**, and `/btw` + cross-node slash-command fixes.

[![Release](https://img.shields.io/github/v/release/tuzkil/antigravity-mobile?color=blue&style=flat-square&logo=github)](https://github.com/tuzkil/antigravity-mobile/releases/latest)
[![App Store](https://img.shields.io/badge/App%20Store-iOS%20Official-0D96F6?style=flat-square&logo=apple&logoColor=white)](https://apps.apple.com/app/id6835508934)
[![TestFlight](https://img.shields.io/badge/TestFlight-Public%20Beta-007AFF?style=flat-square&logo=apple&logoColor=white)](https://testflight.apple.com/join/YM7f4aSK)
[![Android](https://img.shields.io/badge/Android-Official%20APK-3DDC84?style=flat-square&logo=android&logoColor=white)](https://github.com/GHSaiMo/antigravity-mobile/releases/latest)
[![Linux](https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-FCC624?style=flat-square&logo=linux&logoColor=black)](https://github.com/tuzkil/antigravity-mobile/releases/latest)
[![macOS](https://img.shields.io/badge/macOS-Apple%20Silicon%20%2B%20Intel-000000?style=flat-square&logo=apple&logoColor=white)](https://github.com/tuzkil/antigravity-mobile/releases/latest)
[![Windows](https://img.shields.io/badge/Windows-x86__64-0078D6?style=flat-square&logo=windows&logoColor=white)](https://github.com/tuzkil/antigravity-mobile/releases/latest)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev)
[![License](https://img.shields.io/badge/License-MIT-green?style=flat-square)](LICENSE)

<p align="center">
  <img src="images/en/hero.jpg" alt="Multigravity — The Native Mobile Companion for Google Antigravity" width="760" />
</p>

<p align="center">
   <b>Enhanced Releases</b>: <a href="https://github.com/tuzkil/antigravity-mobile/releases/latest">Releases (v1.3.0-hub.4)</a> &nbsp;·&nbsp; <b>Full Guides</b>: <a href="docs/mgy-hub-tunnel_en.md">English</a> / <a href="docs/mgy-hub-tunnel.md">简体中文</a> / <a href="docs/mgy-hub-tunnel_ja.md">日本語</a> &nbsp;·&nbsp; <b>Templates</b>: <a href="deploy/README.md">deploy/</a> &nbsp;·&nbsp; <b>Official iOS App</b>: <a href="https://apps.apple.com/app/id6835508934">App Store</a> &nbsp;·&nbsp; <b>Upstream</b>: <a href="https://github.com/GHSaiMo/antigravity-mobile">GHSaiMo/antigravity-mobile</a>
</p>

---

## Why Build This Enhanced Fork? (Real-World Setup & Network Architecture)

Upstream **Multigravity (`mgy`)** is already a fantastic single-host and same-LAN companion. In everyday multi-machine workflows, however, development hosts rarely sit inside a single LAN — which is why this enhanced fork exists:

### Real-World Pain Points
- **An always-on home soft router / homelab, with dev machines spread across networks**: You run a 24/7 home soft router (with DDNS / public entry + HTTPS reverse proxy) alongside a home desktop/server, while also coding on an office workstation behind a corporate firewall/NAT and a roaming laptop switching between Wi-Fi and 5G hotspots.
- **One single self-hosted Hub entry for the official mobile app**: Pair the unmodified official iOS App Store / Android app **once** with your home soft router (or NAS / VPS) Hub to manage both **same-LAN home machines** and **remote office/roaming machines** in one place — no host-switching hassle, no inbound firewall ports on work machines, and no per-device VPN mesh to maintain.
- **Stay connected even when machines sleep, with full data ownership**: Because the Hub runs 24/7 on your own soft router (or NAS / VPS) behind your own domain, sleeping/offline hosts remain browsable via **`[Node·Offline]` snapshots** instead of vanishing from your phone.
- **Safe and seamless multi-node workflows**: Lock down sensitive hosts with `read_only` or `deny_paths`, and send `/btw` or custom Slash Commands across different machines cleanly without rebuilding the mobile app.

### Typical Network Architecture (Home Soft Router / NAS / VPS)

```text
                    Phone / iPad / Browser
     (Unmodified Official App Store / Android App / PWA)
                              │
           HTTPS / WSS (Own Domain + DDNS/Proxy, optional E2EE)
                              ▼
     Home Soft Router (or NAS / Lightweight VPS · 24/7 Hub)
        Nginx / Caddy HTTPS Proxy ──► mgy hub -headless
     · Single Auth Entry · LAN + WAN Hybrid · Snapshots · Push
          │                       │                       │
     Direct LAN             Outbound WSS/yamux      Outbound WSS/yamux
  (0-hop / 6-char code)   (Zero Ports / Firewall)  (Wi-Fi/5G Auto-Reconnect)
          ▼                       ▼                       ▼
   Home Desktop / Server     Office Workstation      Roaming Laptop
     mgy / mgy node            mgy node -tunnel         mgy node -tunnel
  (Offline snapshots kept)    (read_only / deny_paths) (Seamless roaming)
```

### Which Edition Should You Choose?
- **Choose this Enhanced Edition** if you use **2+ machines across different networks** (home + office + laptop), run a **home soft router / NAS / VPS** with your own domain for a self-hosted 24/7 Hub, want zero port-forwarding / zero VPN NAT traversal, or need offline snapshots, `read_only` / `deny_paths` policies, and cross-node `/btw` + slash-command fixes.
- **Use Upstream Original** if you only use **1 main computer** or keep all machines inside the **same LAN** — install directly from [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile).

> [!NOTE]
> **Tested Environments & Platform Coverage (Use with Caution)**: My personal daily setup is all **Apple devices (macOS workstations + official iOS / iPadOS client)** with **`mgy-hub` deployed on Linux (home soft router)**. So far, this enhanced fork has only been thoroughly adapted and real-world tested on the **Linux `mgy hub` + macOS node + iOS/iPadOS client** combination. While pre-built binaries are provided for all platforms, **Windows**, **Linux as a primary development workstation (running Antigravity node)**, and **Android** have **not been fully tested on real devices yet**. Please proceed with caution (and back up configs) on those platforms — community testing and feedback are very welcome!

**Bug Reports, Feature Requests & Feedback Welcome**: This fork started out to scratch my own itch for cross-network multi-machine development. **My time and skills are limited**, so there are bound to be rough edges or room for improvement — constructive feedback and corrections are always warmly welcome! If you run into any bugs, hit a deployment snag, or have feature ideas, please feel free to open a [**GitHub Issue**](https://github.com/tuzkil/antigravity-mobile/issues) or submit a PR.

---

## Why This Enhanced Edition? (vs Upstream Native `mgy hub`)

| Capability | Upstream Native `mgy hub` (`v1.3.0+`) | This Enhanced Fork (`mgy-hub` Enhanced) |
| :--- | :--- | :--- |
| **Multi-Node Networking** | Same-LAN direct connections only | LAN direct + **Cross-Internet Reverse WSS/`yamux` Tunnel** (NAT/firewall traversal, zero port forwarding or VPN, roaming auto-reconnect) |
| **Public Access Architecture** | Official E2EE relay subdomain | Full **own-domain Nginx / Caddy HTTPS reverse proxy** support, also compatible with `MGY_FORCE_E2EE=1` |
| **Offline Experience** | Sleeping/offline hosts disappear | Preserves **`[Node·Offline]` session & project snapshots** + persistent `hub_routes.json` |
| **Full Layer-2 Aggregation** | Chats, projects, search, files, approvals | **Also aggregates**: same-path disambiguation, multi-node terminals, automations, Sidecar UI, async clone tracking, hidden subagents |
| **Safety & Tunnel Hardening** | LAN rate limiting | **Adds**: per-node `read_only`, `deny_paths`, `-readonly-default` / `-write-default`, per-IP rate limit, auth lockout, browser rejection, `node_token` anti-takeover |
| **`/btw` & Cross-Node Slash Commands** | Cross-node slash commands may return `400` | **Fixed**: device-focus-aware & multi-node aggregated `/gateway/slash-commands`, `/btw` & `/workflow` system enum + attachments/`@` context, fail-closed routing |

> See **[Full English Guide (`docs/mgy-hub-tunnel_en.md`)](docs/mgy-hub-tunnel_en.md)** and **[Deployment Templates (`deploy/`)](deploy/README.md)** for production setup.

---

## Quick Start (Install Enhanced `mgy`)

### 1. One-Line Install Desktop / Server Gateway (`mgy`)

Supports **macOS (Apple Silicon / Intel / Universal)**, **Linux (amd64 / arm64 / NAS / VPS)**, and **Windows (x86_64)**. Uses the release-pinned official GitHub script, downloading pre-built binaries from **this fork's Releases** and verifying **SHA-256** checksums fetched strictly from GitHub:

**macOS / Linux / Windows (Git Bash):**
```bash
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/install.sh | bash
```

**Windows (PowerShell):**
```powershell
irm https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/install.ps1 | iex
```

<details>
<summary>Download & Inspect First / Manual Archive Verification / Build from Source</summary>

> Never pipe scripts fetched from untrusted third-party mirrors directly into `bash` or `iex`. If you prefer to verify manually:

```bash
# 1) Download and inspect the pinned install script before running
curl -fsSLO https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/install.sh
less install.sh && bash install.sh

# 2) Or download release archive + checksums.txt from Releases and verify SHA-256:
shasum -a 256 -c checksums.txt

# 3) Or build from source (Go 1.26+):
go build -o ./bin/mgy ./cmd/gateway
```
</details>

><sub>Looking for the original upstream edition? Visit [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile). To upgrade this enhanced edition later, run `mgy update` or download from [this repository's Releases](https://github.com/tuzkil/antigravity-mobile/releases/latest).</sub>

### 2. Install the Official Mobile / Web Client (100% Compatible, Zero Changes)
- **iOS**: Download the official **[Multigravity app on the App Store](https://apps.apple.com/app/id6835508934)** or join **[TestFlight Public Beta](https://testflight.apple.com/join/YM7f4aSK)**.
- **Android**: Download the official signed `Multigravity-v1.3.0.apk` from upstream [GitHub Releases](https://github.com/GHSaiMo/antigravity-mobile/releases/latest).
- **PC Desktop Web / Mobile PWA**: Embedded directly in the enhanced `mgy` binary — open your Hub domain or console URL in any browser.

### 3. Launch & Connect

**Option A: Public Multi-Node Hub + Reverse WSS Tunnel (Recommended)**
```bash
# 1) Start Headless Hub on your soft router / NAS / VPS (behind Nginx/Caddy, see deploy/)
export MGY_HUB_SECRET="$(openssl rand -hex 32)"
mgy hub -headless -host 127.0.0.1 -port 58900 -no-discovery -name CloudHub

# 2) Mint a short-lived one-time enrollment token on the Hub (avoids sharing cluster secret; optional -readonly)
mgy hub enroll -name Mac-Work

# 3) Connect each workstation over outbound WSS tunnel (auto-persists an independent random node_token)
mgy node -hub https://hub.example.com -enroll <one-time-token> -name Mac-Work -no-discovery

# 4) Verify cluster status & display pairing QR code on Hub
mgy hub status
mgy pair
```

**Option B: Standalone Single-Host Mode (Identical to Upstream)**
```bash
mgy
```
Launches standalone `mgy` with automatic E2EE relay and QR code pairing; same-LAN 6-digit pair codes also work out of the box (see [docs/hub_guide_en.md](docs/hub_guide_en.md)).

### 4. Migrating from Upstream Original `mgy` (Risks & Instructions)

> [!WARNING]
> **Please read before switching from upstream:**
> 1. **Community-Maintained Fork**: This is an independent MIT-licensed community fork, not an official release from the upstream author. Source code and SHA-256 checksums are public — please review before deploying to production or sensitive environments.
> 2. **Self-Update Source Changes**: After switching, `mgy update` and the mobile app's in-app gateway updater will pull from **`tuzkil/antigravity-mobile`** instead of upstream. Upstream releases will arrive here only after rebase + test verification.
> 3. **Homebrew / WinGet Overwrite Risk**: If you originally installed upstream via `brew install GHSaiMo/tap/mgy` or `winget install GHSaiMo.Multigravity`, **uninstall the package-manager copy first** — otherwise a future `brew upgrade` / `winget upgrade` will silently overwrite this enhanced edition back to upstream.
> 4. **Public Reverse-Proxy Hygiene**: When enabling cross-internet reverse WSS tunnels, always use a 32+ byte random `MGY_HUB_SECRET`, `MULTIGRAVITY_DISABLE_QUERY_TOKEN=1`, valid TLS certificates (never `-insecure` in production), and preferably `MGY_FORCE_E2EE=1`.
> 5. **Platform Test Coverage**: Real-world testing so far only covers **Linux `mgy-hub` + macOS workstation nodes + iOS/iPadOS client**. Windows, Linux desktop workstations, and Android have not been fully tested yet — please back up and test carefully.

**Lossless Migration Steps (100% compatible with existing `~/.multigravity/` configs and paired phones — no re-pairing needed):**

1. **Back up your data directory (recommended)**
   ```bash
   # macOS / Linux
   cp -r ~/.multigravity ~/.multigravity.bak
   ```
   ```powershell
   # Windows PowerShell
   Copy-Item -Recurse "$HOME\.multigravity" "$HOME\.multigravity.bak"
   ```
2. **If installed via Homebrew or WinGet, detach package-manager control first** (keeps `~/.multigravity/` intact)
   ```bash
   # macOS / Linux (Homebrew)
   brew uninstall mgy
   ```
   ```powershell
   # Windows (WinGet)
   winget uninstall GHSaiMo.Multigravity
   ```
3. **Install this Enhanced Edition over the existing binary (choose one)**
   - **Option A (Recommended)**: Run the one-line install script in Quick Start Step 1 above (`install.sh` / `install.ps1`).
   - **Option B (Fast in-place switch for script-installed users)**:
     ```bash
     # macOS / Linux
     MULTIGRAVITY_REPO=tuzkil/antigravity-mobile mgy update -force
     ```
     ```powershell
     # Windows PowerShell
     $env:MULTIGRAVITY_REPO="tuzkil/antigravity-mobile"; mgy update -force
     ```
4. **Restart the background service & verify**
   ```bash
   # Required if running mgy as a background service (Windows install.ps1 restarts automatically)
   mgy service restart

   # Verify version & default update repo
   mgy version        # Expected: 1.3.0-hub.1 (with -hub. suffix)
   mgy update help    # Confirm MULTIGRAVITY_REPO defaults to tuzkil/antigravity-mobile
   ```
   <sub>If a stale upstream update notice appears right after switching, remove `~/.multigravity/update_check.json` or run `mgy update -check`.</sub>

<details>
<summary>How to roll back to Upstream Original at any time</summary>

```bash
# macOS / Linux (preserves paired devices; enhanced-only tunnel flags are ignored by upstream)
MULTIGRAVITY_REPO=GHSaiMo/antigravity-mobile mgy update -force
mgy service restart
```

```powershell
# Windows PowerShell
$env:MULTIGRAVITY_REPO="GHSaiMo/antigravity-mobile"; mgy update -force
```
Or re-run the official installer from [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile) / `brew install GHSaiMo/tap/mgy`.
</details>

---

## 🖼️ Interface Gallery

<table>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_01_home_apns.jpg" alt="Unified Overview & Native APNs Push" /><br/><b>Overview & APNs Push</b><br/><sub>Native APNs approval alerts, status badges, background tasks & 5h quota bar</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_02_island_widget.jpg" alt="Dynamic Island & Home Screen Widgets" /><br/><b>Dynamic Island & Widgets</b><br/><sub>Compact Dynamic Island status + 4×4 Quota & Active Chats Home Widget</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_03_island_approval.jpg" alt="Dynamic Island One-Tap Approval" /><br/><b>Dynamic Island Approval</b><br/><sub>Long-press to expand and Allow or Deny high-risk commands off-desk</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_04_lockscreen_live.jpg" alt="Lock Screen Live Activity & APNs" /><br/><b>Lock Screen Live Activity</b><br/><sub>Live step tracking & interactive Allow/Deny paired with native APNs</sub></td>
  </tr>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_05_quota_accounts.jpg" alt="Live Quotas & Multi-Account Switcher" /><br/><b>Account & Quotas</b><br/><sub>5h / weekly burn-rate gauges & one-tap Ultra / Pro / Free account switching</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_06_token_history.jpg" alt="Token History 20-Week Heatmap" /><br/><b>Token History & Spend</b><br/><sub>20-week heatmap, cache hit rate & Gemini 4 Neon / Opus 5.5 breakdown</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_07_model_picker.jpg" alt="Dual-Column Gemini 4 Neon Model Picker" /><br/><b>Dual-Column Model Picker</b><br/><sub>Slide-pick Gemini 4 Neon (Extra/High), Orchestrator & Claude Opus 5.5</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_08_cmd_approval.jpg" alt="High-Risk Production Command Approval" /><br/><b>Security Approval Gate</b><br/><sub>Read-only preflight summary + exact command preview with Allow/Deny</sub></td>
  </tr>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_09_swarm_hive.jpg" alt="Native Swarm Hive Pixel Graph" /><br/><b>Native Swarm Hive</b><br/><sub>Desktop-grade `/teamwork` Hive topology, pixel bees & live shared board</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_10_plan_mermaid.jpg" alt="Plan Review, Mermaid & Proceed" /><br/><b>Plan Review & Proceed</b><br/><sub>Offline Mermaid flowcharts + implementation plan with one-tap Proceed</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_11_workflow_subagents.jpg" alt="Parallel Multi-Agent Sub-Agents" /><br/><b>Multi-Agent Workflows</b><br/><sub>Parallel sub-agent status cards, live step counts & instant drill-down</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/en/screen_12_changes_diff.jpg" alt="Session Changes & Code Diff Review" /><br/><b>Session Changes & Diff</b><br/><sub>Compact changed-files drawer with line-delta stats & inline code diffs</sub></td>
  </tr>
</table>

> *All screenshots above are captured from the built-in **offline Demo Mode** (v1.3.0 native dark English UI, aligned with Antigravity 2.36.0 protocols plus live iOS Dynamic Island, Lock Screen Live Activities & Home Screen Widgets) — try it out-of-the-box before pairing.*

### 📱 Native iPhone Duo Foldable Support

Purpose-built for **iPhone Duo** and iOS 27.1+: the compact cover display embraces the native trailing vertical rail and centered chat navigation title; unfolding flat switches into a proportional 342pt dual-pane workspace with unified horizontal top chrome; **90° Book posture** snaps the split divider directly onto the physical hinge crease via `ReservedRegion (.division)`, while `ChatSessionStore` preserves active streams, drafts, and scroll position seamlessly across fold, unfold, and rotation transitions.

<p align="center">
  <img src="images/en/duo_showcase.jpg" alt="Multigravity for iPhone Duo — Compact Cover Rail and Book Posture Crease-Aligned Split Workspace" width="760" />
</p>

<table>
  <tr>
    <td align="center" valign="top" width="33%"><img src="images/en/duo_01_inner_workflow.jpg" alt="iPhone Duo Unfolded Dual-Pane Parallel Sub-Agents Workflow" /><br/><b>Unfolded Split · Sub-Agents</b><br/><sub>342pt sidebar + unified top bar: track global sessions & 5h quota alongside parallel agents</sub></td>
    <td align="center" valign="top" width="33%"><img src="images/en/duo_02_inner_mermaid.jpg" alt="iPhone Duo Unfolded Offline Mermaid Plan and One-Tap Proceed" /><br/><b>Unfolded Split · Mermaid Plan</b><br/><sub>Review offline dark Mermaid architecture diagrams & metrics on the wide canvas, then Proceed</sub></td>
    <td align="center" valign="top" width="33%"><img src="images/en/duo_03_inner_step_plan.jpg" alt="iPhone Duo Unfolded Step Plan Card and Live Focus Timer" /><br/><b>Unfolded Split · Step Plan</b><br/><sub>Desktop-parity live step checklists, focus elapsed timers & background tasks side-by-side</sub></td>
  </tr>
</table>

---

## ✨ Key Features

### 1. Consistent Real-Time Streaming, Launchpad & AI Assist Suite Across All Platforms
- **4-Surface Coverage, 4-Language Native UI & Decoupled Multi-Gateway**: Native **iOS** (SwiftUI / Swift 6, with **iPhone Duo** foldable adaptation & Home Screen Quick Actions), native **Android** (Jetpack Compose Material 3), zero-build embedded **PWA Web**, and the **Desktop Workbench (`/`)** — supporting automatic **English / 简体中文 / 繁體中文 / 日本語** negotiation (with clean English fallback for other locales), **decoupled multi-host switching** (horizontal title swipe, centered host slide picker & inactive-host approval alerts), and one-tap remote **`mgy` gateway self-updates** under **Settings → About → Host Updates**.
- **Two-State New Chat Launchpad & Per-Account Model Sync**: Switch seamlessly between Compact Focus and Expanded Explore states with pinned slash commands, prompt templates, workflow launchers, and cross-device synced shortcuts; syncs **primary & secondary model preferences per account** across devices.
- **AI Assist Suite**: Statelessly powered by local Antigravity RPC (zero extra sessions, synced toggles across devices) with support for **custom API keys, gateway provider catalogs, and live remote `/models` selection**: **Smart Translation** (auto-translated titles, outline chapters, **lazy on-expand step/thinking translation to prevent token explosion**, Live Focus & iOS Live Activities — default-OFF on English devices while dynamically targeting Simplified/Traditional Chinese, Japanese, or other native locales), **Next-Prompt Suggestions** (inline chip with tap-to-fill and 1.5s hold-to-send progress bar), and **Post-Compact Rehydration** (lightweight local `PreInvocation` hook restoring recent context once after `/compact`).
- **Desktop-Parity Step Plan Card, Offline KaTeX & On-Demand Fullscreen Composer**: Native **Step Plan Cards**, expandable `Working` progress rows, **non-destructive on-demand fullscreen composer**, **conversation sort modes**, **manual-scroll auto-follow pause**, **full-session Turn Outline, tail-window disk caching**, and >64 MiB streaming trajectory decode; 180+ language syntax highlighting, high-contrast light-mode inline code (`#D97706`), word-level inline code diffs, **offline KaTeX math rendering (with `mhchem` & bundled fonts)**, Mermaid auto-repair, **dual-tier HD image previews**, **interactive HTML artifact preview cards**, theme-injected **MCP Apps (`ui://`) / Generative UI**, and lazy-loaded PDF previews.

### 2. Critical Decisions, Antigravity 2.36.0 Capabilities & Model Synergy
- **Interactive Decision Cards, Per-Conversation Permissions & High-Risk Diff Preview**: Full support for single & **multi-select `ask_question`**, high-risk command approvals with summary headers & collapsible diff previews, **Agent Inbox approval pinning**, scoped write approvals, **per-conversation permission mode overrides** (`Review` / `Auto` / `Turbo` via tap-to-cycle & slide-up picker), plugin permission revocation, and one-click authorization for untrusted workspaces.
- **Full Antigravity 2.36.0 Parity**: Native support for **Gemini 4 Neon** (`XHigh` effort), submenu-grouped **Orchestrator (Neon / Carbon / Argon)**, Hydrogen, Carbon, and Claude 5.5 models with inline pool quota; plus **Browser Live View & touch takeover**, **remote SSH host management**, **Marketplace discovery & Plugin/MCP OAuth closure**, workspace file/code search, artifact snapshots, Worktree PRs, and automatic `agy CLI` voice-relay detection.
- **Plan Approvals, `/btw` Recessed Drawer, Multi-Slash & Archiving**: One-click `Proceed` execution, **conversation archiving**, Fork/Worktree branching, code rollback, and **multiple ordered `/slash` commands** per message; redesigned **`/btw` recessed branch drawer & tree spine** with one-tap main-chat insertion, and tap-to-preview `/skill` pills.

### 3. Multi-Agent Workflows, Swarm Board, Terminal & Automations
- **Dynamic Workflow Lifecycle (`run_workflow`)**: Quick start from built-in workflow templates; intercept Python orchestration scripts with security approval cards; live visualization of stage pipelines, grouped concurrent sub-agent grids showing each agent's **actual runtime model**, terminal logs, and structured JSON artifacts. Jump straight to details by tapping running sub-agent status bars.
- **Swarm Board & Live Terminal**: Desktop-grade Swarm collaboration board (`/swarm`) with paging, **full Markdown nested lists & floating scroll-to-bottom button**, and **active Swarm sessions bubbled to top with animated pixel bee badges**; native PTY terminal WebSocket stream, dynamic MCP Server toggles, Agent Memories CRUD, and browser sub-agent controls.
- **Desktop-Aligned Automations & Global Task Center**: Create automations via **Create-with-Prompt** or cron editor across all platforms (with default-collapsed scheduled-task prompt bubbles, tap-to-expand, offline local scan backup, and "Run Now" triggers); monitor global background tasks with live terminal log tailing.

### 4. Full-Duplex Real-Time Voice & Multimodal Interaction
- **Real-Time Voice Calls, Dictation & Narration**: Antigravity full-duplex real-time voice protocol supported on all platforms (iOS includes hardware-level Acoustic Echo Cancellation / AEC); streaming voice dictation, audio narration of answers, live subtitles, conversational interruption, and multi-speed playback.
- **Multimodal Inputs & Artifacts**: Supports `@` context mentions, album switcher with **slide-to-multi-select & edge auto-scroll**, audio/video (`≤200MB`, including `.amr` voice clips) and general file uploads (`≤50MB`) over **streaming E2EE `req-bin2` with real progress and idempotent retry**; **smart WeChat chat history ZIP extraction, offline archive caching, and native typography rendering**; unified cross-platform free text selection popup; iOS document scanning; AI image generation; and one-click long-image poster sharing with 7 curated themes (including Solarized Light, Nord, etc.).

### 5. Context Breakdown, Threshold Auto-Switch & Quota Dashboard
- **Real-Time Context Breakdown, Token Summary & Throughput**: Chat top bar displays live context utilization rings, **Context Breakdown inspection with clickable Top-3 consumer step jumps**, session token summaries, compaction ceiling hints, and `TTFT / TPS` rates, with automatic one-tap `/compact` rescue cards near limits.
- **Low-Risk Quota Refresh, Banked Quota Resets, Classic Book Easter Egg & Swipeable Token Charts**: Real-time quota monitoring for Claude / Gemini (5h & Weekly) and Argon with read-only **Banked Quota Resets**; the active account reads directly from local LS while backup accounts use zero background polling with **10-minute on-demand lazy refresh** via **Cockpit Tools v1.5+** local WebSocket. Includes **idle-safe threshold auto-switching**, dynamic pricing/quota estimates, swipeable **3-view Token History carousel**, **4-language Global Classic Book Token Easter Egg**, and WYSIWYG report posters.
- **Full-Size Quota & Active Chats Widgets + CarPlay Live Activities (iOS)**: Complete WidgetKit suite covering `QuotaStatusWidget` (`Inline` / `Circular` / `Rectangular` / `Small`–`ExtraLarge`) and **`AgentStatusWidget` (Active Chats `Small`–`Large`)** across iPhone, iPad, StandBy, iOS 26 CarPlay Widgets, and macOS Desktop — displaying live 5h/7d balances, ticking reset countdowns, one-tap refresh, and multi-session status; CarPlay Dashboard and Apple Watch Smart Stack also display high-contrast two-row live execution steps and approval alerts.

### 6. Mobile Engineering Loop & Hardware Ecosystem
- **Code & Workspace Management**: Inline project/Chat filtering on the home list, local workspace creation, **redesigned GitHub repo cloning with local directory picker, mkdir, async progress & auto registration**, instant full-text search across conversations (SQLite FTS5), Markdown export, `Changes` diffs, cached fast `git status` + native `Commit & Push` and branch management. Conversation list and chat bubbles automatically display **real-time GitHub PR status pills and detail popups**, alongside `/slash` commands, Tips & Gestures Guide, and MCP/skill health boards.
- **Cross-Device Cursor & Physical Peripherals**: Follow-Me cursor engine intelligently arbitrates active sessions between desktop and mobile. Hardware integration via `integrations/yoooclaw/` enables wearable push-to-talk buttons to inject voice directly into the active session.

### 7. Zero-Knowledge E2EE, Multi-Region Relay Pool & Secure Push
- **Permanent Dedicated Subdomain, Multi-Region E2EE Relay Pool & Zero-Re-Pair SSO**: Connects out-of-the-box to the zero-knowledge multi-VPS E2EE relay pool with zero `cloudflared` dependency (loss-aware multi-sample RTT probing, hysteresis pinning, sleep/wake fast probe, automatic failover), exposing your **permanent subdomain (`https://<8hex>.multigravity.app`) for direct PC Desktop Workbench (non-PWA) access** with central SSO vault & 503 auto-heal across node switches; also supports **[BYO-Relay](docs/self_hosted_relay_guide_en.md)**, **[IPv6 Direct (Dual-Stack / Native HTTPS)](docs/ipv6_direct_guide_en.md)**, LAN Wi-Fi, and Tailscale.
- **Per-Device 4-Language Push, 3-Mode Live Activity Privacy, Lock-Screen Approvals & 5-Bucket Quota Guardian**: Native **iOS APNs, Lock-Screen Quick Approvals & Live Activities** (with 30s routine APNs throttling and **3-mode Live Activity summary privacy: Show All / Hide on Lock / Hide All**) and **Android FCM**, localized **per paired device** in **English / 简体中文 / 繁體中文 / 日本語** (clean English fallback for other locales); supports **push redaction (`MGY_PUSH_REDACT`)**, customizable notification preferences, task stall alerts, distinct high-risk push titles, silent dismissal of desktop-resolved banners, all 5 quota pools, and task-time host idle-sleep prevention.
- **Zero-Knowledge E2EE v2 & Local-First Security**: Implements **E2EE v2** (ECDH P-256 + HKDF-SHA256 + AES-256-GCM with replay & WebSocket sequence protection), Force-E2EE, and strict plaintext rejection over relay routes (`HTTP 426`), with Keychain / EncryptedSharedPreferences storage, sensitive path blacklists, and WebSocket rate limiting.

---

## 🏛️ Architecture Overview

```text
Mobile Clients (iOS / Android / PWA) ──[LAN / Tailscale / Zero-Knowledge E2EE Relay / Cloudflare HTTPS]──▶ mgy Go Gateway ──▶ Antigravity Core (language_server)
```

| Layer | Core Components | Description |
| :--- | :--- | :--- |
| **Mobile Clients** | iOS (SwiftUI) · Android (Compose) · PWA (`web/`) | Complete conversational UI, transparent E2EE transport, voice calls, workflow boards, quota & token audits |
| **Local Gateway (`mgy`)** | Single Go Binary (`cmd/gateway` / `internal/`) | Self-healing instance discovery, E2EE relay/WS/ConnectRPC proxy, FTS5 search, quota & push engine |
| **Remote & Hardware** | Zero-Knowledge Relay (`mgy-relay`) · Cloudflare Tunnel · YoooClaw | Multi-region E2EE relay pool, automatic Cloudflare fallback, concurrent latency probing, wearable hardware voice bridge |

---

## 🛠️ CLI Commands & Configuration

```bash
mgy                  # Start gateway in foreground and print pairing QR code
mgy service install  # Register native auto-start background daemon (Windows Task Scheduler / macOS launchd / Linux systemd)
mgy service status   # Inspect daemon status & logs (supports start / stop / restart / logs -f / uninstall)
mgy update           # Check & self-update mgy gateway (supports specific versions, e.g. mgy update v1.3.0)
mgy pair             # Generate a new pairing QR code (supports -copy / -uri / -hub for a 6-char Hub code)
mgy hub              # Start multi-host Hub (auto-scans LAN mgy hosts; supports -headless)
mgy hub pair <name>  # Pair a discovered LAN mgy host with a 6-char confirmation code
mgy cockpit          # Configure Cockpit reporting service and access token
mgy cloudflare       # Configure Cloudflare tunnel (alias: mgy cf)
mgy list             # List paired devices
mgy clear all        # Revoke all paired devices (or: mgy clear <dev_id>)
mgy help             # Show full command list and startup options
```

- **Default Config Path**: `~/.multigravity/.env` (automatically migrates legacy `~/.antigravity-mobile/`).
- **Core Environment Variables**: `MULTIGRAVITY_PORT` (`58900`), `CF_TUNNEL_ENABLED` (`1`), `APNS_ENABLED` (`1`), `MGY_PREVENT_SLEEP` (`1` task-time idle-sleep guard), `MGY_LANG` (`zh` / `zh-Hant` / `en` / `ja` auto-detect), `MULTIGRAVITY_LOG_LEVEL` (`info`).
- **Advanced Documentation**: Browse the [Documentation Hub](docs/README.md) — including [Self-Hosted Relay (BYO-Relay) Guide](docs/self_hosted_relay_guide_en.md), [IPv6 Direct Guide](docs/ipv6_direct_guide_en.md), [Multi-Host Hub Guide](docs/hub_guide_en.md), [Installation & Operations Guide](docs/installation_and_testing_guide_en.md), [iOS Build Guide](docs/ios_build_guide_en.md), and [language_server RPC Notes](docs/ls_rpc_integration_notes.md).

<details>
<summary>🗑️ Completely Uninstall Gateway & Clean Configurations</summary>

```bash
# macOS / Linux / Git Bash (pinned release tag)
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/uninstall.sh | bash
```

```powershell
# Windows PowerShell (pinned release tag)
irm https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/uninstall.ps1 | iex
```
*(Supports `--keep-config` to preserve configuration or `--keep-cf` to preserve Cloudflare engine)*
</details>

---

## 💻 Building from Source

```bash
make build          # Compile bin/mgy
make run            # Run local test instance
make install-local  # Install binary to ~/.local/bin/mgy
make test           # Run Go unit and integration tests
```

---

## ⚖️ Comparison: Ways to Use Google Antigravity on Mobile

| Capability | Official Remote Control (Web PWA) | Remote Desktop (RDP / RustDesk / VNC) | Third-Party Multi-Agent Wrappers | **Multigravity (Native Local Companion)** |
| :--- | :--- | :--- | :--- | :--- |
| **Native iOS / iPadOS / Android App** | Browser / Web PWA only | Generic screen-streaming viewer | Separate wrapper UI (varies) | **Native SwiftUI (App Store) + Jetpack Compose (Android)** |
| **Preserves Official Local Antigravity Harness** | Yes | Yes (via full desktop GUI) | Replaces or wraps harness / MCP / skills | **Yes — local `mgy` Go gateway talks directly to official Antigravity** |
| **Lock-Screen Approvals & Dynamic Island** | Browser push (limited on iOS) | None (must open screen viewer) | Limited / varies by platform | **Native APNs lock-screen Allow/Deny, Dynamic Island & Live Activities** |
| **5h / Weekly Quota, Cache Hit & Token Audit** | Basic status | Desktop screen only | Often missing Antigravity quota sync | **5-pool 5h/7d gauges, iOS Widgets, 20-week heatmap & cache-drop alerts** |
| **Works on macOS / Linux / Enterprise / GCP Hosts** | Subject to cloud rollout & org policy | Requires open remote desktop host | Depends on provider API / ACP support | **Yes — self-hosted local gateway via LAN, Tailscale, Cloudflare or E2EE relay** |
| **Zero-Knowledge Encryption & Telemetry** | Cloud-hosted session relay | Depends on relay server | Depends on vendor backend | **End-to-end encrypted (`mgy-e2ee-v1`), zero tracking, MIT open-source** |
| **Cost & Offline Preview** | Free (with Google AI plan) | Free / Paid | Free / Subscription | **100% Free & MIT, zero paywalls, built-in offline iOS Demo Mode** |

## ❓ FAQ

- **Is there a native iOS or Android mobile app for Google Antigravity?**  
  Google provides an official web-based Remote Control (PWA) experience for Antigravity. **Multigravity** (`GHSaiMo/antigravity-mobile`) is an independent, MIT open-source **native iOS (App Store) and Android companion app** built specifically for developers who want native mobile performance, lock-screen APNs command approvals, Dynamic Island progress tracking, Home/Lock Screen quota widgets, and full `/swarm` monitoring without pinching a remote desktop screen.
- **How is Multigravity different from `multigravity-pro` or third-party wrappers like T3 Code?**  
  Multigravity is strictly a **mobile & remote companion** (CLI binary `mgy`, official site [multigravity.app](https://multigravity.app/)) for your official local Antigravity IDE/CLI — it is **not** a desktop multi-profile launcher (`multigravity-pro`) and **not** a third-party coding harness. Your official local Antigravity instance executes every model call, skill, MCP server, and `/swarm` worker natively on your own machine.
- **Does Multigravity upload my source code or Google account credentials to a third-party cloud?**  
  No. Multigravity does not extract Google auth tokens or proxy Google APIs. All conversations, diffs, and attachments stay between your phone and the local `mgy` gateway running on your own computer. Remote relay connections enforce end-to-end encryption (`mgy-e2ee-v1`: ECDH P-256 + HKDF-SHA256 + AES-256-GCM; plaintext rejected with HTTP 426). The optional APNs push relay (`push.multigravity.app`) is stateless and stores no database or message logs.
- **Can I try Multigravity before installing the desktop gateway?**  
  Yes. The official [iOS App Store release](https://apps.apple.com/app/id6835508934) includes a zero-config **offline Demo Mode** so you can explore the chat UI, approval cards, `/swarm` Hive topology, Mermaid plan review, and quota/token dashboards immediately before pairing.

---

<a id="telegram-group"></a>
## 💬 Community & Feedback

### ✈️ Telegram Group (Global · EN / JP)

Join our official Telegram group **[t.me/mgyapp](https://t.me/mgyapp)** for bug reports, feature requests, discussions, and release updates — both English and Japanese are welcome!

<a id="wechat-group"></a>
### 💬 WeChat User Group

Scan the QR code below to join the **mgy WeChat User Group** (valid for 7 days; if expired, please open an [Issue](https://github.com/GHSaiMo/antigravity-mobile/issues) to request a refreshed QR code):

<p align="center">
  <img src="images/wechat_group.jpg" alt="mgy WeChat User Group QR Code" width="260" />
</p>

---

<a id="sponsor"></a>
## ☕ Sponsor & Support

**Multigravity** is completely free, open-source, ad-free, and has no paywalls on core features. If it saves you time in your daily workflow, consider buying the author a coffee via WeChat Pay — all sponsorships go directly toward covering ongoing infrastructure costs:

- 🌐 **Multi-region zero-knowledge relay pool (`mgy-relay`)** & VPS bandwidth
- 🔔 **APNs / push notification relay** & website domain hosting
- 🍎 **Apple Developer Program annual membership** (for official iOS App Store & TestFlight distribution)

<p align="center">
  <img src="images/wechat_sponsor.jpg" alt="WeChat Sponsor QR Code" width="240" />
</p>

---

<a id="acknowledgments"></a>
## 🙏 Acknowledgments

Special thanks to the following community contributors for their valuable ideas and feedback:

- **[@tuzkil](https://github.com/tuzkil)**: Contributed design ideas for push notification E2EE and the multi-node aggregation hub (`mgy hub`).

---

## 📄 License

This project is licensed under the [MIT License](LICENSE). Issues and Pull Requests are welcome!
