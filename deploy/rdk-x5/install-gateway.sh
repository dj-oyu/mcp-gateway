#!/usr/bin/env bash
# rdk-x5 の mcp-gateway だけを入れ替える。node agent、設定ファイル、systemd の unit は触らない。
# 同じフォルダに mcp-gateway-linux-arm64 と、その SHA256SUMS を置いて使う（README の「更新と巻き戻し」）。
#   sudo bash install-gateway.sh            入れる（うまく動かなければ、その場で前の版に自動で戻す）
#   sudo bash install-gateway.sh rollback   手で前の版に戻す（DB はそのまま使う）
#   sudo bash install-gateway.sh rollback --db   DB も入れ替え前の写しに戻す（それ以降の記録と更新済みログインは消える）
#   sudo bash install-gateway.sh status     今の状態を見る（何も変えない）
set -Eeuo pipefail
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
NEW="$HERE/mcp-gateway-linux-arm64"
BIN=${MGW_BIN:-/usr/local/bin/mcp-gateway}
ENV_FILE=${MGW_ENV:-/etc/mcp-gateway/gateway.env}
BACKUPS=${MGW_BACKUPS:-/var/backups/mcp-gateway}
UNIT=mcp-gateway.service
WAIT=${MGW_WAIT:-60}      # 起動を待つ秒数（起動時に Google へ問い合わせる）
SETTLE=${MGW_SETTLE:-75}  # 登録済みの MCP サーバーが戻るのを待つ秒数
umask 077

say() { printf '%s\n' "$*"; }
die() { printf '中止: %s\n' "$*" >&2; exit 1; }
# 設定から値を1つだけ読む。ファイルは実行しない。値は画面に出さない。
setting() {
  local v
  v=$(sed -n "s/^[[:space:]]*$1=//p" "$ENV_FILE" | tail -n 1 | tr -d '\r')
  v=${v%"${v##*[![:space:]]}"}
  case "$v" in \"*\") v=${v#\"}; v=${v%\"};; \'*\') v=${v#\'}; v=${v%\'};; esac
  printf '%s' "${v:-$2}"
}
code() { curl -s -o /dev/null -m 5 -w '%{http_code}' "$1" 2>/dev/null || true; }
version() { grep -aoE 'vcs\.(revision|modified)=[0-9a-z]+' "$1" | sort -u | tr '\n' ' ' || true; }
running() { systemctl is-active --quiet "$UNIT"; }

# 登録済みの MCP サーバーの名前。トークンは引数に出さず、標準入力で curl に渡す。
servers() {
  local token; token=$(setting GW_INTERNAL_TOKEN "")
  { [ -z "$token" ] || printf 'header = "Authorization: Bearer %s"\n' "$token"; } |
    curl -fsS -m 5 -K - "http://$INTERNAL/internal/status" 2>/dev/null |
    python3 -c 'import json,sys
for s in json.load(sys.stdin).get("servers") or []:
    n = s.get("name") or s.get("Name")
    if n: print(n)' 2>/dev/null | sort -u || true
}
wait_healthy() {
  local i
  for ((i = 0; i < WAIT; i++)); do
    if running && [ "$(code "http://$PUBLIC/healthz")" = 200 ]; then return 0; fi
    sleep 1
  done
  return 1
}
put_binary() { # 同じ場所に置いてから名前を変えるので、途中で切れても壊れたファイルは残らない
  install -o root -g root -m 0755 "$1" "$BIN.new"
  mv -f "$BIN.new" "$BIN"
}
restore_db() {
  local f
  rm -f -- "$DB-wal" "$DB-shm"
  for f in "$1"/db/*; do cp -p -- "$f" "$(dirname "$DB")/"; done
}
back_to() { # <控えのフォルダ> [--db]
  systemctl stop "$UNIT"
  put_binary "$1/mcp-gateway"
  if [ "${2:-}" = --db ]; then restore_db "$1"; fi
  systemctl start "$UNIT"
  wait_healthy
}
show() {
  say "  サービス: $(systemctl is-active "$UNIT" || true)"
  say "  実行ファイル: $(sha256sum "$BIN" | cut -c1-12) $(version "$BIN")"
  say "  /healthz: $(code "http://$PUBLIC/healthz")（200 が正常）"
  say "  /mcp: $(code "http://$PUBLIC/mcp")（401 が正常）"
  say "  /agents/mcp: $(code "http://$PUBLIC/agents/mcp")（新しい版は 401、前の版は 404）"
  say "  登録済みの MCP サーバー: $(servers | tr '\n' ' ')"
}

[ "$(id -u)" = 0 ] || die "sudo を付けて実行してください"
[ -f "$ENV_FILE" ] || die "$ENV_FILE がありません。この端末は rdk-x5 ですか"
for c in curl python3 systemctl sha256sum install; do command -v "$c" >/dev/null || die "$c がありません"; done
PUBLIC=$(setting GW_PUBLIC_ADDR 127.0.0.1:8080)
INTERNAL=$(setting GW_INTERNAL_ADDR 127.0.0.1:9090)
case "$PUBLIC" in :*|0.0.0.0:*) PUBLIC=127.0.0.1:${PUBLIC##*:};; esac
case "$INTERNAL" in :*|0.0.0.0:*) INTERNAL=127.0.0.1:${INTERNAL##*:};; esac
DB=$(setting GW_DB_PATH /var/lib/mcp-gateway/gateway.db)
case "$DB" in /*) ;; *) DB=/var/lib/mcp-gateway/${DB#./};; esac

case "${1:-install}" in
status) say "今の状態:"; show; exit 0;;
rollback)
  [ -L "$BACKUPS/latest" ] || die "控えがありません"
  dir=$(readlink -f "$BACKUPS/latest")
  case "${2:-}" in ''|--db) ;; *) die "使い方: install-gateway.sh rollback [--db]";; esac
  say "前の版に戻します: $dir"
  back_to "$dir" "${2:-}" || die "戻しましたが応答がありません。journalctl -u $UNIT -n 50 を見てください"
  say "戻しました（MCP サーバーの一覧は1分ほどでそろいます）:"; show; exit 0;;
install) ;;
*) die "使い方: install-gateway.sh [install|rollback [--db]|status]";;
esac

# ---- 入れる前の確認。ここまでは何も変えない ----
[ "$(uname -m)" = "${MGW_ARCH:-aarch64}" ] || die "この実行ファイルは arm64 用です（この端末は $(uname -m)）"
(cd "$HERE" && sha256sum --quiet -c SHA256SUMS) || die "ファイルが壊れています。もう一度送ってください"
[ -f "$BIN" ] || die "$BIN がありません"
[ -f "$DB" ] || die "DB が見つかりません: $DB"
running || die "gateway が今動いていません。先に原因を見てください"
[ "$(code "http://$PUBLIC/healthz")" = 200 ] || die "今の gateway が応答しません。先に原因を見てください"
if cmp -s "$NEW" "$BIN"; then say "すでに同じ版が入っています:"; show; exit 0; fi
mkdir -p "$BACKUPS"
need=$(( $(du -kc "$BIN" "$DB"* | tail -n 1 | cut -f1) * 2 + 51200 ))
[ "$(df -Pk "$BACKUPS" | awk 'NR==2{print $4}')" -gt "$need" ] || die "控えを置く空き容量が足りません"
before=$(servers)
say "入れ替え前:"; show

# ---- 控えを取って入れ替える。失敗、切断、中断のときは前の版に戻す ----
dir="$BACKUPS/$(date +%Y%m%d-%H%M%S)"
mkdir -p "$dir/db"
cp -p "$BIN" "$dir/mcp-gateway"
cmp -s "$BIN" "$dir/mcp-gateway" || die "控えを正しく取れませんでした"
done_ok=
undo() {
  trap - EXIT; trap '' HUP INT TERM PIPE
  [ -z "$done_ok" ] || return 0
  set +e
  journalctl -u "$UNIT" -n 40 --no-pager > "$dir/failed.log" 2>&1
  say "うまくいかなかったので、前の版に戻します"
  if back_to "$dir"; then say "前の版で動いています（MCP サーバーの一覧は1分ほどでそろいます）:"; show
  else say "前の版でも応答がありません。journalctl -u $UNIT -n 50 を見てください"; fi
  say "失敗したときの記録: $dir/failed.log"
  exit 1
}
trap undo EXIT
trap 'exit 1' HUP INT TERM PIPE
systemctl stop "$UNIT"
cp -p "$DB"* "$dir/db/"            # 止めてから写すので、中身がそろっている
ln -sfn "$dir" "$BACKUPS/latest"
put_binary "$NEW"
systemctl start "$UNIT"
say "起動を待っています（最長 ${WAIT} 秒）"
wait_healthy || { say "起動しませんでした"; exit 1; }
[ "$(code "http://$PUBLIC/mcp")" = 401 ] || { say "/mcp の応答がいつもと違います"; exit 1; }
[ "$(code "http://$PUBLIC/agents/mcp")" = 401 ] || { say "/agents/mcp の応答が違います"; exit 1; }
pid=$(systemctl show -p MainPID --value "$UNIT")
sleep 10
[ "$(systemctl show -p MainPID --value "$UNIT")" = "$pid" ] && running || { say "起動後に落ちました"; exit 1; }
done_ok=1
# リポジトリの README にある戻し方（*.prev）も、1つ前の版を指すようにそろえる
if [ -f "$BIN.prev" ]; then cp -p "$BIN.prev" "$dir/mcp-gateway.prev"; fi
cp -p "$dir/mcp-gateway" "$BIN.prev"

# ここからは報告だけ。サーバーは定期連絡で自動的に登録し直すので、戻らなくても入れ替えは戻さない。
missing=$before
for ((i = 0; i < SETTLE; i += 3)); do
  missing=$(comm -23 <(printf '%s\n' "$before") <(servers) | sed '/^$/d')
  [ -n "$missing" ] || break
  sleep 3
done
say ""; say "入れ替えました:"; show
if [ -n "$missing" ]; then say "まだ戻っていない MCP サーバー: $(tr '\n' ' ' <<<"$missing")"; fi
say "控え: $dir"
say "戻すとき: sudo bash $HERE/install-gateway.sh rollback"
