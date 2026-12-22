#!/bin/bash
# Installs mcp-talk on the gateway host. deploy.ps1 uploads this folder and runs it there.
# Run it again to update. docs/spec/07-conversation.md
set -euo pipefail
cd "$(dirname "$0")"

id mcp-talk >/dev/null 2>&1 || sudo useradd --system --no-create-home --shell /usr/sbin/nologin mcp-talk
sudo install -d -m 0750 -o root -g mcp-talk /etc/mcp-talk

if ! sudo test -f /etc/mcp-talk/talk.env; then
  # Everything that is special to this host comes from Tailscale.
  tailscale status --json | python3 -c '
import ipaddress, json, sys
s = json.load(sys.stdin)
me = s["Self"]
host = me["DNSName"].rstrip(".")
# A tagged host has no owner, so look for the one person of this Tailnet.
people = {u["LoginName"] for u in s["User"].values() if "@" in u["LoginName"]}
ip = next(i for i in me["TailscaleIPs"] if ipaddress.ip_address(i).version == 4)
if len(people) != 1:
    sys.exit(f"Found {len(people)} people in this Tailnet. Write /etc/mcp-talk/talk.env by hand (talk.env.example).")
print(f"TALK_ORIGIN=https://{host}:8444\nTALK_USER={people.pop()}\nTALK_ADDR=127.0.0.1:8790\nTALK_NODE_ADDR={ip}:8791")
' > talk.env
  sudo install -m 0640 -o root -g mcp-talk talk.env /etc/mcp-talk/talk.env
  rm talk.env
fi

put() { # <new file> <destination> <mode>
  if [ -f "$2" ] && ! cmp -s "$1" "$2"; then sudo cp -p "$2" "$2.prev"; fi
  sudo install -m "$3" "$1" "$2"
}
put mcp-talk /usr/local/bin/mcp-talk 0755
put mcp-talk-admin /usr/local/bin/mcp-talk-admin 0755
put mcp-talk.service /etc/systemd/system/mcp-talk.service 0644
sudo systemctl daemon-reload
sudo systemctl enable --quiet mcp-talk.service
sudo systemctl restart mcp-talk.service

for _ in $(seq 20); do
  # Without an identity it must refuse, which also shows that it runs.
  code=$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8790/ || true)
  [ "$code" = 403 ] && break
  sleep 0.5
done
if [ "$code" != 403 ]; then
  echo "mcp-talk does not answer (got $code): journalctl -u mcp-talk" >&2
  exit 1
fi

# Tailnet only. Funnel can serve 443, 8443 and 10000 and nothing else.
sudo tailscale serve --bg --https=8444 http://127.0.0.1:8790 >/dev/null
if tailscale serve status --json | python3 -c '
import json, sys
s = json.load(sys.stdin)
sys.exit(0 if any(on and h.endswith(":8444") for h, on in (s.get("AllowFunnel") or {}).items()) else 1)'; then
  sudo tailscale serve --https=8444 off
  echo "port 8444 was public through Funnel and has been closed" >&2
  exit 1
fi
echo "mcp-talk is running. First passkey: mcp-talk-admin enroll"
