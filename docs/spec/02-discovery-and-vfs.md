# Go MCP Gateway 詳細仕様書 — 02. 動的ディスカバリー & Unix-like VFS `/mcp`

対応 Quint 仕様: [`spec/quint/registry.qnt`](../../spec/quint/registry.qnt)

## 1. 動的ディスカバリー（Tailnet 限定 `:9090`）

### 1.1 登録・Heartbeat API (`POST /internal/register`)
Windows PC 上の各 MCP ワーカー（`esp-device-broker-mcp`, `pi-sandbox` 等）が起動時および定期的（例: 10〜15 秒ごと）に呼び出す。

#### リクエスト JSON
```json
{
  "name": "esp-broker",
  "url": "http://100.64.0.10:8765/tunnel/mcp",
  "auth_token": "cpk_...",
  "capabilities": ["tools", "resources"],
  "ttl_sec": 30,
  "metadata": {
    "host": "win11-dev",
    "version": "1.2.0"
  }
}
```
- `auth_token`（任意）: Gateway → バックエンド間リクエストに `Authorization: Bearer <auth_token>` として付与される秘密トークン（`esp-device-broker-mcp` の `remote_mcp` キー等）。`/mcp/status` および `/internal/status` には **絶対に露出しない**。

### 1.1b ホスト常駐エージェント (`mcp-node-agent`) との連携
- `mcp-gateway` 本体は配下 MCP サーバーのプロセス管理（`exec`）を一切行わない。
- ローカル stdio MCP サーバー（`esp32s3-hw-mcp` 等）や `127.0.0.1` バインドの外部 HTTP MCP サーバー（`esp-device-broker-mcp` 等）は、各ホスト上で稼働する独立プロセス `mcp-node-agent`（[`04-node-agent.md`](./04-node-agent.md)）が HTTP 化／中継および Heartbeat（`POST /internal/register`）・即時 `DELETE` を担う。

#### バリデーション
- `name`: `^[a-z0-9][a-z0-9_-]{0,31}$`（小文字英数字・ハイフン・アンダースコアのみ。パス区切り `/` や `:` は禁止）
- `url`: `http://` または `https://` の有効な URL
- `ttl_sec`: `5 <= ttl_sec <= 300`（範囲外は `400 Bad Request`）

#### 動作仕様
1. **新規登録 (`Pending` → 非同期プローブ)**:
   - レジストリにエントリを `state: Pending`, `expires_at: now + ttl_sec` で登録し、即座に `202 Accepted`（または `200 OK`）を返す。
   - バックグラウンド Goroutine で対象 `url` に対し `initialize` → `tools/list` / `resources/list` を **短いタイムアウト（デフォルト 5 秒）** で非同期実行する。
   - プローブ成功で `state: Online` に遷移し、取得したツール・リソース一覧をスナップショット更新する。
   - 1 台のバックエンドが応答遅延・ハングしても、他サーバーの登録・Heartbeat・VFS 参照を一切ブロックしない。
2. **Heartbeat 更新（既存サーバーの再 `POST`）**:
   - `expires_at` を `now + ttl_sec` に延長する。
   - `url` が変更されていた場合、または前回プローブが失敗 (`Degraded`) していた場合は非同期プローブを再スケジュールする。
3. **明示的登録解除 (`DELETE /internal/register/{name}`)**:
   - ワーカーの正常終了時に即時アンマウントする。
4. **TTL 期限切れ自動アンマウント（Sweeper）**:
   - 定期スイーパー（1 秒間隔）および読み取り時の `now >= expires_at` チェックにより、期限切れサーバーを `Expired` / 削除として扱い、`/mcp/tools`・`/mcp/servers`・`/mcp/resources` から即座にアンマウントする。

### 1.2 ツール名衝突解決ルール（決定論的）
複数の `Online` サーバーが提供するツールを `/mcp/tools/` に統合する際、以下の決定論的ルールを適用する:

- **衝突なし**: ツール名 `T` を提供している `Online` サーバーが 1 台だけの場合、`/mcp/tools/T` として公開する。
- **衝突あり**: 複数の `Online` サーバー（例: `esp-broker` と `pi-sandbox`）が同名のツール `T` を提供している場合、衝突したツールはすべて `<server>:<tool>` 形式（例: `/mcp/tools/esp-broker:status`, `/mcp/tools/pi-sandbox:status`）に名前修飾して公開し、修飾なしの `/mcp/tools/T` は公開しない。
- **組み込みツール**: gateway 自身のツール（`notify`）の名前は予約する。`/mcp/tools/notify` は常に組み込みを指し、同名のバックエンドツールは 1 台だけでも `<server>:notify` として公開する（[06](./06-attention.md) §5.1）。
- **サーバー別空間**: `/mcp/servers/<server>/tools/<tool>` および `/mcp/servers/<server>/resources/<path>` では常に非修飾名でアクセス可能とする。

## 2. MCP 単一ツールインターフェース (`mcp_exec`)

Gateway がクライアントへ `tools/list` で公開するツールは `mcp_exec` 1 本のみとする。例外は掲示板の `board` と `board_write` で、`/mcp` の接続だけに出す（[08](./08-agent-mailbox.md) §9.6）。

```json
{
  "name": "mcp_exec",
  "description": "Execute Unix-like discovery and tool invocation commands against the virtual /mcp filesystem (ls, grep, find, cat, head, tail, /mcp/tools/<name>, wait, kill, pipes |).",
  "inputSchema": {
    "type": "object",
    "properties": {
      "command": {
        "type": "string",
        "description": "Command line to execute in /mcp space (e.g. 'ls /mcp/tools', 'grep -i flash /mcp/tools', '/mcp/tools/build --help')"
      },
      "stdin": {
        "type": "string",
        "description": "Optional standard input passed to the first command in the pipeline"
      }
    },
    "required": ["command"]
  }
}
```

### 戻り値フォーマット
- 正常終了 (`exit_code == 0`):
  - テキスト出力（最大 64 KiB、超過時は末尾を切り詰め警告行を付与）を `type: "text"` として返す。
  - パイプ未使用の単一ツール実行でバックエンドが画像等の非テキストコンテンツ（例: M5Stack キャプチャの `{"type": "image", "data": "...", "mimeType": "image/png"}`）を返した場合、そのまま `content` 配列へ透過する。
- コマンドエラー (`exit_code != 0`): `isError: true` とし、標準エラー出力および終了コードを返す。

## 3. Unix-like VFS `/mcp` 空間仕様

### 3.1 仮想ディレクトリツリー
```text
/mcp/
  status                            # Online / Pending / Degraded サーバー一覧、TTL 残秒数、ツール数 (JSON/表形式)
  tools/
    <exposed_name>                  # 実行可能ファイル扱い。cat / --help で説明＋JSON Schema を表示
  servers/
    <server>/
      status                        # 当該サーバーの詳細ステータス
      tools/<tool_name>             # サーバー固有のツール定義・実行パス
      resources/<resource_path>     # バックエンド MCP Resource のプロキシ参照
  resources/
    <exposed_resource_path>         # 統合リソース一覧（衝突時は <server>/<path>）
  jobs/
    <job_id>                        # 非同期ジョブの状態・ログ出力
  attention/                        # 人間待ちの通知（06-attention.md）
    open                            # 未解決の一覧（優先度順）
    <item_id>                       # 1 件の全文 (JSON)
```

### 3.2 サポートコマンド一覧

| コマンド | 構文例 | 動作 |
| :--- | :--- | :--- |
| `ls` | `ls /mcp/tools`, `ls -l /mcp/servers` | 仮想ディレクトリのエントリ一覧。`-l` で種別・説明・TTL 等を併記。 |
| `grep` | `grep [-i] [-r] [-n] <pattern> <path>` | 指定パス配下（`/mcp/tools` のツール名・説明・スキーマ、`/mcp/resources`、`/mcp/jobs/<id>`）を正規表現検索。 |
| `find` | `find <path> [-name "<glob>"] [-type f\|d]` | 仮想ツリーを走査してマッチするパスを列挙。 |
| `cat` | `cat /mcp/status`, `cat /mcp/resources/...` | ファイル内容（リソース本体、ツール定義、ジョブログ）を出力。 |
| `head` / `tail` | `head -n 20 <path>`, `tail -n 50 /mcp/jobs/<id>` | 先頭 / 末尾 N 行を抽出（パイプ入力にも対応）。 |
| `<tool_path>` | `/mcp/tools/<name> [--help \| --json '{...}' \| --<key> <val>] [--stdin] [--async] [--workspace <id>]` | 対応するバックエンドの `tools/call` を実行。`--help` はスキーマと引数ヘルプを返す。`--async` は即座に `job_id` を返す。 |
| `wait` | `wait <job_id> [--timeout 30s]` または `/mcp/jobs/wait <job_id> --timeout 30s` | 指定ジョブの完了を Long Polling 待機（最大 60s）。完了時は結果・ステータス、タイムアウト時は現在の進捗を返す。 |
| `kill` | `kill <job_id>` | 実行中の非同期ジョブの `context.CancelFunc` を呼び出してキャンセルする。 |
| `\|`（パイプ） | `ls /mcp/tools \| grep flash \| head -n 5` | 複数コマンドを `io.Pipe` で直列接続（最大 8 段まで）。 |

### 3.3 パーサ・セキュリティ制約
- シェル展開（`$(...)`, バッククォート, `$ENV`, `;`, `&&`, `||`, リダイレクト `>` / `<`）は **意図的に非サポート** とし、明示的エラーを返す（インジェクション面の排除）。
- シングルクォート `'...'`、ダブルクォート `"..."`（`\"`, `\\` エスケープ対応）のみサポートする。
- パス正規化（`path.Clean`）を適用し、`/mcp` 外へのパストラバーサル（`../etc/passwd` 等）は `403 / exit 1` で拒否する。
- 実行可能パスの省略形は不可とし、ビルトインコマンド以外は `/mcp/tools/...` または `/mcp/servers/<server>/tools/...` のみ実行可能とする。

## 4. 機械検証される不変条件（`registry.qnt` との対応）

| Quint 不変条件名 | 意味 |
| :--- | :--- |
| `expiredServerNotMounted` | `now >= expires_at` のサーバーのツール・リソースは `/mcp/tools` に一切露出しない |
| `onlyOnlineServersMounted` | `Pending` または `Degraded` 状態のサーバーは `/mcp/tools` に露出しない |
| `uniqueExposedToolNames` | 複数サーバー間でツール名が衝突しても、`/mcp/tools` 上の公開名は常に一意（衝突時は `<server>:<tool>`） |
| `serverSpecificAlwaysAccessible` | `Online` サーバーのツールは常に `/mcp/servers/<server>/tools/<tool>` で一意に解決できる |
| `probeIsolation` | あるサーバーのプローブが遅延・タイムアウトしても、他の `Online` サーバーの状態やカタログは損なわれない |
