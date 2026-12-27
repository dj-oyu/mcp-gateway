# Go MCP Gateway 詳細仕様書 — 06. 人間待ちの集約と通知 (Attention)

状態: **実装中**（A8 まで配備済み。進み具合は §10.2）
対応 Quint 仕様: [`spec/quint/attention.qnt`](../../spec/quint/attention.qnt)

## 1. 目的

複数のエージェントや機器に並行して仕事を任せると、次の 2 つが起きる。

- **見落とし**: どれかが人間の確認待ちで止まっているのに気づかない。
- **取り違え**: 文脈が混線し、違う窓口に返事や追加依頼を送る。

並列に増やせないのは人間 1 人だけである。したがって本機能は、エージェントの作業ではなく **「いつ、どこで、何のために人間が必要か」** を管理する。

### 1.1 gateway の役割

1. **集める**: 各アプリ・エージェント・機器の状態を共通形式で受け取る。
2. **覚える**: 何が未解決かの **唯一の正** となる。
3. **選ぶ**: どの画面に、どの強さで出すかを決める。
4. **返す**: 解決を全画面へ同時に反映する。回答を元の相手へ届けるのは [07](./07-conversation.md)。

### 1.2 やらないこと

- タスクの登録・命名・割り当て・依存関係の管理
- エージェントの起動や、人間に代わる判断・承認
- クライアントアプリの置き換え（利用者は各アプリを今のまま使う）
- デバイス同士の直結（各画面は gateway の状態を映すだけで、互いを知らない）
- 状態の共有や排他制御（既存の共有 KV の役割）
- グループチャット、スレッド、厳密に 1 回だけの配達保証

## 2. 技術スタック

gateway に同居するため、既存と同じものだけを使う。**新しい依存は追加しない。**

| 部分 | 採用 | 既存の対応箇所 |
| :--- | :--- | :--- |
| サーバー | Go、標準 `net/http`。`mcp-gateway` と同一バイナリ | `cmd/mcp-gateway`, `internal/*` |
| 永続化 | `modernc.org/sqlite`（Pure Go、WAL、単一接続） | `internal/store` |
| 画面 | `html/template` と素の JavaScript。フレームワーク・ビルド工程なし（受信箱の画面だけは別。[08](./08-agent-mailbox.md) §5.6） | `internal/webui` |
| ホスト側 | Rust `mcp-node-agent`。`serde` / `serde_json` のみ、`tokio` なし | `agent/` |
| 形式仕様 | Quint | `spec/quint/` |
| 開発手順 | 不変条件 → Red → Green → Refactor | [00-overview.md](./00-overview.md) §7 |
| 配布 | `CGO_ENABLED=0` の `linux/arm64` 単一バイナリ | `deploy/rdk-x5/` |

追加する Go パッケージは `internal/attention`（規則・HTTP ハンドラ・配達ワーカー）の 1 つとする。SQL は `internal/store` に置く。`attention` は `store` にだけ依存し、`oauth` や `registry` には依存させない。将来別プロセスへ分ける場合の境界になる。

## 3. 概念

| 用語 | 意味 |
| :--- | :--- |
| **送信元 (source)** | 状態を持つ最小単位。ローカルでは 1 セッション、機器では 1 台。工程表の 1 列になる |
| **出来事 (event)** | 送信元から届いた 1 件の記録。追記のみで、書き換えない |
| **待ち (item)** | 人間が見るべき未解決の 1 件。**1 つの送信元につき最大 1 件** |
| **主体 (principal)** | 認証で確認できた送り手。自己申告の名前とは別に記録する |
| **画面 (surface)** | 待ちを見せる先。Web UI、サイネージ、ntfy.sh など |

「優先度つき通知リスト」は待ちの一覧、「工程表」は出来事を時間軸に並べたものであり、**同じデータの 2 つの見え方** である。

### 3.1 出来事の種類 (`kind`)

| `kind` | 意味 | 待ちへの作用 |
| :--- | :--- | :--- |
| `running` | 作業を開始・再開した | その送信元の待ちを解決する |
| `blocked` | 人間が答えるまで止まっている | 待ちを開く（優先度 1） |
| `failed` | エラーで止まった | 待ちを開く（優先度 2） |
| `done` | 終わった。結果を見てほしい | 待ちを開く（優先度 3） |
| `info` | 途中経過 | 作用しない。履歴に残るだけ |
| `closed` | セッションが閉じられた | `blocked` の待ちだけを解決する。`failed` / `done` は残す（結果を見る前に消さないため） |

- 優先度は `kind` から決まる。**送り手は優先度を指定できない**（全てが「緊急」になるのを防ぐ）。
- 一覧は優先度順、同じ優先度では待ち時間の長い順に並べる。
- 新しい待ちを開くと、同じ送信元の古い待ちは `superseded` として閉じる。**待ち始めた時刻 (`waiting_since`) は引き継ぐ。** 引き継がないと、確認待ちを繰り返し送る相手では猶予が毎回やり直しになり、スマホへ一度も届かない。

### 3.2 人間に必要なもの (`needs`)

| `needs` | 例 | 人間に必要なもの |
| :--- | :--- | :--- |
| `decide` | 実行の許可、A 案か B 案か | 数秒。どこでもよい |
| `review` | 差分や画面の確認 | 数分。PC の前 |
| `hands` | 印刷物の取り出し、USB の差し替え | その場にいること |
| `info` | 仕様や好みを伝える | 考える時間 |

省略時は `blocked` → `decide`、`failed` / `done` → `review` とする。画面ではこの値で絞り込める（外出中は `decide` だけ、など）。

### 3.3 送信元の状態

`running` / `blocked` / `failed` / `done` / `closed` は最後の状態変化から決まる（`info` は状態を変えない）。これに加え、`running` のまま `GW_ATTENTION_STALE_SEC` を超えて何も届かない送信元は、**読み取り時に「不明」と表示する**。連絡が途絶えたものを「進行中」と見せ続けると見落としが再発するためである。「不明」は計算結果であり、DB には書かない。

### 3.4 順序と重複

- 出来事の ID は **発生元で付ける**（小文字 16 進 32 桁）。同じ主体から同じ ID が再び届いたら、新しく記録せず初回の結果を返す。
- `occurred_at` がその送信元の最後の状態変化より古い `running` / `blocked` / `failed` / `done` / `closed` は、履歴には残すが状態と待ちを変えない。
- 受信時刻より先の `occurred_at` は、ずれの大きさによらず受信時刻に直す。進んだ時計の時刻を残すと、次の正しい出来事が「古い」と判定される。
- 最初の出来事が `info` の送信元は `running` として作り、`state_at` は `-1` とする。後から届く状態変化を「古い」と判定させないためである。
- 時計を持たない機器は `occurred_at` を省略でき、受信時刻を使う。

## 4. 共通形式

どの経路から届いても、次の形に直してから同じ処理に渡す。この形式は HTTP に依存しない。

```json
{
  "id": "4f0c2b7a9d3e41c88a61f0d2b5e7c913",
  "source": { "node": "win11-dev", "client": "codex", "session": "0199…", "label": "m5stack-2" },
  "kind": "blocked",
  "needs": "decide",
  "text": "Bash の実行許可を求めています",
  "body": "",
  "content_type": "text/plain",
  "ref": "m5stack-2@fix/display",
  "expected_at": null,
  "occurred_at": 1797750000
}
```

| 項目 | 必須 | 制限 |
| :--- | :---: | :--- |
| `id` | | 省略時は gateway が付ける（再送時の重複排除は効かない） |
| `source` | ✓ | `node` / `client` は `^[a-z0-9][a-z0-9_-]{0,31}$`、`session` は 128 文字以内、`label` は 64 文字以内 |
| `kind` | ✓ | §3.1 の値 |
| `text` | △ | 280 文字以内、プレーンテキスト。人間に伝える文はこれ 1 つ。`blocked` / `failed` / `done` / `info` では書くべきだが、欠けても受け付ける（§4.1） |
| `body` | | 64 KiB 以内。**ntfy.sh とサイネージには送らない** |
| `content_type` | | `text/plain`（既定）、`text/markdown`、`application/json` |
| `ref` | | 256 文字以内。リポジトリ、PR、ジョブなどの目印 |
| `expected_at` | | 次に人間が必要になる見込み時刻（Unix 秒）。印刷の終了予定など |

- 送信元の識別子は `<node>/<client>/<session>` とする。`label` は表示用で、識別には使わない。
- HTML・SVG は受け付けない。Markdown は第 1 段階では整形せず、エスケープした文字列として表示する。
- 欠けた項目や制限を超えた入力の扱いは §4.1 に従う。**黙って直すことはしない。**
- 見出しと本文を送り手に書き分けさせない。送信元と種類は gateway が知っているため、見出しは画面側で組み立てる（§7.2）。

機器が送る最小の形は次のとおり。送信元はトークンから、ID と時刻は gateway が補う。

```json
{"kind": "blocked", "needs": "hands", "text": "印刷物を取り出して"}
```

### 4.1 受理・警告・拒否

「止まっている」という知らせが、書き方の不備で消えてはならない。特に機器はエラーを返されても自分では直せない。そこで、**誰の、何の知らせか（`source` と `kind`）が分かるものは受け付け**、直した点を警告として返す。

| 結果 | 条件 |
| :--- | :--- |
| **受理** | 問題なし |
| **警告つき受理** | 下表のとおり補って記録する |
| **拒否** | 認証失敗、JSON として読めない、`kind` がないか未知の値、`source` がないか形式不正（機器はトークンから決まるため該当しない）、全体サイズの超過、回数制限 |

| 警告コード | 条件 | 補い方 |
| :--- | :--- | :--- |
| `text_missing` | `text` が必要な種類で空 | 「内容の記載なし」とする |
| `text_truncated` | `text` が 280 文字を超える | 280 文字に切る。`body` が空なら全文を `body` に移す |
| `needs_defaulted` | `needs` が未知の値 | 種類ごとの既定値にする（単なる省略は警告しない） |
| `content_type_defaulted` | `content_type` が未知の値 | `text/plain` として扱う |
| `id_replaced` | `id` の形式が不正 | gateway が付け直す。再送時の重複排除は効かない |
| `time_replaced` | `occurred_at` が数値でない、2020 年より前、または受信時刻より 5 分以上先 | 受信時刻にする（5 分未満のずれも直すが、警告はしない。§3.4）。時計を合わせる前の機器は 1970 年からの時刻を送るため、そのままでは「古い」と判定され待ちが開かない |
| `field_ignored` | `expected_at` / `body` / `ref` / `label` の型や値が不正、または未知の項目がある | その項目を無視する（項目名の打ち間違いに気づけるようにする） |
| `field_truncated` | `label` / `ref` / `body` が長すぎる | 上限で切る |

```json
{
  "id": "4f0c2b7a9d3e41c88a61f0d2b5e7c913",
  "result": "accepted_with_warnings",
  "warnings": [
    {"code": "text_missing", "field": "text", "message": "text がないため定型文で補いました。次回は何をしてほしいかを書いてください"}
  ]
}
```

- HTTP では受理も警告つき受理も `202` とし、`warnings` の有無で区別する。`mcp_exec` では終了コード 0 とし、警告を出力に含める。
- 警告は **次にどう直すか** まで書く。エージェントはそれを読んで次回から直せる。
- 警告は出来事と一緒に保存し、履歴に表示する。待ちの優先度や配達には影響させない。
- 同じ ID の再送には、初回と同じ結果と警告を返す。
- **拒否の可視化**: 認証済みの相手からの拒否は、Web UI に「`printer-1` から読めない通知が届いた」と表示する。残すのは主体・時刻・理由だけで、受け取った中身は残さない。同じ主体・同じ理由は 1 件にまとめて回数を数え、直近 100 件を RAM にだけ置き（SQLite には書かない）、スマホへは送らない。

## 5. 受け口

| 経路 | リスナー | 主体と認証 | 送信元の決め方 |
| :--- | :--- | :--- | :--- |
| `/mcp/tools/notify`（`mcp_exec`） | Public `/mcp` | OAuth クライアント | `mcp/<client_name の短縮形>-<client_id のハッシュ 8 桁>/<--source の値>`。トンネルは `mcp/tunnel/<--source の値>` |
| `POST /notify` | Public | 機器トークン | `device/<機器名>/main` に固定。本文の `source` は無視し、警告する |
| `POST /internal/attention/events` | Internal | `GW_INTERNAL_TOKEN`（node agent） | 本文の `source`。`mcp` と `device` は使えない |

### 5.1 エージェント向けツール

```
/mcp/tools/notify --source m5stack-2 --kind blocked --needs decide \
  --text "配色を選んでください。A: 高コントラスト / B: 省電力"
/mcp/tools/notify --source m5stack-2 --kind running      # 回答を受けて再開した
cat /mcp/jobs/<id> | /mcp/tools/notify --source nightly --kind done --text "夜間ビルド完了" --stdin
```

- gateway に組み込みのツールとして `/mcp/tools/` に置き、`ls` / `grep` / `find` / `cat` / `--help` で他のツールと同じように見つかるようにする。
- `--stdin` の内容は `body` になる。
- `--source` は必須とする。省略を許すと、同じコネクタを使う別々の仕事が 1 つの送信元に混ざる。
- `label` は gateway が `<--source の値> (<client_name>)` と組み立てる。エージェントには指定させない。
- 応答の 1 行目は §4.1 の受領結果（JSON）。`blocked` のときだけ、再開時に実行するコマンドを 2 行目に添える。送信は猶予の後なので、スマホに届いたかは応答に含めない。
- 使い方の誤りは、直し方を書いたエラーで返す。引数なしの実行は `--help` と同じ。`--async` は付けても結果が変わらない。
- 接続し直して `client_id` が変わると、前の待ちは別の主体のものになり、エージェントからは閉じられない。残った待ちは人間が画面で解決する。
- **名前の予約**: 現行の衝突規則では、バックエンドが `notify` を公開すると両方が `<server>:<tool>` に変わる。組み込みの名前は `registry` で予約し、`/mcp/tools/notify` は常に組み込みを指す。バックエンド側は `<server>:notify` として公開する。
- **読み取り**: `/mcp/attention/open`（未解決の一覧）と `/mcp/attention/<id>`（1 件の全文、JSON）を VFS に置く。一覧に本文は含めない。改行などの制御文字は空白に替え、送り手が偽の行を作れないようにする。

### 5.2 自律的な発見

いまの `mcp_exec` の説明は「探し方」だけで「何ができるか」を伝えていないため、通知できることにエージェントが気づけない。

1. `mcp_exec` の説明の **先頭** に次の 1 文を置く。`internal/mcpserver` と `internal/openaitunnel` に重複している説明文は 1 つの定数にまとめる。
   > Notify the user's phone and status board when blocked, failed or done (通知/スマホ): run `/mcp/tools/notify --help`.
2. `initialize` の応答に同じ趣旨の `instructions` を 512 文字以内で加える。読まないクライアントもあるため補助とする。
3. `--help` に、引数に加えて使う場面（頼まれた作業の終了、判断待ち、失敗）と使わない場面（会話中の相手への返答）、および「回答を受けたら `running` を送る」ことを書く。

### 5.3 機器向け `POST /notify`

- 本文は共通形式から `source` を除いたもの。8 KiB 以内、`Content-Type: application/json`。
- 応答は、受理と警告つき受理が `202`、拒否は理由に応じて `400`（読めない、`kind` の不備）、`401`（認証）、`413`（サイズ）、`429`（回数制限、`Retry-After` 付き）。
- 機器が同じ `id` で再送するのは、通信の失敗、`429`、`5xx` のときだけとする。`400` と `413` は再送しても直らない。

### 5.4 ローカルアプリのフック

```
アプリのフック → mcp-node-agent hook --client <name> → 127.0.0.1 → 常駐 node agent → gateway
```

Claude Code・Codex・Antigravity のフックは、いずれもコマンドを起動して JSON を標準入力で渡す。この共通点に乗り、アプリ固有の API は使わない。

| 共通形式 | Claude Code | Codex | Antigravity |
| :--- | :--- | :--- | :--- |
| `running` | `UserPromptSubmit` | 同左 | `PreInvocation` |
| `blocked` | `PermissionRequest`、`Notification`（`permission_prompt`、`elicitation_*`） | `PermissionRequest`、`PreToolUse`（選択式の質問 `request_user_input` と `request_user_input_async` だけ） | 対応するイベントが文書にない |
| 待ちの終わり → `running` | `PostToolUse`、`PostToolUseFailure`、`PostToolBatch`、`SubagentStop` | `PostToolUse`、`PreModelRequest`、`SubagentStop` | — |
| `done` | `Stop` | `Stop` | `Stop` |
| `failed` | `StopFailure` | 対応するイベントが文書にない | `Stop`（`error` あり） |
| `closed` | `Interrupt`、`SessionEnd` | 同左 | — |

- Claude Code の `Notification` は約 6 秒遅れ、設定で無効にもできる。このため `PermissionRequest` を主とし、`Notification` は **取りこぼしたときだけ** 使う。
- Codex には質問のためのイベントがなく、質問の前に動くのは `PreToolUse` だけである。ほかのツールでは起動しないよう `matcher` で絞る。質問の文は送らない。
- 中断（`Interrupt`）は人間が自分で止めたものなので、待ちを開かない。

**対応表**: JSON とし、既定値（`agent/clients/*.json`）をバイナリに埋め込む。`NODE_CLIENTS_DIR` に同名のファイルを置けば丸ごと置き換わり、新しい名前なら別のアプリを足せる。アプリ側の仕様変更に gateway の更新は要らない。壊れたファイルは無視して既定値を使い、起動時にログへ出す。

```json
{
  "session": ["/session_id"], "folder": ["/cwd"], "event": "/hook_event_name", "agent": "/agent_id",
  "rules": [
    {"event": ["PermissionRequest"], "when": {"/tool_name": ["Bash"]},
     "kind": "blocked", "wait": "{/tool_name}", "needs": "decide", "text": "{/tool_name} の実行許可を求めています"}
  ]
}
```

場所は JSON Pointer で書き、規則は先に合ったものを使う。`text` と `wait` の `{/…}` は、その場所の値（1 行、80 文字まで）に置き換わる。

**送らないもの**: 会話の本文、ツールの引数と結果、実行コマンド、フォルダの完全なパス。秘密情報が含まれうるためである。フックの時点で捨て、常駐側にも渡さない。`text` は定型文とツール名、エラーの種類だけで作り、アプリの通知文も使わない。`label` は最初に見た作業フォルダの名前とし、ホームフォルダは利用者名を含むため「ホーム」とする。

**状態の判定**: 常駐側はセッションごとの状態を RAM に持ち、**変化があったときだけ** gateway に送る。どのアプリも「許可の問いに答えた」ことを知らせないため、次に動いたものから推定する。

- 待ちは、許可を求めた **エージェント（本体かサブエージェントか）とツール** の組で覚える。同じ組の完了だけが待ちを終わらせる。並行する別のツールの完了で、見るべき待ちを消さないためである。
- 拒否するとツールの結果は届かない。次の段階に進んだ知らせ（`PostToolBatch`、`PreModelRequest`）で、そのエージェントの待ちをすべて終える。
- 作業を止めない質問（Codex の `request_user_input_async`）の待ちは、ツールの完了や作業の終わりでは閉じず、次の指示か答えで閉じる。質問が残ったまま作業が終わったら、「応答が終わりました。質問に答えてください」ともう一度だけ知らせる。対応表では `lasting` と書く。
- サブエージェントが待っている間は、本体への入力や本体の終了では待ちを閉じない。
- 終わった後に遅れて届いたサブエージェントやツールの知らせでは、`running` に戻さない。
- 作業が続く間は、30 分に 1 回だけ `info` を送り、「不明」と表示されるのを防ぐ。

**既知の限界**:

- 許可した後に長いコマンドが動くと、**終わるまで「確認待ち」のまま見え、猶予を過ぎるとスマホも鳴る**。許可した瞬間を知るイベントがないためである。
- 文章で質問して終わった場合は `done` と区別できない。`done` も「あなたの番」として一覧に出るため、見落としにはならない。
- node agent を再起動すると状態を忘れる。次の出来事で追いつく。
- WSL の中で動くアプリからは、Windows 側の `127.0.0.1` に届かないことがある。WSL 側でも node agent を動かす。

**アプリへの影響**: フックは標準出力に何も書かず（応答の JSON を必須とする Antigravity にだけ `{}` を返す）、500 ms で諦め、失敗しても終了コード 0 を返す。`PermissionRequest` は許可・拒否を返せるが、本機能は観測だけを行い、判断を返さない。`--verbose` を付けると、結果を標準エラーに出す（設定時の確認用）。

**受け口**: `NODE_NAME` を設定したときだけ開く。

- ループバック専用の 2 つ目のリスナー（`NODE_HOOK_ADDR`、既定 `127.0.0.1:9801`）。既存の `:9800` は Tailnet 側で待ち受けるため使わない。開けなくても node agent 本来の仕事は続け、10 秒ごとに試し直す。
- 起動のたびにトークンを作り、受け口の場所と共に `~/.mcp-node-agent/hook.json` へ書く（Unix では `0600`）。フックはこれを読む。Windows では利用者フォルダの権限を引き継ぐため、Codex のサンドボックス用アカウントからも読み書きできる（偽の知らせを送れるが、gateway のトークンは含まない）。`%LOCALAPPDATA%` は、パッケージ化されたデスクトップアプリから別の中身に見えるため使わない。
- トークンのない要求、`Origin` ヘッダー付きの要求、`Host` がループバックでない要求を拒否する（ブラウザ上のページからの送信を防ぐ）。
- gateway に届かない間は最大 256 件をメモリに保持し、順に再送する（2 秒から 60 秒まで間隔を延ばす）。あふれたら、`info`、同じセッションの新しい出来事で置き換わったもの、最も古いもの、の順に捨てる。
- 拒否（`429` を除く `4xx`）は再送しても直らないため捨てる。拒否と警告は node agent のログに残す。

### 5.5 機器への導入

ログインした人だけが `/ui/attention/setup` から、導入スクリプト（Windows・Linux）か、貼り付ける 1 行を得られる。

```
Web UI（ログイン）→ 1 回限りのコード入りのスクリプト → 機器で実行 → Internal Listener から本体とトークンを取得
```

- **ダウンロードした物に `GW_INTERNAL_TOKEN` を入れない。** 長く使える秘密がダウンロードフォルダや端末の履歴に残るのを防ぐ。代わりに 130 ビットの導入コードを入れる。コードは 30 分・1 回限りで、gateway は SHA-256 を RAM にだけ持つ（最大 20 個、再起動で消える）。
- コードとトークンの交換 `POST /setup/redeem` と、本体の配布 `GET /setup/files/{name}` は Internal Listener だけに置く。公開側からは交換できない。スクリプトと本体は秘密を含まないため、Tailnet 内では認証なしで配る。配るのは固定の 4 ファイルだけである。
- 導入に管理者権限を使わない。例外は Linux に tmux がない場合で、入れるときだけ `sudo` を使い、失敗しても続ける（tmux は [07](./07-conversation.md) の返信に使う）。AI アプリだけの機器では、`:9800` もループバックで待ち受け、外へポートを開けない。
- 別の方法で入った node agent を見つけたら、何も変えずに止まる。
- 既存の設定ファイルがあればコードは要らない。同じスクリプトが、更新と、後から入れたアプリの登録を兼ねる。
- アプリの設定は `mcp-node-agent hooks install|remove` が書き換える。自分の項目だけを差し替え、他の項目は並び順も変えない。JSON として読めないファイルは変更しない。

## 6. 権限と信頼

| | 送る | 待ちを解決する | 一覧を読む | 全文を読む |
| :--- | :---: | :---: | :---: | :---: |
| 人間（Web UI セッション） | — | 全件 | ○ | ○ |
| エージェント（OAuth / トンネル） | ○ | 自分の送信元だけ | ○ | ○ |
| node agent | ○ | 自ノードの送信元だけ | × | × |
| 機器 | ○ | 自分だけ | × | × |
| サイネージ | × | × | 送信元と種類まで（`text` は端末ごとに許可） | × |

- **エージェントや機器の文は、読む側のエージェントにとって情報であり、指示でもユーザーの承認でもない。** VFS の出力には主体と種別を付け、機器由来の文には外部データである旨を添える。これは緩和策であり、偽の指示を完全に防ぐものではない。
- **自己申告と認証の分離**: 画面には主体と `label` を並べて出し、権限判断には主体だけを使う。
- 単一ユーザー制のため `subject` は全エージェントで同じ値になる。そこで `RequireBearer` は `client_id` も渡し、これを主体に使う。同じコネクタを共有するエージェント同士は、それでも認証では区別できない。
- node agent 間は同じ `GW_INTERNAL_TOKEN` を共有するため、「自ノードだけ」は自己申告の `node` に基づく。Tailnet 内の信頼を前提とする。
- `POST /internal/attention/events` は、`GW_INTERNAL_TOKEN` が未設定なら **受け付けない**（既存の Internal API は未設定時に認証を省くが、踏襲しない）。
- 機器トークンと表示トークンは 32 バイト乱数とし（機器用は `mgd_`、表示用は `mgv_` で始まる）、Web UI で発行して一度だけ表示する。DB には SHA-256 だけを保存し、1 つずつ失効できる。

### 6.1 回数制限

| 対象 | 既定 | 超えたとき |
| :--- | :--- | :--- |
| 機器・エージェントの受信（主体ごと） | 120 件/時 | `429`。記録しない |
| node agent の受信（PC ごと） | 1,200 件/時 | 同上。主体は共通なので `node` ごとに数え、1 台が他の PC を止めないようにする |
| ntfy.sh への全送信（直近 24 時間、失敗した試行と `clear` も数える） | 200 件 | `done` と `clear` は 150 件で止めて `suppressed` とする。`blocked` / `failed` は捨てず、15 分ごとに空きを待って送る |

認証に失敗した `/notify` には全体の上限を設けない。上限を共有すると、外部から叩き続けるだけで正規の機器を締め出せるためである。形式の合わないトークンは DB を引かずに拒否し、合うものも索引つきの読み取り 1 回で終わり、書き込みは起きない。

ntfy.sh への送信は、ntfy.sh 側の上限（§7.2）より低く抑える。抑制しても待ちは一覧に残る。

## 7. 画面と配達

### 7.1 静かな画面から順に強める

| 経過 | 動作 |
| :--- | :--- |
| 直後 | Web UI とサイネージに表示する。音は鳴らさない |
| `GW_ATTENTION_PUSH_AFTER_SEC`（既定 60 秒）後も未解決 | ntfy.sh へ送る |
| 最初の push が届いてから（届かず終わったときは最後の試行から）30 分たっても `blocked` のまま | ntfy.sh へもう一度だけ、最高優先度で送る |

その場で答えた確認待ちは、スマホを鳴らさずに終わる。

### 7.2 ntfy.sh

| `kind` | トピック | `priority` |
| :--- | :--- | :---: |
| `blocked` / `failed` | `GW_NTFY_TOPIC_URGENT` | 4（再送は 5） |
| `done` | `GW_NTFY_TOPIC_NORMAL` | 2 |

- ルート URL へ JSON で `topic` / `title` / `message` / `priority` / `click` / `sequence_id` を送る。**`body` は送らない**。
- `title` は gateway が `<label>: <種類の表示名>` の形に組み立て（例: `printer-1: 確認待ち`）、`message` には `text` をそのまま入れる。`label` が空なら `<node>/<client>` を使う。**どこからの通知かを必ず示す** ことで、取り違えを防ぐ。
- `sequence_id` に待ちの ID を使い、解決時は `PUT /<topic>/<sequence_id>/clear` で既読にする。
  - `clear` は、その待ちの push がすべて決着してから送る。追い越すと、消した通知が後から届く。
  - push を **一度でも試みていれば** `clear` を送る。送信中に gateway が落ちた場合、記録がなくても届いている可能性がある。
  - 送信の直前に待ちが未解決かを確かめ、解決済みなら送らずに `suppressed` とする。
  - `clear` が失敗しても待ちの解決は取り消さない。
- `click` は `<GW_ISSUER_URL>/ui/attention?item=<id>` とする。
- `429` では `Retry-After` に従い、その間は他の送信も止める。その他の一時的な失敗は、間隔を 10 秒から 15 分まで広げながら再試行する。
  - `done` と `clear` は 5 回で諦め、`failed` と記録して Web UI に表示する。
  - `blocked` / `failed` は、**未解決の間は諦めない**。回線が止まっている間に人間待ちの知らせが失われるのを防ぐためである。
  - 再試行しても直らない応答（`400`、`403`、転送など）は、種類によらず 1 回で `failed` とする。転送先へは送らない（トピック名が別のサーバーへ渡るため）。
- `clear` を送るのは、解決から 24 時間以内の待ちだけとする。
- トピック名は推測できないランダムな値にする。知っている人は誰でも読み書きできるため、**秘密情報として扱う**。ログにも出さない。

[公式文書](https://docs.ntfy.sh/publish/)で確認した制約（2026-12-20 時点）: 本文 4,096 バイト、タイトル 1 KB、ntfy.sh の 1 日の上限 250 件、保存は既定 12 時間。ntfy.sh のメッセージは Firebase (FCM) にも渡る。`clear` が上限に数えられるかは記載がないため、数えられる前提で予算に含める。

### 7.3 Web UI (`/ui/attention`)

| 画面 | 内容 |
| :--- | :--- |
| `/ui/attention` | 画面の名前は「ベル」。あなた待ちの一覧と工程表。`?item=<id>` で 1 件の詳細を上に出す（ntfy の通知のリンク先）。`?hours=6\|24\|168` で工程表の期間を選ぶ |
| `/ui/attention/history` | 出来事を新しい順に 50 件ずつ。詳細は `/ui/attention/event` |
| `/ui/attention/devices` | 機器トークンと表示トークンの発行と失効 |
| `/ui/attention/setup` | PC・ボードへの導入（§5.5） |

- **あなた待ち**: 優先度順の一覧。PC 名、アプリ名、`label`、主体、種類、`needs`、待ち時間、`text` を出し、どこに戻って何に答えるかが分かるようにする。スマホへの配達に失敗している待ちは、その理由も出す。
- **工程表**: 送信元を行、時間を横軸として、作業・あなた待ち・不明の区間と、完了・失敗・終了の時点を描く。スマホの縦画面で読めるよう、送信元は列ではなく行に置く。`expected_at` は見込みとして薄く示す。人が計画を書き込む機能は持たない。
  - 期間内に連絡があった送信元と、未解決の待ちを持つ送信元を、新しい順に 30 件まで出す。
  - `running` のまま `GW_ATTENTION_STALE_SEC` を超えて連絡がない部分は、過去の区間でも「不明」と描く。`info` は生存の連絡として数える。
  - 人間が「解決済みにする」を押した待ちは、その時刻で区間を終える。
- **履歴**: 出来事の全文、主体、警告、配達の結果。直近の拒否も示す（RAM にだけ置くため再起動で消える）。
- **機器の管理**: トークンは発行した応答で一度だけ表示する。発行し直すときは、先に失効させる。サイネージの接続コードと表示トークンも同じ画面で扱う。

実装の決まり:

- HTML はサーバーで組み立てる。受け取った文は `html/template` でエスケープし、Markdown も `ref` もリンクにせず文字のまま出す。加えて `Content-Security-Policy` でノンスのないスクリプトとスタイルを禁じる。
- 状態を変える操作は `POST` とし、CSRF トークン（フォームの `csrf_token` か `X-CSRF-Token`）を必須とする。JavaScript がなくても操作できる（受信箱の画面を除く）。
- 開いている画面は 10 秒ごとに取り直す。失敗したら最終更新時刻を目立たせ、古い表示を現状と見誤らせない。
- 未ログインで開いた場合は、ログイン後に **元の URL へ戻す**。通知をタップした人を別の画面に着地させないためである。

### 7.4 サイネージ (`/display`)

- `/ui/*` は Google ログインのセッションを必須とする不変条件（[05](./05-webui-and-proxy.md) §2）があり、12 時間で切れる。常時表示のため別のパスと権限を設ける。
- **接続**: Web UI で接続コードを発行し、端末の `/display` で入力すると、閲覧専用の Cookie（`Path=/display`、`HttpOnly`、`Secure`、`SameSite=Strict`、90 日）を渡す。
  - コードは 8 文字（40 ビットの乱数）で、10 分間、1 回だけ使える。紛らわしい文字は使わず、`o` と `0` などの打ち間違いは読み替える。
  - 入力の失敗回数による締め出しは設けない。期限内の総当たりは現実的でなく、締め出しは、第三者が持ち主の接続を妨げる手段になる。
  - 期限の切れた画面は、同じ名前でつなぎ直せる。
- **表示トークン**: コードを入力できない M5Stack などには、無期限のトークンを発行し、`Authorization: Bearer` で送らせる。
- **返す内容**: `GET /display/api/state` は次だけを返す。`body`・`ref`・主体・セッションの識別子は返さない。家族や来客の目に触れるためである。

```json
{
  "counts": {"blocked": 1, "failed": 0, "done": 0},
  "items": [{"kind": "blocked", "label": "site", "needs": "decide", "waiting_since": 1800000000, "expected_at": 1800003600}],
  "working": [{"label": "printer-1", "state": "running", "since": 1800000000}]
}
```

  - `items` は優先度順に 20 件まで、`counts` は全件の数。`expected_at` はないとき省く。`label` がない送信元は `<node>/<client>` で示す。
  - `working` は 24 時間以内に連絡のあった `running` の送信元。連絡が途絶えたものは `unknown` とし、`since` に最後の連絡の時刻を入れる。
  - 作業台など本人しか見ない端末では、発行時の指定で `items` に `text` を含められる（`show_text`、既定は無効）。
- **更新**: 画面は 15 秒ごとに取得する。返す時刻は経過時間ではなく固定の時刻なので、内容が変わらない間は `ETag` で `304` になる。時計のずれた端末でも正しく映るよう、経過時間は応答の `Date` を基準に計算する。45 秒間更新できなければ、いつの内容かを目立たせる。
- gateway の更新で画面の HTML が変わると、`X-Page-Version` の違いを見て自分で読み直す。失効した画面は接続コードの入力に戻る。

### 7.5 スマホの小窓（PiP）の検討

**未実装。** 他のアプリを使いながら待ちの有無を横目で確かめる手段として、`esp-device-broker-mcp` のミニ表示（同リポジトリの `WEB-UI.md`）を参考に検討した。

**役割**: 気づかせるのは ntfy、小窓は「作業している間だけ出す計器」とする。小窓は利用者が毎回ボタンを押さないと開けず、OS に止められることもある。これだけに頼ると待ちを見落とす。

| 手段 | iPhone | Android | 評価 |
| :--- | :--- | :--- | :--- |
| `<canvas>` を動画にした PiP（broker の方式） | Safari で対応。ホーム画面に追加したアプリでは動かないとの報告があり未解決（[WebKit 303885](https://bugs.webkit.org/show_bug.cgi?id=303885)） | Chrome で対応 | 両方で使える唯一の方法。第一候補 |
| Document PiP（HTML をそのまま浮かべる） | 非対応 | 非対応 | PC 版 Chrome だけ。ボタンも置けるので PC 向けの追加候補 |
| ntfy の 1 件を同じ `sequence_id` で上書きし続ける | 可能な見込み | 可能な見込み | ページが動いていなくても更新される。ただし常に最前面ではなく、消されうる |
| 専用アプリやウィジェット | 要開発 | 要開発 | 保守の手間に見合わない |

**作るなら `/display` に「小窓で表示」ボタンを足す。** 映す内容は §7.4 の返却項目と同じで、API も権限も増えない。スマホを 1 台のサイネージとしてつなげば、12 時間で切れる Web UI のログインにも左右されない。小窓は操作を受け付けないため、解決は元のタブか ntfy の通知から行う。

**broker から引き継ぐ点**（iPhone の実機で確かめられたもの）:

- 縦横比は 2:1 まで。それより横長の小窓は iPhone が拒む。
- 動画はページを開いた時点で再生しておく。ボタンを押してから用意すると、Safari は小窓を開かない。
- 文字は大きく、状態は色だけでなく形でも示す。

**broker から変える点**:

- 映すのは、確認待ち・失敗の件数、最優先の 1 件の `label` と種類、更新時刻だけとする。他のアプリや画面共有に重なるため、端末の `show_text` が有効でも `text` は映さない。
- 鮮度は「N 秒前」ではなく「16:01 時点」と **時刻** で示す。ページが止められると小窓は最後の絵のまま残り、経過秒数も止まって新しく見えるが、時刻なら止まっても嘘にならない。待ち時間も同じ理由で、開始時刻で示す。
- 流れる文字や細かな描き直しは省く。内容が変わったときと 1 分に 1 回だけ描き、電池の消費を抑える。

**最大の未確認点**は、別のアプリに切り替えた後もページの通信と描画が続くかである。broker でも未確認で、画面ロック中に止まることは分かっている。Chrome は裏のページのタイマーを 1 分に 1 回まで間引くことがある。MDN と Chrome の文書に、PiP 中を例外とする記述はなかった。続かない場合、小窓は古い時刻を示すだけになるので、ntfy の上書きへ切り替える。そこで、本実装の前に次だけを実機で測る。

1. 小窓を出して別のアプリに移り、30 分間、取得の間隔を gateway 側で記録する。
2. 画面をロックして戻したとき、表示が追いつくか。
3. 電池の減り方。

## 8. データ

```sql
CREATE TABLE att_sources (
    source_id TEXT PRIMARY KEY,          -- <node>/<client>/<session>
    principal TEXT NOT NULL,             -- 最初に送った主体。他の主体からの送信は拒否する
    label TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,                 -- running|blocked|failed|done|closed
    state_at INTEGER NOT NULL,           -- 最後の状態変化の occurred_at
    last_event_at INTEGER NOT NULL
);

CREATE TABLE att_events (
    principal TEXT NOT NULL,             -- oauth:<client_id> | tunnel | node | device:<機器名>
    event_id TEXT NOT NULL,
    source_id TEXT NOT NULL REFERENCES att_sources(source_id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    needs TEXT NOT NULL DEFAULT '',
    text TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL DEFAULT '',
    content_type TEXT NOT NULL DEFAULT 'text/plain',
    ref TEXT NOT NULL DEFAULT '',
    reply_to TEXT NOT NULL DEFAULT '',   -- 予約（§11）。第 1 段階では常に空
    warnings_json TEXT NOT NULL DEFAULT '[]', -- §4.1 の警告
    expected_at INTEGER,
    occurred_at INTEGER NOT NULL,
    received_at INTEGER NOT NULL,
    PRIMARY KEY (principal, event_id)
);
CREATE INDEX att_events_by_source ON att_events(source_id, occurred_at);
CREATE INDEX att_events_by_time ON att_events(received_at);

CREATE TABLE att_items (
    item_id TEXT PRIMARY KEY,            -- gateway が付ける。小文字 16 進 32 桁
    source_id TEXT NOT NULL REFERENCES att_sources(source_id) ON DELETE CASCADE,
    principal TEXT NOT NULL,
    event_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('blocked', 'failed', 'done')),
    opened_at INTEGER NOT NULL,
    waiting_since INTEGER NOT NULL,      -- superseded した待ちから引き継ぐ。push の猶予の起点
    resolved_at INTEGER,
    resolution TEXT NOT NULL DEFAULT ''  -- resumed|human|superseded|closed|expired
);
CREATE UNIQUE INDEX att_items_one_open ON att_items(source_id) WHERE resolved_at IS NULL;
CREATE INDEX att_items_by_event ON att_items(principal, event_id);
CREATE INDEX att_items_by_resolved ON att_items(resolved_at) WHERE resolved_at IS NOT NULL;

CREATE TABLE att_deliveries (
    item_id TEXT NOT NULL REFERENCES att_items(item_id) ON DELETE CASCADE,
    step TEXT NOT NULL CHECK (step IN ('push', 'repush', 'clear')),
    state TEXT NOT NULL CHECK (state IN ('queued', 'sent', 'failed', 'suppressed')),
    attempts INTEGER NOT NULL DEFAULT 0, -- 送信の前に数える
    queued_at INTEGER NOT NULL,
    last_attempt_at INTEGER NOT NULL DEFAULT 0, -- repush の起点、日次上限の集計
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (item_id, step)
);
CREATE INDEX att_deliveries_queued ON att_deliveries(next_attempt_at) WHERE state = 'queued';
CREATE INDEX att_deliveries_by_attempt ON att_deliveries(last_attempt_at);

CREATE TABLE att_tokens (
    token_hash TEXT PRIMARY KEY,
    token_id TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL CHECK (kind IN ('device', 'display')),
    name TEXT NOT NULL,
    show_text INTEGER NOT NULL DEFAULT 0, -- display のみ。text の表示を許可する
    expires_at INTEGER,                  -- NULL は無期限（device）
    created_at INTEGER NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX att_tokens_active_name ON att_tokens(kind, name) WHERE revoked = 0;
```

- 出来事の記録、送信元の更新、待ちの開閉は **1 トランザクション** で行う。DB 接続は 1 本なので、ntfy.sh への通信は必ずトランザクションの外で行う。
- 配達ワーカーは 1 つだけ動かし、5 秒ごとに DB を読む（対象がなければ書き込まない）。送信の前に試行を数え、次の試行を 1 分後に予約してから送る。途中で落ちても、再起動後にその予約から再開する。送信直後に落ちた場合は二重に送りうるが、`sequence_id` が同じなので受信側では更新として扱われる。
- サイネージ用の単回使用コードは、既存のログイン状態と同じく RAM だけに置く。
- 機器の主体はトークンではなく機器名で表す。トークンを発行し直しても、同じ送信元を使い続けられる。有効な機器名の重複は認めない。
- `SweepAttention` を既存の `SweepExpired` と同じ定期処理から呼び、90 日を過ぎた出来事と解決済みの待ち、それらを失った送信元を消す。未解決の待ちが参照する出来事は消さない。`done` の待ちは 72 時間で `expired` として閉じる。既存の方針どおり、対象がないときは書き込まない。

## 9. 設定

| 環境変数 | 既定 | 説明 |
| :--- | :--- | :--- |
| `GW_NTFY_URL` | `https://ntfy.sh` | 自前サーバーにも向けられる |
| `GW_NTFY_TOPIC_URGENT` / `GW_NTFY_TOPIC_NORMAL` | 空 | 両方空なら ntfy への配達だけを無効にする。片方だけの設定は起動エラー |
| `GW_NTFY_TOKEN` | 空 | アクセストークン（任意） |
| `GW_ATTENTION_PUSH_AFTER_SEC` | `60` | スマホへ送るまでの猶予 |
| `GW_ATTENTION_STALE_SEC` | `7200` | 「不明」と表示するまでの時間 |
| `GW_ATTENTION_RETENTION_DAYS` | `90` | 履歴の保持日数 |
| `GW_INTERNAL_URL` | `GW_INTERNAL_ADDR` から | ほかの機器から見た Internal Listener の URL。`GW_INTERNAL_ADDR` が全アドレスかループバックのときだけ必要 |
| `GW_SETUP_DIR` | `/usr/local/share/mcp-gateway/setup` | 導入画面が配るファイルの置き場所 |
| `GW_TALK_URL` | なし | `mcp-talk` の URL。設定すると「Muxerdeck で会話を開く」が出る（[07](./07-conversation.md) §7） |
| `NODE_NAME` | 空 | node agent のノード名。空ならフックの受け口を開かない |
| `NODE_HOOK_ADDR` | `127.0.0.1:9801` | フック用リスナー。ループバック以外は起動エラー |
| `NODE_CLIENTS_DIR` | 空 | フック対応表の上書き |
| `NODE_HOOK_FILE` | `~/.mcp-node-agent/hook.json` | 受け口の場所とトークンを書くファイル。変えるならフックの側にも同じ値を渡す |

## 10. 不変条件と実装順

### 10.1 Quint で検証する不変条件

| 不変条件名 | 意味 |
| :--- | :--- |
| `atMostOneOpenItemPerSource` | 1 つの送信元に未解決の待ちは最大 1 件 |
| `runningSourceHasNoOpenItem` | 最新の状態が `running` の送信元に未解決の待ちはない |
| `staleEventNeverChangesState` | 古い出来事は状態も待ちも変えない |
| `duplicateEventIsIdempotent` | 同じ主体・同じ ID の再送は結果を変えない |
| `infoNeverTouchesItems` | `info` は待ちを開閉しない |
| `closeKeepsUnseenResult` | `closed` は `failed` / `done` の待ちを解決しない |
| `resolvedItemNeverPushed` | 解決済みの待ちに対する `push` / `repush` を新たに始めない |
| `onlyOwnerOrHumanResolves` | 待ちを解決できるのは人間、同じ送信元の主体、期限切れ処理だけ |
| `identifiableNeverRejected` | `source` と `kind` が正しい出来事は、サイズと回数の上限を除き、内容の不備では拒否されない |
| `unresolvedNeverSilentlyLost` | 未解決の待ちは、配達の失敗や抑制、履歴の掃除では消えない |
| `supersedeKeepsWaitingClock` | 待ちが置き換わっても、待ち始めた時刻は引き継がれる |
| `stateNeverFromFuture` | 送信元の `state_at` は現在時刻を超えない |
| `clearedStaysCleared` | `clear` が届いた通知は、スマホに再び現れない |
| `phoneAlwaysClearable` | スマホに出ている通知は、必ず送信を試みた記録があり、消しに行ける |

### 10.2 第 1 段階の Red-Green スライス

| Slice | 対象 | 検証項目 |
| :---: | :--- | :--- |
| **A0**（完了） | `spec/quint/attention.qnt` | 上記の不変条件。`package.json` の各スクリプトにも加える |
| **A1**（完了） | `internal/store` | 送信元・出来事・待ちのスキーマ、1 トランザクションでの状態遷移、重複、順序逆転、掃除（定期処理への接続は A2） |
| **A2**（完了） | `internal/attention` | 共通形式の検証（受理・警告・拒否の全条件）、`att_tokens`、回数制限、`SweepAttention` の接続、`/internal/attention/events`、`/notify` |
| **A3**（完了） | `internal/attention` | `att_deliveries` と ntfy 配達ワーカー（モックサーバー）: 猶予、再試行、`clear`、日次予算、再起動 |
| **A4**（完了） | `internal/vfs`, `registry`, `mcpserver`, `openaitunnel`, `oauth` | 組み込み `notify`、名前予約、説明文の共通化、`client_id` の伝達 |
| **A5**（完了） | `internal/webui` | 一覧、工程表、履歴、解決、トークン管理。HTML エスケープと CSRF |
| **A6**（完了） | `internal/attention` | `/display` の接続コード、返却項目の制限、`ETag`、表示トークンの管理 |
| **A7**（完了） | `agent/` | `hook` サブコマンド、ループバック受け口、対応表、再送。フックがアプリを妨げないこと |
| **A8** | `deploy/` と実機 | 設定例、フック設定手順、Claude Code と Codex での通し確認。Linux の systemd ユニットは `ProtectHome=read-only` のため、`~/.mcp-node-agent` への書き込みを許可する。2026-12-20 に rdk-x5（gateway）、Windows 機、ai-pyramid へ配備し、Claude Code（端末版・デスクトップ版）、Codex CLI（0.168 / 0.179）、Antigravity CLI の実行・終了、スマホへの通知を実物で確認した。`internal/setup` と `hooks install`（§5.5）は、WSL と Windows で導入・再実行・取り外しを確認した。Codex では、実物の許可の要求が「確認待ち」になり、答えると消えることも確認した。残り: Claude Code と Antigravity の許可画面 |

A1〜A3 で「機器から送るとスマホが鳴り、解決すると消える」までが、A4 でエージェントからの送信と一覧の読み取りが動く。

## 11. 将来段階

第 1 段階では作らないが、共通形式を変えずに足せるようにしておく。

| 項目 | 方針 |
| :--- | :--- |
| 3D プリンター | node agent が状態を読み、共通形式で送る。機種が決まってから設計する |
| Web UI からの返信 | 公開側の Web UI には作らず、Tailnet だけの別プロセスで扱う（[07](./07-conversation.md)） |
| Muse | [Gadget SDK](https://github.com/facebookincubator/muse-gadget-sdk) の `send-user-msg` と独自コマンドで双方向につなぐ。`system.run` が付くため、gateway の秘密情報を読めない専用ユーザーで動かす |
| PC での通知 | 在席の検知、該当ウィンドウの前面表示 |
| ESP-NOW・BLE | USB 接続の親機と node agent を出入口にする。機器は種類・番号・連番だけを送り、残りを node agent が補う |
| スマホの小窓（PiP） | §7.5 のとおり、裏で更新が続くかを実機で測ってから `/display` に足す |
| M5Stack の表示灯 | `/display/api/state` を小さく映す。ボタンでの解決には、閲覧とは別の権限を設ける |
| MCP Events | 各クライアントの対応が安定したら、gateway からエージェントへの通知に使う |
| 待ちを減らす | 事前の質問の取りまとめ、期限つきの既定案（やり直せる作業だけ）、待ち時間の集計 |

## 12. 未確認・未決事項

- Codex の **デスクトップ版** でフックが端末版と同じように動くか。Claude Code は 2.1.353 のデスクトップ版で動くことを確認した（2026-12-20）。
- Duet と Dots から `mcp_exec` を呼べるか。公式文書では確認できていない。
- 3D プリンターの機種と接続方法。
- 最初のサイネージの設置場所と画面サイズ。
- スマホの小窓を出して別のアプリに移った後も、更新が続くか（§7.5）。
- スマホの ntfy アプリが `clear` をどこまで反映するか（A3 で実機確認）。
