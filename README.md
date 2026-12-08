# mcp-gateway

24/365 稼働の Linux SBC（例: RDK X5 / ARM64）上に常駐し、Tailscale Funnel 越しに外部 AI エージェント（Gemini CLI / Claude 等）からのアクセスを受け付ける **Go 製 MCP Gateway** です。

## 主な特徴

- **OAuth 2.1 + Google OIDC（単一 `sub` 許可）**: DCR (`/register`)・PKCE `S256` 必須・Refresh Token Rotation＋再利用検知（ファミリー全失効）・RFC 9728 メタデータ・SQLite WAL 永続化。
- **動的ディスカバリー（Tailnet 限定 `:9780`）**: `mcp-gateway` 本体は子プロセスを一切 `exec` せず、`POST /internal/register`（Heartbeat / TTL）で Tailnet / LAN 上の HTTP MCP バックエンドを自動発見・自動アンマウント。ツール名衝突時は `<server>:<tool>` へ決定論的に名前修飾。
- **超軽量 Rust 製ホスト常駐エージェント（`agent/` → `mcp-node-agent`）**: `tokio` なし・`serde` + `serde_json` のみの最小構成（バイナリ ~1 MB / 常駐 RSS 数 MB、RAII ガードでリーク防止）。各ホストの `conf.d/*.json` を無停止ホットリロードし、既存 MCP サーバーを 1 行も改変せずに stdio→HTTP 変換・ローカル HTTP 中継・Heartbeat／即時 `DELETE` を代行。
- **Unix-like VFS `/mcp` & 単一ツール `mcp_exec`**: クライアントへ公開するツールを `mcp_exec` 1 本に集約し、`ls` / `grep` / `find` / `cat` / `head` / `tail` / `/mcp/tools/<name>` / `wait` / `kill` / `|` パイプで動的にツールを発見・実行。画像コンテンツ（M5Stack キャプチャ等）もそのまま透過。
- **並列レーン＆非同期ジョブ**: 読み取り並列・サーバー間並列・同一ワークスペース変更の `KeyedMutex` 直列化、Long Polling `wait` と冪等 `kill`。
- **形式仕様（Quint）＋ Red-Green TDD**: 状態遷移と安全性不変条件を [spec/quint/](spec/quint/) で機械検証済み。

## ドキュメント・形式仕様

- 人間可読仕様書: [docs/spec/00-overview.md](docs/spec/00-overview.md) / [01-oauth21.md](docs/spec/01-oauth21.md) / [02-discovery-and-vfs.md](docs/spec/02-discovery-and-vfs.md) / [03-concurrency-and-jobs.md](docs/spec/03-concurrency-and-jobs.md)
- 機械可読 Quint 仕様: [spec/quint/oauth21.qnt](spec/quint/oauth21.qnt), [spec/quint/registry.qnt](spec/quint/registry.qnt), [spec/quint/dispatcher.qnt](spec/quint/dispatcher.qnt)
- RDK X5 デプロイプロファイル: [deploy/rdk-x5/README.md](deploy/rdk-x5/README.md)

## 開発・検証コマンド

```bash
# Go ユニット・E2E テスト
go test -count=1 -v ./...
go vet ./...

# Linux ARM64 SBC 向け Pure-Go クロスビルド (CGO 不要)
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o bin/mcp-gateway-linux-arm64 ./cmd/mcp-gateway

# Quint 形式仕様の型チェック・シナリオテスト・不変条件シミュレーション
npm --prefix spec/quint install
npm --prefix spec/quint run typecheck
npm --prefix spec/quint run test
npm --prefix spec/quint run verify
```
