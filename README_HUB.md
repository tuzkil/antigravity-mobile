# Multigravity Hub Enhanced（`mgy-hub` 增强版）

> **简体中文** &nbsp;|&nbsp; [完整部署与运维手册 (ZH)](docs/mgy-hub-tunnel.md) &nbsp;|&nbsp; [Complete Guide (EN)](docs/mgy-hub-tunnel_en.md) &nbsp;|&nbsp; [日本語ガイド (JA)](docs/mgy-hub-tunnel_ja.md) &nbsp;|&nbsp; [部署模板 (`deploy/`)](deploy/README.md) &nbsp;|&nbsp; [项目主页 README](README.md)

本项目是基于开源项目 [**GHSaiMo/antigravity-mobile (Multigravity / `mgy`)**](https://github.com/GHSaiMo/antigravity-mobile)（MIT License，`v1.3.0+` 基线）构建的 **多机聚合中枢增强旁支（Fork）**。

在不改动上游单机 `mgy` 体验、不引入任何新第三方依赖、且**完全兼容未改动的 App Store iOS 客户端 / Android 客户端 / Web PWA** 的前提下，采用**高内聚、低侵入的插件化架构**，为 `mgy hub` 补齐**跨公网 WSS/`yamux` 反向隧道**、**多机全功能聚合**、**节点只读与路径安全策略**、**离线快照**，并同步修复了多机场景下的 `/btw` 与跨机斜杠命令问题。

> [!NOTE]
> **已测环境说明**：作者日常设备均为 **Apple 全家桶（macOS 工作站 + iOS / iPadOS 官方客户端）**，并将 **`mgy-hub` 部署在 Linux 环境中**。目前仅针对该组合进行了完整适配与实机验证；**Windows**、**作为主力开发机的 Linux（运行 Antigravity 节点）** 以及 **Android 端** 均**未经过完整实机测试**，请谨慎使用，也欢迎提交测试反馈与 Issue。

---

## 为什么需要本增强旁支？（与上游原生 `mgy hub` 对比）

| 能力维度 | 上游原生 `mgy hub`（`v1.3.0+`） | 本增强版旁支（`mgy-hub` Enhanced） |
| :--- | :--- | :--- |
| **多机联网方式** | 仅限同一局域网直连 | 局域网直连 + **跨公网 WSS/`yamux` 反向隧道**（穿透 NAT，免开路由器端口、免 VPN，笔记本切 Wi-Fi/热点自动重连） |
| **公网访问架构** | 默认依赖官方 E2EE 中继子域 | 完整支持 **自有域名 + 自建 HTTPS 反代**（Nginx / Caddy 等），完全自主可控，也兼容上游 `MGY_FORCE_E2EE=1` |
| **节点离线体验** | 节点休眠/断网后列表消失 | 保留 **`[节点名·离线]` 历史会话与项目快照** + `hub_routes.json` 防抖持久化，重启不丢路由 |
| **多机同名项目** | 相同本地路径易混淆 | 自动同路径消歧编解码（`EncodeNodePath` / `DecodeNodePath`），多台电脑同名仓库互不冲突 |
| **全功能多机聚合** | 会话、项目、搜索、后台任务、文件/附件、权限、AI Assist | **额外完整支持**：多机终端与流、多机定时任务（Automations）、Sidecar 插件 UI、异步克隆追踪、远程目录浏览/创建、隐藏子代理探测与停止 |
| **节点安全与读写隔离** | 局域网白名单 + 限流 | **额外支持**：单节点 `read_only` 只读保护、`deny_paths` 敏感目录黑名单、`-readonly-default` / `-write-default` 读写默认分离、脱敏推送可选保留机器标签（`MGY_PUSH_REDACT_KEEP_LABEL=1`） |
| **公网隧道防护** | 无反向隧道端点 | 独立 per-IP 限流（30 次/分）、鉴权失败锁定、浏览器指纹拦截（403）、`node_token` 防节点抢占（409）、4 MiB WS 帧上限 |
| **`/btw` 与跨机斜杠命令** | 多机技能易报 400、`/btw` 部分边界报错 | **已全部修复**：按设备焦点会话精准路由 `/gateway/slash-commands`（无焦点时多机聚合标注）、修复 `/btw` & `/workflow` 合成枚举名、补全 `/btw` 附件/索引/带引用发送与 fail-closed 路由 |
| **上游同步成本** | — | 核心增量全部隔离在独立文件，上游文件仅留极少 Hook，后续 `git rebase upstream/main` 极低冲突 |

---

## 典型部署拓扑

```text
[未改动的 iOS App Store / Android App / 手机浏览器 PWA]
                 │  HTTPS / WSS（直连自有域名，可选 MGY_FORCE_E2EE=1）
                 ▼
[自建 HTTPS 反向代理（Nginx / Caddy）]
                 │  反代至本机 127.0.0.1:58900
                 ▼
[公网 VPS / 云服务器：mgy hub -headless]（统一鉴权 + 多机聚合 + 推送出口）
       ├── wss://<你的域名>/api/v1/hub/tunnel（出站 WSS/yamux 反向隧道）──► [公司 Mac: mgy node -tunnel]
       ├── wss://<你的域名>/api/v1/hub/tunnel（出站 WSS/yamux 反向隧道）──► [家里电脑 / 漫游笔记本: mgy node -tunnel]
       └── 局域网直连 / 6 位确认码热配对 ──────────────────────────────────► [同网段主机: 普通 mgy]
```

---

## 5 分钟极速开始

> 详细配置、Docker / systemd / macOS `launchd`、节点策略与排错指南请直接查看 **[docs/mgy-hub-tunnel.md](docs/mgy-hub-tunnel.md)**（English: **[docs/mgy-hub-tunnel_en.md](docs/mgy-hub-tunnel_en.md)**）。

### 1. 一键安装增强版 `mgy`（推荐）或源码编译

```bash
# macOS / Linux / Git Bash（国内镜像加速）
curl -fsSL https://ghfast.top/https://raw.githubusercontent.com/tuzkil/antigravity-mobile/mgy-hub-enhanced/scripts/install.sh | bash

# macOS / Linux / Git Bash（GitHub 直连）
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/mgy-hub-enhanced/scripts/install.sh | bash
```

```powershell
# Windows PowerShell（国内镜像加速）
irm https://ghfast.top/https://raw.githubusercontent.com/tuzkil/antigravity-mobile/mgy-hub-enhanced/scripts/install.ps1 | iex
```

如需自行源码编译（需 Go 1.26+）：
```bash
# 编译当前本机二进制（用于工作站）
go build -o ./mgy ./cmd/gateway

# 交叉编译 Linux x86_64 二进制（用于公网 VPS / Debian / Ubuntu）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ./mgy-linux-amd64 ./cmd/gateway

# 如需 Linux ARM64（如树莓派 / ARM 云服务器）
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ./mgy-linux-arm64 ./cmd/gateway
```

### 2. 在公网服务器启动无头 Hub

生成高强度集群密钥（32 字节以上随机串）：
```bash
openssl rand -hex 32
```

参考 [deploy/hub.env.example](deploy/hub.env.example) 配置环境变量并启动：
```bash
export MGY_HUB_SECRET="<上一步生成的随机密钥>"
export MULTIGRAVITY_ADMIN_TOKEN="<另生成一个管理员随机密钥>"
export MULTIGRAVITY_DISABLE_QUERY_TOKEN=1
export MULTIGRAVITY_ALLOWED_ORIGINS="https://hub.example.com"
export CF_TUNNEL_ENABLED=0               # 使用自有域名反代时关闭外部穿透
export MGY_FORCE_E2EE=1                  # 可选：公网强制客户端走 E2EE
export MGY_PUSH_REDACT=1                 # 可选：推送内容脱敏
export MGY_PUSH_REDACT_KEEP_LABEL=1      # 可选：脱敏时保留 [机器名] 标签

./mgy-linux-amd64 hub -headless -host 127.0.0.1 -port 58900 -no-discovery -name CloudHub
```

接着在服务器配置 HTTPS 反代（务必开启 WebSocket 升级与长超时），开箱模板见：
- Nginx：[deploy/nginx/mgy-hub.conf](deploy/nginx/mgy-hub.conf)
- Caddy：[deploy/caddy/Caddyfile](deploy/caddy/Caddyfile)
- Systemd 后台服务：[deploy/systemd/mgy-hub.service](deploy/systemd/mgy-hub.service)
- Docker Compose：[deploy/docker/docker-compose.yml](deploy/docker/docker-compose.yml)

### 3. 在各台工作站启动 Node 并打通反向隧道

在你的 macOS / Linux / Windows 开发机上（确保本机已打开 Antigravity）：

```bash
export MGY_HUB_SECRET="<与 Hub 完全一致的集群密钥>"

./mgy node -hub https://hub.example.com -tunnel -name Mac-Work -no-discovery
```

### 4. 手机扫码配对 & 验证集群

在公网 Hub 服务器上生成配对二维码或查看节点在线状态：

```bash
./mgy-linux-amd64 pair
./mgy-linux-amd64 hub status
```

打开手机官方 **Multigravity** App 扫描配对即可同屏管理所有电脑！

---

## 文档与模板索引

| 路径 | 说明 |
| :--- | :--- |
| [docs/mgy-hub-tunnel.md](docs/mgy-hub-tunnel.md) | 完整中文指南：架构、部署、反代、安全策略、环境变量全表、FAQ、上游同步与拆 PR |
| [docs/mgy-hub-tunnel_en.md](docs/mgy-hub-tunnel_en.md) | Complete English documentation for deployment, security policies, CLI/env reference & troubleshooting |
| [docs/mgy-hub-tunnel_ja.md](docs/mgy-hub-tunnel_ja.md) | 日本語完全ガイド：構成・デプロイ・セキュリティ・バグ修正・上流追従 |
| [deploy/README.md](deploy/README.md) | 开箱即用的脱敏部署模板（Nginx / Caddy / systemd / macOS launchd / Docker / 环境变量与节点策略示例） |
| [docs/hub_guide.md](docs/hub_guide.md) | 上游原版局域网 6 位确认码热配对指南（本旁支完全兼容） |
| [README.md](README.md) | 项目主页（一键安装、对比一览与客户端完整界面展示） |

---

## 如何持续跟进上游 `mgy` 新版本

本旁支将约 95% 的增强代码隔离在独立文件中（`internal/hub/tunnel.go`、`internal/hub/extensions.go`、`internal/hub/e2e/` 等），跟进上游非常简单：

```bash
git remote add upstream https://github.com/GHSaiMo/antigravity-mobile.git
git fetch upstream --tags --force
git rebase upstream/main
go test -race ./...
```

---

## 致谢与开源协议

- 衷心感谢原作者 [**@GHSaiMo**](https://github.com/GHSaiMo) 开源 [**Multigravity (`antigravity-mobile`)**](https://github.com/GHSaiMo/antigravity-mobile) 这一优秀项目。
- 本旁支延续上游 [**MIT License**](LICENSE)，可自由使用、修改与二次分发；所有示例代码与部署配置均已彻底脱敏，不含任何个人密钥、域名或私有数据。
