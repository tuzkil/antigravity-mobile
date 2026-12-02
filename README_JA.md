# Multigravity Hub Enhanced (`mgy-hub` 拡張版)

<p align="center">
  <a href="README.md">简体中文</a> &nbsp;|&nbsp; <a href="README_ZH_HANT.md">繁體中文</a> &nbsp;|&nbsp; <a href="README_EN.md">English</a> &nbsp;|&nbsp; <b>日本語</b>
</p>

> **Google Antigravity 向け・インターネット越しマルチノード集約ハブ拡張版（`mgy-hub` Enhanced Fork）。**  
> 上流プロジェクト [**GHSaiMo/antigravity-mobile**](https://github.com/GHSaiMo/antigravity-mobile)（MIT License、`v1.3.0+` ベースライン `c3ffb91b`）の上に**低侵襲なプラグイン構造**で構築。単体 `mgy` および**無改造の公式 iOS App Store / Android / Web PWA クライアントと 100% 互換**を保ちつつ、**逆方向 WSS/`yamux` トンネル**・**レイヤー 2 全機能集約**・**オフラインスナップショット**・**`read_only` / `deny_paths` 安全ポリシー**・`/btw` およびノード横断スラッシュコマンド修正を追加しています。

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
  <img src="images/ja/hero.jpg" alt="Multigravity — Google Antigravity のネイティブモバイルコンパニオン" width="760" />
</p>

<p align="center">
   <b>拡張版リリース</b>：<a href="https://github.com/tuzkil/antigravity-mobile/releases/latest">Releases (v1.3.0-hub.4)</a> &nbsp;·&nbsp; <b>詳細ガイド</b>：<a href="docs/mgy-hub-tunnel_ja.md">日本語</a> / <a href="docs/mgy-hub-tunnel.md">简体中文</a> / <a href="docs/mgy-hub-tunnel_en.md">EN</a> &nbsp;·&nbsp; <b>テンプレート</b>：<a href="deploy/README.md">deploy/</a> &nbsp;·&nbsp; <b>公式 iOS アプリ</b>：<a href="https://apps.apple.com/app/id6835508934">App Store</a> &nbsp;·&nbsp; <b>上流リポジトリ</b>：<a href="https://github.com/GHSaiMo/antigravity-mobile">GHSaiMo/antigravity-mobile</a>
</p>

---

## この拡張版をおすすめする理由（実運用の課題とネットワーク構成）

上流の **Multigravity (`mgy`)** は単体 PC および同一 LAN 環境においてすでに非常に優秀です。一方で、日常的に複数ネットワークをまたいで複数台の開発機を使い分ける現場では、次のような課題がありました。

### 実際のニーズと課題
- **自宅に 24 時間稼働のローカルソフトルーターがある一方、開発機は複数拠点に分散**：自宅には DDNS・HTTPS リバースプロキシを備えたソフトルーター（24 時間稼働）とデスクトップ機／サーバーがあり、普段は社内ファイアウォール配下の会社 PC や、Wi-Fi／5G テザリングを切り替えながら使う持ち運びノート PC も併用している。
- **自宅ソフトルーターに Hub を集約し、スマホからは常に 1 つの入口だけで完結させたい**：無改造の公式 App Store / Android アプリを**一度だけペアリング**すれば、**自宅 LAN 内のマシン**も**外部ネットワークの会社 PC・ノート PC**もすべて一画面で管理したい。会社 PC 側のポート開放や各マシンごとの VPN 構築は不要にしたい。
- **PC がスリープしても履歴を見失わず、データも手元で完全管理**：中枢となる Hub を自宅のソフトルーター（または NAS / 軽量 VPS）上で常時稼働させることで、独自ドメイン直結のまま、開発機がスリープ・オフラインになっても **`[ノード名·Offline]` スナップショット**として直近の会話やプロジェクトを閲覧し続けられる。
- **安全かつ快適にマルチノード連携**：重要マシンは `read_only` や `deny_paths` で保護しつつ、スマホから別マシンの `/btw` やカスタムスラッシュコマンドを公式アプリ無改造のまま的確にルーティングしたい。

### 典型的なネットワーク構成（自宅ソフトルーター / NAS / VPS 共通）

```text
                    スマホ / iPad / ブラウザ
          （公式 App Store / Android アプリ / PWA 無改造）
                              │
         HTTPS / WSS（独自ドメイン＋DDNS/反代、任意で強制 E2EE）
                              ▼
      自宅ソフトルーター（または NAS / 軽量 VPS・24h 常時稼働 Hub）
        Nginx / Caddy HTTPS 反代 ──► mgy hub -headless
      ・統合認証入口 ・LAN+WAN 混合集約 ・オフラインスナップショット ・通知集約
          │                       │                       │
       LAN 直結               外向き WSS/yamux         外向き WSS/yamux
  （同一セグメント / 6桁コード） （ポート開放不要 / FW通過）  （回線切替時自動再接続）
          ▼                       ▼                       ▼
   自宅デスクトップ / サーバー   会社の開発機            持ち運びノート PC
      mgy / mgy node           mgy node -tunnel         mgy node -tunnel
   (スリープ時も履歴閲覧可)     (read_only / deny_paths)  (Wi-Fi/5G 無縫再接続)
```

### 本拡張版が向いているケース
- **本拡張版がおすすめ**：**2 台以上の PC を異なるネットワークで併用**しており（自宅＋会社＋持ち運びノート）、**自宅ソフトルーター / NAS / 軽量 VPS** と独自ドメインで **24 時間稼働のセルフホスト統合ハブ** を組みたい方、ポート開放や VPN なしで NAT 越えしたい方、オフラインスナップショット・読み取り専用/パス制限・ノード横断 `/btw` 修正を活用したい方。
- **上流オリジナル版で十分**：**メイン PC 1 台のみ**、または全マシンが**同一 LAN 内**で完結している場合は、原作者の [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile) をそのままご利用ください。

> [!NOTE]
> **実機検証済み環境と対応状況（ご注意ください）**：作者自身の普段の環境はすべて **Apple 製品（macOS 開発機 ＋ 公式 iOS / iPadOS クライアント）** で、**`mgy-hub` のみを Linux 環境（自宅ソフトルーター）に配置**して運用しています。そのため、現時点で十分な調整と実機検証ができているのは **「Linux 上の `mgy hub` ＋ macOS ノード ＋ iOS/iPadOS クライアント」** の組み合わせのみです。他プラットフォーム向けバイナリも提供していますが、**Windows**・**メイン開発機としての Linux（Antigravity ノード）**・**Android 端末** は**いずれも完全な実機テストを行えていません**。該当環境で試される際はバックアップのうえ慎重にご利用ください。テスト結果のフィードバックや不具合報告も大歓迎です！

**バグ報告・機能要望・ご指摘大歓迎**：この拡張版はもともと自身のマルチマシン・ネットワーク横断運用のニーズを満たすために作り始めたものです。**個人の力量や時間にも限りがあるため**、至らない点や改善の余地が多々あるかと思います。不具合やデプロイ時のつまずき、欲しい機能・改善アイデア、コードへのご指摘などがありましたら、ぜひ気軽に [**GitHub Issues**](https://github.com/tuzkil/antigravity-mobile/issues) や PR をお寄せください！

---

## 拡張版の主な追加機能（上流ネイティブ `mgy hub` との比較）

| 機能領域 | 上流ネイティブ `mgy hub`（`v1.3.0+`） | 本拡張版（`mgy-hub` Enhanced） |
| :--- | :--- | :--- |
| **マルチノード接続** | 同一 LAN 内の直接接続のみ | LAN 直結 ＋ **インターネット越し逆方向 WSS/`yamux` トンネル**（NAT 越え・ポート開放不要・VPN 不要・回線切替時自動再接続） |
| **公開アクセス構成** | 公式 E2EE リレーサブドメイン | **独自ドメイン ＋ Nginx / Caddy リバースプロキシ**に完全対応（`MGY_FORCE_E2EE=1` とも両立） |
| **オフライン体験** | スリープ／切断ノードが非表示 | **`[ノード名·Offline]` 会話＆プロジェクトスナップショット**＋ `hub_routes.json` ルート永続化 |
| **レイヤー 2 フル集約** | 会話・プロジェクト・検索・ファイル・承認 | **さらに統合**：同名パス識別、マルチノードターミナル、オートメーション、Sidecar UI、非同期クローン追跡、隠しサブエージェント |
| **安全ポリシー＆公開防御** | LAN レート制限 | **追加**：ノード単位 `read_only`・`deny_paths`、読み書き既定ノード分離、IP 単位レート制限・認証ロックアウト・ブラウザ遮断・`node_token` 乗っ取り防止 |
| **`/btw` とノード横断スラッシュコマンド** | 別ノードのコマンドが 400 になる場合あり | **修正済み**：デバイスフォーカス連動＆マルチノード集約 `/gateway/slash-commands`、`/btw`・`/workflow` 列挙値および添付/`@`対応、Fail-Closed ルーティング |

> 詳しい構成図・Nginx/Caddy/systemd/launchd/Docker テンプレート・運用ガイドは **[日本語完全ガイド (`docs/mgy-hub-tunnel_ja.md`)](docs/mgy-hub-tunnel_ja.md)** および **[`deploy/`](deploy/README.md)** をご覧ください。

---

## クイックスタート（拡張版 `mgy` のインストール）

### 1. ワンライナーで拡張版ゲートウェイ (`mgy`) をインストール

**macOS (Apple Silicon / Intel / Universal)**・**Linux (amd64 / arm64 / NAS / VPS)**・**Windows (x86_64)** に対応。固定リリースリグの GitHub 公式スクリプトから**本リポジトリの Releases** を取得し、GitHub 公式の `checksums.txt` による **SHA-256** 検証付きで導入します：

**macOS / Linux / Windows (Git Bash):**
```bash
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/install.sh | bash
```

**Windows (PowerShell):**
```powershell
irm https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/install.ps1 | iex
```

<details>
<summary>事前確認してから実行 / 手動 SHA-256 検証 / ソースからビルド</summary>

> 第三者ミラーサイト経由のスクリプトを直接 `bash` や `iex` へパイプ実行することは推奨しません。安全に手動検証する場合は以下の方法をご利用ください。

```bash
# 1) スクリプトを一度保存して内容を確認してから実行
curl -fsSLO https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/install.sh
less install.sh && bash install.sh

# 2) または Releases からアーカイブと checksums.txt をダウンロードして検証
shasum -a 256 -c checksums.txt

# 3) ソースからビルド（Go 1.26+）
go build -o ./bin/mgy ./cmd/gateway
```
</details>

><sub>上流オリジナル版をご利用の場合は [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile) をご覧ください。本拡張版のアップデート時は `mgy update` を実行するか、本リポジトリの [Releases](https://github.com/tuzkil/antigravity-mobile/releases/latest) から最新版を取得してください。</sub>

### 2. 公式モバイル／Web クライアントを利用（無改造 100% 互換）
- **iOS**：**[App Store から公式 Multigravity をダウンロード](https://apps.apple.com/app/id6835508934)**（日本語ネイティブ対応）または **[TestFlight パブリックベータ](https://testflight.apple.com/join/YM7f4aSK)**。
- **Android**：上流公式 [Releases](https://github.com/GHSaiMo/antigravity-mobile/releases/latest) から署名済み `Multigravity-v1.3.0.apk` をダウンロード。
- **PC Web / モバイル PWA**：拡張版 `mgy` バイナリに内蔵済みのため、そのままブラウザから利用できます。

### 3. 起動して接続

**パターン A：公開マルチノード Hub ＋ 逆方向 WSS トンネル（拡張版推奨）**
```bash
# 1) 自宅ソフトルーター / NAS / VPS で Headless Hub を起動（Nginx/Caddy 設定は deploy/ を参照）
export MGY_HUB_SECRET="$(openssl rand -hex 32)"
mgy hub -headless -host 127.0.0.1 -port 58900 -no-discovery -name CloudHub

# 2) Hub 側でワークステーション用の短時間・ワンタイム登録トークンを発行（任意で -readonly 指定可）
mgy hub enroll -name Mac-Work

# 3) 各開発機から逆方向トンネルで接続（初回登録時にノード固有のランダム node_token を自動保存）
mgy node -hub https://hub.example.com -enroll <ワンタイムトークン> -name Mac-Work -no-discovery

# 4) Hub 側でノード状態確認 ＆ QR コード表示
mgy hub status
mgy pair
```

**パターン B：単体マシン起動（上流オリジナルと完全互換）**
```bash
mgy
```
単体起動時は E2EE リレー経由で自動接続し QR コードを表示します。同一 LAN 内の 6 桁確認コード接続もそのまま利用できます（[docs/hub_guide_ja.md](docs/hub_guide_ja.md)）。

### 4. 上流オリジナル版からの切り替え（リスク注意事項・手順）

> [!WARNING]
> **切り替え前に必ずご確認ください：**
> 1. **非公式コミュニティフォーク**：本拡張版は MIT ライセンスに基づき個人で保守しているフォークであり、原作者公式リリースではありません。ソースコードと SHA-256 チェックサムは公開していますが、本番環境や重要端末への導入は十分ご確認のうえご判断ください。
> 2. **自動更新ソースの変更**：切り替え後、`mgy update` およびスマホアプリ内のゲートウェイ更新は **`tuzkil/antigravity-mobile`** を参照するようになります。上流の新バージョンは本フォーク側でマージ・検証後に追従リリースされます。
> 3. **Homebrew / WinGet 上書きリスク**：以前 `brew install GHSaiMo/tap/mgy` や `winget install GHSaiMo.Multigravity` で上流版を導入している場合、**先にパッケージマネージャー側をアンインストールしてください**。残したままだと次回の `brew upgrade` / `winget upgrade` で上流版に上書きされてしまいます。
> 4. **公開リバースプロキシのセキュリティ**：インターネット越し逆方向 WSS トンネルを使う場合は、32 バイト以上の強力な `MGY_HUB_SECRET`、`MULTIGRAVITY_DISABLE_QUERY_TOKEN=1`、正規 TLS 証明書（本番で `-insecure` 禁止）および `MGY_FORCE_E2EE=1` の併用を強く推奨します。
> 5. **実機検証の範囲**：現時点で十分に実機確認できているのは「Linux 上の `mgy-hub` ＋ macOS ノード ＋ iOS/iPadOS クライアント」のみです。Windows・メイン開発機 Linux・Android は未検証部分があるため慎重にご判断ください。

**データ保持のまま切り替える手順（`~/.multigravity/` の `.env` やスマホのペアリング情報は 100% 互換、再ペアリング不要）：**

1. **既存設定ディレクトリをバックアップ（推奨）**
   ```bash
   # macOS / Linux
   cp -r ~/.multigravity ~/.multigravity.bak
   ```
   ```powershell
   # Windows PowerShell
   Copy-Item -Recurse "$HOME\.multigravity" "$HOME\.multigravity.bak"
   ```
2. **Homebrew / WinGet 経由で導入していた場合は先に解除**（`~/.multigravity/` は消えません）
   ```bash
   # macOS / Linux (Homebrew)
   brew uninstall mgy
   ```
   ```powershell
   # Windows (WinGet)
   winget uninstall GHSaiMo.Multigravity
   ```
3. **本拡張版を上書きインストール（いずれかを選択）**
   - **方法 A（推奨）**：上記「クイックスタート → 1」の本リポジトリ用ワンライナースクリプト（`install.sh` / `install.ps1`）を実行。
   - **方法 B（既存スクリプト導入済みユーザー向け即時切替）**：
     ```bash
     # macOS / Linux
     MULTIGRAVITY_REPO=tuzkil/antigravity-mobile mgy update -force
     ```
     ```powershell
     # Windows PowerShell
     $env:MULTIGRAVITY_REPO="tuzkil/antigravity-mobile"; mgy update -force
     ```
4. **バックグラウンドサービスを再起動して確認**
   ```bash
   # バックグラウンドサービス運用中は再起動必須（Windows の install.ps1 は自動再起動済み）
   mgy service restart

   # バージョンと既定更新リポジトリを確認
   mgy version        # 1.3.0-hub.1 のように -hub. 付きバージョンが表示されること
   mgy update help    # MULTIGRAVITY_REPO の既定値が tuzkil/antigravity-mobile であること
   ```
   <sub>切替直後に古い更新キャッシュ通知が残る場合は `~/.multigravity/update_check.json` を削除するか `mgy update -check` を実行してください。</sub>

<details>
<summary>いつでも上流オリジナル版へ戻す方法</summary>

```bash
# macOS / Linux（既存ペアリング情報を保持したまま上流最新安定版へ戻せます）
MULTIGRAVITY_REPO=GHSaiMo/antigravity-mobile mgy update -force
mgy service restart
```

```powershell
# Windows PowerShell
$env:MULTIGRAVITY_REPO="GHSaiMo/antigravity-mobile"; mgy update -force
```
または [GHSaiMo/antigravity-mobile](https://github.com/GHSaiMo/antigravity-mobile) の公式インストーラー／`brew install GHSaiMo/tap/mgy` を再実行してください。
</details>

---

## 🖼️ 画面イメージ

<table>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_01_home_apns.jpg" alt="全体俯瞰と純正 APNs 通知" /><br/><b>全体俯瞰＆APNs 通知</b><br/><sub>純正 APNs 承認バナー、ステータスバッジ、バックグラウンドタスク、5h 枠</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_02_island_widget.jpg" alt="Dynamic Island とホームウィジェット" /><br/><b>Dynamic Island＆ウィジェット</b><br/><sub>コンパクト島の進捗表示＋ホーム画面 4×4 クォータ＆アクティブ会話</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_03_island_approval.jpg" alt="Dynamic Island 展開ワンタップ承認" /><br/><b>Dynamic Island ワンタップ承認</b><br/><sub>長押し展開でアプリを開かず本番コマンドを即座に許可・拒否</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_04_lockscreen_live.jpg" alt="ロック画面ライブアクティビティ" /><br/><b>ロック画面ライブアクティビティ</b><br/><sub>ステップ進捗と許可・拒否ボタン、APNs 通知をロック画面で完結</sub></td>
  </tr>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_05_quota_accounts.jpg" alt="アカウントと残枠ダッシュボード" /><br/><b>アカウント＆クォータ</b><br/><sub>5時間 / 週間クォータの消費ペース計、Ultra / Pro / Free 即時切替</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_06_token_history.jpg" alt="トークン履歴ヒートマップ" /><br/><b>トークン履歴＆内訳</b><br/><sub>直近 20 週ヒートマップ、キャッシュ率、Gemini 4 Neon 等モデル別集計</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_07_model_picker.jpg" alt="Gemini 4 Neon 2列モデルスイッチャー" /><br/><b>2列モデルスイッチャー</b><br/><sub>Gemini 4 Neon (Extra/High)・Orchestrator・Opus 5.5 をスライド即切替</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_08_cmd_approval.jpg" alt="本番コマンド安全承認ゲート" /><br/><b>高リスクコマンド承認</b><br/><sub>事前ドライラン結果と実行コマンドを明示し、細粒度で許可・拒否</sub></td>
  </tr>
  <tr>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_09_swarm_hive.jpg" alt="Swarm 蜂群 Hive グラフ" /><br/><b>Swarm 蜂群グラフ</b><br/><sub>デスクトップ同等の `/teamwork` Hive トポロジと共有ボードを可視化</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_10_plan_mermaid.jpg" alt="Mermaid 構成図とワンタップ進める" /><br/><b>プラン確認＆承認</b><br/><sub>オフライン Mermaid 構成図と実装計画を同時確認し、ワンタップで実行</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_11_workflow_subagents.jpg" alt="並列サブエージェントワークフロー" /><br/><b>並列サブエージェント</b><br/><sub>複数サブエージェントの進捗とステップをリアルタイムに一覧・詳細閲覧</sub></td>
    <td align="center" valign="top" width="25%"><img src="images/ja/screen_12_changes_diff.jpg" alt="この会話の変更 Diff プレビュー" /><br/><b>コード変更＆Diff 確認</b><br/><sub>変更ファイル一覧、追加・削除行数、インライン Diff を手元でレビュー</sub></td>
  </tr>
</table>

> *上記スクリーンショットはクライアント内蔵の**オフラインデモモード**（v1.3.0 ネイティブ日本語ダーク UI・Antigravity 2.36.0 準拠および実機 Dynamic Island / ロック画面ライブアクティビティ / ホームウィジェット）で撮影したもので、ペアリング前でもすぐ操作感を体験できます。*

### 📱 iPhone Duo 折りたたみネイティブ対応

**iPhone Duo** および iOS 27.1+ の折りたたみ体験にネイティブ最適化しています。閉じたカバー画面では純正の右側縦ツールバーと中央揃えのチャットタイトルを維持し、180° 展開時は 342pt 比率の 2 ペイン作業台＋統一トップバーへ自動切替。**Book 90° 姿勢**では `ReservedRegion (.division)` により分割境界を物理的な折り目にぴったり揃え、開閉や回転時も `ChatSessionStore` でストリーミング会話・下書き・スクロール位置を途切れず保持します。

<p align="center">
  <img src="images/ja/duo_showcase.jpg" alt="Multigravity for iPhone Duo — カバー縦レール＆Book姿勢の折り目揃え2ペイン作業台" width="760" />
</p>

<table>
  <tr>
    <td align="center" valign="top" width="33%"><img src="images/ja/duo_01_inner_workflow.jpg" alt="iPhone Duo 展開2ペイン 並列サブエージェントワークフロー" /><br/><b>展開 2 ペイン · 並列サブエージェント</b><br/><sub>342pt サイドバー＋統一ヘッダーで全会話・5h 枠と並列サブエージェントを同時操作</sub></td>
    <td align="center" valign="top" width="33%"><img src="images/ja/duo_02_inner_mermaid.jpg" alt="iPhone Duo 展開2ペイン オフライン Mermaid 構成図とワンタップ進める" /><br/><b>展開 2 ペイン · Mermaid プラン承認</b><br/><sub>大画面でオフライン Mermaid 構成図と基準指標を確認し、ワンタップで Proceed</sub></td>
    <td align="center" valign="top" width="33%"><img src="images/ja/duo_03_inner_step_plan.jpg" alt="iPhone Duo 展開2ペイン ステップ計画カードとリアルタイムタイマー" /><br/><b>展開 2 ペイン · ステップ計画＆計測</b><br/><sub>デスクトップ同等のステップチェックリスト・経過時間・並列タスクを 1 画面で監視</sub></td>
  </tr>
</table>

---

## ✨ 主な機能

### 1. 全プラットフォームで一貫したリアルタイム体験・Launchpad・AI アシストスイート
- **4 プラットフォーム・4 言語ネイティブ対応＆マルチゲートウェイ切替**：ネイティブ **iOS**（SwiftUI / Swift 6、**iPhone Duo** 折りたたみ対応＆ホーム画面クイックアクション搭載）、ネイティブ **Android**（Jetpack Compose Material 3）、組み込み **PWA Web**、**デスクトップワークベンチ（`/`）**のすべてで**日本語 / English / 简体中文 / 繁體中文**（その他言語は英語 UI へクリーンにフォールバック）に対応。**複数ホストの独立管理・横スワイプ切替**や、「設定 → バージョン情報 → ホスト更新」からの `mgy` 遠隔ワンタップ更新を備えています。
- **2 状態「新規チャット Launchpad」＆アカウント別モデル同期**：コンパクト／展開の 2 状態で使えるモバイル Launchpad と端末間同期ショートカットにより、スラッシュコマンドやワークフローを即座に起動。アカウントごとの**メイン／サブモデル設定も端末間で自動同期**します。
- **AI アシストスイート**：ローカル Antigravity ネイティブ RPC でステートレス実行（余計な会話生成なし・端末間設定同期）し、**カスタム API キー＆リモート `/models` 選択**にも対応。**スマート翻訳**（タイトル・見出し・**展開時のみの遅延ステップ／思考翻訳でトークン消費を抑制**・リアルタイム状態・iOS Live Activity 翻訳）、**次プロンプト提案チップ**（タップで入力・1.5 秒長押し直送信）、**ロングセッション記憶保護**（`/compact` 後の自動再注入 Hook）を搭載します。
- **ステップ計画カード・オフライン KaTeX＆オンデマンド全画面コンポーザー**：全クライアントで**ステップ計画カード**・**非破壊のオンデマンド全画面コンポーザー**・**会話ソートモード**・`Working` 行・**手動スクロール時の自動追従一時停止**・**全ターン目次＆64 MiB 超履歴のストリーミング復号**をネイティブ実装。180 言語以上の構文ハイライト、高視認ライトモード・インラインコード（`#D97706`）、単語単位 Diff、**オフライン KaTeX 数式（`mhchem`・ローカルフォント同梱）**、Mermaid 自動修復、**インタラクティブ HTML 成果物カード**、テーマ注入 **MCP Apps (`ui://`) / Generative UI**、高密度 PDF プレビューを備えています。

### 2. 重要な意思決定・Antigravity 2.36.0 ネイティブ機能・モデル連携
- **インタラクティブ承認・会話別権限上書き・高リスク Diff プレビュー**：単一＆**複数選択 `ask_question`**、要約ヘッダー＋折りたたみ Diff 付き高リスクコマンド承認、**Agent Inbox 承認ピン留め**、スコープ限定書き込み承認、**会話ごとの権限モード上書き**（`Review` / `Auto` / `Turbo` のタップ循環＆スライドアップ選択）、プラグイン権限取り消し、未信頼ワークスペースのワンタップ信頼付与に対応します。
- **Antigravity 2.36.0 に完全準拠**：**Gemini 4 Neon**（`XHigh` 思考レベル）、サブメニュー整理された **Orchestrator (Neon / Carbon / Argon)**、Hydrogen / Carbon / Claude 5.5 とプール残量表示に対応。さらに**ブラウザライブプレビュー＆操作引き継ぎ**、**リモート SSH ホスト管理**、**プラグインマーケット検索＆Plugin/MCP OAuth 完結**、ワークスペース検索、成果物スナップショット、Worktree PR、`agy CLI` 音声リレー状態検出をネイティブ搭載します。
- **プラン承認・`/btw` 引き出しドロワー・複数スラッシュ・アーカイブ**：ワンタップ `Proceed`、**会話アーカイブ**、Fork / Worktree 分岐、コードロールバック、1 通のメッセージでの**複数順序付き `/slash` コマンド**実行に対応。カード下部に収まる **`/btw` 引き出しドロワー＆ツリー接続線**と `/skill` タッププレビューも備えています。

### 3. マルチエージェントワークフロー・Swarm ボード・ターミナル・自動化
- **動的ワークフロー全ライフサイクル (`run_workflow`)**：組み込みテンプレートからのクイック起動に対応。Python オーケストレーションスクリプトを安全承認カードで確実にインターセプトし、ステージパイプライン、**実稼働モデルを表示**するグループ化並列サブエージェントグリッド、ターミナルログ、JSON 成果物をリアルタイムに表示します。
- **Swarm ボードとリアルタイムターミナル**：デスクトップ同等の Swarm コラボレーションボード（`/swarm`）にページング、**完全 Markdown ネストリスト＆最下部ジャンプボタン**、**稼働中 Swarm セッションの最上位表示＋ドット絵ミツバチバッジ**を搭載。ネイティブ PTY ターミナル WebSocket、MCP Server 動的切替、Agent Memories CRUD に対応します。
- **デスクトップ準拠の定期実行＆グローバルタスクセンター**：全クライアントで **Prompt からの自動化作成**・詳細確認・編集・今すぐ実行に対応（スケジュール起動プロンプト吹き出しは初期折りたたみ＆タップ展開）。全セッションのバックグラウンドタスクとターミナルログ Tail を監視できます。

### 4. フルデュプレックス音声対話とマルチモーダル入力・出力
- **リアルタイム音声通話・音声入力・読み上げ**：全プラットフォームで Antigravity フルデュプレックス音声プロトコルに対応（iOS ではハードウェアレベルの音響エコーキャンセル AEC を有効化）。ストリーミング音声ディクテーション、回答の音声読み上げ（Narration）、リアルタイム字幕、割り込み発話、倍速再生をサポートします。
- **マルチモーダル入出力と共有**：`@` コンテキストメンション、アルバム切替＆**スライド複数選択（端自動スクロール付き）**、音声・動画（`≤200MB`、`.amr` 音声含む）および一般ファイル（`≤50MB`）の **実進捗＆冪等リトライ付き E2EE `req-bin2` ストリーミングアップロード**、**WeChat チャット履歴 ZIP の自動解析・オフラインアーカイブキャッシュ・ネイティブ閲覧**、クロスプラットフォーム共通の長押し自由テキスト選択、iOS ドキュメントスキャン、AI 画像生成、7 種の厳選テーマ（Solarized Light・Nord など）によるロング画像ポスター共有に対応します。

### 5. コンテキスト内訳・しきい値自動切替・クォータダッシュボード
- **リアルタイムのコンテキスト内訳・トークン集計・スループット**：チャット上部バーにコンテキスト使用率リング、**コンテキスト内訳（Context Breakdown）と Top 3 消費ステップへのワンタップジャンプ**、トークン集計・圧縮上限ガイド、`TTFT / TPS` 生成速度を表示。上限付近ではワンタップ `/compact` レスキューカードへ自動昇格します。
- **低リスククォータ更新・Banked Quota Resets・世界名作書籍換算＆トークン履歴 3 ビューチャート**：Claude / Gemini（5時間枠＆週間枠）および Argon と読み取り専用 **Banked Quota Resets** をリアルタイム監視。メインアカウントはローカル LS 直読、サブアカウントは定期バックグラウンド巡回を廃止し **Cockpit Tools v1.5+** ローカル WebSocket による 10 分クールダウン遅延取得へ移行しました。アイドル安全自動切替、トークン履歴 3 ビューカルーセル、**4 言語対応の世界名作書籍トークン換算**、WYSIWYG レポート画像出力を備えています。
- **フルサイズクォータ＆アクティブチャットウィジェット・車載詳細ステップ（iOS）**：全サイズ対応のクォータウィジェット（`Inline` / `Circular` / `Rectangular` / `Small`〜`ExtraLarge`）に加え、複数セッションの進行状況を一覧できる **`AgentStatusWidget`（アクティブチャット `Small`〜`Large`）** を搭載（iPhone / iPad / StandBy / iOS 26 CarPlay / Mac デスクトップ対応）。CarPlay ダッシュボードと Apple Watch スマートスタックでも、高コントラストな 2 段表示で現在ステップと承認待ちをひと目で確認できます。

### 6. モバイル完結の開発ループとハードウェア連携
- **コード＆ワークスペース管理**：ホーム画面でのプロジェクト / Chat インライン絞り込み、ローカルワークスペース新規作成、**ローカルフォルダ選択・ディレクトリ作成・非同期進捗＆自動登録を備えた GitHub リポジトリクローン**、SQLite FTS5 による会話全文の高速検索、Markdown エクスポート、`Changes` Diff 閲覧、キャッシュ最適化された `git status` とネイティブ `Commit & Push`・ブランチ管理に対応。セッション一覧とチャット内には **GitHub PR のリアルタイムステータスバッジと詳細ポップアップ**が自動連携され、`/slash` コマンド、操作ヒント＆ジェスチャーガイド、MCP / スキルヘルスダッシュボードも備えています。
- **クロスデバイスカーソルと物理ハードウェア連携**：Follow-Me カーソルエンジンがデスクトップとモバイル間のアクティブセッションを自動調停。`integrations/yoooclaw/` 経由でウェアラブルデバイスの物理ボタンから音声をアクティブセッションへ直接送信できます。

### 7. ゼロ知識 E2EE・マルチリージョンリレープール・セキュア通知
- **固定専用サブドメイン・マルチリージョン E2EE リレープール＆再ペアリング不要 SSO**：`cloudflared` 不要でゼロ知識マルチ VPS リレープールへ自動接続（ロス感知計測・ヒステリシス固定・スリープ復帰高速プローブ・自動フェイルオーバー）。**固定専用サブドメイン（`https://<8桁ID>.multigravity.app`）から PC デスクトップワークベンチ（非 PWA）へ直結**し、中央 SSO ボルトと 503 自動修復でノード切替時も再ペアリング不要です。**[BYO-Relay](docs/self_hosted_relay_guide_ja.md)**・**[IPv6 直結](docs/ipv6_direct_guide_ja.md)**・LAN Wi-Fi・Tailscale も併用可能です。
- **端末別 4 言語通知・Dynamic Island 3 段階プライバシー制御・ロック画面承認＆全 5 プール守護**：iOS の **APNs / ロック画面クイック承認 / Dynamic Island**（通常進捗 30 秒スロットリングおよび**3 段階の要約プライバシー制御：すべて表示 / ロック時非表示 / すべて非表示**）と Android の **FCM** が端末ごとの言語（**日本語 / English / 简体中文 / 繁體中文**）に合わせて通知。**通知本文秘匿（`MGY_PUSH_REDACT`）**、カテゴリ別通知設定、停滞アラート、承認済みバナー自動消去、全 5 プール守護、稼働中ホストスリープ防止を標準搭載します。
- **ゼロ知識 E2EE v2 とローカルファースト設計**：全クライアント＆ゲートウェイに **E2EE v2 エンドツーエンド暗号化**（ECDH P-256 + HKDF-SHA256 + AES-256-GCM＋リプレイ・WS 連番保護）と強制 E2EE を実装し、リレー経路での平文アクセスを厳格に拒否（HTTP 426）。Keychain / EncryptedSharedPreferences 保護、機密パスブラックリスト、WebSocket レート制限も標準搭載しています。

---

## 🏛️ アーキテクチャ概要

```text
モバイルクライアント (iOS / Android / PWA) ──[LAN / Tailscale / Zero-Knowledge E2EE Relay / Cloudflare HTTPS]──▶ mgy Go ゲートウェイ ──▶ Antigravity Core (language_server)
```

| レイヤー | 主なコンポーネント | 役割 |
| :--- | :--- | :--- |
| **モバイルクライアント** | iOS (SwiftUI) · Android (Compose) · PWA (`web/`) | チャット UI、透過 E2EE 通信、リアルタイム音声、ワークフローボード、クォータ＆トークン監査 |
| **ローカルゲートウェイ (`mgy`)** | 単一 Go バイナリ (`cmd/gateway` / `internal/`) | インスタンス自動検出＆自己修復、E2EE リレー/WS/ConnectRPC ブリッジ、FTS5 検索、クォータ＆通知エンジン |
| **リモート＆周辺機器** | ゼロ知識リレー (`mgy-relay`) · Cloudflare Tunnel · YoooClaw | マルチリージョン E2EE リレー、Cloudflare 自動フォールバック、複数経路並列計測、ウェアラブル音声ブリッジ |

---

## 🛠️ 主な CLI コマンドと設定

```bash
mgy                  # ゲートウェイをフォアグラウンド起動し、ペアリング用 QR コードを表示
mgy service install  # OS ネイティブ自動起動サービスを登録（Windows タスク スケジューラ / macOS launchd / Linux systemd）
mgy service status   # 自動起動サービス状態・ログを確認（start / stop / restart / logs -f / uninstall 対応）
mgy update           # mgy ゲートウェイを確認・ワンタップ自己更新（バージョン指定可: mgy update v1.3.0）
mgy pair             # 新しいペアリング用 QR コードを発行（-copy / -uri / -hub 6 桁 Hub コード対応）
mgy hub              # マルチホスト集約 Hub を起動（LAN 内の mgy を自動スキャン、-headless 対応）
mgy hub pair <name>  # 検出された LAN 内 mgy を 6 桁確認コードでペアリング接続
mgy cockpit          # Cockpit レポートサービスおよびトークンを設定
mgy cloudflare       # Cloudflare トンネルを設定（エイリアス: mgy cf）
mgy list             # ペアリング済みデバイス一覧を表示
mgy clear all        # ペアリング済みデバイスをすべて失効（個別指定: mgy clear <dev_id>）
mgy help             # 全コマンド一覧と起動オプションを表示
```

- **デフォルト設定パス**：`~/.multigravity/.env`（旧 `~/.antigravity-mobile/` からの自動マイグレーションに対応）。
- **主な環境変数**：`MULTIGRAVITY_PORT` (`58900`)、`CF_TUNNEL_ENABLED` (`1`)、`APNS_ENABLED` (`1`)、`MGY_PREVENT_SLEEP` (`1` 稼働時スリープ防止)、`MGY_LANG` (`zh` / `zh-Hant` / `en` / `ja` 自動判別)、`MULTIGRAVITY_LOG_LEVEL` (`info`)。
- **詳細ドキュメント**：全体インデックスは [ドキュメント一覧](docs/README.md) を参照してください（[セルフホストリレー（BYO-Relay）構築ガイド](docs/self_hosted_relay_guide_ja.md) · [IPv6 直結設定ガイド](docs/ipv6_direct_guide_ja.md) · [マルチホスト Hub 接続ガイド](docs/hub_guide_ja.md) · [インストール＆運用テストガイド](docs/installation_and_testing_guide_ja.md) · [iOS ローカルビルドガイド](docs/ios_build_guide_ja.md) · [language_server RPC 技術ノート](docs/ls_rpc_integration_notes.md)）。

<details>
<summary>🗑️ ゲートウェイの完全アンインストールと設定削除</summary>

```bash
# macOS / Linux / Git Bash（固定リリースタグ）
curl -fsSL https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/uninstall.sh | bash
```

```powershell
# Windows PowerShell（固定リリースタグ）
irm https://raw.githubusercontent.com/tuzkil/antigravity-mobile/v1.3.0-hub.4/scripts/uninstall.ps1 | iex
```
*（`--keep-config` で設定ファイルを保持、`--keep-cf` で Cloudflare エンジンを保持できます）*
</details>

---

## 💻 ソースからのビルド

```bash
make build          # bin/mgy をビルド
make run            # ローカルテスト起動
make install-local  # ~/.local/bin/mgy へインストール
make test           # Go のユニットテストおよび結合テストを実行
```

---

## ⚖️ Google Antigravity をスマホから操作する主な方法の比較

| 機能・特徴 | 公式 Remote Control（Web / PWA） | リモートデスクトップ（RDP / RustDesk） | サードパーティ製ラッパー | **Multigravity（ネイティブ・ローカルコンパニオン）** |
| :--- | :--- | :--- | :--- | :--- |
| **ネイティブ iOS / iPadOS / Android アプリ** | モバイルブラウザ / Web PWA のみ | 汎用画面ストリーミング | 独自フロントエンド（ツール依存） | **ネイティブ SwiftUI（App Store 正式版）+ Jetpack Compose（Android）** |
| **純正ローカル Antigravity 本体を維持** | はい | はい（デスクトップ画面経由） | ハーネスや MCP / Skills を置換・ラップ | **はい — ローカル Go ゲートウェイ `mgy` が純正 Antigravity と直接連携** |
| **ロック画面承認 & Dynamic Island** | Web 通知（iOS バックグラウンド制約あり） | なし（画面を開いて操作が必要） | 限定的 / プラットフォーム依存 | **ネイティブ APNs ロック画面承認・Dynamic Island・ライブアクティビティ対応** |
| **5時間 / 週間クォータ & キャッシュ監査** | 基本ステータスのみ | PC 画面のみ | Antigravity クォータ同期が非対応な場合あり | **全 5 プール 5h/7d ゲージ・iOS ウィジェット・20 週ヒートマップ・キャッシュ低下警告** |
| **macOS / Linux / 企業 / GCP 環境対応** | 段階ロールアウト・組織ポリシー依存 | 画面共有ホスト常時稼働が必要 | 外部 API / ACP 対応に依存 | **全面対応 — LAN / Tailscale / Cloudflare / E2EE リレーでセルフホスト直結** |
| **ゼロ知識暗号化 & テレメトリ** | クラウド中継 | リモートデスクトップ中継に依存 | ベンダーのバックエンドに依存 | **エンドツーエンド暗号化（`mgy-e2ee-v1`）・追跡ゼロ・MIT オープンソース** |
| **料金 & 事前お試し** | 無料（Google AI プラン付帯） | 無料 / 有料 | 無料 / サブスクリプション | **完全無料・MIT・アプリ内課金なし・オフライン Demo モード内蔵** |

## ❓ よくある質問（FAQ）

- **Google Antigravity にネイティブの iOS / Android アプリはありますか？**  
  Google 公式が提供しているのは Web ベースの Remote Control（PWA）です。**Multigravity**（リポジトリ `GHSaiMo/antigravity-mobile`、公式サイト [multigravity.app/ja.html](https://multigravity.app/ja.html)）は、ネイティブ UI、ロック画面からの APNs ワンタップ承認、Dynamic Island 進捗表示、ホーム／ロック画面クォータウィジェット、`/swarm` 監視を求める開発者向けに作られた **MIT オープンソースのネイティブ iOS / Android コンパニオンアプリ**です。
- **デスクトップ向けマルチプロファイルツール（`multigravity-pro`）やサードパーティ製ラッパーとは何が違いますか？**  
  Multigravity は純正ローカル Antigravity IDE / CLI 専用の**モバイル＆リモートコンパニオン**（CLI バイナリ `mgy`）であり、デスクトップ複数起動スクリプトや外部 API ラッパーではありません。すべてのモデル推論・Skills・MCP・`/swarm` はお使いの PC 上の純正 Antigravity 内でそのまま実行されます。
- **ソースコードや Google 認証情報が開発者サーバーに送信されることはありますか？**  
  ありません。Multigravity は Google 認証トークンを抽出せず、会話・差分・添付ファイルはすべてスマホとご自身の PC 上で動くローカル `mgy` ゲートウェイ間でのみ通信されます。リレー経路ではエンドツーエンド暗号化（`mgy-e2ee-v1`：ECDH P-256 + HKDF-SHA256 + AES-256-GCM、平文は HTTP 426 で拒否）を強制し、オプションの APNs 通知リレー（`push.multigravity.app`）もステートレスでログやデータベースを一切保持しません。
- **PC 側ゲートウェイを入れる前にアプリを試せますか？**  
  はい。[iOS App Store 正式版](https://apps.apple.com/app/id6835508934) には設定不要の**オフライン Demo モード**が内蔵されており、ペアリング前にチャット・高リスク承認・`/swarm` トポロジー・Mermaid 計画レビュー・クォータ画面をすぐ体験できます。

---

<a id="telegram-group"></a>
## 💬 コミュニティ・フィードバック

### ✈️ Telegram グループ（グローバル · 日本語 / English）

不具合報告・機能リクエスト・使い方の相談や最新リリースの確認は、公式 Telegram グループ **[t.me/mgyapp](https://t.me/mgyapp)** へお気軽にご参加ください（日本語での投稿も大歓迎です！）。

<a id="wechat-group"></a>
### 💬 WeChat ユーザーグループ

以下の QR コードをスキャンして **mgy WeChat ユーザーグループ** に参加できます（QR コードの有効期限は 7 日間です。期限切れの場合は [Issue](https://github.com/GHSaiMo/antigravity-mobile/issues) よりお知らせください）：

<p align="center">
  <img src="images/wechat_group.jpg" alt="mgy WeChat ユーザーグループ QR コード" width="260" />
</p>

---

<a id="sponsor"></a>
## ☕ スポンサー・支援

**Multigravity** は完全無料・オープンソース・広告なしで、主要機能にペイウォールを設けていません。日々の開発効率向上に役立っていれば、WeChat Pay の投げ銭コードからコーヒー一杯ご馳走いただけると嬉しいです。いただいたご支援は以下の継続的な運用コストに優先的に充当します：

- 🌐 **マルチリージョン・ゼロ知識リレーノード (`mgy-relay`)** およびサーバー帯域費
- 🔔 **APNs / プッシュ通知リレー** および公式サイト・ドメイン運用費
- 🍎 **Apple Developer Program 年間メンバーシップ費**（iOS App Store 正式配信・TestFlight パブリックベータ維持のため）

<p align="center">
  <img src="images/wechat_sponsor.jpg" alt="WeChat スポンサー QR コード" width="240" />
</p>

---

<a id="acknowledgments"></a>
## 🙏 謝辞

Multigravity に貴重なアイデアやフィードバックを寄せてくださったコミュニティメンバーに感謝します：

- **[@tuzkil](https://github.com/tuzkil)**：プッシュ通知の E2EE およびマルチノード集約ハブ（`mgy hub`）の設計アイデアを提供いただきました。

---

## 📄 ライセンス

本プロジェクトは [MIT License](LICENSE) のもとで公開されています。Issue や Pull Request を歓迎します！
