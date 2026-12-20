#!/bin/sh
# Installs mcp-node-agent for the current user and connects the AI apps of this machine to the
# gateway. No root, except to install tmux where it is missing. Run it again at any time to update or to add an app installed later.
#   sh install-mcp-node-agent.sh              install or update
#   sh install-mcp-node-agent.sh --uninstall  remove everything it made
set -eu
GATEWAY='@GATEWAY@'
CODE='@CODE@'
NAME='@NAME@'

die() { echo "中止しました: $*" >&2; exit 1; }

# Replies reach apps in a terminal through tmux (docs/spec/07-conversation.md). Everything else works without it.
ensure_tmux() {
  if command -v tmux >/dev/null; then return; fi
  if command -v apt-get >/dev/null; then set -- apt-get install -y tmux
  elif command -v dnf >/dev/null; then set -- dnf install -y tmux
  elif command -v pacman >/dev/null; then set -- pacman -S --noconfirm tmux
  else set --; fi
  if [ $# -gt 0 ] && command -v sudo >/dev/null; then
    echo "tmux を入れます（管理者のパスワードを聞かれることがあります）: sudo $*"
    # Not our stdin, which may be this very script. sudo asks on the terminal.
    sudo "$@" </dev/null || true
  fi
  command -v tmux >/dev/null || echo "注意: tmux がありません。一覧への知らせは届きますが、離れた端末からの返信には tmux が必要です"
}

# Most systems put ~/.local/bin on the PATH at login, some only if it was there. Elsewhere the shell is told.
ensure_path() {
  case ":$PATH:" in *":$HOME/.local/bin:"*) return;; esac
  for f in .profile .bash_profile .bash_login .bashrc .zshenv .zprofile .zshrc; do
    if grep -q '\.local/bin' "$HOME/$f" 2>/dev/null; then return; fi
  done
  case ${SHELL:-} in
    */bash) f=.bashrc;;
    */zsh) f=.zshrc;;
    */fish) echo "PATH に通すには: fish_add_path ~/.local/bin"; return;;
    *) f=.profile;;
  esac
  printf '\n%s\n' 'export PATH="$HOME/.local/bin:$PATH" # mcp-node-agent' >> "$HOME/$f"
  echo "mcp-node-agent を PATH に通しました（~/$f）。新しく開いたターミナルから、名前だけで使えます"
}

forget_path() {
  for f in .bashrc .zshrc .profile; do
    if grep -q '# mcp-node-agent$' "$HOME/$f" 2>/dev/null; then sed -i --follow-symlinks '/# mcp-node-agent$/d' "$HOME/$f"; fi
  done
}

main() {
  bin=$HOME/.local/bin/mcp-node-agent
  conf=${XDG_CONFIG_HOME:-$HOME/.config}/mcp-node-agent
  env=$conf/node-agent.env
  unit=${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/mcp-node-agent.service
  XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}; export XDG_RUNTIME_DIR

  [ "$(uname -s)" = Linux ] || die "Linux 用です（$(uname -s)）"
  [ "$(id -u)" != 0 ] || die "root ではなく、AI アプリを使うユーザーで実行してください"

  if [ "${1:-}" = --uninstall ]; then
    if [ -x "$bin" ]; then "$bin" hooks remove; fi
    systemctl --user disable --now mcp-node-agent 2>/dev/null || true
    rm -f "$bin" "$bin.prev" "$unit" "$env" "$HOME/.mcp-node-agent/hook.json"
    forget_path
    systemctl --user daemon-reload 2>/dev/null || true
    echo "取り除きました。"
    return
  fi
  [ -z "${1:-}" ] || CODE=$1
  [ -z "${2:-}" ] || NAME=$2

  case $(uname -m) in
    x86_64|amd64) arch=x86_64;;
    aarch64|arm64) arch=aarch64;;
    *) die "この CPU 用の実行ファイルはありません（$(uname -m)）";;
  esac
  command -v curl >/dev/null || die "curl が必要です"
  systemctl --user show-environment >/dev/null 2>&1 || die "systemd のユーザーサービスが使えません"
  if [ ! -f "$unit" ] && [ -f /etc/systemd/system/mcp-node-agent.service ]; then
    die "この機器の node agent はシステム側に入っています。deploy/rdk-x5 の手順で更新し、'mcp-node-agent hooks install' でアプリを登録してください"
  fi

  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  curl -fsS --max-time 120 -o "$tmp/agent" "$GATEWAY/setup/files/mcp-node-agent-linux-$arch" \
    || die "gateway（$GATEWAY）からダウンロードできません。Tailscale の接続を確かめてください"
  chmod 755 "$tmp/agent"
  "$tmp/agent" hook </dev/null || die "ダウンロードした実行ファイルが動きません"

  umask 077
  mkdir -p "$conf/conf.d" "$HOME/.mcp-node-agent"
  if [ ! -f "$env" ]; then
    [ -n "$CODE" ] || die "導入コードが必要です。Web UI の「導入」で作ってください"
    if [ -z "$NAME" ]; then
      NAME=$(uname -n | tr 'A-Z' 'a-z' | sed 's/\..*//; s/[^a-z0-9_-]/-/g; s/^[-_]*//' | cut -c1-32)
    fi
    echo "$NAME" | grep -Eqx '[a-z0-9][a-z0-9_-]{0,31}' || die "名前は小文字の英数字と - _ で指定してください: $NAME"
    token=$(printf %s "$CODE" | curl -fsS --max-time 20 --data-binary @- "$GATEWAY/setup/redeem") \
      || die "導入コードが違うか、使用済みか、期限切れです。Web UI で作り直してください"
    cat > "$env.new" <<EOF
NODE_GATEWAY_URL=$GATEWAY
GW_INTERNAL_TOKEN=$token
NODE_LISTEN_ADDR=127.0.0.1:9800
NODE_CONF_DIR=$conf/conf.d
NODE_NAME=$NAME
EOF
    mv "$env.new" "$env"
  else
    echo "今の設定を使います: $env"
  fi

  umask 022
  mkdir -p "$(dirname "$bin")" "$(dirname "$unit")"
  if [ -f "$bin" ] && ! cmp -s "$bin" "$tmp/agent"; then cp -p "$bin" "$bin.prev"; fi
  cp "$tmp/agent" "$bin.new" && mv "$bin.new" "$bin"
  cat > "$unit" <<'EOF'
[Unit]
Description=MCP Node Agent (app hooks)

[Service]
EnvironmentFile=%E/mcp-node-agent/node-agent.env
ExecStart=%h/.local/bin/mcp-node-agent
Restart=always
RestartSec=10
NoNewPrivileges=true

[Install]
WantedBy=default.target
EOF
  rm -f "$HOME/.mcp-node-agent/hook.json"
  systemctl --user daemon-reload
  systemctl --user enable mcp-node-agent 2>/dev/null
  systemctl --user restart mcp-node-agent
  loginctl enable-linger 2>/dev/null || echo "注意: ログアウトすると止まります。止めたくなければ: sudo loginctl enable-linger $(id -un)"

  n=0
  until [ -f "$HOME/.mcp-node-agent/hook.json" ]; do
    n=$((n + 1)); [ $n -le 20 ] || die "node agent が起動しません: journalctl --user -u mcp-node-agent"
    sleep 0.5
  done
  echo
  "$bin" hooks install || echo "上の「変更していません」のアプリは、設定ファイルを直してからもう一度実行してください"
  for e in UserPromptSubmit SessionEnd; do
    printf '{"session_id":"setup-check","cwd":"/setup-check","hook_event_name":"%s"}' $e | "$bin" hook --client claude-code --verbose 2>&1
  done | grep -q 'closed -> 202' || die "受け口が応答しません: journalctl --user -u mcp-node-agent"
  echo
  ensure_path
  ensure_tmux
  echo "終わりました。この機器は「$(sed -n 's/^NODE_NAME=//p' "$env")」として、Web UI の「あなた待ち」に出ます。"
}

main "$@"
