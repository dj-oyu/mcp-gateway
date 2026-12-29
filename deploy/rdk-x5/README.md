# RDK X5 (`ssh rdk-x5`) デプロイプロファイル

ARM64 Linux SBC（RDK X5）上で `mcp-gateway` を 24/365 常駐させ、Tailscale Funnel 経由で公開するためのプロファイルです。

## 含まれるファイル

- `mcp-gateway.service` — systemd サービス定義（ハードニング済み、`Restart=always`、`uvx` 用の `PATH`/`~/.cache` 設定済み）
- `gateway.env.example` — 環境変数テンプレート（`/etc/mcp-gateway/gateway.env` へコピーして使用）
- `setup-tailscale.sh` — 既存 `:443` 競合ガード付きで `tailscale funnel --bg 8080` を永続有効化し、`GW_ISSUER_URL` / `GW_INTERNAL_ADDR` を出力するスクリプト
- `deploy.ps1` — Windows 11 から `linux/arm64` クロスビルド → `scp` → `systemd` 更新（＋ `-EnableFunnel` で Funnel 設定）を一括実行するスクリプト。Web UI の「導入」で配るファイルも作って置く（`-SkipSetup` で省略）
- `install-gateway.sh` — rdk-x5 の上で gateway だけを入れ替えるスクリプト。応答がおかしければ前の版に自動で戻す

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

## 更新と巻き戻し

```powershell
.\deploy\rdk-x5\deploy.ps1 -SkipAgent
```

- `-SkipAgent` は gateway だけを更新し、node agent とその配下のサーバーを止めません。
- 直前のバイナリとユニットは `*.prev`、データベースは `/var/lib/mcp-gateway/prev/` に残ります（どちらも 1 世代）。
- この機器だけの設定（`PATH` など）は、ユニットを直接直さず `/etc/systemd/system/<unit>.d/*.conf` に書きます。ユニット本体の手直しは、次の配備で置き換わります（差分は表示されます）。

gateway を巻き戻すには、次のようにします。新しい版が足した表は古い版の邪魔をしないので、データベースは戻さなくて構いません。

```bash
sudo install -m 0755 /usr/local/bin/mcp-gateway.prev /usr/local/bin/mcp-gateway && sudo systemctl restart mcp-gateway
```

### 失敗したら自動で戻る入れ替え

gateway が唯一の接続口のときは、`install-gateway.sh` を使います。起動しない、応答がおかしい、すぐ落ちる、途中で SSH が切れる、のどれでも前の版に戻します。控えは `/var/backups/mcp-gateway/<日時>/` に残り、上書きしません。

1. リポジトリのフォルダで `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o <フォルダ>/mcp-gateway-linux-arm64 ./cmd/mcp-gateway` を実行します。
2. 同じフォルダに `install-gateway.sh`（改行は LF）を置き、`sha256sum mcp-gateway-linux-arm64 > SHA256SUMS` で照合用のファイルを作ります。
3. フォルダごと rdk-x5 へ送り、`sudo bash install-gateway.sh` を実行します。`status` で今の状態を見られ、`rollback` で手で戻せます。

## スマホ通知（任意）

1. 推測できないトピック名を 2 つ作ります（`openssl rand -hex 16` を 2 回）。名前を知る人は誰でも読み書きできるため、パスワードと同じに扱います。
2. `/etc/mcp-gateway/gateway.env` に `GW_NTFY_TOPIC_URGENT` と `GW_NTFY_TOPIC_NORMAL` を書き、`mcp-gateway` を再起動します。
3. スマホの ntfy アプリで、両方のトピックを購読します。

### Tailscale 端末キーの期限通知（任意）

RDK X5 上で 5 分ごとに端末キーの期限を確認します。対象は本体と
`tailnet_watch.py` の `PEERS` に指定した端末です。別の環境では、導入前に
端末の DNS 名の先頭部分と通知用の表示名を変更してください。

- 残り 14 日、7 日、1 日、期限切れの各段階で重要トピックへ 1 回ずつ通知します。初回は該当する直近の段階だけを通知します。
- 電源オフやスリープだけでは通知しません。オフラインでも期限が取得できる場合は期限通知の対象になります。
- 本体の `NeedsLogin` または `NeedsMachineAuth` が 5 分以上続くと通知します。送信には ntfy への接続が必要です。
- `gateway.env` がない場合や `GW_NTFY_TOPIC_URGENT` が空の場合は状態取得をスキップします。スマホ側の購読状態は確認しません。

RDK X5 にこのディレクトリのファイルをコピーし、コピー先で実行します。通常の gateway 配備とは独立しています。

```bash
python3 -B test_tailnet_watch.py
sudo install -D -m 0644 tailnet_watch.py /usr/local/lib/mcp-tailnet-watch/tailnet_watch.py
sudo install -m 0644 mcp-tailnet-watch.service mcp-tailnet-watch.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now mcp-tailnet-watch.timer
systemctl list-timers mcp-tailnet-watch.timer
```

停止するには `sudo systemctl disable --now mcp-tailnet-watch.timer` を実行します。
