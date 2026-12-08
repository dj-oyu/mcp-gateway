# Go MCP Gateway & 分散開発基盤 設計引き継ぎ書

本ドキュメントは、24/365 稼働の Linux SBC 上に構築する **Go 製 MCP Gateway** と、Windows 11 開発 PC 上の既存 2 リポジトリ（`esp-device-broker-mcp` / `pi-sandbox`）を統合し、外部の AI エージェント（Gemini CLI 等）から安全にローカル資源を利用した開発を回すための設計引き継ぎ書である。

## 1. 設計の動機（Motivation）

- **ローカル開発資源へのシームレスなリモートアクセス**: 別端末や外出先のエージェントから、Windows 開発 PC 上の M5Stack 実機制御・ESP-IDF ビルド・`wslc` サンドボックス・ローカル GPU（Sync-Strata）を安全に利用したい。
- **常時接続性と動的構成の両立**: Windows PC は作業に合わせてスリープ・再起動するため、PC 側に直接 Tailscale Funnel や OAuth 入口を置くとセッションが切れる。また、開発中に MCP サーバーやコンテナが増減しても Gateway の再起動なしに追従させたい。
- **「自由な開発環境」と「堅牢な境界」の分離**: AI エージェントにコード編集・テストの自由を与えつつ、ホスト OS の破壊、認証情報（GitHub / クラウド API キー）の漏洩、USB デバイスの競合は構造的に防ぐ。
- **低コンテキスト負荷と認証一元化**: 独自 Bearer トークンの手動管理を廃止して OAuth 2.1 に一元化し、配下ツールが増えても大量の JSON スキーマを都度ロードさせない Unix-like なディスカバリーを維持する。

## 2. 設計ゴール（Goals）とスコープ外（Non-Goals）

### ゴール
- **G1. 24/365 単一入口と OAuth 2.1 の永続化**: Linux SBC 上の Go Gateway だけをインターネット公開（Tailscale Funnel `:443`）し、Google OIDC ベースの OAuth 2.1 認証とトークン維持を開発 PC の稼働状態から切り離す。
- **G2. Heartbeat による動的ディスカバリー**: Tailnet 内の各 MCP ワーカー（`esp-device-broker-mcp` / `pi-sandbox` 等）の起動・停止を TTL 付き自己登録で自動検知し、`/mcp` カタログを無停止で更新する。
- **G3. Unix-like な発見・実行 UX**: 専用のメタ検索ツールを露出させず、`ls` / `grep` / `--help` の文法で動的に増減するツールを発見・実行できる仮想 `/mcp` 空間を提供する（`openai/mcpfs` の思想を継承）。
- **G4. リソース単位の並列実行と混信ゼロ**: 実機操作（USB 排他）とコンテナ作業（`wslc` 並列）のレーンを分離し、`Mcp-Session-Id`・`jsonrpc.id`・`job_id` による相関管理で複数エージェントの同時実行でも応答を混信させない。
- **G5. 透過的なモデル選択とクレデンシャル隔離**: `pi-proxy` がローカル GPU（`Sync-Strata`）とクラウドモデルを切り替え、API キーやデバイス鍵をホスト側（DPAPI 等）に閉じ込めたままコンテナに一切渡さない。

### スコープ外（Non-Goals）
- **ホスト OS 上の汎用シェル（`pwsh` 等）の直接公開**: パス制限によるホスト直接実行は行わず、汎用実行は `wslc`（`--cap-drop=ALL`）内、ホスト操作は事前登録済みプロファイルのみに限定する。
- **永続メモリ・ホスト権限を持つ自律エージェントの無制限開放**: 常用環境のメモリ汚染や横展開を防ぐため、外部からの実行は使い捨て・権限分離されたワーカー範囲に留める。
- **MCP 経由での大容量 ZIP / バイナリ直接転送**: テストハーネスや成果物の受け渡しは GitHub（ブランチ・Commit SHA）をハブとして行う。

## 3. 全体アーキテクチャとネットワークトポロジー

```mermaid
flowchart LR
    Client["Gemini CLI / MCP Client<br/>(外部・別端末)"]
    Google["Google OIDC<br/>(sub 検証)"]

    subgraph SBC["24/365 Linux SBC (常時稼働)"]
        Funnel["Tailscale Funnel<br/>https://sbc.ts.net:443"]
        OAuth["OAuth 2.1 認可サーバー<br/>(/.well-known, /authorize, /token)"]
        GW["Go Gateway<br/>(Dynamic Registry + Unix VFS /mcp)"]
        RegAPI["内部登録 API<br/>(Tailnet 限定 :9090)"]
        Funnel --> OAuth
        Funnel --> GW
        OAuth <-->|"ID Token 検証"| Google
        RegAPI -->|"ノード追加・TTL管理"| GW
    end

    subgraph WinPC["Windows 11 開発 PC (必要時のみ起動)"]
        Broker["esp-device-broker-mcp<br/>(100.x.y.z:8765 / Tailnet Serve)"]
        Proxy["pi-proxy.exe<br/>(100.x.y.z:18080 / Tailnet Serve)"]
        WSLC["wslc コンテナ群<br/>(--cap-drop=ALL / /workspace)"]
        Egress["Egress Allowlist Proxy<br/>(:18888)"]
        M5["M5Stack 実機<br/>(USB / COM ポート)"]

        Broker -->|"Flash / Serial / Capture"| M5
        Proxy -->|"wslc exec (並列レーン)"| WSLC
        WSLC -.->|"許可ドメインのみ"| Egress
    end

    Client <-->|"HTTPS (OAuth 2.1 Bearer)"| Funnel
    GW <-->|"Tailnet (WireGuard 暗号化)<br/>tools/list, tools/call"| Broker
    GW <-->|"Tailnet (WireGuard 暗号化)<br/>pi_run, jobs, github"| Proxy
    Broker -.->|"Heartbeat / 自己登録 (TTL)"| RegAPI
    Proxy -.->|"Heartbeat / 自己登録 (TTL)"| RegAPI
```

## 4. 新規 Go Gateway サーバー仕様（SBC 常駐）

### 4.1 認証・認可層（Python `gateway_oauth.py` / `gateway_store.py` の Go 移植）
- **対象エンドポイント**: `/.well-known/oauth-authorization-server`、`/.well-known/oauth-protected-resource`、`/register`（DCR）、`/authorize`、`/token`、`/revoke`、`/oauth/google/callback`。
- **IdP 検証**: `coreos/go-oidc/v3` 等を用い、Google の `openid` ID トークン（署名・`iss`・`aud`・`nonce`・許可済み単一アカウント `sub`）を検証する。
- **永続化**: Opaque アクセストークン・リフレッシュトークンのハッシュ値、DCR クライアント情報を SQLite に永続化し、SBC 再起動時もセッションを維持する。

### 4.2 動的ディスカバリー（Tailnet 限定 `:9090`）
- **登録 API**: `POST /internal/register` で `{ "name", "url", "capabilities", "ttl_sec" }` を受け付ける（例: `ttl_sec: 30`、10〜15 秒ごとに Heartbeat）。
- **カタログ構築**: 登録時にバックエンドへ `initialize` → `tools/list` / `resources/list` を非同期発行（短いタイムアウトを設定し、1 台の遅延で全体がブロックしないようにする）。TTL 切れで自動アンマウントする。

### 4.3 Unix-like VFS `/mcp` 空間（G3）
SBC 上には `wslc` が存在しないため、Go Gateway 自身が仮想 `/mcp` 空間を解釈してディスパッチする。

```text
/mcp/
  status                  # オンライン中のバックエンド一覧・TTL 状態
  tools/<name>            # 統合ツール一覧（衝突時のみ <server>:<tool>）
  servers/<server>/...    # サーバー別の tools/ と resources/
  resources/<path>        # 統合リソース一覧
  jobs/<job_id>           # 非同期ジョブ状態・ログ
```

| コマンド | 用途・サポートする主な引数 |
| :--- | :--- |
| `ls` | `ls /mcp/tools`, `ls -l /mcp/servers` |
| `grep` | `grep -i -r <pattern> /mcp/tools`（専用 `mcp_search` の代替） |
| `find` | `find /mcp/resources -name "*.md"` |
| `cat` / `head` / `tail` | `cat /mcp/status`, `tail -n 50 /mcp/jobs/<id>` |
| `/mcp/tools/<name>` | `--help`（スキーマ表示）, `--<key> <val>`, `--json '{...}'`, `--stdin`, `--async` |
| `wait` | `/mcp/jobs/wait <job_id> --timeout 30s`（Long Polling） |
| `kill` | `kill <job_id>`（実行中の非同期ジョブをキャンセル） |
| `\|`（パイプ） | コマンド出力を次段へ渡す最小限の `io.Pipe` 連結 |

### 4.4 並列実行・混信防止（G4）
- **レーン分離**:
  - 異なるサーバー間（`esp-device-broker` ∥ `pi-sandbox`）および読み取り系（`RLock`）は並列実行。
  - 同一ワークスペース／プロジェクトへの変更・ビルドは `KeyedMutex` で直列化（複数エージェント同時作業は `git worktree` で分離）。
  - 実機操作（USB/Serial）は `esp-device-broker-mcp` 既存の Lease/Queue に委譲して直列保護。
- **混信防止**: 各 HTTP リクエストを独立 Goroutine で捌き、`Mcp-Session-Id`＋`jsonrpc.id` で応答チャネルを 1 対 1 に相関付ける（stdio 配下は内部 `id` を差し替えてデマルチプレクス）。
- **非同期ジョブと Long Polling**: 重い処理（`pi_run`, `esp-idf build`）は即座に `job_id` を返し、呼び出し元エージェントは `wait <job_id> --timeout 30s`（Long Polling）でタイムアウトとトークン消費を抑えつつ完了を拾う。人間向け UI には既存の `/admin/events`（SSE）を維持する。

## 5. 既存リポジトリの変更箇所

### 5.1 `esp-device-broker-mcp`
参照: `https://github.com/dj-oyu/esp-device-broker-mcp`

- **維持**: `broker.py` を中心とする USB 排他 Lease、登録済みプロジェクト限定の `source` / `build` / `flash` / `capture` ロジック。
- **変更・追加**:
  - `src/cardputer_mcp/gateway_*.py` の役割を SBC 側の Go Gateway へ移管。
  - `/tunnel/mcp` を `127.0.0.1` 固定から Tailnet IP（または `tailscale serve`）経由で SBC から到達可能にする。
  - `Start-CardputerStack.ps1` 等に、起動中 SBC の `:9090/internal/register` へ Heartbeat を送る処理を追加。

### 5.2 `pi-sandbox`
参照: `https://github.com/dj-oyu/pi-sandbox`

`pi-sandbox` は任意のシェルコマンドを外部から受け付けるのではなく、**「プロンプト＋テストハーネス（`.pi/verifier.json` / `refs/`）を渡して `wslc` 内で自己検証ループを回す」** 設計をそのまま維持する。

- **維持**: `wslc` の不変条件（non-root `agent`, `--cap-drop=ALL`, `/workspace rw`, `/refs ro`）、`:18888` Egress Allowlist、`verify_metrics`、`/admin/github/*`、`/admin/arena/advice`。
- **変更・追加（主に `go-proxy/` と `run-pi.ps1`）**:
  1. **ライフサイクルの反転（常駐ワーカー化）**: `pi-proxy.exe` を Windows 側で常駐させ、Gateway からの `pi_run`（`repo`, `branch`/`commit_sha`, `prompt`, `model`）を受けて `git worktree` を用意し、`wslc.exe` を子プロセスとして非同期起動・監視する（既存の `/admin/jobs` に統合）。コンテナには `GITHUB_TOKEN` を渡さない。
  2. **Heartbeat 登録**: 起動時に SBC の `:9090/internal/register` へ登録し、定期 Heartbeat を送信。
  3. **モデルルーター化（`:18080/v1` / G5）**: `/v1/models` でローカル `Sync-Strata`（`:8080`）と `PI_SAAS_CONFIG`（DPAPI 暗号化キー）のクラウドモデルを統合返却し、`model` プレフィックスで転送先を振り分ける。`PI_STRATA_CONCURRENCY=1` セマフォはローカル GPU 宛てのみに適用し、クラウドモデルは並列実行を許可する。
  4. **`.runtime-models.json` の拡張**: コンテナ内 `~/.pi/agent/models.json` にローカル・クラウド双方のモデル定義を展開し、`--model` 指定で切り替え可能にする。

## 6. GitHub をハブとした E2E 開発フロー

1. **タスク＋テストハーネス投入**: 上位エージェント（または開発者）が、対象リポジトリの作業ブランチにテストコードと `.pi/verifier.json` を含めて GitHub へ Push する。
2. **自律修正・検証（SBC Gateway → `pi-sandbox`）**: Gateway 経由で `pi_run` を起動。`wslc` 内の `pi` が `verify_metrics` を通すまで修正と `git commit` を繰り返す。途中修正は `/admin/arena/advice` を使用。
3. **成果物の Push（`pi-proxy.exe` ホスト側）**: `.pi/DONE.json`（`targetMet=true`）を確認後、ホスト側 `pi-proxy.exe` の `/admin/github/push`（作業ブランチ `pi/<job_id>` 宛て）および `/admin/github/pr` を実行し、確定 Commit SHA を Gateway へ返す。
4. **実機ビルド・検証（SBC Gateway → `esp-device-broker-mcp`）**: 確定した Commit SHA を `esp-device-broker-mcp` の `submit(source)` → `build` → `flash` へ渡し、M5Stack 実機への書き込みとシリアル／HOME キャプチャを確認する。

## 7. 推奨実装ステップ

1. **Phase 1（SBC Go Gateway 最小構成）**: Google OIDC + OAuth 2.1（SQLite 永続化）と Tailscale Funnel 公開を Go で実装し、既存の `esp-device-broker-mcp` を単一バックエンドとして疎通させる。
2. **Phase 2（動的ディスカバリー＋Unix VFS）**: `:9090/internal/register`（Heartbeat/TTL）と `/mcp` VFS インタープリタ（`ls`, `grep`, `find`, `cat`, `<tool>`, `wait`, `kill`）を実装する。
3. **Phase 3（`pi-sandbox` ワーカー化＋モデルルーター）**: `pi-proxy.exe` に `wslc` ジョブランナー（`worktree` 分離＋`GITHUB_TOKEN` なし起動）と `:18080/v1` モデルルーターを追加し、GitHub 経由の E2E ループ（`pi_run` → `gh push` → `esp-device-broker` ビルド）を接続する。
