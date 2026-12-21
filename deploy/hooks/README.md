# AI アプリのフック設定

Claude Code・Codex・Antigravity の「確認待ち」「終了」を、その機器の `mcp-node-agent` 経由で gateway に送る設定です。送る内容と判定の規則は [06-attention.md](../../docs/spec/06-attention.md) §5.4 にあります。会話の本文やコマンドは送りません。

## 新しい機器に入れる

gateway の Web UI にログインし、**導入**（`/ui/attention/setup`）を開きます。スクリプトをダウンロードするか、画面のない機器では表示された 1 行を貼り付けて実行します。node agent の導入、自動起動、アプリへの登録、受け口の確認まで行い、`mcp-node-agent` を PATH に通します（新しく開いたターミナルから使えます）。管理者権限は要りません（Linux に tmux がないときだけ、入れるために `sudo` を使います。断っても知らせは届きます）。

- 対応: Windows、Linux（x86_64 / ARM64、systemd のユーザーサービスが使えるもの）。
- スクリプトに入っているのは、30 分で切れる 1 回限りのコードだけです。gateway のトークンは、実行したときに Tailnet 内で受け取ります。
- 同じファイルをもう一度実行すると更新になります。このときコードは要りません。
- 取り除くときは `-Uninstall`（Windows）、`--uninstall`（Linux）を付けます。
- 置き場所: Windows は `~\.mcp-node-agent\service` とタスク `MCPNodeAgent`、Linux は `~/.local/bin`、`~/.config/mcp-node-agent`、`~/.config/systemd/user`。

## node agent がすでにある機器

MCP サーバーも置く機器（[Windows](../windows/README.md)、[RDK X5](../rdk-x5/README.md)）では、`node-agent.env` に名前を足して node agent を再起動します。名前は小文字の英数字と `-` `_` です。

```
NODE_NAME=my-pc
```

ログに `mcp-node-agent hooks on 127.0.0.1:9801` と出れば開いています。systemd で動かす Linux では、先に `mkdir -m 700 ~/.mcp-node-agent` を実行します（ユニットの `ReadWritePaths` が、起動時にあるフォルダだけを書き込み可にするため）。

続けて、AI アプリを使うユーザーで登録します。`mcp-node-agent` は、Windows では `Install-WinNodeAgentTask.ps1` が PATH に通します（新しく開いたターミナルから使えます）。

```
mcp-node-agent hooks install
mcp-node-agent hooks remove     # やめるとき
```

| アプリ | 書き足すファイル |
| :--- | :--- |
| Claude Code（端末版・デスクトップ版） | `~/.claude/settings.json` |
| Codex（端末版・デスクトップ版） | `~/.codex/hooks.json` |
| Antigravity | `~/.gemini/config/hooks.json` |

入っているアプリだけが対象です。他の設定は並び順も含めて残し、最初に変える前の内容を `*.before-attention` に控えます。実行中のプログラムの場所がそのまま登録されるため、動かさない場所に置いてから実行します。何度実行しても増えません。

- **Codex は、承認するまでフックを動かしません。** Codex で `/hooks` を開き、9 件を確認して信頼します。プログラムの場所が変わると、もう一度承認が必要です。
- 登録後に始めたセッションから確実に効きます。

## 確かめる

```powershell
'{"session_id":"test","cwd":"/demo","hook_event_name":"UserPromptSubmit"}' | mcp-node-agent hook --client claude-code --verbose
```

`running -> 202` と出て、Web UI の `/ui/attention` に `demo` が現れれば届いています。届かないときは理由が出ます。`--verbose` を付けなければ、フックは何も表示せず、失敗してもアプリを止めません。片付けるには、`UserPromptSubmit` を `SessionEnd` に変えて実行します。

## 配布物を更新する

`deploy/setup/build.ps1` が、Linux 2 種類と Windows の実行ファイルを `bin/setup` に作ります。`deploy/rdk-x5/deploy.ps1` はこれを呼び、gateway の `GW_SETUP_DIR`（既定 `/usr/local/share/mcp-gateway/setup`）に置きます。各機器では、導入スクリプトをもう一度実行すると新しくなります。`bin/setup/version.txt` は配布中の版で、Muxerdeck（会話ページ）の設定画面が、各機器で動いている版と比べて「古い」と出すのに使います。手元の版は `mcp-node-agent version` で分かります。初回だけ、ビルドする PC で次を実行します。

```powershell
rustup target add x86_64-unknown-linux-musl aarch64-unknown-linux-musl
```
