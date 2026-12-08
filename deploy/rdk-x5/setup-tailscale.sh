#!/usr/bin/env bash
set -euo pipefail

PUBLIC_PORT="${1:-8780}"

if ! command -v tailscale >/dev/null 2>&1; then
  echo "ERROR: tailscale CLI not found." >&2
  exit 1
fi

# Inspect existing serve/funnel config so we never silently overwrite another service on :443.
CURRENT_FUNNEL="$(tailscale funnel status --json 2>/dev/null || echo '{}')"
CURRENT_SERVE="$(tailscale serve status --json 2>/dev/null || echo '{}')"

if [ "$CURRENT_FUNNEL" != "{}" ] && ! echo "$CURRENT_FUNNEL" | grep -q "127.0.0.1:${PUBLIC_PORT}"; then
  echo "ERROR: tailscale funnel already has a non-${PUBLIC_PORT} configuration. Refusing to overwrite:" >&2
  echo "$CURRENT_FUNNEL" >&2
  exit 1
fi

if [ "$CURRENT_SERVE" != "{}" ] && ! echo "$CURRENT_SERVE" | grep -q "127.0.0.1:${PUBLIC_PORT}"; then
  echo "ERROR: tailscale serve already has a non-${PUBLIC_PORT} configuration. Refusing to overwrite:" >&2
  echo "$CURRENT_SERVE" >&2
  exit 1
fi

echo "[tailscale] Enabling persistent Funnel :443 -> http://127.0.0.1:${PUBLIC_PORT} (Internal :9780 stays Tailnet-only)..."
sudo tailscale funnel --bg "${PUBLIC_PORT}"

echo "[tailscale] Current Funnel status:"
tailscale funnel status

TS_IP="$(tailscale ip -4 | head -n 1)"
TS_DNS="$(tailscale status --json | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("Self",{}).get("DNSName","").rstrip(".").lower())' 2>/dev/null || true)"

echo ""
echo "Suggested /etc/mcp-gateway/gateway.env values for this host:"
if [ -n "$TS_DNS" ]; then
  echo "  GW_ISSUER_URL=https://${TS_DNS}"
fi
if [ -n "$TS_IP" ]; then
  echo "  GW_INTERNAL_ADDR=${TS_IP}:9780"
fi
