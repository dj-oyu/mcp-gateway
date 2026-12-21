# Windows 11 `mcp-node-agent` 運用ガイド

Windows 11 開発 PC 上で超軽量 Rust 製 `mcp-node-agent.exe`（約 360 KB）を常駐させ、配下の MCP サーバーを 1 コマンドで追加・削除するためのスクリプト群です。

> MCP サーバーを置かず、AI アプリの確認待ちだけを送る PC では、この手順は要りません。gateway の Web UI の「導入」を使ってください（[deploy/hooks](../hooks/README.md)）。

## 1. ビルド

```powershell
cargo build --release --manifest-path agent/Cargo.toml
```

## 2. バックグラウンド自動起動の登録（タスクスケジューラ）

> `pi-sandbox` の `wslc`（WSL2）や `Sync-Strata` はログオン済みユーザーセッションで動くため、Session 0 の `SYSTEM` サービスではなく **ユーザー権限のタスクスケジューラ（ログオン時自動起動・ウィンドウ非表示・異常終了時 1 分おき自動再起動）** を使用します。

```powershell
.\deploy\windows\Install-WinNodeAgentTask.ps1 `
  -GatewayURL "http://<gateway-tailnet-ip>:9780" `
  -InternalToken "<GW_INTERNAL_TOKEN>"
```

**管理者の PowerShell で実行してください。** ゲートウェイが node agent に届くよう、`NODE_LISTEN_PORT`（既定 9800）への TCP の受信を **Tailscale のインターフェースだけ**で許可するファイアウォール規則（グループ `mcp-node-agent`）を作ります。管理者でないときは規則を作らず、実行すべきコマンドを表示します。

初回起動で Windows が `mcp-node-agent.exe` のアプリ単位の規則を作っていたら、警告を出します（スクリプトは消しません）。Private で「ブロック」の規則があると、Tailscale は Private なので上の許可より優先され、ゲートウェイから届かなくなります（サーバーが Pending のまま、`initialize: ... context deadline exceeded`）。Public で「許可」の規則は、待ち受けているすべてのポートを Public のネットワークに開けます。どちらも不要なら `Remove-NetFirewallRule -Name <Name>` で削除してください（無効にするだけだと、経緯が分からないまま後で有効に戻されることがあります）。

再実行しても、`node-agent.env` に手で追加した項目（例：子サーバー用の環境変数）やコメントは残ります。`-ListenPort` と `-BrokerPort` は指定したときだけ変わります（`-BrokerPort 0` で削除）。廃止された `BROKER_EXE` / `BROKER_CONFIG` / `WEBUI_PORT` は取り除かれます。

AI アプリの確認待ちを一覧に送るなら、`-NodeName <PC の名前>` を付けるか、`node-agent.env` に `NODE_NAME` を足し、`agent\target\release\mcp-node-agent.exe hooks install` を実行します（[deploy/hooks](../hooks/README.md)）。

解除する場合：

```powershell
.\deploy\windows\Install-WinNodeAgentTask.ps1 -Uninstall
```

ランナー（`Run-NodeAgentService.ps1`）の動作：

- **ウィンドウを出さない**：タスクは `conhost.exe --headless powershell.exe -NonInteractive -File ...` で起動します（既定のターミナルが Windows Terminal だと、`-WindowStyle Hidden` だけでは空のウィンドウが残るため）。
- **起動時に名乗る**：スクリプト名、スクリプトと `mcp-node-agent.exe` の SHA-256、インストール元の mcp-gateway コミット（インストーラーが書く `runner.version`）をログ（`logs\run-YYYYMMDD.log`）とコンソールに出します。
- **多重起動しない**：ランナーや `mcp-node-agent.exe` がすでに動いていれば、既定では何も止めません。対話コンソールでは `[y/N]` で確認し（60 秒で No）、タスク（`-NonInteractive`）ではログに書いて終了コード 3 で終わります。手動で引き継ぐときは `-Force` を付けます。
- **broker は起動しない**：ランナーが動かすのは `mcp-node-agent` だけです。esp-device-broker などのローカル MCP サーバーは、それぞれのログオンタスクで起動します（esp-device-broker-mcp の `Install-BrokerServiceTask.ps1`）。node agent を止めても broker には影響しません。`-BrokerPort` を指定すると、その待ち受け状態をログに記録するだけです（`-BrokerExe` などは無視されます）。
- **Codex の常駐サーバーを起こす**（任意）：`node-agent.env` に `NODE_CODEX_START=1` と書くと、ランナーの起動時に一度だけ `codex app-server daemon start` を実行します。このサーバーは再起動後に自動では立ち上がらず、止まっていると会話ページからその PC の Codex の会話を読めません。タスクの中からは常駐できないため、WMI に起動を頼みます。結果はログの `codex server:` の行に出ます。

## 3. MCP サーバーの追加・無効化・削除（無停止ホットリロード）

```powershell
# 一覧表示
.\deploy\windows\mcp-node.ps1 list

# stdio MCP サーバーを追加（例: pi-sandbox）
.\deploy\windows\mcp-node.ps1 add-stdio `
  -Name pi-sandbox `
  -Command D:\apps\pi-sandbox\pi-proxy.exe `
  -Args mcp-server

# ローカル 127.0.0.1 HTTP MCP サーバーを追加（例: esp-device-broker-mcp）
.\deploy\windows\mcp-node.ps1 add-http `
  -Name esp-broker `
  -TargetURL http://127.0.0.1:8765/tunnel/mcp `
  -EnvFile "C:\Users\<user>\AppData\Local\DeviceBroker\gateway-broker.env" `
  -EnvKey CARDPUTER_CLIENT_KEY

# 一時停止 / 再開 / 削除（すべて数秒以内に Gateway へ即時反映）
.\deploy\windows\mcp-node.ps1 disable -Name pi-sandbox
.\deploy\windows\mcp-node.ps1 enable  -Name pi-sandbox
.\deploy\windows\mcp-node.ps1 remove  -Name pi-sandbox

# 稼働状態・RSS 確認
.\deploy\windows\mcp-node.ps1 status
```
