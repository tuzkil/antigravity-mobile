# Multigravity Hub 拡張版ガイド（逆方向 WSS トンネル ＋ マルチノード集約）

> [简体中文](mgy-hub-tunnel.md) &nbsp;|&nbsp; [English](mgy-hub-tunnel_en.md) &nbsp;|&nbsp; **日本語** &nbsp;|&nbsp; [拡張版概要 (ZH)](../README_HUB.md) &nbsp;|&nbsp; [デプロイテンプレート (`deploy/`)](../deploy/README.md)

この拡張版フォークは、上流オープンソースプロジェクト [**GHSaiMo/antigravity-mobile**](https://github.com/GHSaiMo/antigravity-mobile)（`upstream/main`、`v1.3.0+` ベースライン `c3ffb91b`、MIT License）の上に、**高凝集・低侵襲なプラグイン構造**で構築されています。上流の単体 `mgy` モード、LAN 内 `mgy hub` ＋ 6 桁確認コード接続、E2EE リレー、そして**未改変の公式 iOS App Store / Android / Web PWA クライアントとの 100% 互換性**を保ったまま、以下の拡張機能を提供します。

- **インターネット越しの逆方向 WSS / `yamux` トンネル**：ルーターのポート開放や VPN なしで、NAT や社内ネットワーク配下の複数 PC を公開 Hub へ接続（Wi-Fi / テザリング切替時も自動再接続）
- **オフラインスナップショット＆ルーティング永続化**：ノード休止・オフライン時も `[Node·Offline]` として会話・プロジェクトを閲覧可能（デバウンス付き `hub_routes.json`）
- **複数ノード間の同名パス衝突回避**：`EncodeNodePath` / `DecodeNodePath` による完全なパス識別
- **レイヤー 2 フル集約**：ターミナル、オートメーション、Sidecar UI、非同期クローン進捗、リモートディレクトリ参照、隠しサブエージェントの検知・停止まで複数ノード横断で統合
- **ノード安全ポリシー＆読み書き既定ノード分離**：`read_only`、`deny_paths`、`-readonly-default`、`-write-default` による誤操作・機密ディレクトリ保護
- **公開トンネルのセキュリティ強化・リバースプロキシ最適化・重要バグ修正**：IP 単位レート制限、認証失敗ロックアウト、ブラウザ指紋ブロック、`node_token` 乗っ取り防止、`MGY_PUSH_REDACT_KEEP_LABEL=1`、および `/btw`・ノード横断 `/gateway/slash-commands` 修正

> [!NOTE]
> **実機検証済み環境について**：作者の普段の環境はすべて **Apple 製品（macOS 開発機 ＋ 公式 iOS / iPadOS クライアント）**、**`mgy-hub` は Linux 環境にデプロイ**して運用しています。現時点で十分な調整と実機検証ができているのはこの構成のみであり、**Windows**・**メイン開発機としての Linux（Antigravity ノード）**・**Android 端末** は**いずれも完全な実機テストを行えていません**。該当環境でのご利用は慎重にご判断ください。テスト結果のフィードバックも歓迎します！

---

## 1. アーキテクチャ概要

```text
[公式 iOS App Store / Android アプリ / モバイル PWA（クライアント改造不要）]
                   │  HTTPS / WSS（独自ドメイン、任意で MGY_FORCE_E2EE=1）
                   ▼
[セルフホスト HTTPS リバースプロキシ（Nginx / Caddy 等）]
                   │  127.0.0.1:58900 へ転送
                   ▼
[公開 VPS / クラウドホスト: mgy hub -headless]
   ├── 統合認証エントリ ＋ マルチノードルーター ＋ 統合 APNs/FCM プッシュゲートウェイ
   ├── 逆方向トンネル wss://<domain>/api/v1/hub/tunnel（TLS + yamux）
   │      ├──► [開発機 A（macOS / Linux / Windows）: mgy node -tunnel]
   │      └──► [持ち運びノート PC（回線切替時も自動再接続）: mgy node -tunnel]
   └── 同一 LAN 直接接続 / 6 桁確認コード接続（トンネルノードと共存可能）
          └──► [同一 LAN ホスト: 通常の mgy]
```

**新規サードパーティ依存ゼロ**：上流 `go.mod` に含まれる `github.com/hashicorp/yamux` と `github.com/gorilla/websocket` のみを再利用しています。

---

## 2. インストール・ソースからのビルド

### 方法 A：リリース済みバイナリを利用（推奨）

GitHub Releases からお使いの OS / アーキテクチャ向けアーカイブ（`multigravity-linux-amd64.tar.gz`、`multigravity-darwin-arm64.tar.gz`、`multigravity-windows-amd64.zip` 等）と `checksums.txt` をダウンロードして展開してください。

```bash
# 整合性チェック（macOS の例）
shasum -a 256 -c checksums.txt
```

### 方法 B：ソースからビルド

**Go 1.26 以上**が必要です。

```bash
# 現在のマシン向けビルド
go build -o ./bin/mgy ./cmd/gateway

# Linux x86_64 向けクロスコンパイル（VPS / Debian / Ubuntu / NAS）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ./bin/mgy-linux-amd64 ./cmd/gateway

# Linux ARM64 向けクロスコンパイル
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ./bin/mgy-linux-arm64 ./cmd/gateway

# Windows x86_64 向けクロスコンパイル
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o ./bin/mgy-windows-amd64.exe ./cmd/gateway
```

---

## 3. 公開 Headless Hub ＋ 逆方向トンネルノードのデプロイ手順

個人情報を含まない設定テンプレート一式を [`deploy/`](../deploy/README.md) に用意しています。

### ステップ 1：公開サーバーで Headless Hub を起動する

十分な長さ（32 バイト以上）のランダムシークレットを生成します。

```bash
openssl rand -hex 32   # MGY_HUB_SECRET（クラスタ共通鍵）
openssl rand -hex 32   # MULTIGRAVITY_ADMIN_TOKEN（管理者トークン）
```

[`deploy/hub.env.example`](../deploy/hub.env.example) を `/etc/mgy-hub/hub.env` へコピーし、パーミッションを `chmod 600` に設定します。

```env
MGY_HUB_SECRET=<クラスタ用ランダムシークレット>
MULTIGRAVITY_ADMIN_TOKEN=<管理者ランダムトークン>
MULTIGRAVITY_DISABLE_QUERY_TOKEN=1
MULTIGRAVITY_ALLOWED_ORIGINS=https://hub.example.com
MULTIGRAVITY_DATA_DIR=/var/lib/mgy-hub
CF_TUNNEL_ENABLED=0
MGY_FORCE_E2EE=1
MGY_PUSH_REDACT=1
MGY_PUSH_REDACT_KEEP_LABEL=1
```

Hub を起動します（常駐運用には [`deploy/systemd/mgy-hub.service`](../deploy/systemd/mgy-hub.service) または [`deploy/docker/docker-compose.yml`](../deploy/docker/docker-compose.yml) を利用できます）。

```bash
set -a && source /etc/mgy-hub/hub.env && set +a
mgy hub -headless -host 127.0.0.1 -port 58900 -no-discovery -name CloudHub
```

### ステップ 2：HTTPS リバースプロキシを設定する

- **Nginx**（[`deploy/nginx/mgy-hub.conf`](../deploy/nginx/mgy-hub.conf)）：HTTP/1.1 WebSocket アップグレード、`proxy_buffering off`、`proxy_read_timeout 3600s`、および `client_max_body_size 256m`（v1.3.0 の最大 200MB 動画アップロード対応）を有効にしてください。
- **Caddy**（[`deploy/caddy/Caddyfile`](../deploy/caddy/Caddyfile)）：
  ```caddyfile
  hub.example.com {
      reverse_proxy 127.0.0.1:58900
  }
  ```

### ステップ 3：開発機から逆方向 WSS トンネルで接続する

まず Hub 側で短時間・ワンタイムの登録トークンを発行します（クラスタ共通シークレットを各開発機へ配布せずに済みます）：
```bash
mgy hub enroll -name Mac-Work
```

次に Antigravity を稼働させている各 macOS / Linux / Windows マシンで接続します（公開 `https://` の Hub URL を指定した場合は `-tunnel` を省略しても自動で逆方向トンネルを使用します）：

```bash
mgy node -hub https://hub.example.com -enroll <ワンタイムトークン> -name Mac-Work -no-discovery
```

- macOS 自動起動テンプレート：[`deploy/launchd/com.multigravity.mgy-node.plist`](../deploy/launchd/com.multigravity.mgy-node.plist)
- 自己署名証明書によるローカル検証のみ `-insecure`（または `MGY_HUB_INSECURE=1`）を使用可能です。**本番環境では絶対に `-insecure` を使用しないでください。**
- 初回登録後、Hub が生成したノード固有のランダム `node_token`（`mgy_ntok_...`）が `~/.multigravity/hub_node.json` に保存され、以降の再接続は自動的にそのトークンで認証されます。

### ステップ 4：スマートフォンとペアリングして確認する

```bash
mgy hub status   # 全トンネルノードが Online ＋ トンネル接続済みであることを確認
mgy pair         # モバイルアプリ用のワンタイム QR コードを表示
```

---

## 4. ノード安全ポリシーとルーティング制御

登録トークン発行時に直接ポリシーを付与（`mgy hub enroll -name Prod-Readonly -readonly -deny "/Users/alice/.ssh,/etc"`）するか、Hub のデータディレクトリ内の `hub_nodes.json` を編集します（サンプル：[`deploy/hub_nodes.example.json`](../deploy/hub_nodes.example.json)）。既存ノードを編集する際は `base_url`・`transport`・`token` を保持してください。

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

- **読み取り／書き込みの既定ノード分離**：
  - `-readonly-default <node>`（環境変数 `MGY_HUB_READONLY_DEFAULT`）：コンテキスト未指定の読み取り系 API の既定転送先ノード
  - `-write-default <node>`（環境変数 `MGY_HUB_WRITE_DEFAULT`）：コンテキスト未指定の書き込み／新規作成系 API の既定転送先ノード（`read_only` ノードは選択されません）
- **ノード独立トークンと権限分離**：各ノードには `MGY_HUB_SECRET` から独立したランダム `node_token`（`mgy_ntok_...`）が発行され、旧式の派生トークンは再接続時に自動ローテーションされます。`v1.3.0-hub.1` からの移行や共有シークレット漏洩が懸念される場合は、`MGY_HUB_SECRET` を更新し `mgy hub revoke-legacy`（全失効は `-all`）を実行した上で `MGY_HUB_DISABLE_LEGACY_TOKENS=1` を有効にし、`mgy hub enroll -id <node_id>` で各ノードを再登録してください。ノードトークンは Hub 上で `/api/v1/hub/internal/event` のみに制限され、他ノードの会話ルート乗っ取りも遮断されます。公開リバースプロキシ経由の 6 桁確認コード登録は既定で拒否されます。

---

## 5. セキュリティ強化まとめ

- **`HandleTunnel`（`/api/v1/hub/tunnel`）**：IP 単位レート制限（`30/min`）、認証失敗の指数バックオフロックアウト（`429` + `Retry-After`）、ブラウザ `Origin` / `Sec-Fetch-*` 拒否（`403`）、WebSocket フレーム上限 `4 MiB`、独立ランダム `node_token` による乗っ取り防止（`409`）、無効化ノード遮断（`403`）、公開リバースプロキシでの 6 桁コード拒否。
- **`handleNodeRegister`（`/api/v1/hub/register`）**：LAN ノード向けの `registerRL` 制限と LAN 境界チェックを維持しつつ、`transport == "tunnel"` の公開リバースプロキシ経由登録はワンタイム登録トークンまたは厳格認証通過後のみ許可し、事前設定とチケットの `deny_paths` / `read_only` をトンネル登録と同一ロジックで統合。
- **`deny_paths` の二重適用とインタラクティブ端末の隔離境界**：Hub 側（リクエスト検証＋オンライン／オフラインのプロジェクト・検索フィルタ）と対象ノード側（ファイル探索・コード検索・`@` メンション・ディレクトリ参照／作成・クローン・スナップショット・アーカイブ読取・Git／Worktree 操作 `status`/`commit`/全履歴 `push`/`checkout`/`discard`/`worktree`＋シンボリックリンク・`/` 判定）の両方で遮断します。なお `deny_paths` はゲートウェイ／Hub の API 層で機能するため、書き込み可能ノードでインタラクティブ端末（`/gateway/terminal/*`）を使う場合は OS ユーザー権限を継承します。厳格な隔離が必要なホストでは `read_only: true` または最小権限 OS ユーザー／コンテナで運用してください。
- **E2EE 強制（`MGY_FORCE_E2EE=1`）**：モバイルクライアント通信をすべて E2EE で保護しつつ、内部の `/api/v1/hub/{register,tunnel,internal/event}` 経路は正常稼働を維持。
- **本番運用チェックリスト**：Hub は `127.0.0.1:58900` にバインドして TLS リバースプロキシ配下へ配置、`MULTIGRAVITY_DISABLE_QUERY_TOKEN=1` と `MGY_HUB_DISABLE_LEGACY_TOKENS=1` を有効化、`hub.env` はリポジトリ／Docker ビルドコンテキスト外へ配置（`chmod 600`）、ワークステーション追加は `mgy hub enroll` を利用（launchd 等へ `MGY_HUB_SECRET` を配布しない）、重要ホストには `read_only` / `deny_paths` を適用。

---

## 6. 主なバグ修正（上流 `c3ffb91b` ベースライン比）

1. **システムスラッシュコマンド列挙値と `/btw` 添付・コンテキスト対応**：`internal/proxy/slash_commands.go` の `"COMMAND_TYPE_SYSTEM"` を `"SLASH_COMMAND_TYPE_SYSTEM"` に修正。Go プロキシ・iOS（`ChatView+Actions.swift`）・Android（`ChatScreen.kt`）横断で `/btw` の画像・ファイル・`@` コンテキスト添付および複数スラッシュ処理に対応。
2. **Fail-Closed な会話ルーティング＆トンネル探活タイムアウト**：明示的な `cascadeId` / `parentCascadeId` / `taskId` 指定リクエストがインデックス未一致時に既定ノードへ誤フォールバックしないよう修正（適切な `404` / `403` / `503` を返却）。トンネル接続ノードの隠しサブエージェント探索タイムアウトを `5s` 以上に確保。
3. **マルチノード `/btw` の完全化**：`/gateway/btw/reply` の添付ファイル複製、`/gateway/btw/list` での一括 `cascadeIndex` 補完、Hub 自身のローカルノードが親会話を保持する場合のレスポンス検査を追加。
4. **ノード横断 `/gateway/slash-commands`**：読み取り系 Hub ルートへ組み込み、デバイス単位のアクティブ会話フォーカス追跡と `[NodeName]` 付きマルチノード集約フォールバックを実装（App Store 公式アプリ無改造のままノード横断時の `400 unknown slash command` を解消）。

---

## 7. 上流アップデート追従と検証

本拡張版は独立プラグインファイル（`internal/hub/tunnel.go`、`internal/hub/extensions.go` 等）を中心に設計しているため、上流リリースの取り込みを最小限の衝突で行えます。

```bash
# 上流の最新リリースを取り込む
git fetch upstream --tags --force
git rebase upstream/main

# 静的解析・レース検出付きテスト・クロスコンパイル検証
go vet ./...
go test -race -count=1 ./...
go build -o /dev/null ./cmd/gateway ./cmd/relay
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/gateway ./cmd/relay
```

---

## 8. 謝辞・ライセンス

- 原作者 [**@GHSaiMo**](https://github.com/GHSaiMo) 氏および [**Multigravity (`antigravity-mobile`)**](https://github.com/GHSaiMo/antigravity-mobile) の全コントリビューターに深く感謝いたします。
- 本フォークは上流と同じ **MIT License**（[`LICENSE`](../LICENSE)）のもとで公開されています。
