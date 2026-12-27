# Go MCP Gateway 詳細仕様書 — 00. 全体構成・アーキテクチャ・TDD計画

本仕様書群は、24/365 稼働の Linux SBC 上に構築する **Go 製 MCP Gateway**（Phase 1〜2 一括スコープ）の人間可読な詳細仕様を定義する。
状態遷移と安全性不変条件（Safety Invariants）は [`spec/quint/`](../../spec/quint/) の機械可読な Quint 形式仕様と 1 対 1 に対応付けられており、実装は **Red-Green TDD** で進める。

## 1. ドキュメント構成と Quint 対応表

| 人間可読仕様 | 機械可読仕様 (Quint) | 主な責務 |
| :--- | :--- | :--- |
| [00-overview.md](./00-overview.md) | — | 全体構成、ネットワーク境界、設定、SQLite スキーマ、TDD ロードマップ |
| [01-oauth21.md](./01-oauth21.md) | [`oauth21.qnt`](../../spec/quint/oauth21.qnt) | Google OIDC 検証、OAuth 2.1（PKCE S256 / DCR / Refresh Token Rotation＋再利用検知）、SQLite 永続化 |
| [02-discovery-and-vfs.md](./02-discovery-and-vfs.md) | [`registry.qnt`](../../spec/quint/registry.qnt) | Tailnet 限定動的登録 API (`:9090`)、Heartbeat/TTL、非同期カタログ取得、Unix VFS `/mcp` と `mcp_exec` 単一ツール |
| [03-concurrency-and-jobs.md](./03-concurrency-and-jobs.md) | [`dispatcher.qnt`](../../spec/quint/dispatcher.qnt) | 並列レーン分離、`Mcp-Session-Id`＋`jsonrpc.id` 相関管理、`KeyedMutex`、非同期ジョブ・Long Polling・キャンセル |
| [04-node-agent.md](./04-node-agent.md) | [`node_agent.qnt`](../../spec/quint/node_agent.qnt) | ホスト常駐エージェント、`conf.d` ホットリロード、stdio→HTTP 変換、Heartbeat 代行 |
| [05-webui-and-proxy.md](./05-webui-and-proxy.md) | [`webui.qnt`](../../spec/quint/webui.qnt) | Web コンソール、Google OIDC セッション、バックエンド UI のリバースプロキシ |
| [06-attention.md](./06-attention.md)（実装中） | [`attention.qnt`](../../spec/quint/attention.qnt) | 人間待ちの集約、優先度つき一覧と工程表、ntfy.sh・サイネージへの配達 |
| [07-conversation.md](./07-conversation.md)（実装中） | [`conversation.qnt`](../../spec/quint/conversation.qnt) | Tailnet だけから会話の履歴・画像を見て返信する別プロセス |
| [08-agent-mailbox.md](./08-agent-mailbox.md)（実装中） | [`mailbox.qnt`](../../spec/quint/mailbox.qnt) | AI エージェント同士の依頼と返事の受信箱、受信箱だけの入口 `/agents/mcp` |

## 2. ネットワーク境界とリスナー分離

Go Gateway は **2 つの独立した HTTP リスナー** を起動し、公開面と内部管理面を物理的・論理的に分離する。

| リスナー | デフォルト Bind | 公開範囲 | 認証方式 | 主なエンドポイント |
| :--- | :--- | :--- | :--- | :--- |
| **Public Listener** | `127.0.0.1:8080`（Tailscale Funnel `:443` の背後） | インターネット（HTTPS 終端は Funnel） | OAuth 2.1 Bearer（`.well-known`・認可フロー除く） | `/.well-known/*`, `/register`, `/authorize`, `/oauth/google/callback`, `/token`, `/revoke`, `/mcp`, `/agents/*`（受信箱だけの鍵か OAuth。[08](./08-agent-mailbox.md)）, `/oauth/consent`, `/healthz` |
| **Internal Listener** | `<tailnet-ip>:9090`（または `127.0.0.1:9090`） | Tailnet 内部限定（Funnel 非公開） | Tailnet ACL + 任意で共有シークレットヘッダ | `POST /internal/register`, `DELETE /internal/register/{name}`, `GET /internal/status` |

### セキュリティ不変条件
- Internal Listener は **絶対に** Tailscale Funnel の転送対象にしない。
- Public Listener の `/mcp` エンドポイントは、有効かつ未失効・未期限切れの OAuth 2.1 アクセストークンを持たないリクエストを必ず `401 Unauthorized`（`WWW-Authenticate: Bearer resource_metadata="..."` 付き）で拒否する。
- ホスト OS（SBC および Windows PC）の任意シェル実行は一切公開しない。

## 3. MCP ツール露出方針（VFS 単一ツール統一）

Phase 1 から一貫して、MCP クライアント（Gemini CLI 等）へ `tools/list` で公開するツールは **単一の仮想シェルツール `mcp_exec`** のみとする（G3: 低コンテキスト負荷と Unix-like UX の両立）。

- Phase 1 の単一バックエンド（`esp-device-broker-mcp`）疎通も、`mcp_exec` 経由で `ls /mcp/tools` や `/mcp/tools/<name> --help` / `/mcp/tools/<name> --json '{...}'` として統一的に検証・利用する。
- バックエンドの増減によってクライアント側の `tools/list` スキーマが肥大化しない。
- バックエンド構成が変わった際、MCP クライアントに対しては必要に応じて `notifications/tools/list_changed` ではなく `/mcp/status` および `ls /mcp/tools` の即時反映で透過的に追従する。

## 4. Go プロジェクト構成案

Pure Go（CGO 無効: `CGO_ENABLED=0`）で Windows から `linux/arm64` / `linux/amd64` へ単一バイナリとしてクロスコンパイルできる構成とする。

```text
mcp-gateway/
├── cmd/mcp-gateway/          # エントリポイント・DI・グレースフルシャットダウン
├── internal/
│   ├── config/               # 環境変数・設定読み込み・バリデーション
│   ├── store/                # SQLite (modernc.org/sqlite) 永続化層・マイグレーション
│   ├── oauth/                # OAuth 2.1 認可サーバー・Google OIDC 検証・Bearer ミドルウェア
│   ├── registry/             # 動的ディスカバリー・TTL管理・非同期カタログプローブ・名前解決
│   ├── mcpclient/            # バックエンド向け MCP Streamable HTTP / JSON-RPC クライアント
│   ├── vfs/                  # /mcp 仮想ファイルシステム・コマンドパーサ・パイプ実行器
│   ├── dispatcher/           # 並列レーン・KeyedMutex・セッション相関・非同期ジョブ管理
│   └── mcpserver/            # クライアント向け MCP Streamable HTTP サーバー (mcp_exec 露出)
├── docs/spec/                # 人間可読仕様書
└── spec/quint/               # 機械可読 Quint 形式仕様
```

## 5. 設定パラメータ（環境変数）

| 環境変数 | 必須 | デフォルト | 説明 |
| :--- | :---: | :--- | :--- |
| `GW_PUBLIC_ADDR` | | `127.0.0.1:8080` | Public Listener の待受アドレス |
| `GW_INTERNAL_ADDR` | | `127.0.0.1:9090` | Internal Listener の待受アドレス（Tailnet IP 推奨） |
| `GW_ISSUER_URL` | ✓ | — | 外部公開ベース URL（例: `https://sbc.ts.net`） |
| `GW_DB_PATH` | | `./data/gateway.db` | SQLite データベースパス |
| `GW_GOOGLE_CLIENT_ID` | ✓ | — | Google OIDC クライアント ID |
| `GW_GOOGLE_CLIENT_SECRET` | ✓ | — | Google OIDC クライアントシークレット |
| `GW_ALLOWED_GOOGLE_SUB` | ✓ | — | 許可する単一 Google アカウントの `sub` 値 |
| `GW_INTERNAL_TOKEN` | | `""` | Internal API 用の任意 Bearer トークン（設定時は検証必須） |
| `GW_INTERNAL_URL` / `GW_SETUP_DIR` | | `GW_INTERNAL_ADDR` から / `/usr/local/share/mcp-gateway/setup` | 機器への導入画面で使う（[06](./06-attention.md) §5.5） |
| `GW_TALK_URL` | | — | 「ベル」から会話を開くリンク先（[07](./07-conversation.md) §7） |
| `GW_PROBE_TIMEOUT_SEC` | | `5` | バックエンドへの `initialize` / `tools/list` タイムアウト秒 |
| `GW_JOB_RETENTION_SEC` | | `3600` | 完了済み非同期ジョブの保持期間（秒） |
| `GW_ATTENTION_RETENTION_DAYS` | | `90` | 通知履歴の保持日数（[06](./06-attention.md)） |
| `GW_NTFY_URL` / `GW_NTFY_TOPIC_URGENT` / `GW_NTFY_TOPIC_NORMAL` / `GW_NTFY_TOKEN` | | `https://ntfy.sh` / 空 / 空 / 空 | スマホ通知の配達先。トピックは両方設定か両方省略（[06](./06-attention.md)） |
| `GW_ATTENTION_PUSH_AFTER_SEC` | | `60` | 未解決の待ちをスマホへ送るまでの猶予（秒） |
| `GW_ATTENTION_STALE_SEC` | | `7200` | 連絡のない作業を「不明」と表示するまでの時間（秒） |
| `GW_MAILBOX_*` | | [08](./08-agent-mailbox.md) §6 | エージェントの受信箱の相手・期限・上限 |

## 6. SQLite スキーマ（WAL モード）

`PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;` を接続初期化時に適用する。

```sql
-- DCR 登録済みクライアント
CREATE TABLE oauth_clients (
    client_id TEXT PRIMARY KEY,
    client_name TEXT NOT NULL,
    redirect_uris_json TEXT NOT NULL, -- JSON array of exact redirect URIs
    token_endpoint_auth_method TEXT NOT NULL DEFAULT 'none',
    created_at INTEGER NOT NULL
);

-- 認可フロー一時状態 (Google OIDC リダイレクト往復用、短命)
CREATE TABLE oauth_auth_requests (
    state TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    code_challenge_method TEXT NOT NULL CHECK (code_challenge_method = 'S256'),
    scope TEXT NOT NULL,
    client_state TEXT NOT NULL,
    oidc_nonce TEXT NOT NULL,
    resource TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    consumed INTEGER NOT NULL DEFAULT 0
);

-- 認可コード (単回使用、短命)
CREATE TABLE oauth_auth_codes (
    code_hash TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    scope TEXT NOT NULL,
    subject TEXT NOT NULL,
    resource TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    used INTEGER NOT NULL DEFAULT 0
);

-- リフレッシュトークンファミリー (再利用検知による一括失効の単位)
CREATE TABLE oauth_token_families (
    family_id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    subject TEXT NOT NULL,
    scope TEXT NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

-- アクセストークン (Opaque トークンの SHA-256 ハッシュのみ保存)
CREATE TABLE oauth_access_tokens (
    token_hash TEXT PRIMARY KEY,
    family_id TEXT NOT NULL REFERENCES oauth_token_families(family_id) ON DELETE CASCADE,
    client_id TEXT NOT NULL,
    subject TEXT NOT NULL,
    scope TEXT NOT NULL,
    resource TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0
);

-- リフレッシュトークン (Rotation 世代管理、SHA-256 ハッシュのみ保存)
CREATE TABLE oauth_refresh_tokens (
    token_hash TEXT PRIMARY KEY,
    family_id TEXT NOT NULL REFERENCES oauth_token_families(family_id) ON DELETE CASCADE,
    parent_hash TEXT,
    expires_at INTEGER NOT NULL,
    used INTEGER NOT NULL DEFAULT 0,
    revoked INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
```

## 7. Red-Green TDD 実装ロードマップ

すべての機能は以下の小さな垂直スライスに分割し、**Red（失敗するテストを書く）→ Green（最小実装で通す）→ Refactor** のサイクルで実装する。各スライスのテストは Quint の不変条件（`oauth21.qnt` / `registry.qnt` / `dispatcher.qnt`）を直接アサートする。

| Slice | 対象パッケージ | Red-Green TDD 検証項目 | 対応 Quint 不変条件 |
| :---: | :--- | :--- | :--- |
| **S1** | `internal/store` | SQLite マイグレーション、DCR・コード・トークンファミリーの CRUD と原子性 | — |
| **S2** | `internal/oauth` | `.well-known/*`, DCR, `/authorize` (PKCE S256 強制), Google OIDC `sub`/`nonce` 検証 | `onlyAllowedSubjectGetsToken`, `codeSingleUse` |
| **S3** | `internal/oauth` | `/token` (code 交換・Refresh Rotation・再利用検知によるファミリー全失効), `/revoke`, Bearer ミドルウェア | `reuseRevokesFamily`, `revokedFamilyHasNoActiveTokens` |
| **S4** | `internal/registry` | `:9090/internal/register`, Heartbeat/TTL 期限切れ自動アンマウント, ツール名衝突解決 (`<server>:<tool>`) | `expiredServerNotMounted`, `uniqueExposedToolNames` |
| **S5** | `internal/mcpclient` | バックエンドへの非同期 `initialize`/`tools/list`（タイムアウト隔離）、`tools/call` 相関管理 | `isolatedProbeTimeout`, `noCrossTalk` |
| **S6** | `internal/dispatcher` | 並列レーン（Read 並列 / Cross-server 並列 / 同一 Workspace `KeyedMutex` 直列）、非同期ジョブ・`wait`・`kill` | `mutexExcludesConcurrentWrites`, `terminalJobImmutable` |
| **S7** | `internal/vfs` | `/mcp` VFS パーサ・ビルトイン (`ls`, `grep`, `find`, `cat`, `head`, `tail`, `wait`, `kill`, `|`, `<tool> --help/--json/--async`) | — |
| **S8** | `internal/mcpserver` & `cmd/` | `mcp_exec` 単一ツール露出、`Mcp-Session-Id` 管理、E2E 統合テスト（モックバックエンド 2 台同時稼働） | 全不変条件の結合検証 |
