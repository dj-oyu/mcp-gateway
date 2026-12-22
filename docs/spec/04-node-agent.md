# Go MCP Gateway 詳細仕様書 — 04. ホスト常駐エージェント (`mcp-node-agent`)

対応 Quint 仕様: [`spec/quint/node_agent.qnt`](../../spec/quint/node_agent.qnt)

## 1. 責務と設計原則

`mcp-node-agent` は各ホスト（Linux SBC、Windows 11 開発 PC、LAN 内マシン）に **ホストあたり 1 プロセス** 常駐し、そのホスト上の MCP サーバー群と中央 `mcp-gateway` の間を仲介する。

- **MCP サーバー本体の無改変・単独利用維持**: 配下の MCP サーバー（`esp32s3-hw-mcp`, `esp-device-broker-mcp`, `pi-sandbox` 等）は `mcp-gateway` の存在を一切知らなくてよく、Gateway なしで単体運用できる。
- **`mcp-gateway` 本体の純粋化**: `mcp-gateway` 本体は子プロセスを一切 `exec` せず、Tailnet / LAN 内の HTTP MCP バックエンドを `POST /internal/register`（Heartbeat/TTL）で動的ディスカバリーする責務に専念する。
- **ホスト単位のシークレット集約**: `GW_INTERNAL_TOKEN` と接続先 `GW_INTERNAL_URL` は `mcp-node-agent` 本体が 1 か所で保持し、各 MCP サーバー定義（`conf.d/*.json`）にはサーバー固有情報のみを記述する。

## 2. 設定ファイル構造 (`conf.d/*.json`)

`mcp-node-agent` は `--conf-dir <dir>` 配下の `*.json` を定期監視（デフォルト 2 秒間隔）し、追加・変更・削除を **他サーバー無停止でホットリロード** する。

### 2.1 `transport: "stdio"`（例: `esp32s3-hw-mcp`）
```json
{
  "name": "esp32s3-hw",
  "enabled": true,
  "transport": "stdio",
  "command": "uvx",
  "args": ["--from", "git+https://github.com/dj-oyu/esp32s3-hw-mcp", "esp32s3-hw-mcp"],
  "ttl_sec": 30
}
```
- `mcp-node-agent` が子プロセスとして起動し、自身の Tailnet/LAN リスナー配下に Streamable HTTP エンドポイント `/mcp/<name>` を公開して内部 `jsonrpc.id` でデマルチプレクスする。
- 子プロセスが異常終了した場合は即座に `DELETE /internal/register/<name>` を送信し、バックオフ付きで自動再起動する。

### 2.2 `transport: "http_proxy"`（例: `127.0.0.1` 固定バインドの `esp-device-broker-mcp`）
```json
{
  "name": "esp-broker",
  "enabled": true,
  "transport": "http_proxy",
  "target_url": "http://127.0.0.1:8765/tunnel/mcp",
  "env_file": "C:\\Users\\<user>\\AppData\\Local\\DeviceBroker\\gateway-broker.env",
  "env_key": "CARDPUTER_CLIENT_KEY",
  "ttl_sec": 30
}
```
- `mcp-node-agent` は外部プロセスを起動・停止しない。
- `target_url` へのローカル死活確認（TCP 接続 / ヘルス確認）を数秒間隔で行い、生存時のみ `/mcp/<name>` リバースプロキシ（ローカル `env_file` から読み込んだ `Authorization: Bearer` をホスト内で付与し、秘密キーを Gateway へ送らない）を `POST /internal/register` で広告する。
- `target_url` が停止した瞬間、TTL 切れを待たず即座に `DELETE /internal/register/<name>` を送信する。

### 2.3 `transport: "http_direct"`（既に Tailnet/LAN で到達可能な HTTP(S) MCP サーバー）
```json
{
  "name": "pi-sandbox",
  "enabled": true,
  "transport": "http_direct",
  "advertise_url": "https://<tailnet-host>:8443/api/mcp",
  "advertise_ui_url": "https://<tailnet-host>:8443/api/ui/",
  "env_file": "/etc/mcp-node-agent/remote-mcp.env",
  "ttl_sec": 30
}
```
- リバースプロキシを挟まず、生存確認できた間だけ `advertise_url` をそのまま `POST /internal/register` で広告する。
- TCP 死活確認には `health_url` があればその接続先を、なければ `advertise_url` の接続先を使用する。
- 認証が必要な場合は `env_file`（既定キー `MCP_AUTH_TOKEN`）または `auth_token` で指定し、Gateway のバックエンド認証に渡す。
- Gateway から Web UI に直接到達できる場合は `advertise_ui_url` を指定する。Node Agent がローカル UI を中継する場合は `ui_url` を使用する。

## 3. ライフサイクルとホットリロード不変条件（`node_agent.qnt` との対応）

| Quint 不変条件名 | 意味 |
| :--- | :--- |
| `unconfiguredNeverRegistered` | `conf.d` から削除または無効化されたサーバーは、次回リコンサイル後に必ず Gateway から登録解除される |
| `downBackendNeverHeartbeated` | ローカル死活確認が `Down` のサーバーに対して Heartbeat は送信されない |
| `externalHttpNeverKilledByAgent` | `http_proxy` / `http_direct` のサーバー定義を削除しても、外部プロセス自体はエージェントから停止されない |
| `stdioProcessMatchesConfig` | `stdio` サーバーが `conf.d` から削除された場合、その子プロセスは必ず停止される |
| `hotReloadPreservesOtherServers` | あるサーバーの追加・削除は、他の稼働中サーバーの登録状態や子プロセスを中断しない |

## 補足: アプリのフックの受け口

`NODE_NAME` を設定すると、ローカルの AI アプリのフックを受けて「確認待ち」などを gateway へ送る。`mcp-node-agent hook --client <claude-code|codex|antigravity>` がフックから呼ばれる側のコマンドである。詳細は [06-attention.md](./06-attention.md) §5.4。
