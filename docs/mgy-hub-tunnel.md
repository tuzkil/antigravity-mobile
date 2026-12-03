# Multigravity Hub 增强版完整使用与部署手册（反向隧道 + 多机全功能聚合）

> **简体中文** &nbsp;|&nbsp; [English Version](mgy-hub-tunnel_en.md) &nbsp;|&nbsp; [日本語](mgy-hub-tunnel_ja.md) &nbsp;|&nbsp; [开源旁支总览](../README_HUB.md) &nbsp;|&nbsp; [部署模板 (`deploy/`)](../deploy/README.md)

本增强版直接基于上游 [**GHSaiMo/antigravity-mobile**](https://github.com/GHSaiMo/antigravity-mobile) `upstream/main`（`v1.3.0+` 基线 `c3ffb91b`）采用**高内聚、低侵入的插件化架构**构建：在不改变上游 `mgy` 单机模式、E2EE 中继、局域网 `mgy hub / mgy node` 6 位确认码热配对及任何既有单测的前提下，补充**跨公网 WSS/`yamux` 反向隧道**、**多机全功能聚合**、**节点只读/路径安全策略**、**离线快照与路由持久化**，并修复了多机场景下的 `/btw` 与跨机斜杠命令问题。

> [!NOTE]
> **已测环境说明**：作者日常使用设备均为 **Apple 全家桶（macOS 工作站 + iOS / iPadOS 官方客户端）**，`mgy-hub` 部署在 **Linux** 环境中。目前仅针对此场景做了完整适配与实测；**Windows**、**主力开发机 Linux（运行 Antigravity 节点）** 与 **Android 端** 均**未经过完整实机测试**，请谨慎评估使用，也非常欢迎社区测试反馈！

---

## 目录

1. [架构与拓扑总览](#一架构与拓扑总览)
2. [相较原版的增强能力与修复清单](#二相较原版的增强能力与修复清单)
3. [从源码编译（含交叉编译）](#三从源码编译含交叉编译)
4. [公网无头 Hub + 多机反向隧道部署指南](#四公网无头-hub--多机反向隧道部署指南)
5. [节点权限策略、读写分离与运维管理](#五节点权限策略读写分离与运维管理)
6. [安全模型与公网防护最佳实践](#六安全模型与公网防护最佳实践)
7. [CLI 参数与环境变量完整速查](#七cli-参数与环境变量完整速查)
8. [常见问题排查（FAQ）](#八常见问题排查faq)
9. [插件化文件清单、上游同步与 PR 拆分](#九插件化文件清单上游同步与-pr-拆分)
10. [测试与构建验证](#十测试与构建验证)

---

## 一、架构与拓扑总览

```text
[iOS App Store 官方客户端 / Android 客户端 / Web PWA（零修改）]
                   │  标准 HTTPS / WSS（自有域名，可选 MGY_FORCE_E2EE=1）
                   ▼
[自建 HTTPS 反向代理（Nginx / Caddy / 其他 WAF）]
                   │  反代转发至 127.0.0.1:58900
                   ▼
[公网 VPS / 云服务器：mgy hub -headless]
   ├── 唯一对外鉴权点 + 多机聚合路由 + 唯一 APNs/FCM 推送源
   ├── 出站反向隧道 wss://<域名>/api/v1/hub/tunnel（TLS + yamux 多路复用）
   │      ├──► [工作站 A（macOS / Linux / Windows）：mgy node -tunnel]
   │      └──► [漫游笔记本（Wi-Fi / 热点自动重连）：mgy node -tunnel]
   └── 局域网直连（同网段节点可继续用 6 位确认码热配对或静态地址）
          └──► [同局域网主机：普通 mgy]
```

**设计原则**：
- **零新增第三方依赖**：完全复用上游 `go.mod` 中已有的 `github.com/hashicorp/yamux` 与 `github.com/gorilla/websocket`。
- **约 95% 增量代码独立文件隔离**：核心逻辑集中在独立文件，上游文件仅含极少挂载钩子，方便长期 `git rebase upstream/main`。
- **零客户端改造**：App Store 官方 iOS 客户端、官方 Android APK 与浏览器 PWA 均可直接扫码连接使用。

---

## 二、相较原版的增强能力与修复清单

### 1. 6 项核心独特性
1. **跨公网 WSS/`yamux` 反向隧道**（[internal/hub/tunnel.go](../internal/hub/tunnel.go)）
   - 工作站主动发起出站 `wss://<域名>/api/v1/hub/tunnel`，NAT 后无需端口映射、无需 VPN/组网工具、切换 Wi-Fi/热点自动指数退避重连。
   - 虚拟主机路由 `*.tunnel.mgy.local` 无缝复用到 HTTP 与 WebSocket 桥接链路。
2. **离线快照 + 路由持久化**（[internal/hub/extensions.go](../internal/hub/extensions.go)）
   - 节点离线或笔记本合盖时，手机端继续显示 `[节点名·离线]` 历史会话和项目卡片。
   - 会话、终端、定时任务、Sidecar 路由索引防抖持久化至 `hub_routes.json`（权限 `0600`），Hub 重启秒级恢复。
3. **多机同路径消歧编解码**
   - `EncodeNodePath` / `DecodeNodePath` 区分不同机器上的相同本地路径（如两台电脑都有 `/Users/dev/my-repo`），并保持类 Unix/Windows 路径格式合法，不干扰移动端平台识别。
4. **Layer-2 全功能多机聚合**
   - 完整聚合与路由：多机终端（`/gateway/terminals`、`/gateway/terminal/*`）、多机定时任务（`/gateway/automations*`）、Sidecar UI（`/gateway/sidecar-ui/*`）、项目创建与异步 GitHub 克隆进度追踪（1 小时 TTL）、远程目录浏览/新建（`/gateway/fs/*`）、隐藏子代理探测与停止（`/gateway/subagent/stop`）。
5. **节点安全策略与读写默认分离**
   - 单节点支持配置 `read_only: true`（禁止创建/写操作）与 `deny_paths`（阻断敏感路径访问，如 `~/.ssh`、`/etc`），热重注册不会覆盖运维配置。
   - 支持 `-readonly-default` 与 `-write-default` 拆分只读查询与新建/写入的默认目标节点。
6. **自建反代打磨与脱敏标签保留**
   - 规范化反代默认端口 `:80`/`:443`、支持运行时动态 `MULTIGRAVITY_ALLOWED_ORIGINS` / `ALLOWED_ORIGINS`、双向透传 `Sec-WebSocket-Protocol` 与 `Accept-Language`、清洗反代头。
   - 默认严格遵守上游 `MGY_PUSH_REDACT=1` 全量脱敏；仅当显式开启 `MGY_PUSH_REDACT_KEEP_LABEL=1` 时，在脱敏正文的同时保留多机来源机器名标签。

### 2. 上游 `v1.3.0+` 全路由多机适配与 5 项共同 Bug 修复
- **全面适配 `v1.3.0+` 新特性**：6 位确认码热配对（`/gateway/hub/pair/{start,confirm}`）、`/gateway/self/*`、AI Assist（`/gateway/ai-assist/{prefs,models,translate}`）、单会话权限（`/gateway/cascade/permissions`）、工作流模板、Launchpad 快捷入口、模型偏好、诊断日志、`/gateway/worktree/pr`、`/gateway/artifacts/snapshots`、`/gateway/cascade/proceed/dismiss`、`GetCascadeTrajectorySteps` 等。
- **修复 5 项与上游原生共同存在的 Bug**：
  1. 修正 [internal/proxy/slash_commands.go](../internal/proxy/slash_commands.go) 中合成 `workflow` / `btw` 枚举名（`"COMMAND_TYPE_SYSTEM"` → `"SLASH_COMMAND_TYPE_SYSTEM"`），完善 Go 后端及仓库内 iOS/Android 源码对 `/btw` 附带图片/文件/`@`引用/多斜杠命令的处理。
  2. 补齐 Android 主输入栏 `/btw` 的 `selectedContextItems.isEmpty()` 校验，避免附带 `@` 引用时丢失上下文。
  3. 明确携带 `cascadeId`/`parentCascadeId`/`taskId` 却未命中索引时严格 fail-closed（返回 `404`/`403`/`503`），不再静默错转默认节点；隧道节点子代理探测超时自动放宽至 `>=5s`。
  4. 补齐 `/gateway/btw/reply` 跨节点附件复制、`/gateway/btw/list` 批量回填 `cascadeIndex`，以及 Hub 本机父会话发起 `/btw` 的索引记录。
  5. `/gateway/slash-commands` 纳入只读白名单，实现按设备当前活跃焦点会话路由 + 无焦点时多机聚合带 `[节点名]` 标注，**零客户端改动即可解决跨机技能 400 报错**。

---

## 三、从源码编译（含交叉编译）

要求：**Go 1.26+**（见 `go.mod`）。

```bash
# 1. 编译本机可执行文件（macOS / Linux / Windows）
go build -o ./bin/mgy ./cmd/gateway

# 2. 交叉编译 Linux x86_64（常见 VPS / Debian / Ubuntu / NAS）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ./bin/mgy-linux-amd64 ./cmd/gateway

# 3. 交叉编译 Linux ARM64（树莓派 / ARM 云主机 / Apple Silicon Linux VM）
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ./bin/mgy-linux-arm64 ./cmd/gateway

# 4. 交叉编译 Windows x86_64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o ./bin/mgy-windows-amd64.exe ./cmd/gateway
```

---

## 四、公网无头 Hub + 多机反向隧道部署指南

> 所有配置文件模板均在 [`deploy/`](../deploy/README.md) 目录中，可直接复制修改。

### 场景假设
- **公网中枢 Hub**：一台带公网 IP 和域名的 Linux 服务器（示例域名 `hub.example.com`），前面挂 Nginx 或 Caddy 提供 HTTPS。
- **内网工作站 Nodes**：多台位于家庭或公司 NAT 后的电脑（如 `Mac-Work`、`Home-PC`），无需公网 IP。

### 第一步：在公网服务器部署无头 Hub

1. 将编译好的 `mgy-linux-amd64` 放到服务器（例如 `/usr/local/bin/mgy`，`chmod +x`）。
2. 生成高强度随机密钥（**至少 32 字节，切勿使用简单密码**）：
   ```bash
   openssl rand -hex 32   # 用作 MGY_HUB_SECRET
   openssl rand -hex 32   # 用作 MULTIGRAVITY_ADMIN_TOKEN
   ```
3. 复制 [`deploy/hub.env.example`](../deploy/hub.env.example) 为 `/etc/mgy-hub/hub.env` 并锁定权限 `chmod 600`：
   ```env
   MGY_HUB_SECRET=<粘贴集群随机密钥>
   MULTIGRAVITY_ADMIN_TOKEN=<粘贴管理员随机密钥>
   MULTIGRAVITY_DISABLE_QUERY_TOKEN=1
   MULTIGRAVITY_ALLOWED_ORIGINS=https://hub.example.com
   MULTIGRAVITY_DATA_DIR=/var/lib/mgy-hub
   CF_TUNNEL_ENABLED=0
   MGY_FORCE_E2EE=1
   MGY_PUSH_REDACT=1
   MGY_PUSH_REDACT_KEEP_LABEL=1
   ```
4. 手动试跑或使用 [`deploy/systemd/mgy-hub.service`](../deploy/systemd/mgy-hub.service) 托管后台运行：
   ```bash
   # 手动测试启动
   set -a && source /etc/mgy-hub/hub.env && set +a
   mgy hub -headless -host 127.0.0.1 -port 58900 -no-discovery -name CloudHub

   # 或使用 systemd（详见 deploy/README.md）
   sudo systemctl enable --now mgy-hub
   ```
   > 也支持 Docker Compose 一键部署，见 [`deploy/docker/docker-compose.yml`](../deploy/docker/docker-compose.yml)。

### 第二步：配置 HTTPS 反向代理

公网入口必须使用正规 TLS 证书（HTTPS / WSS），并确保**透传 WebSocket 升级头**、**关闭代理缓冲**、**拉长读取超时**、**放宽请求体上限至 256MB**（适配 `v1.3.0` 视频上传）。

- **Nginx**：直接参考 [`deploy/nginx/mgy-hub.conf`](../deploy/nginx/mgy-hub.conf)，核心片段如下：
  ```nginx
  client_max_body_size 256m;

  location / {
      proxy_pass http://127.0.0.1:58900;
      proxy_http_version 1.1;
      proxy_set_header Host $host;
      proxy_set_header Upgrade $http_upgrade;
      proxy_set_header Connection "upgrade";
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Proto $scheme;
      proxy_buffering off;
      proxy_read_timeout 3600s;
      proxy_send_timeout 3600s;
  }
  ```
- **Caddy**（自动申请续期 Let's Encrypt 证书，最简方案）：直接参考 [`deploy/caddy/Caddyfile`](../deploy/caddy/Caddyfile)：
  ```caddyfile
  hub.example.com {
      reverse_proxy 127.0.0.1:58900
  }
  ```

### 第三步：在各工作站签发一次性入网令牌并接入隧道

先在公网 Hub 服务器上签发短时、一次性入网令牌（避免向各工作站分发集群共享密钥 `MGY_HUB_SECRET`）：

```bash
mgy hub enroll -name Mac-Work
```

再在每台装有 Antigravity 的电脑上执行接入（直连 `https://` 或 `wss://` 公网地址且未指定内网广播地址时会自动启用反向隧道）：

```bash
# 推荐：使用一次性入网令牌 + 关闭局域网广播
mgy node -hub https://hub.example.com -enroll <一次性入网令牌> -name Mac-Work -no-discovery
```

- macOS 开机自启模板见 [`deploy/launchd/com.multigravity.mgy-node.plist`](../deploy/launchd/com.multigravity.mgy-node.plist)（先用一次性令牌完成首次接入落盘 `hub_node.json`，再加载自启服务，无需在 plist 写入 `MGY_HUB_SECRET`）。
- 若仅在测试环境使用自签 HTTPS 证书，可临时加 `-insecure`（或 `MGY_HUB_INSECURE=1`）；**公网生产环境严禁开启 `-insecure`**。
- 首次成功接入后，Hub 会为节点签发独立高熵随机 `node_token`（`mgy_ntok_...`）并持久化至 `~/.multigravity/hub_node.json`，后续重连自动复用该凭证；切换目标 Hub 时会自动清空旧 Hub 凭据要求重新配对。

### 第四步：手机配对与验收

1. 在公网 Hub 服务器查看已连上的节点与隧道状态：
   ```bash
   mgy hub status
   ```
   确认目标节点显示在线且传输方式为 `tunnel`（已连接）。
2. 在 Hub 服务器生成一次性配对二维码：
   ```bash
   mgy pair
   ```
3. 打开手机 App Store 版 **Multigravity**（或 Android App / 手机浏览器），手动填写或扫码配对 `https://hub.example.com`，即可在单一界面看到所有机器的 `[Mac-Work]`、`[Home-PC]` 会话与项目。

> **局域网混合模式**：与 Hub 处于同一局域网的机器，既可以走 `-tunnel`，也可以直接运行普通 `mgy` 并使用上游原生的 6 位确认码热配对（`mgy hub pair <节点名或IP>`），两者完全共存。

---

## 五、节点权限策略、读写分离与运维管理

### 1. 配置节点只读与敏感路径黑名单
方式 A（推荐，最省心）：在签发一次性入网令牌时直接附加策略，无需手改 JSON：
```bash
mgy hub enroll -name Prod-Readonly -readonly -deny "/Users/alice/.ssh,/home/deploy/.aws,/etc"
```

方式 B：编辑 Hub 数据目录下的 `hub_nodes.json`（默认 `~/.multigravity/hub_nodes.json`，或 `$MULTIGRAVITY_DATA_DIR/hub_nodes.json`），示例见 [`deploy/hub_nodes.example.json`](../deploy/hub_nodes.example.json)。**对已注册节点追加策略时，请务必保留其原有的 `base_url`、`transport` 与 `token` 字段**：

```json
{
  "nodes": [
    {
      "id": "prod-server",
      "name": "Prod-Readonly",
      "base_url": "http://prod-server.tunnel.mgy.local",
      "transport": "tunnel",
      "read_only": true,
      "deny_paths": [
        "/Users/alice/.ssh",
        "/home/deploy/.aws",
        "/etc"
      ],
      "enabled": true
    }
  ]
}
```

- **`read_only: true`**：禁止在该节点上创建新会话/目录/终端、发起会写回会话的语音通话（`/voice/ws`）、发送变更请求、执行 Git 写入、修改权限等写操作；查看会话、Git 状态/分支、代码/文件搜索、只读终端输出流等查询可正常使用。
- **`deny_paths`**：在 Hub 层与节点本机遍历/搜索层双重拦截文件读取、文档快照、归档读取、目录浏览/新建、项目列表与克隆、工作区搜索、`@` 引用扫描与 Git/Worktree（`status`/`commit`/`push` 全历史/`checkout`/`discard`/`worktree`）对受限目录及其子目录（含符号链接目标与根路径 `/`）的访问。
- **交互式终端安全边界**：`deny_paths` 作用于网关与 Hub 的 API 层；若对可写节点开放交互式终端（`/gateway/terminal/*`），终端内执行命令将继承该节点的操作系统用户权限。对需要严格文件隔离的敏感主机，请配置 `read_only: true`，或以最小权限专用 OS 用户 / 容器运行节点。
- **配置加载校验与热重注册安全**：`hub_nodes.json` 出现 JSON 语法错误或无效 LAN 记录时 Hub 启动会直接报错而不会静默丢弃策略；已注册节点携带新签发的一次性入网令牌重新接入时，Hub 会优先校验并合并更严格的新策略同时轮换独立随机 `node_token`。

### 2. 读写默认分离
当请求不带具体会话或节点上下文时（如查全局配额、拉取模型列表 vs 新建未指定项目的对话）：
- `-readonly-default <node>`（环境变量 `MGY_HUB_READONLY_DEFAULT`）：指定只读全局请求的默认节点（例如常驻在线节点）。
- `-write-default <node>`（环境变量 `MGY_HUB_WRITE_DEFAULT`）：指定无上下文写入/创建操作的默认节点（自动跳过 `read_only: true` 节点）。

### 3. 节点独立随机 `node_token`、一次性入网与身份隔离
- **每节点独立随机 `node_token`**：Hub 为每个通过 `/api/v1/hub/tunnel` 或 `/api/v1/hub/register` 接入的节点签发高熵随机令牌（`mgy_ntok_...`），不再与集群 `MGY_HUB_SECRET` 绑定；老版本基于 `MGY_HUB_SECRET` 派生的 `mgy_node_...` 令牌在重连时会自动平滑轮换为随机令牌。
- **一次性短时入网令牌（推荐）**：在公网多机环境建议用 `mgy hub enroll` 签发 15 分钟有效、用完即毁的 `mgy_enroll_...` 令牌接入新工作站，无需在工作站落盘集群密钥；公网反代入口默认禁止 6 位 `JoinCode` 入网。
- **严格身份隔离**：节点自己的 `node_token` 在 Hub 上仅能访问 `/api/v1/hub/internal/event`（且强校验 `node_id` 一致），绝不可充当手机客户端凭据读取其他节点。
- **老集群彻底撤销旧派生令牌**：若从 `v1.3.0-hub.1` 升级且怀疑旧 `MGY_HUB_SECRET` 曾经外泄，请先更换新的 `MGY_HUB_SECRET`、在 Hub 上执行 `mgy hub revoke-legacy`（可加 `-all` 撤销全部节点令牌，保留节点 `read_only`/`deny_paths` 策略），并在 `hub.env` 中设置 `MGY_HUB_DISABLE_LEGACY_TOKENS=1`，随后用 `mgy hub enroll -id <node_id>` 逐台重新登记工作站（工作站端也支持 `-id <node_id>` 显式指定 ID）。
- 如果某台电脑重装系统或手动清空了 `hub_node.json`，想继续沿用旧 `node_id`，请先在 Hub 侧移除旧节点记录（`mgy hub remove <node_id>`），再重新签发一次性令牌接入。

### 4. 常用运维命令
```bash
mgy hub status                 # 查看集群状态、节点在线情况与隧道状态
mgy hub scan                   # 主动扫描同局域网普通 mgy 设备
mgy hub pair <目标>            # 局域网 6 位确认码热配对
mgy hub enroll [-id ID]        # 签发短时一次性入网令牌
mgy hub revoke-legacy [-all]   # 吊销旧版派生令牌并保留节点权限策略
mgy hub filter <节点名|all>    # 切换或重置 Hub 聚合视角
mgy hub remove <node_id>       # 移除失效或重建前的节点
mgy pair                       # 生成手机配对二维码
```

---

## 六、安全模型与公网防护最佳实践

因为公网 Hub 会通过反向隧道连接你的多台工作站，**公网 Hub 的安全就是整个集群的边界**，本增强版已内置多层硬防护：

1. **隧道入口硬防护（`HandleTunnel`）**：
   - **每 IP 限流**：`/api/v1/hub/tunnel` 独立限流 30 次/分钟；
   - **鉴权失败锁定**：连续鉴权失败触发锁定冷却（`429` + `Retry-After`）；
   - **阻断浏览器直连（防 CSWSH）**：携带 `Origin` 或浏览器指纹头（`Sec-Fetch-*` 等）的握手一律返回 `403 Forbidden`；
   - **帧体积限制**：隧道 WebSocket 强制 `4 MiB` 读上限防 OOM；
   - **防节点劫持**：已注册 `node_id` 必须匹配原 `node_token`，且被禁用节点返回 `403`。
2. **注册接口分层防护（`handleNodeRegister`）**：
   - 保留上游 `99f44eda` 的 `registerRL` 限流与失败锁定；
   - 普通局域网节点仍强制校验局域网来源与局域网目标地址；仅当请求通过 `AuthorizeJoin` 严格鉴权且声明 `transport == "tunnel"` 时，才放行公网隧道注册。
3. **强制 E2EE 与推送脱敏**：
   - 建议在公网反代场景开启 `MGY_FORCE_E2EE=1`（控制面 `/api/v1/hub/{register,tunnel,internal/event}` 已在 `isRelayCorePath` 自动放行，不受影响）；
   - 建议开启 `MGY_PUSH_REDACT=1`（按需加 `MGY_PUSH_REDACT_KEEP_LABEL=1` 保留机器名标签）。
4. **公网部署必做清单**：
   - Hub 仅监听 `127.0.0.1:58900`，对外只通过 HTTPS 反代暴露 `443` 端口；
   - `MGY_HUB_SECRET` 与 `MULTIGRAVITY_ADMIN_TOKEN` 均使用 32 字节以上高强度随机串，配置文件 `chmod 600`；
   - 开启 `MULTIGRAVITY_DISABLE_QUERY_TOKEN=1`，禁止 URL 参数传 Token；
   - **切勿在公网依赖 6 位短 `JoinCode` 接入节点**，公网节点统一使用 Hub 签发的短时一次性入网令牌（`mgy hub enroll`）首次入网并换发独立随机 `node_token`，避免向工作站分发集群共享密钥；
   - 生产/重要主机配置 `read_only: true` 与 `deny_paths`（若开放可写终端，请同时做好 OS 账户/容器隔离）。

---

## 七、CLI 参数与环境变量完整速查

### Hub 端常用参数与环境变量

| CLI 参数 | 对应环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `-headless` | `MGY_HUB_HEADLESS` | `false` | 无头模式（VPS / NAS 上不依赖本机 Antigravity） |
| `-host` | `MULTIGRAVITY_HOST` | 全部接口 | 监听地址（挂反代时强烈建议设 `127.0.0.1`） |
| `-port` | `MULTIGRAVITY_PORT` | `58900` | 监听端口 |
| `-name` | `MGY_HUB_NAME` | `Multigravity Hub` | Hub 显示名称 |
| `-secret` | `MGY_HUB_SECRET` | 自动生成 | 集群共享密钥（公网隧道务必设为高强度随机串） |
| `-nodes` | `MGY_HUB_NODES` | 空 | 逗号分隔静态局域网节点列表 |
| `-no-discovery` | `MGY_DISABLE_DISCOVERY` | `false` | 关闭局域网 UDP 广播发现（公网 VPS 推荐开启） |
| `-readonly-default` | `MGY_HUB_READONLY_DEFAULT` | 空 | 只读全局请求的默认节点 ID/名称 |
| `-write-default` | `MGY_HUB_WRITE_DEFAULT` | 空 | 无上下文写入/创建请求的默认节点 ID/名称 |
| — | `MULTIGRAVITY_ADMIN_TOKEN` | 空 | 管理员特权密钥（非 loopback / 公网场景必备） |
| — | `MULTIGRAVITY_DISABLE_QUERY_TOKEN` | `0` | 设为 `1` 禁用 URL query 传 Token（推荐） |
| — | `MULTIGRAVITY_ALLOWED_ORIGINS` | 空 | 允许的外部反代源站（逗号分隔，如 `https://hub.example.com`） |
| — | `MGY_FORCE_E2EE` | `0` | 设为 `1` 强制外部/反代客户端走 E2EE（自动放行集群控制面） |
| — | `MGY_PUSH_REDACT` | `0` | 设为 `1` 启用推送内容强脱敏 |
| — | `MGY_PUSH_REDACT_KEEP_LABEL` | `0` | 设为 `1` 时在脱敏正文同时保留来源机器名标签 |
| — | `CF_TUNNEL_ENABLED` | `1` | 使用自有域名反代时设为 `0` 关闭外部穿透 |

### Node 端常用参数与环境变量

| CLI 参数 | 对应环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `-hub` | `MGY_HUB_URL` | 空 | 目标 Hub 地址（如 `https://hub.example.com` 或 `wss://hub.example.com`） |
| `-tunnel` | `MGY_NODE_TUNNEL` | 自动判断 | 显式启用出站 WSS/`yamux` 反向隧道 |
| `-secret` | `MGY_HUB_SECRET` | 空 | 与 Hub 一致的集群共享密钥 |
| `-code` | `MGY_HUB_CODE` | 空 | 6 位加入码（仅建议局域网交互使用） |
| `-name` | `MGY_NODE_NAME` | 本机主机名 | 该工作站在手机端显示的 `[节点名]` 标签 |
| `-no-discovery` | `MGY_DISABLE_DISCOVERY` | `false` | 关闭局域网 UDP 发现 |
| `-insecure` | `MGY_HUB_INSECURE` | `false` | 跳过 TLS 证书校验（**仅限本地自签证书测试，生产禁用**） |
| — | `MGY_NODE_ENABLE_TUNNEL` | `0` | 默认关闭节点自身的独立公网穿透，统一由 Hub 出口提供访问 |

---

## 八、常见问题排查（FAQ）

1. **节点连接隧道返回 `409 Conflict` 或 `403 Forbidden`？**
   - 如果是因为节点重装或删除了 `~/.multigravity/hub_node.json` 导致 `node_token` 丢失，Hub 会防劫持拦截。先在 Hub 上执行 `mgy hub remove <node_id>` 再重连即可。
   - 若返回 `403` 且日志提示 Origin/Browser，检查反代是否误注入了 `Origin` 或浏览器请求头。
2. **公网反代下每隔 60 秒断线重连？**
   - 检查 Nginx/反代的 `proxy_read_timeout` 和 `proxy_send_timeout`（默认通常为 60s），请调大至 `3600s`，并确保配置了 `proxy_http_version 1.1`、`Upgrade`、`Connection "upgrade"`。
3. **在某台机器会话里发送自定义 `/skill` 提示 `unknown slash command`？**
   - 本增强版已支持按设备当前打开的会话焦点自动拉取**该台机器**的真实 `/` 命令菜单；如刚切换机器，下拉刷新或重新输入 `/` 触发拉取即可。若某技能仅安装在 A 机器，在 B 机器的会话里无法直接调用，需在 B 机器也安装该技能。
4. **手机发 `/btw` 带图或 `@` 文件报错？**
   - 请确保 Hub 与**所有工作站节点**均已升级到本增强版构建的 `mgy` 二进制（避免老版本工作站节点缺少修复）。
5. **电脑合盖休眠后，手机上还能看到历史对话吗？**
   - 可以，会显示为 `[节点名·离线]` 快照，点击前能直观看到该机器当前离线；唤醒联网后隧道自动重连并恢复在线标签。

---

## 九、插件化文件清单、上游同步与 PR 拆分

### 1. 独立新增文件（核心主体）
| 文件 | 层级 | 核心职责 |
| :--- | :--- | :--- |
| [internal/hub/tunnel.go](../internal/hub/tunnel.go) | Layer 1 | `GET /api/v1/hub/tunnel` 握手认证（per-IP 限流、失败锁定、浏览器阻断、4 MiB 帧上限、`node_token` 防劫持）与 `yamux` 多路复用；`dialTunnelOrDirect`；Node 端 `runTunnelLoop` |
| [internal/hub/extensions.go](../internal/hub/extensions.go) | Layer 2 | 离线快照；`hub_routes.json` 防抖持久化；`EncodeNodePath` / `DecodeNodePath`；终端/自动化/Sidecar UI/克隆/FS/子代理探测；`ReadOnly`/`DenyPaths` 策略；`v1.3.0+` 新路由多机适配；设备焦点感知 `/gateway/slash-commands` |
| [internal/hub/tunnel_extensions_test.go](../internal/hub/tunnel_extensions_test.go) | 单元测试 | 覆盖反向隧道、离线快照、权限策略、`/btw` 与斜杠命令路由、安全加固等全套单测 |
| [internal/hub/e2e/](../internal/hub/e2e/) | 端到端测试 | 223 个隔离黑盒与对抗端到端测试套件（全 `-race` 通过） |
| [internal/notifier/redact_keep_label_test.go](../internal/notifier/redact_keep_label_test.go) | 单元测试 | `MGY_PUSH_REDACT_KEEP_LABEL=1` 行为单测 |
| `README_HUB.md`、`docs/mgy-hub-tunnel*.md`、`deploy/` | 文档与模板 | 开源说明、双语手册与脱敏部署模板 |

### 2. 上游文件最小化挂载点（Hooks）
- `internal/hub/{types,store,client,ws_bridge,node_agent,router,phase2,discovery,pair_hub}.go`
- `internal/auth/{middleware,hostcheck}.go`、`internal/e2ee/{http,ws}.go`
- `internal/config/config.go`、`internal/notifier/{apns,live_activity,messages,notifier}.go`
- `internal/proxy/{slash_commands,btw,proxy,proxy_cascade_handlers,proxy_rpc,trajectory_cache,trajectory_fetch,ws}.go`
- `cmd/gateway/{hub_cli,main}.go`
- `ios/Multigravity/...` & `android/app/...`（仅 `/btw` 附件/`@`引用/多斜杠修复）

### 3. 日常跟进上游升级方式
```bash
git fetch upstream --tags --force
git rebase upstream/main
go test -race ./...
```

### 4. 向上游拆 PR 建议
如需按模块贡献回上游 `GHSaiMo/antigravity-mobile`，可拆为 4 个独立 PR：
1. **PR 1（Bugfix）**：`/btw` 与 `/workflow` 合成枚举修正 + 移动端带附件/`@`引用/多斜杠 `/btw` 修复 + Hub `/btw` & `/gateway/slash-commands` 路由修复；
2. **PR 2（Tunnel）**：Hub Reverse WSS/`yamux` 公网反向隧道与入口限流加固；
3. **PR 3（Extensions & Policies）**：Layer-2 多机扩展聚合、离线快照、路由持久化、同路径消歧、`ReadOnly`/`DenyPaths`；
4. **PR 4（Reverse Proxy Polish）**：反代 `:80`/`:443` 与动态 `ALLOWED_ORIGINS`、`Sec-WebSocket-Protocol` 透传、可选 `MGY_PUSH_REDACT_KEEP_LABEL`。

---

## 十、测试与构建验证

```bash
# 1. 静态检查
go vet ./...

# 2. 全仓单元测试 + 端到端测试 + 竞态检查
go test -race -count=1 ./...

# 3. 验证本机与 Linux amd64 交叉编译（不产生垃圾文件）
go build -o /dev/null ./cmd/gateway ./cmd/relay
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/gateway ./cmd/relay
```
