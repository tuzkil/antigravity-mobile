# Multigravity Hub Enhanced (`mgy-hub` 增強版)

<p align="center">
  <a href="README.md">简体中文</a> &nbsp;|&nbsp; <b>繁體中文</b> &nbsp;|&nbsp; <a href="README_EN.md">English</a> &nbsp;|&nbsp; <a href="README_JA.md">日本語</a>
</p>

> **面向 Google Antigravity 的跨公網多機聚合中樞增強版（`mgy-hub` Enhanced Fork）。**  
> 基於開源專案 [**GHSaiMo/antigravity-mobile (Multigravity / `mgy`)**](https://github.com/GHSaiMo/antigravity-mobile)（MIT License，`v1.3.0+` 基線 `c3ffb91b`）以**低侵入外掛架構**建構：在 100% 相容上游單機 `mgy` 與**未改動的官方 iOS App Store / Android / Web PWA 客戶端**的前提下，補齊**跨公網 WSS/`yamux` 反向隧道**、**多機全功能聚合**、**離線快照**、**節點唯讀／敏感目錄黑名單策略**以及 `/btw` 與跨機斜線指令修復。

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
  <img src="images/zh/hero.jpg" alt="Multigravity —— Google Antigravity 的原生行動伴侶" width="760" />
</p>

<p align="center">
   <b>增強版下載</b>：<a href="https://github.com/tuzkil/antigravity-mobile/releases/latest">Releases (v1.3.0-hub.5)</a> &nbsp;·&nbsp; <b>完整部署手冊</b>：<a href="docs/mgy-hub-tunnel.md">中文</a> / <a href="docs/mgy-hub-tunnel_en.md">EN</a> / <a href="docs/mgy-hub-tunnel_ja.md">日本語</a> &nbsp;·&nbsp; <b>部署範本</b>：<a href="deploy/README.md">deploy/</a> &nbsp;·&nbsp; <b>官方 iOS 客戶端</b>：<a href="https://apps.apple.com/app/id6835508934">App Store</a> &nbsp;·&nbsp; <b>上游原版</b>：<a href="https://github.com/GHSaiMo/antigravity-mobile">GHSaiMo/antigravity-mobile</a>
</p>

---

## 為什麼推薦這個增強版？（真實需求與網路架構）

原版 **Multigravity (`mgy`)** 已是非常優秀的單機與區網多機行動伴侶。但在真實日常開發中，多台電腦往往分散在不同網路，也希望能由自家設備掌控中樞入口——這正是本增強版誕生的原因：

### 真實痛點與典型架構（家用軟路由 / NAS / VPS 通用）
- **把 Hub 部署在家裡 24 小時在線的本地軟路由（或 NAS / 輕量 VPS）**：手機端使用未改動的官方 App Store / Android App **只需配對一次固定域名入口**，就能同時管理**家裡區網內的主機**（零延遲直連）以及**公司內網開發機 / 外出隨身筆電**（出站 WSS/`yamux` 反向隧道穿透防火牆與 NAT，免開連接埠、免 VPN、切換 Wi-Fi/5G 熱點自動重連）。
- **休眠不失聯、權限更安心**：開發機休眠時軟路由上的 Hub 仍保留 `[節點·離線]` 會話與專案快照；重要機器可設 `read_only` / `deny_paths`；跨機 `/btw` 與斜線指令也可精準路由。

```text
                     手機 / iPad / 瀏覽器
       （直接使用官方 App Store / Android App / PWA，零改動）
                             │
              HTTPS / WSS（自有網域 + DDNS/反代，可選強制 E2EE）
                             ▼
       家裡本地軟路由（或 NAS / 輕量 VPS · 24h 在線統一中樞）
         Nginx / Caddy HTTPS 反代 ──► mgy hub -headless
           │                       │                       │
        區網直連               出站 WSS/yamux          出站 WSS/yamux
   （同網段 / 6位確認碼）    （免開埠 / 穿公司防火牆）   （切 Wi-Fi/熱點自動重連）
           ▼                       ▼                       ▼
    家裡桌機 / 伺服器         公司開發機             隨身筆電
     mgy / mgy node          mgy node -tunnel        mgy node -tunnel
```

- **推薦本增強版**：擁有 **2 台以上跨網路電腦**、想在**本地軟路由 / NAS / VPS** 自建 24 小時多機中樞、免開埠免 VPN 穿透內網，並需要離線快照與節點安全策略。
- **使用上游原版即可**：僅有單台主力電腦或全部在同一個區網內，直接使用 [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile) 即可。

> [!NOTE]
> **已測環境與平台適配說明（請謹慎評估）**：作者本人的日常設備均為 **Apple 全家桶（macOS 開發機 + iOS / iPadOS 官方客戶端）**，並將 **`mgy-hub` 部署在 Linux 環境（家用軟路由）** 中運行。目前本增強版僅針對 **「Linux 端 `mgy hub` + macOS 開發機節點 + iOS/iPadOS 客戶端」** 這一組合完成了完整的日常適配與實測。雖然有提供全平台預編譯檔，但 **Windows**、**將 Linux 作為主力開發機（執行 Antigravity 節點）** 以及 **Android 端** 均**尚未經過完整實機測試**，在這些平台使用前請務必謹慎並先備份設定，也非常歡迎社群朋友協助測試與回報！

**歡迎回饋與交流**：本增強版最初是為了滿足我自己的多機跨網需求所做的延伸擴充。**個人能力與精力有限**，難免有考慮不周或實作不夠完善之處，誠摯歡迎各位前輩與開發者指正！若使用過程遇到任何 Bug、部署踩坑，或有新功能需求與建議，歡迎直接開 [**GitHub Issue**](https://github.com/tuzkil/antigravity-mobile/issues) 或提交 PR 一起改進。

---

## 快速開始（安裝增強版 `mgy`）

### 1. 一鍵安裝增強版桌面／伺服器閘道 (`mgy`)

支援 **macOS (Apple Silicon / Intel / Universal)**、**Linux (amd64 / arm64 / NAS / VPS)** 與 **Windows (x86_64)**，採用固定版本標籤的 GitHub 官方腳本，從**本倉庫 Releases** 下載預編譯包並以 GitHub 官方 `checksums.txt` 驗證 **SHA-256**：

**macOS / Linux / Windows (Git Bash)：**
```bash
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/install.sh | bash
```

**Windows (PowerShell)：**
```powershell
irm https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/install.ps1 | iex
```

<details>
<summary>先檢視再執行 / 手動下載驗證 SHA-256 / 原始碼編譯</summary>

> 不建議直接將第三方鏡像站回傳的腳本透過管線輸入 `bash` 或 `iex`。如需手動驗證可採以下方式：

```bash
# 1) 先下載固定版本腳本檢查後再執行
curl -fsSLO https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/install.sh
less install.sh && bash install.sh

# 2) 或手動下載 Releases 壓縮檔與 checksums.txt 校驗 SHA-256
shasum -a 256 -c checksums.txt

# 3) 原始碼編譯（需 Go 1.26+）
go build -o ./bin/mgy ./cmd/gateway
```
</details>

><sub>如需安裝原作者原版閘道，請前往上游倉庫 [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile)。完整架構與多機反向隧道部署請見 [docs/mgy-hub-tunnel.md](docs/mgy-hub-tunnel.md) 與 [deploy/](deploy/README.md)。</sub>

### 2. 安裝官方行動端／開啟網頁端（零改動 100% 相容）
- **iOS**：直接前往 **[App Store 下載官方 Multigravity](https://apps.apple.com/app/id6835508934)** 或加入 **[TestFlight 公開測試](https://testflight.apple.com/join/YM7f4aSK)**。
- **Android**：前往上游官方 [Releases](https://github.com/GHSaiMo/antigravity-mobile/releases/latest) 下載簽章正式版 `Multigravity-v1.3.0.apk`。
- **PC 網頁工作台／手機 PWA**：已內建於增強版 `mgy` 執行檔，直接以瀏覽器開啟即可使用。

### 3. 啟動使用
```bash
# 1) 在軟路由 / NAS / VPS 啟動無頭 Hub
mgy hub -headless -host 127.0.0.1 -port 58900 -no-discovery -name CloudHub
# 2) 簽發短時一次性入網令牌並讓工作站接入（詳見 docs/mgy-hub-tunnel.md）
mgy hub enroll -name Mac-Work
mgy node -hub https://hub.example.com -enroll <一次性令牌> -name Mac-Work -no-discovery

# 或單機快速啟動（與上游原版完全一致）
mgy
```
閘道於前景啟動後自動接入多地域 E2EE 中繼池（**免下載 `cloudflared`**），並於終端機顯示**永久專屬公網子網域（`https://<8位ID>.multigravity.app`）**與一次性配對 QR Code，手機掃碼或 PC 瀏覽器輸入配對碼即可秒連。

### 4. 從原作者原版切換至本增強版（風險提示與操作說明）

> [!WARNING]
> **切換前請先了解：**
> 1. **非官方社群分支**：本增強版為基於上游 MIT 授權維護的社群擴充版，請評估後再部署於生產或敏感環境。
> 2. **自動更新來源變更**：切換後 `mgy update` 與手機 App 閘道更新會預設改抓 **`tuzkil/antigravity-mobile`**，不會第一時間跟隨原作者發版。
> 3. **Homebrew / WinGet 覆蓋風險**：若先前透過 `brew install GHSaiMo/tap/mgy` 或 `winget install GHSaiMo.Multigravity` 安裝原版，**請務必先解除安裝**，避免日後套件管理員升級時把增強版覆蓋回原版。
> 4. **公網反代安全**：啟用跨公網反向 WSS 隧道時請使用 ≥32 位元組隨機 `MGY_HUB_SECRET`、`MULTIGRAVITY_DISABLE_QUERY_TOKEN=1`、正式 TLS 憑證（生產環境嚴禁 `-insecure`）並建議啟用 `MGY_FORCE_E2EE=1`。
> 5. **平台實測範圍**：目前僅在「Linux 部署 `mgy-hub` + macOS 工作站節點 + iOS/iPadOS 客戶端」組合完成充分實測；Windows、Linux 主力開發機與 Android 端均未完整實機測試，切換前請謹慎評估並備份。

**無損切換步驟（`~/.multigravity/` 設定與手機配對憑證完全相容，無須重新掃碼）：**
1. 先備份設定：`cp -r ~/.multigravity ~/.multigravity.bak`（Windows：`Copy-Item -Recurse "$HOME\.multigravity" "$HOME\.multigravity.bak"`）。
2. 若曾用 Homebrew / WinGet 安裝原版，先執行 `brew uninstall mgy` 或 `winget uninstall GHSaiMo.Multigravity`（不影響 `~/.multigravity/`）。
3. 執行上方本倉庫一鍵安裝腳本，或直接執行 `MULTIGRAVITY_REPO=tuzkil/antigravity-mobile mgy update -force` 覆蓋切換。
4. 執行 `mgy service restart` 重啟背景服務，並以 `mgy version`（應含 `-hub.`）與 `mgy update help` 確認預設來源已切至 `tuzkil/antigravity-mobile`。
5. **隨時切回原版**：執行 `MULTIGRAVITY_REPO=GHSaiMo/antigravity-mobile mgy update -force && mgy service restart` 即可無損還原。

---

## 🖼️ 介面一覽

<table>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_01_home_apns.jpg" alt="全域視野與原生 APNs 推播" /><br/><b>全域視野與推播</b><br/><sub>原生 APNs 審批推播、狀態徽章、背景任務與 5h 額度條</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_02_island_widget.jpg" alt="動態島與主畫面 4x4 小工具" /><br/><b>動態島與主畫面小工具</b><br/><sub>精簡動態島進度提醒 + 主畫面 4×4 額度與活躍對話小工具</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_03_island_approval.jpg" alt="動態島展開一鍵審批" /><br/><b>動態島一鍵審批</b><br/><sub>長按展開動態島，離席無須開 App 直接允許或拒絕高風險指令</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_04_lockscreen_live.jpg" alt="鎖定螢幕即時活動與推播" /><br/><b>鎖定螢幕即時活動</b><br/><sub>鎖定螢幕卡片即時追蹤步驟與互動審批，與原生 APNs 推播連動</sub></td>
  </tr>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_05_quota_accounts.jpg" alt="即時額度與多帳號熱切" /><br/><b>帳戶與額度看板</b><br/><sub>5h / 每週額度均速刻度、Ultra / Pro / Free 多帳號熱切換</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_06_token_history.jpg" alt="Token 歷史 20 週熱力圖" /><br/><b>Token 歷史熱力圖</b><br/><sub>20 週活躍密度、快取命中率與 Gemini 4 Neon 等各模型消耗明細</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_07_model_picker.jpg" alt="Gemini 4 Neon 雙欄選檔" /><br/><b>雙欄模型選檔</b><br/><sub>滑動直選 Gemini 4 Neon (Extra/High)、Orchestrator 與 Opus 5.5</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_08_cmd_approval.jpg" alt="高風險生產指令安全審批" /><br/><b>高風險指令安全門禁</b><br/><sub>唯讀預檢摘要 + 完整指令預覽，細粒度授權或拒絕執行</sub></td>
  </tr>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_09_swarm_hive.jpg" alt="Swarm 多代理像素蜂巢拓撲" /><br/><b>Swarm 蜂群拓撲</b><br/><sub>桌面級 `/teamwork` 蜂巢視圖、像素蜜蜂分工與協作板回放</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_10_plan_mermaid.jpg" alt="方案預覽、Mermaid 與一鍵 Proceed" /><br/><b>方案與架構放行</b><br/><sub>離線 Mermaid 架構圖與實施計畫同屏預覽，一鍵 Proceed</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_11_workflow_subagents.jpg" alt="動態多代理工作流" /><br/><b>並行子代理工作流</b><br/><sub>並發 Sub-Agents 狀態網格、進度追蹤與獨立對話穿透查看</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/zh/screen_12_changes_diff.jpg" alt="對話改動 Diff 審查" /><br/><b>程式碼改動審查</b><br/><sub>精簡檔案改動清單、增刪行數統計與行級程式碼 Diff 直覽</sub></td>
  </tr>
</table>

> 以上截圖均來自用戶端內建**離線展示模式**（v1.3.0 原生深色介面，完整對齊 Antigravity 2.36.0 真實協定與系統級動態島／鎖定螢幕即時活動／主畫面小工具），下載後未配對即可零設定直接體驗。

### 📱 iPhone Duo 摺疊形態原生適配

針對 **iPhone Duo** 摺疊形態與 iOS 27.1+ 特性進行全端原生適配：闔蓋外螢幕自動啟用側邊縱向工具列與置中對話標題；展開 180° 切換 342pt 比例雙欄工作台並統一頂部導覽列；**Book 90° 半折姿態**透過 `ReservedRegion (.division)` 將分欄邊界精準對齊實體摺痕，同時由 `ChatSessionStore` 在摺疊／展開／旋轉全過程中零中斷保留活躍串流與草稿狀態。

<p align="center">
  <img src="images/zh/duo_showcase.jpg" alt="Multigravity for iPhone Duo —— 闔蓋縱軌與 Book 姿態實體摺痕對齊雙欄協同" width="760" />
</p>

<table>
  <tr>
    <td align="center" valign="top" width="33%"><img src="images/zh/duo_01_inner_workflow.jpg" alt="iPhone Duo 展開雙欄並發子代理工作流" /><br/><b>展開雙欄 · 並行子代理</b><br/><sub>342pt 比例側欄 + 統一頂欄，左覽全域對話與 5h 額度、右控並行 Sub-Agents</sub></td>
    <td align="center" valign="top" width="33%"><img src="images/zh/duo_02_inner_mermaid.jpg" alt="iPhone Duo 展開雙欄離線 Mermaid 架構圖與一鍵 Proceed" /><br/><b>展開雙欄 · Mermaid 方案放行</b><br/><sub>寬幅內螢幕原生算繪離線暗黑 Mermaid 拓撲與指標表，審定後一鍵 Proceed</sub></td>
    <td align="center" valign="top" width="33%"><img src="images/zh/duo_03_inner_step_plan.jpg" alt="iPhone Duo 展開雙欄步驟清單卡與即時聚焦計時器" /><br/><b>展開雙欄 · 步驟清單與計時</b><br/><sub>桌面 1:1 即時步驟清單、聚焦耗時計時與背景常駐任務雙欄同屏盡覽</sub></td>
  </tr>
</table>

---

## ✨ 重點特性

### 1. 四端一致的即時串流體驗、新對話啟動台與智慧輔助套件
- **四端全涵蓋、四語原生介面與一機多主機**：原生 **iOS**（SwiftUI / Swift 6，含 **iPhone Duo** 摺疊機與主畫面快捷操作）、原生 **Android**（Jetpack Compose Material 3，設定頁內建 5 檔即時語言切換）、零建置嵌入式 **PWA Web** 與**桌面工作台（`/`）**，全端支援**繁體中文 / 简体中文 / English / 日本語**四語自適應，支援**解耦多主機自由切換**及「設定 → 關於 → 主機更新」遠端一鍵自更新 `mgy` 閘道。
- **雙態「新對話啟動台（New Chat Launchpad）」與跨裝置快捷方式**：支援精簡聚焦 ↔ 探索展開雙態切換，一鍵發起常用斜線指令、提示詞範本與工作流並跨裝置同步置頂編排；支援**依帳號同步主／副模型偏好**一鍵快切。
- **智慧輔助套件（AI Assist）**：透過本機 Antigravity 原生介面無狀態執行（零額外對話、跨裝置同步），並支援**自訂 API Key、閘道 Provider 目錄與遠端 `/models` 即時拉取**；內建**智慧翻譯**（對話標題、大綱章節、**步驟／思考按展開懶翻譯防 Token 暴漲**、即時狀態與 iOS 動態島）、**下一步提示詞建議膠囊**（輕按填入、長按 1.5 秒直傳）與**長對話防失憶**（`/compact` 後原生 `PreInvocation` Hook 自動回灌上下文）。
- **桌面級步驟計畫卡片、離線 KaTeX 與按需全螢幕輸入**：原生重現步驟計畫卡片、**非破壞性按需全螢幕輸入框**、**對話排序模式**、可展開 `Working` 列、**手動捲動暫停自動跟隨**與超過 64 MiB 超大對話軌跡串流解碼；支援 180+ 語言離線語法高亮、高對比淺色行內程式碼（`#D97706`）、詞級行內 Diff、**全端離線 KaTeX（內建 `mhchem` 與本機字型）**、離線 Mermaid 自動修復、**雙級高畫質圖**、**可互動 HTML 產物預覽卡片**、**MCP Apps (`ui://`) / Generative UI** 與高密度 PDF 懶載入預覽。

### 2. 關鍵決策、Antigravity 2.36.0 原生能力與模型協同
- **原生互動卡片、單對話權限覆寫與高風險 Diff 預檢**：完整支援單選與多選 `ask_question`、帶摘要標頭與可折疊 Diff 預覽的高風險指令審批、**Agent Inbox 審批置頂**、限定工作區寫入授權、**單對話權限模式覆寫**（`Review` / `Auto` / `Turbo`）與未信任工作區一鍵授信。
- **完整對齊 Antigravity 2.36.0 原生生態**：支援 **Gemini 4 Neon**（含 `XHigh` 思考檔）、子選單分組的 **Orchestrator (Neon / Carbon / Argon)**、Hydrogen / Carbon / Claude 5.5 全系模型與即時額度池預覽；涵蓋**瀏覽器即時預覽（Live View）與觸控接管**、**遠端 SSH 主機管理**、**外掛市集檢索與 Plugin/MCP OAuth 閉環**、工作區程式碼搜尋、產物快照、Worktree PR 與 `agy CLI` 語音中繼狀態偵測。
- **方案放行、`/btw` 內收抽屜與多斜線指令**：支援一鍵 `Proceed`、對話封存／取消封存、Fork/Worktree 分叉、程式碼復原、單則訊息組合多條有序 `/slash` 指令，以及貼合卡片底部的 `/btw` 旁路抽屜；點按 `/skill` 徽章直達 `SKILL.md` 預覽。

### 3. 多代理工作流、Swarm 蜂群看板、終端機與自動化
- **動態工作流全生命週期 (`run_workflow`)**：內建常用範本快捷發起，攔截 Python 編排腳本並彈出安全審批卡，即時呈現階段流水線、顯示**真實執行模型**的並發子代理網格、終端機日誌與 JSON 產物。
- **Swarm 協作板與即時終端機**：桌面級 `/swarm` 蜂群協作板（分頁、完整 Markdown 巢狀清單、懸浮回底按鈕與運行中蜂群置頂）；原生接入 PTY 終端機 WebSocket 串流、MCP Server 開關熱更新與 Agent Memories 讀寫。
- **桌面級排程任務與背景任務中心**：三端支援用 Prompt 建立排程任務、詳情編輯、立即執行與啟停 Automations，並跨對話監控全域背景任務與即時日誌。

### 4. 全雙工即時語音與多模態輸入
- **即時語音通話、聽寫與朗讀**：全端支援 Antigravity 全雙工語音協定（iOS 啟用硬體級回聲消除 AEC）、原生串流語音聽寫、回覆語音朗讀與倍速播放。
- **多模態輸入與產出**：支援 `@` 上下文提及、相簿切換器與**橫向滑動多選（含邊緣自動捲動）**、影音（`≤200MB`，含 `.amr` 語音）與一般檔案（`≤50MB`）的 **E2EE `req-bin2` 串流上傳與冪等重試**、**微信聊天紀錄 ZIP 離線封存與原生排版預覽**、雙端統一長按自由選詞浮層、iOS 文件掃描、AI 生圖與 7 款精選配色長圖海報分享。

### 5. 上下文水位拆解、閾值自動切號與額度儀表板
- **即時上下文水位拆解與速率**：頂部狀態列即時顯示上下文圓環、**Context Breakdown 佔比拆解與 Top 3 步驟直跳定位**、`TTFT / TPS` 生成速率，逼近上限時提供一鍵 `/compact` 救援卡片。
- **低風控額度重新整理、備用重置額度、經典名著彩蛋與 Token 三視圖圖表**：即時監控 Claude / Gemini（5h & Weekly）、Argon 與唯讀**備用重置額度（Banked Quota Resets）**；主帳號直讀本機 LS、備用號零背景輪詢改採 **Cockpit Tools v1.5+** 10 分鐘冷卻懶載入；內建空閒安全自動切號、可滑動 **Token 歷史三視圖輪播**與**四語全球經典名著 Token 消耗彩蛋**。
- **全尺寸額度與活躍對話小工具 & CarPlay 即時步驟（iOS）**：涵蓋鎖定螢幕與主畫面全尺寸額度小工具、`AgentStatusWidget`、StandBy、iOS 26 CarPlay 與 Apple Watch 智慧疊放。

### 6. 行動端工程閉環與外設生態
- **程式碼與工作區管理直達**：支援首頁依專案／Chat 原地篩選、新建本機工作區、**附本機目錄選擇器、原地新建資料夾與非同步進度的 GitHub 倉庫 Clone**、對話全文秒搜（SQLite FTS5）、匯出 Markdown、查看 `Changes` Diff、快取加速 `git status` 與原生 `Commit & Push`／分支管理；對話清單與氣泡自動關聯 **GitHub PR 即時狀態膠囊與詳情彈窗**，並內建 `/slash` 斜線指令、操作提示手勢指南與 MCP／技能健康看板。
- **跨端游標與實體外設**：Follow-Me 游標引擎智慧仲裁桌面與行動端活躍對話；支援 `integrations/yoooclaw/` 隨身硬體按鍵語音直連注入活躍對話。

### 7. 零知識端對端加密、永久專屬子網域與動態島隱私控制
- **永久專屬子網域、多地域 E2EE 中繼池與免重配 SSO**：預設免 `cloudflared` 接入零知識多節點 VPS 中繼池（丟包感知測速、遲滯釘選、休眠喚醒快探、自動故障切換），提供**永久專屬公網子網域（`https://<8位ID>.multigravity.app`）直達 PC 桌面工作台（非 PWA）**並內建中央 SSO 憑證保險箱與 503 自癒切節點免重配；同步支援 **[自建中繼（BYO-Relay）](docs/self_hosted_relay_guide_zh_hant.md)**、**[IPv6 直連（雙堆疊／原生 HTTPS）](docs/ipv6_direct_guide_zh_hant.md)**、區網 Wi-Fi 與 Tailscale 並發擇優。
- **依裝置語言四語推播、動態島三檔隱私控制與安全守護**：iOS 原生 **APNs 推播、鎖定螢幕快捷審批與遠端動態島即時活動**（支援**全部顯示 / 鎖定時隱藏 / 全部隱藏**三檔摘要隱私控制與 30 秒智慧節流）與 Android **FCM**，依各配對裝置語系原生輸出 **繁體中文 / 简体中文 / English / 日本語**，支援 `MGY_PUSH_REDACT` 推播脫敏、任務停滯告警與工作期動態防休眠守衛。
- **零知識 E2EE v2 與本機優先安全架構**：內建 **E2EE v2**（ECDH P-256 + HKDF-SHA256 + AES-256-GCM + 防重放與 WS 序號保護），中繼明文直拒（HTTP 426），憑證存於系統 Keychain / EncryptedSharedPreferences。

---

## 🏛️ 架構概覽

```text
行動端 (iOS / Android / PWA) ──[LAN / Tailscale / Zero-Knowledge E2EE Relay / Cloudflare HTTPS]──▶ mgy Go 閘道 ──▶ Antigravity Core (language_server)
```

| 層級 | 核心元件 | 說明 |
| :--- | :--- | :--- |
| **行動用戶端** | iOS (SwiftUI) · Android (Compose) · PWA (`web/`) | 完整互動體驗、透明 E2EE 傳輸、即時語音、工作流看板、額度與 Token 稽核 |
| **本機閘道 (`mgy`)** | Go 單一執行檔 (`cmd/gateway` / `internal/`) | 實例自癒探索、E2EE 中繼/WS/ConnectRPC 代理、FTS5 全文檢索、額度與推播引擎 |
| **遠端與外設** | 零知識中繼池 (`mgy-relay`) · Cloudflare Tunnel · YoooClaw | 端對端加密多地域中繼、自動備援切換、多鏈路並發測速、穿戴式硬體語音網橋 |

---

## 🛠️ 常用 CLI 與設定

```bash
mgy                  # 前景啟動閘道並列印配對 QR Code
mgy service install  # 註冊開機自動背景常駐服務 (macOS launchd / Linux systemd / Windows 工作排程)
mgy service status   # 查看背景服務狀態與日誌 (支援 start / stop / restart / logs -f / uninstall)
mgy update           # 檢查並一鍵自更新 mgy 閘道 (可指定版本，如 mgy update v1.3.0)
mgy pair             # 產生新的 5 分鐘配對 QR Code (支援 -copy / -uri / -hub 6 碼 Hub 接入碼)
mgy hub              # 啟動多機聚合 Hub（自動掃描區網 mgy，支援 -headless）
mgy hub pair <名稱>  # 透過 6 碼確認碼接入區網普通 mgy（亦可用 mgy hub scan 掃描）
mgy cockpit          # 設定 Cockpit 報表服務與 Token
mgy cloudflare       # 設定 Cloudflare 穿透隧道 (別名: mgy cf)
mgy list             # 查看已配對裝置
mgy clear all        # 撤銷所有已配對裝置 (或 mgy clear <dev_id>)
mgy help             # 查看完整指令與啟動參數
```

- **預設設定目錄**：`~/.multigravity/.env`（自動相容遷移舊版 `~/.antigravity-mobile/`）。
- **核心環境變數**：`MULTIGRAVITY_PORT` (`58900`)、`CF_TUNNEL_ENABLED` (`1`)、`APNS_ENABLED` (`1`)、`MGY_PREVENT_SLEEP` (`1`)、`MGY_LANG` (`zh` / `zh-Hant` / `en` / `ja` 自動偵測)、`MULTIGRAVITY_LOG_LEVEL` (`info`)。
- **進階文件**：完整索引見 [文件中心](docs/README.md)——含 [自建中繼節點（BYO-Relay）指南](docs/self_hosted_relay_guide_zh_hant.md) · [IPv6 直連設定指南](docs/ipv6_direct_guide_zh_hant.md) · [多機聚合 Hub 指南](docs/hub_guide_zh_hant.md) · [安裝與維運指南](docs/installation_and_testing_guide_zh_hant.md) · [iOS 本機建置指南](docs/ios_build_guide_zh_hant.md) · [language_server RPC 說明](docs/ls_rpc_integration_notes.md)。

<details>
<summary>🗑️ 徹底解除安裝閘道與清理設定</summary>

```bash
# macOS / Linux / Git Bash（GitHub 官方固定版本標籤）
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/uninstall.sh | bash
```

```powershell
# Windows PowerShell（GitHub 官方固定版本標籤）
irm https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.5/scripts/uninstall.ps1 | iex
```
*（支援 `--keep-config` 保留設定或 `--keep-cf` 保留 Cloudflare 引擎）*
</details>

---

## 💻 原始碼編譯

```bash
make build          # 編譯 bin/mgy
make run            # 本機測試執行
make install-local  # 安裝至 ~/.local/bin/mgy
make test           # 執行 Go 單元與整合測試
```

---

## ⚖️ 行動端操控 Google Antigravity 主流方案比較

| 能力維度 | 官方 Remote Control（Web PWA） | 遠端桌面（RDP / RustDesk / VNC） | 第三方跨模型套殼用戶端 | **Multigravity（原生本機伴侶 · MIT）** |
| :--- | :--- | :--- | :--- | :--- |
| **原生 iOS / iPadOS / Android App** | 僅手機瀏覽器 / 網頁 PWA | 通用桌面畫面串流 | 獨立第三方前端（各異） | **原生 SwiftUI（App Store 正式上架）+ Jetpack Compose（Android）** |
| **完整保留官方原生 Antigravity 本體** | 是 | 是（直接操作桌面 GUI） | 替換或外掛殼層（Skills / 用量易受限） | **是——本機 `mgy` Go 閘道直連官方原版 Antigravity IDE/CLI** |
| **鎖定螢幕審批與動態島即時追蹤** | 網頁通知（iOS 背景受限） | 無（需手動切入畫面縮放） | 視平台而定，通常無動態島 | **原生 APNs 鎖定螢幕一鍵允許／拒絕、遠端動態島與即時活動** |
| **5h / 每週額度、快取命中與 Token 稽核** | 基本狀態檢視 | 僅能看電腦螢幕 | 常缺失 Antigravity 真實額度同步 | **全 5 池 5h/7d 均速儀表板、iOS 全尺寸小工具、20 週熱力圖與掉快取告警** |
| **企業 / GCP / macOS 宿主持久相容** | 受官方雲端灰度與企業策略限制 | 需維持高頻寬圖形桌面 | 依賴第三方服務或 ACP 協定支援 | **全支援——本機閘道自託管，支援區網、Tailscale、IPv6 與 E2EE 中繼** |
| **端對端加密與隱私邊界** | 雲端工作階段中轉 | 依賴遠控服務商中轉 | 依賴第三方後端 | **零知識端對端加密（`mgy-e2ee-v1`）、零埋點、全量 MIT 開源可稽核** |
| **費用與免配對體驗** | 免費（隨 Google AI 訂閱） | 免費 / 付費 | 免費 / 訂閱制 | **100% 免費開源無內購，iOS 內建零設定離線 Demo 模式** |

## ❓ 常見問題（FAQ）

- **Google Antigravity 有原生 iOS / Android 手機 App 嗎？**  
  Google 官方目前提供網頁版 Remote Control（PWA），尚未推出獨立原生 App。**Multigravity**（開源倉庫 `GHSaiMo/antigravity-mobile`、官網 [multigravity.app](https://multigravity.app/)）是社群獨立維護的 **MIT 開源原生 iOS / Android 行動伴侶**，專為希望獲得原生流暢度、鎖定螢幕 APNs 快捷審批、動態島即時步驟、桌面／鎖定螢幕額度小工具與完整 `/swarm` 看板的開發者打造。
- **Multigravity 與桌面多開腳本（如 `multigravity-pro`）或第三方套殼工具有何區別？**  
  Multigravity 是專注**手機與跨端遠端操控**的原生行動伴侶（命令列工具為 `mgy`），與桌面多開腳本無關，也**不是**第三方 AI 套殼或 API 代理。所有模型呼叫、Skills、MCP 工具與 `/swarm` 編排仍 100% 在你電腦上的官方原版 Antigravity 內本機執行。
- **程式碼或 Google 帳號憑證會上傳到開發者伺服器嗎？**  
  不會。Multigravity 不擷取 Google 登入憑證，也不直連 Google 後端；手機僅與你電腦本機執行的 `mgy` 閘道通訊。經公網中繼路徑傳輸時強制啟用 **`mgy-e2ee-v1` 端對端加密**（ECDH P-256 + HKDF-SHA256 + AES-256-GCM，明文直拒 HTTP 426）；選配 APNs 推播中繼（`push.multigravity.app`）完全無狀態，無資料庫、不記錄訊息正文。
- **還沒安裝電腦端閘道前可以先體驗嗎？**  
  可以。[iOS App Store 正式版](https://apps.apple.com/app/id6835508934) 內建零設定**離線 Demo 模式**，下載後 5 秒即可完整體驗對話流、高風險審批卡片、`/swarm` 蜂巢拓撲、Mermaid 計畫審閱與 5h／週額度看板。

---

## 💬 社群與回饋

- ✈️ **Telegram 全球回饋群**：[t.me/mgyapp](https://t.me/mgyapp)（歡迎使用繁體中文、英文、日文交流回報）
- 𝕏 **官方帳號**：[@MultigravityApp](https://x.com/MultigravityApp)

<a id="wechat-group"></a>
### 💬 微信用戶群
<p align="center">
  <img src="images/wechat_group.jpg" alt="mgy 微信用戶群 QR Code" width="260" />
</p>

<a id="sponsor"></a>
### ☕ 贊助與支持
**Multigravity** 堅持免費開源、無廣告且核心功能不設付費牆，贊助將優先用於分攤以下長期維運開銷：

- 🌐 **多地域零知識中繼節點 (`mgy-relay`)** 與伺服器頻寬費用
- 🔔 **APNs / 推播服務** 與官網網域維運
- 🍎 **Apple Developer 開發者年費**（用於 iOS App Store 正式分發與 TestFlight 公測）

<p align="center">
  <img src="images/wechat_sponsor.jpg" alt="微信贊賞碼" width="240" />
</p>

---

<a id="acknowledgments"></a>
## 🙏 致謝

感謝以下社群夥伴為 Multigravity 提供的寶貴思路與建議：

- **[@tuzkil](https://github.com/tuzkil)**：貢獻了推播通知的 E2EE 以及多節點聚合閘道（`mgy hub`）的設計思路。

---

## 📄 開源授權

本專案採用 [MIT License](LICENSE) 開源授權，歡迎提交 Issue 與 Pull Request！
