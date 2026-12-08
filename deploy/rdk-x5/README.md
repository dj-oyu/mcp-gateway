# RDK X5 (`ssh rdk-x5`) デプロイプロファイル

ARM64 Linux SBC（RDK X5）上で `mcp-gateway` を 24/365 常駐させ、Tailscale Funnel 経由で公開するためのプロファイルです。

## 含まれるファイル

- `mcp-gateway.service` — systemd サービス定義（ハードニング済み、`Restart=always`、`uvx` 用の `PATH`/`~/.cache` 設定済み）
- `gateway.env.example` — 環境変数テンプレート（`/etc/mcp-gateway/gateway.env` へコピーして使用）
- `setup-tailscale.sh` — 既存 `:443` 競合ガード付きで `tailscale funnel --bg 8080` を永続有効化し、`GW_ISSUER_URL` / `GW_INTERNAL_ADDR` を出力するスクリプト
- `deploy.ps1` — Windows 11 から `linux/arm64` クロスビルド → `scp` → `systemd` 更新（＋ `-EnableFunnel` で Funnel 設定）を一括実行するスクリプト

## 初回セットアップ手順

### 1. バイナリ・systemd ユニット配置と Tailscale Funnel 有効化（Windows 側から）

```powershell
.\deploy\rdk-x5\deploy.ps1 -EnableFunnel
```

`-EnableFunnel` を付けると、既存の `:443` 設定と競合しないことを確認したうえで `tailscale funnel --bg 8080`（再起動後も永続）を有効化し、`gateway.env` に設定すべき `GW_ISSUER_URL` と `GW_INTERNAL_ADDR` を表示します。**Internal Listener (`:9090`) は Funnel には公開されません。**

### 2. 環境変数ファイルを作成（`rdk-x5` 側で）

`rdk-x5` の Tailnet IPv4 と MagicDNS 名を確認します：

```bash
tailscale ip -4
tailscale status --json | grep -i DNSName
```

`gateway.env.example` を元に `/etc/mcp-gateway/gateway.env` を作成します（権限 `600` 推奨）：

```bash
sudo nano /etc/mcp-gateway/gateway.env
sudo chmod 600 /etc/mcp-gateway/gateway.env
```

※ `mcp-gateway.service` の `User=` / `Group=` が `rdk-x5` の実ユーザー（デフォルト `sunrise`）と異なる場合は合わせて変更してください。

### 3. サービス起動とヘルスチェック

```bash
sudo systemctl start mcp-gateway.service
sudo systemctl status mcp-gateway.service
curl -fsS http://127.0.0.1:8080/healthz
```

### 4. Tailscale Funnel 公開（Public `:8080` のみ）

**Internal Listener (`:9090`) は絶対に Funnel へ公開しないでください。** Public (`127.0.0.1:8080`) のみを `:443` へ公開します：

```bash
sudo tailscale funnel --bg 8080
tailscale funnel status
```

疎通確認：

```bash
curl -fsS https://<rdk-x5-dns-name>/.well-known/oauth-authorization-server | jq .
```

### 5. Windows 開発 PC からの Heartbeat 登録例（Tailnet 経由）

```powershell
$body = @{
  name       = "esp-broker"
  url        = "http://<win11-tailnet-ip>:8765/tunnel/mcp"
  auth_token = $env:CARDPUTER_CLIENT_KEY
  ttl_sec    = 30
} | ConvertTo-Json

Invoke-RestMethod -Method Post `
  -Uri "http://<rdk-x5-tailnet-ip>:9090/internal/register" `
  -Headers @{ Authorization = "Bearer $env:GW_INTERNAL_TOKEN" } `
  -ContentType "application/json" `
  -Body $body
```
