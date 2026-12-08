# Go MCP Gateway 詳細仕様書 — 03. 並列実行・相関管理・非同期ジョブ

対応 Quint 仕様: [`spec/quint/dispatcher.qnt`](../../spec/quint/dispatcher.qnt)

## 1. 並列実行レーン設計（G4）

複数の AI エージェント（または同一エージェントの並列ツール呼び出し）が同時に Gateway を叩いても、**安全な操作は並列実行し、競合する操作だけを最小粒度で直列化**する。

### 1.1 ロック粒度とレーン分類

| 操作種別 | 例 | 排他制御 |
| :--- | :--- | :--- |
| **読み取り系（VFS / メタ参照）** | `ls`, `grep`, `find`, `cat /mcp/status`, `--help` | Registry の `sync.RWMutex` による `RLock`（完全並列） |
| **異なるサーバー間の実行** | `esp-broker` の操作 ∥ `pi-sandbox` の操作 | 互いにブロックしない（独立 Goroutine で完全並列） |
| **同一ワークスペースの変更系** | 同一 `workspace` キーに対するビルド・編集・push | **`KeyedMutex`**（キー: `<server>:<workspace>`）で直列化 |
| **異なるワークスペースの変更系** | `worktree-A` ∥ `worktree-B` | キーが異なるため並列実行 |
| **実機 USB / Serial 操作** | `esp-broker` の `flash` / `capture` | `esp-device-broker-mcp` 既存の Lease / Queue に委譲 |

### 1.2 `KeyedMutex` の仕様
- `workspace` パラメータ（`--workspace <id>` またはツール引数 `workspace` / `project`）が指定された変更系ツール呼び出しは、キー `server + ":" + workspace` のミューテックスを取得してから実行する。
- ミューテックス待機中は呼び出し元の `context.Context` のキャンセル（タイムアウトや `kill`）を尊重し、デッドロックやリークを防ぐ。
- 参照カウントが 0 になったキーのエントリはマップから解放し、メモリリークを防ぐ。

## 2. セッション・リクエスト相関管理（混信ゼロ）

### 2.1 クライアント側 (`Mcp-Session-Id` + `jsonrpc.id`)
- MCP Streamable HTTP (`POST /mcp`) の各リクエストは独立した Goroutine で処理される。
- `initialize` 時に暗号論的乱数で `Mcp-Session-Id` を発行し、セッション管理テーブルへ登録する。
- 応答は必ず対応する HTTP レスポンスストリームへ `jsonrpc.id` をそのまま返却し、他セッションや他リクエストの応答と混信させない。

### 2.2 バックエンド側（HTTP / stdio デマルチプレクス）
- **Streamable HTTP バックエンド**: 1 ツール呼び出し = 1 HTTP リクエスト（またはバックエンドセッションごとの相関 ID）で 1 対 1 に対応付ける。
- **stdio バックエンド（将来拡張・テスト用）**: 内部で単調増加する `internal_id` を採番して `pending[internal_id] = chan Response` に登録し、バックエンドからの応答を受信したら `internal_id` で元の呼び出し元 Goroutine のチャネルにのみ配送する。タイムアウト・キャンセル時は必ず `pending` から削除する。

## 3. 非同期ジョブ管理と Long Polling

`pi_run` や `esp-idf build` などの長時間処理で HTTP / MCP タイムアウトやトークン浪費を防ぐため、Gateway 内に非同期ジョブマネージャを持つ。

### 3.1 ジョブ状態遷移

```mermaid
stateDiagram-v2
    [*] --> Running: submit (--async)
    Running --> Completed: backend returns success
    Running --> Failed: backend returns error / timeout
    Running --> Cancelled: kill <job_id>
    Completed --> [*]
    Failed --> [*]
    Cancelled --> [*]
```

- **終端状態の不変性**: 一度 `Completed` / `Failed` / `Cancelled` に到達したジョブは、後から到着した遅延イベントや重複 `kill` によって状態が上書きされない。

### 3.2 `wait` (Long Polling) 仕様
- 構文: `wait <job_id> [--timeout 30s]`（デフォルト `30s`、上限 `60s`）。
- 動作:
  - ジョブがすでに終端状態なら即座に結果（`status`, `exit_code`, `output` / `error`）を返す。
  - ジョブが `Running` なら、ジョブの完了通知チャネル (`doneCh`) と `time.After(timeout)` および HTTP リクエストの `ctx.Done()` を `select` で待機する。
  - タイムアウト到達時はエラーにせず、`status: "running"` と最新ログ末尾（任意）を返す。エージェントは必要に応じて再度 `wait` できる。

### 3.3 `kill` (キャンセル) 仕様
- 構文: `kill <job_id>`
- 動作:
  - 対象ジョブが `Running` であれば、紐づく `context.CancelFunc` を呼び出してバックエンドリクエストを中断し、状態を `Cancelled` に遷移させ、`doneCh` をクローズして待機中の `wait` 呼び出しを即座に起床させる。
  - すでに終端状態のジョブに対する `kill` は冪等に現在ステータスを返す（状態を変更しない）。

### 3.4 ジョブのオーナーシップ・保持期間
- 各ジョブは発行元セッション (`session_id`) と紐付けて記録する（ただし同一認証ユーザー `sub` 配下であれば再接続後の別セッションからも `cat /mcp/jobs/<id>` / `wait` / `kill` 可能）。
- 終端状態になったジョブは `GW_JOB_RETENTION_SEC`（デフォルト 3600 秒）経過後にバックグラウンドで GC される。

## 4. 機械検証される不変条件（`dispatcher.qnt` との対応）

| Quint 不変条件名 | 意味 |
| :--- | :--- |
| `noCrossTalk` | 任意の完了済みリクエスト応答の `(session_id, jsonrpc_id)` は、元のリクエストと完全に一致し、他セッションのペイロードが混入しない |
| `mutexExcludesConcurrentWrites` | 同一 `(server, workspace)` キーに対する変更系実行は同時に高々 1 つしか `InFlight` にならない |
| `differentKeysCanRunConcurrently` | 異なるサーバーまたは異なるワークスペースキーの実行は互いに排他されない（到達可能性テストで検証） |
| `terminalJobImmutable` | 一度 `Completed` / `Failed` / `Cancelled` になったジョブの状態と結果は二度と変化しない |
| `waiterWokenOnTerminal` | ジョブが終端状態になったとき、そのジョブを `wait` している待機者はすべて起床可能（取り残されない） |
