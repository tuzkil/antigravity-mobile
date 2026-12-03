# Multigravity Hub Enhanced (`mgy-hub` 增强版)

<p align="center">
  <b>简体中文</b> &nbsp;|&nbsp; <a href="README_ZH_HANT.md">繁體中文</a> &nbsp;|&nbsp; <a href="README_EN.md">English</a> &nbsp;|&nbsp; <a href="README_JA.md">日本語</a>
</p>

> **面向 Google Antigravity 的跨公网多机聚合中枢增强版（`mgy-hub` Enhanced Fork）。**  
> 基于开源项目 [**GHSaiMo/antigravity-mobile (Multigravity / `mgy`)**](https://github.com/GHSaiMo/antigravity-mobile)（MIT License，`v1.3.0+` 基线 `c3ffb91b`）采用**低侵入插件架构**构建：在 100% 兼容上游单机 `mgy` 与**未改动的官方 iOS App Store / Android / Web PWA 客户端**的前提下，补齐**跨公网 WSS/`yamux` 反向隧道**、**多机全功能聚合**、**离线快照**、**节点只读/目录黑名单安全策略**以及 `/btw` 与跨机斜杠命令修复。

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
  <img src="images/zh/hero.jpg" alt="Multigravity —— Google Antigravity 的原生移动伴侣" width="760" />
</p>

<p align="center">
   <b>增强版下载</b>：<a href="https://github.com/tuzkil/antigravity-mobile/releases/latest">Releases (v1.3.0-hub.5)</a> &nbsp;·&nbsp; <b>完整部署手册</b>：<a href="docs/mgy-hub-tunnel.md">中文</a> / <a href="docs/mgy-hub-tunnel_en.md">EN</a> / <a href="docs/mgy-hub-tunnel_ja.md">日本語</a> &nbsp;·&nbsp; <b>部署模板</b>：<a href="deploy/README.md">deploy/</a> &nbsp;·&nbsp; <b>官方 iOS 客户端</b>：<a href="https://apps.apple.com/app/id6835508934">App Store</a> &nbsp;·&nbsp; <b>上游原版</b>：<a href="https://github.com/GHSaiMo/antigravity-mobile">GHSaiMo/antigravity-mobile</a>
</p>

---

## 为什么要做这个增强版？（真实需求与网络架构）

原版 **Multigravity (`mgy`)** 已经是非常出色的单机及局域网多机移动伴侣。但在真实的日常开发里，很多人的机器并不都在同一个局域网，也不想把中枢托管在第三方——这正是本增强版诞生的直接原因：

### 真实痛点与需求
- **家里有 24 小时在线的本地软路由 / Homelab，但开发机分散在多地**：家里有本地软路由（自带 DDNS / 公网入口与 HTTPS 反代，7×24 小时在线）和主力台式机/服务器；平时还有公司工位机（在企业内网/防火墙后）和出门携带的笔记本（随时切 Wi-Fi / 5G 热点）。
- **希望把 Hub 直接部署在本地软路由，手机只连这一个固定入口**：官方 App Store / Android 原版 App 只需配对一次，就能把**家里局域网内的机器**与**身处外网的公司电脑/笔记本**全部聚合在同一个界面里，不用反复切换主机、不用在公司电脑开入站端口、也不用给每台电脑折腾 VPN 组网。
- **电脑合盖休眠也不“失联”，数据自主可控**：中枢跑在自家软路由（或轻量 VPS / NAS）上，流量直连自有域名与反代；哪怕某台开发机合盖休眠或断网，软路由上的 Hub 依然在线，手机端照样可以翻看它最近的会话和项目离线快照，而不是整个节点凭空消失。
- **多机协同要安全、顺手**：重要主机可按节点配置只读（`read_only`）或拉黑敏感目录（`deny_paths`）；在手机上跨机器发 `/btw`、触发不同电脑的自定义斜杠命令（Slash Commands）时能精准路由，且完全无需修改官方手机客户端。

### 典型网络架构（本地软路由 / NAS / VPS 通用）

```text
                     手机 / iPad / 浏览器
       （直接用官方 App Store / Android App / PWA，零改动）
                             │
              HTTPS / WSS（自有域名 + DDNS/反代，可选强制 E2EE）
                             ▼
       家里本地软路由（或 NAS / 轻量 VPS · 24h 在线统一中枢）
         Nginx / Caddy HTTPS 反代 ──► mgy hub -headless
        · 唯一鉴权入口  · 局域网+公网混合聚合  · 离线快照  · 统一推送
           │                       │                       │
      局域网直连               出站 WSS/yamux          出站 WSS/yamux
  （同网段零延迟 / 6位码）  （免开端口 / 穿公司防火墙）  （切 Wi-Fi/热点自动重连）
           ▼                       ▼                       ▼
    家里台式机 / 服务器       公司开发机             随身笔记本
     mgy / mgy node          mgy node -tunnel        mgy node -tunnel
   (休眠保留离线快照)         (可设 read_only /       (Wi-Fi / 5G 热点
                               deny_paths)             无缝自动重连)
```

### 什么时候推荐选本增强版？
- **推荐用本增强版**：你有 **2 台及以上电脑且跨网络分布**（家里 + 公司 + 笔记本），手里有**本地软路由 / 家用 NAS / 轻量 VPS** 与自有域名，想搭建 **24 小时在线、数据自主可控的自托管多机中枢**，同时免端口映射、免 VPN，并希望拥有离线快照、只读/目录安全策略及多机 `/btw`・斜杠命令修复。
- **直接用上游原版即可**：你只有 **1 台主力电脑**，或所有电脑都在**同一个局域网**内使用，直接安装原作者的 [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile) 即可享受官方一键托管体验。

> [!NOTE]
> **已测环境与平台适配说明（请谨慎评估）**：作者本人的日常设备均为 **Apple 全家桶（macOS 开发机 + iOS / iPadOS 官方客户端）**，并将 **`mgy-hub` 部署在 Linux 环境（本地软路由）** 中运行。目前本增强版仅针对 **「Linux 端 `mgy hub` + macOS 开发机节点 + iOS/iPadOS 客户端」** 这一组合进行了完整的日常适配与实测。虽然提供了全平台预编译包，但 **Windows**、**将 Linux 作为主力开发机（运行 Antigravity 节点）** 以及 **Android 端** 均**尚未经过完整实机测试**，在这些平台使用前请务必谨慎并做好备份，也非常欢迎社区朋友实测并提交反馈！

**欢迎反馈与交流**：本增强版最初是为了满足我自己的多机跨网使用需求而做的二次扩展。**个人水平与精力有限**，难免有考虑不周、遗漏边界或实现不够优雅的地方，非常欢迎各位大佬批评指正！如果你在使用中遇到任何 Bug、部署踩坑，或者有新的功能需求与改进建议，欢迎直接提 [**GitHub Issue**](https://github.com/tuzkil/antigravity-mobile/issues) 或发起 PR，一起把多机体验打磨得更好用。

---

## 增强版核心亮点（对比上游原生 `mgy hub`）

| 能力维度 | 上游原生 `mgy hub`（`v1.3.0+`） | 本增强版（`mgy-hub` Enhanced） |
| :--- | :--- | :--- |
| **多机联网方式** | 仅限同一局域网直连 | 局域网直连 + **跨公网 WSS/`yamux` 反向隧道**（穿透 NAT / 公司内网，免端口映射、免 VPN，切 Wi-Fi/热点自动重连） |
| **公网访问架构** | 默认依赖官方 E2EE 中继子域 | 完整支持 **自有域名 + Nginx / Caddy 自建 HTTPS 反代**，也兼容 `MGY_FORCE_E2EE=1` |
| **节点离线体验** | 节点休眠/断网后列表消失 | 保留 **`[节点名·离线]` 会话与项目快照** + `hub_routes.json` 路由持久化，重启不丢路由 |
| **全功能二层聚合** | 会话、项目、搜索、文件、权限等 | **额外补齐**：同名路径消歧、多机终端与流、定时任务、Sidecar UI、异步克隆追踪、隐藏子代理探测与停止 |
| **安全策略与公网防护** | 局域网限流 | **额外支持**：单节点 `read_only` 只读保护、`deny_paths` 敏感目录黑名单、读写默认节点分离、单 IP 限流 + 鉴权锁定 + 浏览器拦截 + `node_token` 防顶号 |
| **`/btw` 与跨机斜杠命令** | 多机斜杠命令易报 400、`/btw` 边界异常 | **已修复**：设备焦点感知 + 跨机聚合 `/gateway/slash-commands`、修复 `/btw` & `/workflow` 枚举与附件/`@`上下文、Fail-Closed 级联路由 |

> 详细架构图、运维参数、Docker / systemd / launchd 模板与排错指南请看 **[增强版总览 (`README_HUB.md`)](README_HUB.md)**、**[完整中文部署手册](docs/mgy-hub-tunnel.md)** 与 **[部署模板 (`deploy/`)](deploy/README.md)**。

---

## 极速开始（安装增强版 `mgy`）

### 1. 一键安装增强版桌面 / 服务器网关 (`mgy`)

支持 **macOS (Apple Silicon / Intel / Universal)**、**Linux (amd64 / arm64 / NAS / VPS)** 与 **Windows (x86_64)**。安装脚本从 **GitHub 官方固定版本标签** 获取，自动从**本仓库 Releases** 下载增强版预编译包，并强制从 GitHub 官方源拉取 `checksums.txt` 执行 **SHA-256** 校验（脚本内部已支持在校验前提下自动利用加速节点下载安装包）：

**macOS / Linux / Windows (Git Bash) — GitHub 官方直连（推荐）：**
```bash
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/install.sh | bash
```

**Windows (PowerShell) — GitHub 官方直连（推荐）：**
```powershell
irm https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/install.ps1 | iex
```

<details>
<summary>无代理直连困难时的安全替代方案（手动下载校验 / 源码编译）</summary>

> 为避免第三方镜像站篡改安装脚本的风险，**不建议**将第三方镜像返回的脚本直接通过管道喂给 `bash` 或 `iex`。如无法直接访问 `raw.githubusercontent.com`，建议采用以下两种安全方式之一：

1. **下载预编译压缩包并用官方 `checksums.txt` 校验 SHA-256**：
   从 [Releases (`v1.3.0-hub.5`)](https://github.com/tuzkil/antigravity-mobile/releases/latest) 下载对应平台压缩包及 `checksums.txt`：
   ```bash
   shasum -a 256 -c checksums.txt   # macOS（Linux 使用 sha256sum -c checksums.txt）
   ```
2. **先下载脚本人工检查内容，再本地执行**：
   ```bash
   curl -fsSLO https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/install.sh
   less install.sh && bash install.sh
   ```
3. **从源码自行编译（需 Go 1.26+）**：
   ```bash
   go build -o ./bin/mgy ./cmd/gateway
   ```
</details>

><sub>如需安装原作者原版网关，请前往上游仓库 [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile)。本增强版后续升级可直接执行 `mgy update` 或从本仓库 [Releases](https://github.com/tuzkil/antigravity-mobile/releases/latest) 下载覆盖。</sub>

### 2. 安装官方手机端 / 打开网页端（零改动 100% 兼容）

增强版完整兼容原作者发布的官方客户端，无需自行编译 App：
- **iOS**：直接前往 **[App Store 下载官方 Multigravity](https://apps.apple.com/app/id6835508934)**（支持简体中文 / 繁體中文 / English / 日本語），或加入 **[TestFlight 公开测试](https://testflight.apple.com/join/YM7f4aSK)**。
- **Android**：前往上游官方 [Releases](https://github.com/GHSaiMo/antigravity-mobile/releases/latest) 下载签名正式版 `Multigravity-v1.3.0.apk`。
- **PC 网页工作台 / 手机 PWA**：已内嵌在增强版 `mgy` 二进制中，浏览器访问你的公网 Hub 域名或控制台子域名即可直接使用。

### 3. 启动使用

**方式 A：跨公网多机聚合 Hub + 反向 WSS 隧道（增强版推荐）**
```bash
# 1) 在软路由 / NAS / VPS 启动无头 Hub（配 Nginx/Caddy 反代，模板见 deploy/）
export MGY_HUB_SECRET="$(openssl rand -hex 32)"
mgy hub -headless -host 127.0.0.1 -port 58900 -no-discovery -name CloudHub

# 2) 在 Hub 侧为每台工作站签发短时一次性入网令牌（免向工作站分发共享密钥，可附带 -readonly）
mgy hub enroll -name Mac-Work

# 3) 在各台 Mac / Linux / Windows 开发机反向接入公网 Hub（首次入网后自动持久化独立随机 node_token）
mgy node -hub https://hub.example.com -enroll <上一步签发的一次性令牌> -name Mac-Work -no-discovery

# 4) 在 Hub 上查看在线节点并生成手机配对二维码
mgy hub status
mgy pair
```

**方式 B：单机快速启动（与上游原版完全一致）**
```bash
mgy
```
单机启动后自动接入 E2EE 中继并打印配对二维码；需要同一局域网 6 位确认码热配对同样开箱即用（详见 [docs/hub_guide.md](docs/hub_guide.md)）。

### 4. 从原作者原版切换到本增强版（风险提示与操作说明）

> [!WARNING]
> **切换前风险提示（请先阅读）：**
> 1. **非官方社区分支**：本增强版为基于上游 MIT 协议维护的社区个人增强分支，非原作者官方发布；虽全部开源并提供 SHA-256 校验，请评估后再用于生产或敏感环境。
> 2. **自动更新源变更**：切换后，内置 `mgy update` 与手机 App「一键更新网关」将默认改从 **`tuzkil/antigravity-mobile`** 拉取更新，不再跟随原作者第一时间同步发版（需待本分支合并测试后发布对应新版）。
> 3. **Homebrew / WinGet 覆盖风险**：若你此前通过 `brew install GHSaiMo/tap/mgy` 或 `winget install GHSaiMo.Multigravity` 安装过原版，**务必先卸载包管理器中的原版**，否则下次执行 `brew upgrade` / `winget upgrade` 会悄悄把增强版覆盖回原版。
> 4. **公网反代安全边界**：若启用跨公网反向 WSS 隧道，请务必配置 ≥32 字节强随机 `MGY_HUB_SECRET`、开启 `MULTIGRAVITY_DISABLE_QUERY_TOKEN=1` 与正式 TLS 证书（生产环境严禁 `-insecure`），并建议开启 `MGY_FORCE_E2EE=1`。
> 5. **平台实测范围**：目前仅在「Linux 部署 `mgy-hub` + macOS 工作站节点 + iOS/iPadOS 客户端」组合下完成充分实测；Windows、Linux 主力开发机及 Android 端均未经过完整实机测试，切换前请谨慎评估并做好备份。

**无损切换步骤（`~/.multigravity/` 下的 `.env` 与手机配对凭据 100% 兼容，无需重新扫码配对）：**

1. **备份现有配置目录（建议，方便随时回滚）**
   ```bash
   # macOS / Linux
   cp -r ~/.multigravity ~/.multigravity.bak
   ```
   ```powershell
   # Windows PowerShell
   Copy-Item -Recurse "$HOME\.multigravity" "$HOME\.multigravity.bak"
   ```
2. **如果此前使用包管理器安装过原版，先解除包管理器托管**（不会删除 `~/.multigravity/` 数据）
   ```bash
   # macOS / Linux (Homebrew 用户)
   brew uninstall mgy
   ```
   ```powershell
   # Windows (WinGet 用户)
   winget uninstall GHSaiMo.Multigravity
   ```
3. **覆盖安装本增强版（二选一）**
   - **方式 A（推荐，全平台通用）**：直接执行上方「极速开始 → 1」中的本仓库一键安装脚本（`install.sh` / `install.ps1`）。
   - **方式 B（原版脚本安装老用户极速切换）**：直接利用现有 `mgy update` 指定本仓库覆盖：
     ```bash
     # macOS / Linux
     MULTIGRAVITY_REPO=tuzkil/antigravity-mobile mgy update -force
     ```
     ```powershell
     # Windows PowerShell
     $env:MULTIGRAVITY_REPO="tuzkil/antigravity-mobile"; mgy update -force
     ```
4. **重启后台服务并验证切换成功**
   ```bash
   # 若曾安装后台守护服务，必须重启以加载新二进制（Windows 安装脚本已自动重启）
   mgy service restart

   # 验证版本与默认更新源已切换为增强版
   mgy version        # 应显示 1.3.0-hub.1 等带 -hub. 的版本号
   mgy update help    # 确认 MULTIGRAVITY_REPO 默认值为 tuzkil/antigravity-mobile
   ```
   <sub>若刚切换完仍看到旧版缓存提示，删除 `~/.multigravity/update_check.json` 或执行 `mgy update -check` 刷新即可。</sub>

<details>
<summary>如何随时无损切回原作者原版？</summary>

```bash
# macOS / Linux：一键切回上游官方最新正式版（保留现有配对数据；增强版专属反向隧道参数原版会自动忽略）
MULTIGRAVITY_REPO=GHSaiMo/antigravity-mobile mgy update -force
mgy service restart
```

```powershell
# Windows PowerShell
$env:MULTIGRAVITY_REPO="GHSaiMo/antigravity-mobile"; mgy update -force
```
也可直接重新运行原作者仓库 [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile) 的官方安装脚本或 `brew install GHSaiMo/tap/mgy`。
</details>

---

## 🖼️ 界面一览

<table>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_01_home_apns.jpg" alt="全局视野与原生 APNs 推送" /><br/><b>全局视野与推送</b><br/><sub>原生 APNs 审批推送、状态徽标、后台任务与 5h 额度条</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_02_island_widget.jpg" alt="灵动岛与主屏 4x4 大组件" /><br/><b>灵动岛与主屏组件</b><br/><sub>紧凑灵动岛进度提醒 + 主屏 4×4 额度与活跃对话小组件</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_03_island_approval.jpg" alt="灵动岛展开一键审批" /><br/><b>灵动岛一键审批</b><br/><sub>长按展开灵动岛，离席无需开 App 直接允许或拒绝高危命令</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_04_lockscreen_live.jpg" alt="锁屏实时活动与推送" /><br/><b>锁屏实时活动</b><br/><sub>锁屏卡片实时追踪步骤与交互审批，与原生 APNs 推送联动</sub></td>
  </tr>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_05_quota_accounts.jpg" alt="实时配额与多账号热切" /><br/><b>账户与配额看板</b><br/><sub>5h / 每周额度均速刻度、Ultra / Pro / Free 多账号热切换</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_06_token_history.jpg" alt="Token 历史 20 周热力图" /><br/><b>Token 历史热力图</b><br/><sub>20 周活跃密度、缓存命中率与 Gemini 4 Neon 等各模型消耗明细</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_07_model_picker.jpg" alt="Gemini 4 Neon 双列选档" /><br/><b>双列模型选档</b><br/><sub>滑动直选 Gemini 4 Neon (Extra/High)、Orchestrator 与 Opus 5.5</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_08_cmd_approval.jpg" alt="高危生产命令安全审批" /><br/><b>高危命令安全门禁</b><br/><sub>只读预检摘要 + 完整命令预览，细粒度授权或拒绝执行</sub></td>
  </tr>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_09_swarm_hive.jpg" alt="Swarm 多智能体像素蜂巢拓扑" /><br/><b>Swarm 蜂群拓扑</b><br/><sub>桌面级 `/teamwork` 蜂巢视图、像素蜜蜂分工与协作板回放</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_10_plan_mermaid.jpg" alt="方案预览、Mermaid 与一键 Proceed" /><br/><b>方案与架构放行</b><br/><sub>离线 Mermaid 架构图与实施计划同屏预览，一键 Proceed</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_11_workflow_subagents.jpg" alt="动态多智能体工作流" /><br/><b>并行子代理工作流</b><br/><sub>并发 Sub-Agents 状态网格、进度追踪与独立会话穿透查看</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_12_changes_diff.jpg" alt="会话改动 Diff 审查" /><br/><b>代码改动审查</b><br/><sub>紧凑文件改动列表、增删行数统计与行级代码 Diff 直览</sub></td>
  </tr>
</table>

> 以上截图均来自客户端内置**离线演示模式**（v1.3.0 原生深色中文界面，完整对齐 Antigravity 2.36.0 真实协议与系统级灵动岛 / 锁屏实时活动 / 主屏小组件），下载后未配对即可零配置直接体验。

### 📱 iPhone Duo 折叠形态原生适配

针对 **iPhone Duo** 折叠形态与 iOS 27.1+ 特性做了全栈原生适配：合盖外屏自动启用侧边竖向工具栏与居中聊天标题；展开 180° 切换 342pt 比例双栏工作台并统一顶部导航；**Book 90° 半折姿态**基于 `ReservedRegion (.division)` 自动将分栏边界精准对齐物理折痕，同时通过 `ChatSessionStore` 在折叠 / 展开 / 旋转全过程中零中断保留活跃会话流与草稿状态。

<p align="center">
  <img src="images/zh/duo_showcase.jpg" alt="Multigravity for iPhone Duo —— 合盖竖轨与 Book 姿态物理折痕对齐双栏协同" width="760" />
</p>

<table>
  <tr>
    <td align="center" valign="top" width="33%"><img src="images/zh/duo_01_inner_workflow.jpg" alt="iPhone Duo 展开双栏并发子代理工作流" /><br/><b>展开双栏 · 并行子代理</b><br/><sub>342pt 比例侧栏 + 统一顶栏，左览全局会话与 5h 配额、右控并行 Sub-Agents</sub></td>
    <td align="center" valign="top" width="33%"><img src="images/zh/duo_02_inner_mermaid.jpg" alt="iPhone Duo 展开双栏离线 Mermaid 架构图与一键 Proceed" /><br/><b>展开双栏 · Mermaid 方案放行</b><br/><sub>宽幅内屏原生渲染离线暗黑 Mermaid 拓扑与指标表，审定后一键 Proceed</sub></td>
    <td align="center" valign="top" width="33%"><img src="images/zh/duo_03_inner_step_plan.jpg" alt="iPhone Duo 展开双栏步骤清单卡与实时聚焦计时器" /><br/><b>展开双栏 · 步骤清单与计时</b><br/><sub>桌面 1:1 实时步骤清单、聚焦耗时计时与后台守护任务双栏同屏尽览</sub></td>
  </tr>
</table>

---

## ✨ 重点特性

### 1. 全端一致的实时流式体验、新对话启动台与智能辅助套件
- **四端全覆盖、四语原生适配与一机多主机**：原生 **iOS**（SwiftUI / Swift 6，含 **iPhone Duo** 折叠屏与主屏快捷操作）、原生 **Android**（Jetpack Compose Material 3）、零构建嵌入式 **PWA Web** 与**桌面工作台（`/`）**，全端支持**简体中文 / 繁體中文 / English / 日本語**四语自适应（其他语种干净降级英文），支持**解耦多主机自由切换**（聊天标题左右轻扫切机、居中主机滑选器与后台主机审批微提醒）及「设置 → 关于 → 宿主机更新」远程一键自更新 `mgy` 网关。
- **双态新对话启动台（New Chat Launchpad）与跨设备快捷方式**：支持聚焦精简态 ↔ 探索展开态平滑切换，一键发起高频斜杠指令、提示词模板与工作流并支持自定义置顶和跨设备同步；支持**按账号同步主/副模型偏好**与一键快切。
- **智能辅助套件（AI Assist）**：通过本机 Antigravity 原生接口无状态执行（零额外会话、跨设备同步），并支持**自定义 API Key、网关 Provider 目录与远端 `/models` 实时拉取**；内置**智能翻译**（会话标题、大纲章节、**步骤/思考按展开懒翻译防 Token 暴涨**、实时状态与灵动岛，英文端默认关闭并支持多语目标动态适配）、**下一步提示词建议胶囊**（短按填入、长按 1.5 秒进度条防呆直发）与**长会话防失忆**（`/compact` 后原生 `PreInvocation` Hook 自动单次回灌上下文）。
- **桌面级步骤计划卡片、离线 KaTeX 数学公式与按需全屏输入**：四端原生复刻步骤计划卡片（Step Plan Card）、默认折叠思考过程的 `Working` 进度行、**非破坏性按需全屏输入框**、**会话排序模式**、**手动滚动暂停自动跟随**、**全量会话轮次大纲、尾部窗口磁盘缓存**与超 64 MiB 大轨迹流式解码；支持 180+ 语言离线高亮、高对比浅色行内代码（`#D97706`）、词级行内代码 Diff、**全端离线 KaTeX（含 `mhchem` 化学式与本地字体）**、离线 Mermaid 自动修复、**双级高清图**、**可交互 HTML 产物预览卡片**、全主题 Token 注入的 **MCP Apps (`ui://`) / Generative UI** 及高密度 PDF 懒加载预览。

### 2. 关键决策、Antigravity 2.36.0 原生能力与模型协同
- **原生交互卡片、单会话权限覆盖与高危 Diff 预检**：完整支持多选与多题决策（`ask_question`）、带摘要头与可折叠 Diff 预览的高危命令审批、**Agent Inbox 审批置顶**、限定范围写入审批、**单会话权限模式覆盖**（`Review` / `Auto` / `Turbo`，点按循环 + 上滑选单）、插件权限撤销以及未信任工作区一键授信。
- **全面对齐 Antigravity 2.36.0 原生生态**：原生支持 **Gemini 4 Neon**（含 `XHigh` 思考档）、收入子菜单的 **Orchestrator (Neon / Carbon / Argon)**、Hydrogen / Carbon / Claude 5.5 全系模型与选择器内直览池配额；完整支持 **浏览器实时预览（Live View）与触控接管**、**远程 SSH 主机管理**、**插件市场检索安装与 Plugin/MCP OAuth 闭环**、工作区代码/文件搜索、产物历史快照、Worktree PR 与 `agy CLI` 语音中继状态自动识别。
- **方案放行、`/btw` 内收抽屉、多斜杠指令与会话归档**：支持一键 `Proceed` 推进、**会话归档/取消归档**、Fork/Worktree 分叉、代码回滚、单条消息组合**多条有序 `/slash` 指令**；重构 **`/btw` 旁路内收抽屉与完整树形连线**并支持一键回插主对话；点击 `/skill` 徽章直达 `SKILL.md` 预览。

### 3. 多智能体工作流、蜂群看板、终端与自动化
- **动态工作流全生命周期 (`run_workflow`)**：内置常用模板快捷发起，精准拦截 Python 编排脚本并弹出安全审批卡，实时展示阶段流水线、按分组呈现且解析**真实运行模型**的并发子智能体网格、终端日志与 JSON 产物；单子代理运行时点击浮条即可一步直达详情。
- **蜂群看板与实时终端**：桌面级复刻蜂群协作板（`/swarm`），支持协作板分页、**完整 Markdown 嵌套列表与悬浮回底按钮**、**运行中 Swarm 蜂群置顶 + 像素蜜蜂动态标识**；原生接入 PTY 终端 WebSocket 实时交互流、MCP Server 开关热刷新、Agent Memories 增删改查与浏览器子智能体跳过/加白控制。
- **桌面级定时任务与后台任务中心**：三端支持**用 Prompt 创建定时任务**、详情查看、完整编辑、立即运行与启停 Automations（触发提示词气泡默认折叠且支持点按展开），跨会话监控全局后台任务并实时查看终端日志 Tail。

### 4. 全双工实时语音与多模态交互
- **实时语音通话、听写与朗读**：四端支持 Antigravity 全双工实时语音协议（iOS 启用硬件级回声消除 AEC），支持原生流式语音听写（Dictation）、回答语音朗读（Narration）、实时字幕、打断与倍速播放。
- **多模态输入与产出**：支持 `@` 上下文提及、微信式相册切换器与**横向滑动多选（含边缘自动滚动）**、音视频（`≤200MB`，含 `.amr` 语音）与常规文件（`≤50MB`）的 **E2EE `req-bin2` 流式进度上传与幂等重试**、**微信聊天记录 ZIP 智能识别、离线归档缓存与原生排版预览**、双端统一长按自由选词浮层、iOS 文稿扫描、AI 生图与 7 款精选皮肤（含 Solarized Light、Nord 等桌面配色）长图海报分享。

### 5. 上下文水位拆解、阈值自动切号与配额仪表盘
- **实时上下文水位拆解、Token 汇总与速率**：聊天顶栏实时展示上下文占用圆环、**上下文占用分布拆解（Context Breakdown）与 Top 3 步骤直跳定位**、会话 Token 汇总、压缩阈值提示及 `TTFT / TPS` 吐字速率，遇到上下文溢出自动升级为带「一键压缩 `/compact`」和「开启新会话」的救援卡片。
- **低风控配额刷新、备用重置额度、经典名著彩蛋与可滑动 Token 三视图图表**：实时监控 Claude / Gemini（5h & Weekly）及 Argon 额度并展示只读**备用重置额度（Banked Quota Resets）**；主号全程直读本地 LS，备用号零后台轮询、按需 10 分钟冷却懒加载（优先经 **Cockpit Tools v1.5+** 本地 WebSocket）；支持**空闲安全阈值自动切号**、动态模型定价与配额预估；内置支持满 1 小时自动刷新的可滑动 **Token 历史三视图轮播**（近 14 天每日柱状图、模型累计占比与 20 周热力图）、**四语全球经典名著 Token 消耗彩蛋**与成本报告海报分享。
- **全尺寸额度与活跃对话小组件 & CarPlay 实时步骤（iOS）**：内置全套尺寸锁屏与桌面额度小组件（`Inline` / `Circular` / `Rectangular` / `Small`～`ExtraLarge`）及 **`AgentStatusWidget` 活跃对话监控小组件**（`Small`～`Large`），覆盖 iPhone、iPad、StandBy、iOS 26 CarPlay 与 Mac 桌面，支持 5h/7d 双窗走秒倒计时、一键轻刷与多会话审批总览；CarPlay 仪表盘与 Apple Watch 智能叠放同步支持两段式高对比实时步骤卡片。

### 6. 移动端工程闭环与外设生态
- **代码与工作区管理直达**：支持首页按项目 / Chat 原地筛选、新建本地工作区、**带本机目录选择器、原地新建文件夹与异步进度的 GitHub 仓库克隆**、会话全文秒搜（SQLite FTS5）、导出 Markdown、查看 `Changes` Diff、带短时缓存提速的原生 `Commit & Push` 与分支管理；会话列表与气泡自动关联 **GitHub PR 实时状态胶囊与详情弹窗**，同时支持 `/slash` 斜杠命令、交互提示与手势指南及 MCP/技能健康看板。
- **跨端游标与物理外设**：Follow-Me 游标引擎智能仲裁桌面与移动端活跃会话；支持 `integrations/yoooclaw/` 随身硬件按键语音直连注入活跃会话。

### 7. 零知识端到端加密、多地域中继池与安全推送
- **永久专属子域名、多地域 E2EE 中继池与跨节点免重配**：默认零 `cloudflared` 接入全球多节点 E2EE 中继池（丢包感知多样本测速、滞回钉选、休眠唤醒快探、故障自动切换），支持**永久专属公网子域名（`https://<8位ID>.multigravity.app`）直达 PC 桌面工作台（非 PWA）**并内置中央 SSO 保险箱与 503 自愈切节点免重配；同时支持 **[自建中继（BYO-Relay）](docs/self_hosted_relay_guide.md)**、**[IPv6 直连（双栈 / 原生 HTTPS）](docs/ipv6_direct_guide.md)**、局域网 Wi-Fi 与 Tailscale 并发择优。
- **按设备语言四语推送、灵动岛三档隐私控制、锁屏快批与全 5 池额度守护**：iOS 原生支持 **APNs 推送、锁屏快捷审批、远程 Live Activity 灵动岛更新**（常规进度 30s 智能节流）及**三档灵动岛摘要隐私控制（全部显示 / 锁屏隐藏 / 全部隐藏）**，Android 支持 `dataSync` 前台保活与 FCM 推送；全量通知按**各配对设备语言**原生输出 **简体中文 / 繁體中文 / English / 日本語**（其他语种自动降级英文），支持**推送正文脱敏（`MGY_PUSH_REDACT`）**、可定制通知偏好子页、任务停滞告警、高危审批独立标题与桌面端已审批横幅静默撤回，覆盖全 5 池低水位、官方提前回满喜报及异常骤降告警；网关内置跨平台**任务期动态防休眠守卫**（仅活跃任务期持锁、允许熄屏、空闲 2 分钟自动释放）。
- **零知识 E2EE v2 与本地优先安全架构**：全端内置 **E2EE v2 端到端加密协议**（ECDH P-256 + HKDF-SHA256 + AES-256-GCM + 防重放与 WS 序号保护），支持强制 E2EE 与中继明文直拒（HTTP 426）确保中转节点零知识不可见；支持老设备双轨静默升级，设备凭据存入系统 Keychain / EncryptedSharedPreferences，集成敏感路径黑名单与 WS 限流防刷。

---

## 🏛️ 架构概览

```text
手机端 (iOS / Android / PWA) ──[LAN / Tailscale / Zero-Knowledge E2EE Relay / Cloudflare HTTPS]──▶ mgy Go 网关 ──▶ Antigravity Core (language_server)
```

| 层级 | 核心组件 | 说明 |
| :--- | :--- | :--- |
| **移动客户端** | iOS (SwiftUI) · Android (Compose) · PWA (`web/`) | 完整交互体验、透明 E2EE 传输、语音通话、工作流看板、额度与 Token 审计 |
| **本地网关 (`mgy`)** | Go 单一二进制 (`cmd/gateway` / `internal/`) | 实例自愈发现、E2EE 中继/WS/ConnectRPC 代理、FTS5 检索、配额与通知引擎 |
| **远程与外设** | 零知识中继池 (`mgy-relay`) · Cloudflare Tunnel · YoooClaw | 端到端加密多地域中继、自动 Cloudflare 回退、多链路并发测速、硬件语音网桥 |

---

## 🛠️ 常用 CLI 与配置

```bash
mgy                  # 前台启动网关并打印配对二维码
mgy service install  # 注册开机自动接管后台守护 (Windows 任务计划 / macOS launchd / Linux systemd)
mgy service status   # 查看后台自启服务状态与日志 (支持 start / stop / restart / logs -f / uninstall)
mgy update           # 检查并一键自更新 mgy 网关 (支持指定版本，如 mgy update v1.3.0)
mgy pair             # 申请新的 5 分钟有效配对二维码 (支持 -copy / -uri / -hub 签发 6 位 Hub 接入码)
mgy hub              # 启动多机聚合 Hub（启动自动扫描局域网 mgy，支持 -headless）
mgy hub pair <名>    # 通过 6 位确认码热接入局域网普通 mgy（亦可用 mgy hub scan 扫描）
mgy cockpit          # 配置 Cockpit 报表服务与 Token
mgy cloudflare       # 配置 Cloudflare 穿透隧道 (别名: mgy cf)
mgy list             # 查看已配对设备
mgy clear all        # 吊销所有已配对设备 (或 mgy clear <dev_id>)
mgy help             # 查看完整命令与启动参数
```

- **默认配置目录**：`~/.multigravity/.env`（自动兼容迁移旧版 `~/.antigravity-mobile/`）。
- **核心环境变量**：`MULTIGRAVITY_PORT` (`58900`)、`CF_TUNNEL_ENABLED` (`1`)、`APNS_ENABLED` (`1`)、`MGY_PREVENT_SLEEP` (`1` 任务期按需防休眠)、`MGY_LANG` (`zh` / `zh-Hant` / `en` / `ja` 自适应)、`MULTIGRAVITY_LOG_LEVEL` (`info`)。
- **进阶文档**：完整目录见 [文档中心](docs/README.md)——含 [自建中继节点（BYO-Relay）配置指南](docs/self_hosted_relay_guide.md)、[IPv6 直连配置指南](docs/ipv6_direct_guide.md)、[多机聚合 Hub 接入指南](docs/hub_guide.md)、[安装与运维指南](docs/installation_and_testing_guide.md)、[iOS 本地构建指南](docs/ios_build_guide.md) 与 [language_server RPC 说明](docs/ls_rpc_integration_notes.md)。

<details>
<summary>🗑️ 彻底卸载网关与清理配置</summary>

```bash
# macOS / Linux / Git Bash（GitHub 官方固定版本标签）
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/uninstall.sh | bash
```

```powershell
# Windows PowerShell（GitHub 官方固定版本标签）
irm https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/uninstall.ps1 | iex
```
*(支持 `--keep-config` 保留配置或 `--keep-cf` 保留 Cloudflare 引擎)*
</details>

---

## 💻 源码编译

```bash
make build          # 编译 bin/mgy
make run            # 本地测试运行
make install-local  # 安装到 ~/.local/bin/mgy
make test           # 运行 Go 单元与集成测试
```

---

## ⚖️ 移动端操控 Google Antigravity 主流方案对比

| 能力维度 | 官方 Remote Control（Web PWA） | 远程桌面（RDP / RustDesk / 向日葵） | 第三方跨模型套壳客户端 | **Multigravity（原生本地伴侣 · MIT）** |
| :--- | :--- | :--- | :--- | :--- |
| **原生 iOS / iPadOS / Android 客户端** | 仅手机浏览器 / 网页 PWA | 通用桌面画面串流 | 独立第三方前端（各异） | **原生 SwiftUI（App Store 正式上架）+ Jetpack Compose（Android）** |
| **完整保留官方原生 Antigravity 本体** | 是 | 是（直接操作桌面 GUI） | 替换或外挂壳层（Skills / 用量易受限） | **是——本机 `mgy` Go 网关直连官方原版 Antigravity IDE/CLI** |
| **锁屏审批与灵动岛实时追踪** | 网页通知（iOS 后台受限） | 无（需手动切入画面缩放） | 视平台实现，通常无灵动岛 | **原生 APNs 锁屏一键放行/拒绝、远程灵动岛与实时活动** |
| **5h / 每周额度、缓存命中与 Token 审计** | 基础状态查看 | 仅能看电脑屏幕 | 常缺失 Antigravity 真实配额同步 | **全 5 池 5h/7d 均速仪表盘、iOS 全尺寸小组件、20 周热力图与掉缓存告警** |
| **企业 / GCP / macOS 宿主机兼容** | 受官方云端灰度与企业策略限制 | 需维持高带宽图形桌面 | 依赖第三方服务或 ACP 协议支持 | **全支持——本地网关自托管，支持局域网、Tailscale、Cloudflare 与 E2EE 中继** |
| **端到端加密与隐私边界** | 云端会话中转 | 依赖远控服务商中转 | 依赖第三方后端 | **零知识端到端加密（`mgy-e2ee-v1`）、零埋点、全量 MIT 开源可审计** |
| **费用与免配对体验** | 免费（随 Google AI 订阅） | 免费 / 付费 | 免费 / 订阅制 | **100% 免费开源无内购，iOS 内置零配置离线 Demo 模式** |

## ❓ 常见问题（FAQ）

- **Google Antigravity 有原生 iOS / Android 手机 App 吗？**  
  Google 官方目前提供的是网页版 Remote Control（PWA），尚未推出独立原生 App。**Multigravity**（开源仓库 `GHSaiMo/antigravity-mobile`、官网 [multigravity.app/zh.html](https://multigravity.app/zh.html)）是社区独立维护的 **MIT 开源原生 iOS / Android 移动伴侣**，专为希望获得原生流畅度、锁屏 APNs 快捷审批、灵动岛实时步骤、桌面/锁屏额度小组件与完整 `/swarm` 看板的开发者打造。
- **Multigravity 与桌面多开脚本（如 `multigravity-pro`）或第三方套壳工具有什么区别？**  
  Multigravity 是专注**手机与跨端远程操控**的原生移动伴侣（命令行工具为 `mgy`），与桌面多开脚本无关，也**不是**第三方 AI 套壳或 API 代理。所有模型调用、Skills、MCP 工具与 `/swarm` 编排仍 100% 在你电脑上的官方原版 Antigravity 内本地执行。
- **代码或 Google 账号凭据会上传到开发者服务器吗？**  
  不会。Multigravity 不提取 Google 登录凭据，也不直连 Google 后端；手机仅与你电脑本地运行的 `mgy` 网关通信。经公网中继路径传输时强制启用 **`mgy-e2ee-v1` 端到端加密**（ECDH P-256 + HKDF-SHA256 + AES-256-GCM，明文直拒 HTTP 426）；可选 APNs 推送中继（`push.multigravity.app`）完全无状态，无数据库、不记录消息正文。
- **还没安装电脑端网关前可以先体验吗？**  
  可以。[iOS App Store 正式版](https://apps.apple.com/app/id6835508934) 内置零配置 **离线 Demo 模式**，下载后 5 秒即可完整体验对话流、高危审批卡片、`/swarm` 蜂巢拓扑、Mermaid 计划审阅与 5h/周额度看板。

---

<a id="wechat-group"></a>
## 💬 微信用户群

欢迎扫码加入 **mgy 微信用户群**，交流使用心得、反馈建议或第一时间获取版本更新动态（二维码 7 天内有效，若过期请提交 [Issue](https://github.com/GHSaiMo/antigravity-mobile/issues) 提醒更新）：

<p align="center">
  <img src="images/wechat_group.jpg" alt="mgy 微信用户群二维码" width="260" />
</p>

---

<a id="sponsor"></a>
## ☕ 赞助与支持

**Multigravity** 坚持免费开源、无广告且核心功能不设付费墙。如果它确实提升了你的日常开发效率，欢迎请作者喝杯咖啡——所有赞赏将优先用于分摊以下长期运维开支：

- 🌐 **多地域零知识中继节点 (`mgy-relay`)** 与服务器带宽费用
- 🔔 **APNs / 推送服务** 与官网域名运维
- 🍎 **Apple Developer 开发者年费**（用于 iOS App Store 正式分发与 TestFlight 公测）

<p align="center">
  <img src="images/wechat_sponsor.jpg" alt="微信赞赏码" width="240" />
</p>

---

<a id="acknowledgments"></a>
## 🙏 致谢

感谢以下社区伙伴为 Multigravity 提供的宝贵思路与建议：

- **[@tuzkil](https://github.com/tuzkil)**：贡献了推送通知的 E2EE 以及多节点聚合网关（`mgy hub`）的设计思路。

---

## 📄 开源许可证

本项目基于 [MIT License](LICENSE) 协议开源。欢迎提交 Issue 与 Pull Request！
