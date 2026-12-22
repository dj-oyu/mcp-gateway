# mcp-talk の配備

離れた端末から、AI アプリの会話を見るためのプログラム。設計と守り方は [docs/spec/07-conversation.md](../../docs/spec/07-conversation.md)。

公開している `mcp-gateway` とは、プロセス・実行ユーザー・データベースを分ける。**Tailscale につないだ自分の端末からだけ** 開ける。

## 入れる・更新する

```powershell
.\deploy\talk\deploy.ps1
```

`install.sh` が gateway 機で次を行う。`mcp-gateway` には触らない。

- システムユーザー `mcp-talk` を作る。
- `/etc/mcp-talk/talk.env` を、なければ Tailscale の情報から作る（項目は [talk.env.example](./talk.env.example)）。
- `mcp-talk.service` を登録して起動する。データは `/var/lib/mcp-talk`。
- `tailscale serve` でポート 8444 を Tailnet に出す。Funnel で公開されていたら閉じて失敗にする。

## 最初の端末を登録する

gateway 機で次を実行し、出てきたアドレスを端末で開いて、コードを入れる。

```bash
mcp-talk-admin enroll
```

2 台目からは、登録済みの端末の「端末を追加」でコードを出せる。

## 機器を追加する

画面の「機器を追加」に出るコマンドを、その機器で実行する。止めるには、その機器で `mcp-node-agent talk disable` を実行する。

会話から送った画像は、送り先の機器の `~/.mcp-node-agent/images` に 30 日だけ残る。

端末の Claude Code へ返信できるのは、Linux の tmux の中で開かれ、入力を待っている会話だけである（Claude Code 2.1.275 以降。[仕様 §3.1](../../docs/spec/07-conversation.md)）。`/clear`・`/compact`・`/resume`・`/rename`・`/plan`・`/init`・`/quit` も送れる。

端末の Antigravity（`agy`）の会話は、読むことだけできる。返信するには、その端末で `/remote-control` をオンにして公式の画面を使う。

マージ済みの会話に「一区切り」の印（波の模様）を付けるには、その機器で `gh auth login` を済ませておく。なくても、ほかの機能は動く。

## 「ベル」から会話を開く

`/etc/mcp-gateway/gateway.env` に `GW_TALK_URL`（`/etc/mcp-talk/talk.env` の `TALK_ORIGIN` と同じ値）を足し、`mcp-gateway` を再起動する。

## 困ったとき

| 状況 | すること |
| :--- | :--- |
| 端末をなくした | 別の端末で「失効」を押す |
| 登録した端末をすべてなくした | gateway 機で `mcp-talk-admin revoke-all`、続けて `mcp-talk-admin enroll` |
| すぐに全部止めたい | gateway 機で `sudo systemctl disable --now mcp-talk` |
| 取り除く | 上に加えて `sudo tailscale serve --https=8444 off`、`/etc/mcp-talk` と `/var/lib/mcp-talk` を消す |

## iPhone で開けないとき

iCloud プライベートリレーがオンの iPhone では、gateway の名前が Funnel 用の公開側の住所に変換され、8444 が開かないことがある（[tailscale/tailscale#21677](https://github.com/tailscale/tailscale/issues/21677)）。Tailscale のポリシーに次を足し、iPhone の Tailscale をつなぎ直すと、プライベートリレーをオンにしたまま開ける（2026-12-20 に実機で確認）。公式の修正ではなく、利用者が見つけた回避策である。

```json
"nodeAttrs": [
    {"target": ["<iPhone の Tailscale IP>"], "attr": ["disable-split-dns-when-no-custom-resolvers"]}
]
```

IP アドレスで `https://` を開いても、証明書が名前にだけ出ているため接続できない。`http://` ではパスキーが使えない。
