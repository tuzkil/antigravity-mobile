# Multigravity Hub Enhanced Guide (Reverse WSS Tunnel + Full Multi-Node Aggregation)

> [简体中文](mgy-hub-tunnel.md) &nbsp;|&nbsp; **English** &nbsp;|&nbsp; [日本語](mgy-hub-tunnel_ja.md) &nbsp;|&nbsp; [Fork Overview (ZH)](../README_HUB.md) &nbsp;|&nbsp; [Deploy Templates (`deploy/`)](../deploy/README.md)

This enhanced fork is built directly on top of [**GHSaiMo/antigravity-mobile**](https://github.com/GHSaiMo/antigravity-mobile) (`upstream/main`, `v1.3.0+` baseline `c3ffb91b`, MIT License) using a **high-cohesion, low-intrusion plugin architecture**. It preserves 100% compatibility with upstream standalone `mgy`, LAN `mgy hub` / 6-char pair codes, E2EE relays, and **unmodified official iOS App Store / Android / Web PWA clients**, while adding:

- **Cross-Internet Reverse WSS/`yamux` Tunnels** (zero router port-forwarding, zero VPN, automatic roaming reconnect)
- **Offline Snapshots & Persistent Route Storage** (`[Node·Offline]` sessions/projects + debounced `hub_routes.json`)
- **Multi-Node Same-Path Disambiguation** (`EncodeNodePath` / `DecodeNodePath`)
- **Full Layer-2 Multi-Node Aggregation** (terminals, automations, Sidecar UI, async clone tracking, remote directory browsing, hidden subagent probing & stop)
- **Node Safety Policies & Read/Write Default Split** (`read_only`, `deny_paths`, `-readonly-default`, `-write-default`)
- **Public Tunnel Hardening, Reverse-Proxy Polish & Bug Fixes** (per-IP rate limiting, auth lockout, browser-fingerprint blocking, `node_token` takeover prevention, `MGY_PUSH_REDACT_KEEP_LABEL=1`, and fixes for `/btw` & cross-node `/gateway/slash-commands`)

> [!NOTE]
> **Tested Environments**: The maintainer's daily setup consists solely of **Apple devices (macOS workstations + official iOS / iPadOS client)** with **`mgy-hub` deployed on Linux**. Only this combination has been fully adapted and real-world tested so far. **Windows**, **Linux as a primary development host (running Antigravity node)**, and **Android** have **not been fully tested yet** — please use with caution and feel free to report issues or test feedback!

---

## 1. Architecture Overview

```text
[Unmodified iOS App Store / Android App / Mobile PWA]
                   │  HTTPS / WSS (your own domain; optional MGY_FORCE_E2EE=1)
                   ▼
[Self-Hosted HTTPS Reverse Proxy (Nginx / Caddy)]
                   │  forwards to 127.0.0.1:58900
                   ▼
[Public VPS / Cloud Host: mgy hub -headless]
   ├── Single Auth Entry + Multi-Node Router + Single APNs/FCM Push Gateway
   ├── Outbound Reverse Tunnel wss://<domain>/api/v1/hub/tunnel (TLS + yamux)
   │      ├──► [Workstation A (macOS / Linux / Windows): mgy node -tunnel]
   │      └──► [Roaming Laptop (auto-reconnect across Wi-Fi/hotspot): mgy node -tunnel]
   └── Direct LAN / 6-char Pair Code (coexists cleanly with tunneled nodes)
          └──► [Same-LAN Host: regular mgy]
```

**Zero new third-party dependencies**: reuses `github.com/hashicorp/yamux` and `github.com/gorilla/websocket` already in upstream `go.mod`.

---

## 2. Building from Source

Requires **Go 1.26+**.

```bash
# Current host binary (workstation)
go build -o ./bin/mgy ./cmd/gateway

# Cross-compile for Linux x86_64 (VPS / Debian / Ubuntu / NAS)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ./bin/mgy-linux-amd64 ./cmd/gateway

# Cross-compile for Linux ARM64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ./bin/mgy-linux-arm64 ./cmd/gateway

# Cross-compile for Windows x86_64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o ./bin/mgy-windows-amd64.exe ./cmd/gateway
```

---

## 3. Deploying a Public Headless Hub + Reverse-Tunneled Nodes

Ready-to-use sanitized configuration templates are provided under [`deploy/`](../deploy/README.md).

### Step 1: Start the Headless Hub on Your Public Server

Generate strong random secrets (32+ bytes each):
```bash
openssl rand -hex 32   # MGY_HUB_SECRET
openssl rand -hex 32   # MULTIGRAVITY_ADMIN_TOKEN
```

Copy [`deploy/hub.env.example`](../deploy/hub.env.example) to `/etc/mgy-hub/hub.env` (`chmod 600`):
```env
MGY_HUB_SECRET=<cluster-random-secret>
MULTIGRAVITY_ADMIN_TOKEN=<admin-random-token>
MULTIGRAVITY_DISABLE_QUERY_TOKEN=1
MULTIGRAVITY_ALLOWED_ORIGINS=https://hub.example.com
MULTIGRAVITY_DATA_DIR=/var/lib/mgy-hub
CF_TUNNEL_ENABLED=0
MGY_FORCE_E2EE=1
MGY_PUSH_REDACT=1
MGY_PUSH_REDACT_KEEP_LABEL=1
```

Start the Hub (or manage via [`deploy/systemd/mgy-hub.service`](../deploy/systemd/mgy-hub.service) / [`deploy/docker/docker-compose.yml`](../deploy/docker/docker-compose.yml)):
```bash
set -a && source /etc/mgy-hub/hub.env && set +a
mgy hub -headless -host 127.0.0.1 -port 58900 -no-discovery -name CloudHub
```

### Step 2: Configure HTTPS Reverse Proxy

- **Nginx** ([`deploy/nginx/mgy-hub.conf`](../deploy/nginx/mgy-hub.conf)): enable HTTP/1.1 WebSocket upgrade, `proxy_buffering off`, `proxy_read_timeout 3600s`, and `client_max_body_size 256m` (for v1.3.0 200MB video uploads).
- **Caddy** ([`deploy/caddy/Caddyfile`](../deploy/caddy/Caddyfile)):
  ```caddyfile
  hub.example.com {
      reverse_proxy 127.0.0.1:58900
  }
  ```

### Step 3: Connect Workstations Over Outbound WSS Tunnel

First, mint a short-lived one-time enrollment token on the Hub (avoids distributing the shared cluster secret to workstations):
```bash
mgy hub enroll -name Mac-Work
```

Then run on each macOS / Linux / Windows workstation running Antigravity (public `https://` Hub URLs automatically enable reverse tunnel even without `-tunnel`):

```bash
mgy node -hub https://hub.example.com -enroll <one-time-token> -name Mac-Work -no-discovery
```

- macOS auto-start template: [`deploy/launchd/com.multigravity.mgy-node.plist`](../deploy/launchd/com.multigravity.mgy-node.plist).
- Self-signed test TLS certificates only: pass `-insecure` (or `MGY_HUB_INSECURE=1`). **Never use `-insecure` in production.**
- Upon enrollment, the Hub mints an independent random per-node `node_token` (`mgy_ntok_...`) persisted in `~/.multigravity/hub_node.json` for all subsequent reconnects.

### Step 4: Pair Your Phone & Verify

```bash
mgy hub status   # Verify all tunneled nodes show Online + tunnel connected
mgy pair         # Display one-time QR code for the mobile app
```

---

## 4. Node Safety Policies & Routing Controls

You can attach policies directly at enrollment time (`mgy hub enroll -name Prod-Readonly -readonly -deny "/Users/alice/.ssh,/etc"`), or edit `hub_nodes.json` in the Hub data directory (see [`deploy/hub_nodes.example.json`](../deploy/hub_nodes.example.json)). When editing an existing node, preserve its `base_url`, `transport`, and `token`:

```json
{
  "nodes": [
    {
      "id": "prod-server",
      "name": "Prod-Readonly",
      "base_url": "http://prod-server.tunnel.mgy.local",
      "transport": "tunnel",
      "read_only": true,
      "deny_paths": ["/Users/alice/.ssh", "/etc"],
      "enabled": true
    }
  ]
}
```

- **Default Target Split**:
  - `-readonly-default <node>` (`MGY_HUB_READONLY_DEFAULT`): default node for unscoped read-only endpoints.
  - `-write-default <node>` (`MGY_HUB_WRITE_DEFAULT`): default node for unscoped write/creation endpoints (never selects a `read_only` node).
- **Per-Node Independent Tokens & Credential Isolation**: Each onboarded node receives a CSPRNG random `node_token` (`mgy_ntok_...`) independent of `MGY_HUB_SECRET`; legacy derived tokens rotate automatically on reconnect. If upgrading from `v1.3.0-hub.1` or suspecting shared-secret exposure, rotate `MGY_HUB_SECRET`, run `mgy hub revoke-legacy` (or `-all`), set `MGY_HUB_DISABLE_LEGACY_TOKENS=1`, and re-enroll workstations via `mgy hub enroll -id <node_id>`. Node tokens on the Hub are strictly restricted to `/api/v1/hub/internal/event` (never accepted as mobile client credentials), and cross-node event claims cannot hijack another node's cascade routes. Public reverse-proxy endpoints reject 6-char join codes by default. If you wipe `hub_node.json` on a rebuilt machine, run `mgy hub remove <node_id>` on the Hub and re-enroll.

---

## 5. Security Hardening Summary

- **`HandleTunnel` (`/api/v1/hub/tunnel`)**: per-IP rate limiting (`30/min`), failed-auth lockout (`429` + `Retry-After`), browser `Origin` & `Sec-Fetch-*` rejection (`403`), `4 MiB` WebSocket read cap, per-node random `node_token` anti-takeover (`409`), disabled-node blocking (`403`), and rejection of 6-char join codes over public reverse proxies.
- **`handleNodeRegister` (`/api/v1/hub/register`)**: retains upstream `registerRL` rate limiting and LAN restrictions for LAN nodes, permitting public reverse-proxy registration **only** after strict enrollment/secret authentication when `transport == "tunnel"`, and merges pre-seeded and ticket `deny_paths` / `read_only` identically to tunnel registration.
- **Two-Layer `deny_paths` Enforcement & Terminal Isolation Boundary**: enforced both on the Hub (request validation + online/offline project & search response filtering) and directly inside the target Node's file walker, code/file search, `@` mentions, directory browser/mkdir, project clone, artifact snapshots, archive readers, and Git/Worktree operations (`status`, `commit`, full-history `push`, `checkout`, `discard`, `worktree`, including symlink & `/` root checks). Note: `deny_paths` operates at the gateway/Hub API layer; interactive shells (`/gateway/terminal/*`) on writable nodes inherit the host OS user's permissions, so sensitive hosts should set `read_only: true` or run under a dedicated least-privilege OS user / container.
- **E2EE Enforcement**: setting `MGY_FORCE_E2EE=1` protects all client traffic while keeping `/api/v1/hub/{register,tunnel,internal/event}` operational.
- **Recommended Production Hygiene**: bind Hub to `127.0.0.1:58900` behind TLS, enable `MULTIGRAVITY_DISABLE_QUERY_TOKEN=1` and `MGY_HUB_DISABLE_LEGACY_TOKENS=1`, store `hub.env` outside the repo/Docker build context (`chmod 600`), onboard workstations via `mgy hub enroll` (never distribute `MGY_HUB_SECRET` in launchd/systemd workstation templates), and apply `read_only` / `deny_paths` to sensitive hosts.

---

## 6. Key Bug Fixes Included (vs Upstream `c3ffb91b`)

1. **Synthetic Slash Command Enum & `/btw` Attachments/Context**: Fixed `"COMMAND_TYPE_SYSTEM"` → `"SLASH_COMMAND_TYPE_SYSTEM"` in `internal/proxy/slash_commands.go`; added `/btw` support for images, files, `@` context items, and multi-slash handling across Go proxy, iOS (`ChatView+Actions.swift`), and Android (`ChatScreen.kt`, including missing `selectedContextItems` check on the main composer).
2. **Fail-Closed Cascade Routing & Tunnel Probe Timeout**: Explicit `cascadeId`/`parentCascadeId`/`taskId` requests no longer fall back silently to a default node on index miss (`404`/`403`/`503` instead); tunnel-connected nodes use `>=5s` probe timeouts for hidden subagents.
3. **`/btw` Multi-Node Completeness**: Added attachment replication on `/gateway/btw/reply`, bulk `cascadeIndex` backfill on `/gateway/btw/list`, and local-node response inspection when Hub hosts the parent conversation.
4. **Cross-Node `/gateway/slash-commands`**: Added to read-only Hub routes with per-device active conversation focus tracking and `[NodeName]`-annotated multi-node fallback, eliminating cross-node `400 unknown slash command` errors without modifying the App Store app.

---

## 7. Keeping Up with Upstream Releases & Verification

```bash
# Sync with upstream releases cleanly
git fetch upstream --tags --force
git rebase upstream/main

# Verify code quality, race-free tests, and cross-compilation
go vet ./...
go test -race -count=1 ./...
go build -o /dev/null ./cmd/gateway ./cmd/relay
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/gateway ./cmd/relay
```
