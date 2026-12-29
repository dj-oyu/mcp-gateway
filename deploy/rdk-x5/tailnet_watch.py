"""RDK X5 local check. Peer presence and MCP registration are not auth signals."""
import json
import os
import subprocess
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.request import Request, urlopen

JST = timezone(timedelta(hours=9))
PEERS = {"level-infinity-1": "LEVEL-Infinity", "omnibook-1": "OmniBook"}


def check(status, now, state, send):
    backend = status["BackendState"]
    if backend in ("NeedsLogin", "NeedsMachineAuth"):
        if "auth" not in state:
            state["auth"] = now.timestamp()
        elif state["auth"] and now.timestamp() - state["auth"] >= 300:
            send("RDK X5", f"Tailscale が {backend} のままです。再ログインまたは端末承認を確認してください。")
            state["auth"] = 0
        return
    if backend != "Running":
        return
    state.pop("auth", None)
    nodes = {"RDK X5": status["Self"]}
    for peer in (status.get("Peer") or {}).values():
        name = peer.get("DNSName", "").split(".")[0]
        if name in PEERS:
            nodes[PEERS[name]] = peer
    for label, node in nodes.items():
        expiry = node.get("KeyExpiry")
        if not expiry:
            continue
        end = datetime.fromisoformat(expiry.replace("Z", "+00:00"))
        left = (end - now).total_seconds()
        days = next((d for d in (0, 1, 7, 14) if left <= d * 86400), None)
        if days is None or state.get(label) == [expiry, days]:
            continue
        when = end.astimezone(JST).strftime("%Y-%m-%d %H:%M JST")
        reason = f"期限まで残り{days}日以内" if days else "期限切れ"
        send(label, f"Tailscale 端末キーが{reason}です。期限は {when} です。再認証をお願いします。")
        state[label] = [expiry, days]


def notify(label, message):
    payload = {"topic": os.environ["GW_NTFY_TOPIC_URGENT"].strip(),
               "priority": 4, "title": f"Tailscale / {label}", "message": message}
    url = os.getenv("GW_NTFY_URL", "").rstrip("/") or "https://ntfy.sh"
    req = Request(url + "/", data=json.dumps(payload).encode(),
                  headers={"Content-Type": "application/json"})
    token = os.getenv("GW_NTFY_TOKEN", "").strip()
    if token:
        req.add_header("Authorization", "Bearer " + token)
    with urlopen(req, timeout=10) as response:
        if not 200 <= response.status < 300:
            raise RuntimeError("ntfy unavailable")


def main():
    if not os.getenv("GW_NTFY_TOPIC_URGENT", "").strip():
        return
    path = Path(os.environ["STATE_DIRECTORY"]) / "state.json"
    state = json.loads(path.read_text()) if path.exists() else {}
    before = state.copy()
    status = json.loads(subprocess.check_output(
        ["/usr/bin/tailscale", "status", "--json"], env={"PATH": "/usr/bin:/bin"}, timeout=12))
    try:
        check(status, datetime.now(timezone.utc), state, notify)
    finally:
        if state != before:
            tmp = path.with_suffix(".tmp")
            tmp.write_text(json.dumps(state))
            tmp.replace(path)


if __name__ == "__main__":
    main()
