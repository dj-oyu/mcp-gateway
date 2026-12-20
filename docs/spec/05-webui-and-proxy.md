# 05. Gateway Web Console & Authenticated UI Reverse Proxy

## 1. Purpose

`mcp-gateway` acts as the **single Google OIDC gatekeeper** not only for MCP clients (OAuth 2.1), but also for human browser access to:
1. **Gateway Web Console (`/ui/`)** — live view of all registered nodes, MCP servers, tools, and unified async jobs.
2. **Backend WebUI Reverse Proxy (`/ui/proxy/<server>/...`)** — authenticated reverse proxy to loopback-only WebUIs running on remote nodes (such as `esp-device-broker-mcp`'s read-only Web Console on `127.0.0.1:8771`), forwarded through `mcp-node-agent` over Tailnet.
3. **Attention screens (`/ui/attention`)** — what waits for the human, timeline, history, device and display tokens ([06](./06-attention.md) §7.3). The signage screen `/display` is not part of `/ui/*` and has its own read-only credential (§7.4).

Because `mcp-gateway` owns Google OIDC authentication and Tailscale Funnel TLS termination, backend MCP servers never need their own OAuth/OIDC/Funnel code.

---

## 2. Authentication & Session Model (Google OIDC Single-`sub` Gatekeeper)

- **Gatekeeper Invariant**: Every route under `/ui` and `/ui/*` **except** `/ui/login`, `/ui/callback`, and `/ui/logout` MUST reject requests that do not present a valid, unexpired, unrevoked `mcp_ui_session` cookie.
- **Login Flow**:
  1. `GET /ui/login` generates a cryptographically random `state` (32 bytes) and `nonce` (32 bytes), persists them in SQLite (`ui_login_states`, 10-minute TTL, single-use), and redirects `302` to Google OIDC Authorization Endpoint (`scope=openid email`, `redirect_uri=<PUBLIC_BASE_URL>/ui/callback`).
  2. `GET /ui/callback?code=...&state=...`:
     - Atomically consumes `state` (rejects missing, expired, or already-used states with `400`).
     - Exchanges `code` at Google Token Endpoint and verifies the ID Token (`iss`, `aud == GOOGLE_CLIENT_ID`, `exp`, `nonce`).
     - Enforces **strict single-`sub` allowlist**: `claims.sub == ALLOWED_GOOGLE_SUB`. Any other Google account receives `403 Forbidden` and **no session is created**.
     - Mints a random 32-byte `session_id` + `csrf_token`, stores `sha256(session_id)` in SQLite (`ui_sessions`, 12-hour TTL), sets cookie:
       `mcp_ui_session=<session_id>; Path=/ui; HttpOnly; Secure; SameSite=Lax; Max-Age=43200`
     - Redirects `302` to `/ui/`.
- **Logout**:
  - `POST /ui/logout` requires matching `csrf_token` (form field or `X-CSRF-Token` header), revokes the session row in SQLite, clears the cookie, and redirects `302` to `/ui/login`.
- **Unauthenticated Behavior**:
  - `GET /ui` or `GET /ui/` (browser navigation) -> `302` redirect to `/ui/login`.
  - `/ui/api/*` or `/ui/proxy/*` -> `401 Unauthorized` (or `302 /ui/login` on top-level `GET /ui/proxy/<server>/` navigation with `Accept: text/html`).

---

## 3. Reverse Proxy & Node-Agent Contract

### 3.1 `mcp-node-agent` Side
- Each server config in `conf.d/<name>.json` accepts an optional field:
  ```json
  "ui_url": "http://127.0.0.1:8771"
  ```
- When `ui_url` is set:
  - `mcp-node-agent` exposes `/ui/<name>` and `/ui/<name>/*` on its Tailnet HTTP listener (`:9800`).
  - Access requires the same `Authorization: Bearer <MCP_NODE_SECRET>` as `/mcp/<name>`.
  - Requests are forwarded to `ui_url` with `Host` rewritten to the local target's `host:port`, preserving method, query string, body, and streaming responses (including SSE `text/event-stream` with zero full-body buffering).
  - The node-agent heartbeat payload includes `"ui_url": "http://<advertise_host>:<port>/ui/<name>"` on that server entry.

### 3.2 `mcp-gateway` Side
- `registry.ServerEntry` stores optional `UIURL string`.
- `GET/POST /ui/proxy/<server>/...`:
  1. Enforces valid `mcp_ui_session` (Google OIDC gatekeeper).
  2. Looks up `<server>` in the registry; rejects with `404` if not found, offline, or `UIURL == ""`.
  3. Rejects path traversal (`..` segments) with `400`.
  4. **Cookie Isolation Invariant**: Strips `Cookie` header (never forwards `mcp_ui_session` to upstream!).
  5. Injects `Authorization: Bearer <MCP_NODE_SECRET>` for the node-agent hop.
  6. Streams response body (flushing immediately for `text/event-stream`).
  7. Redirects `GET /ui/proxy/<server>` (no trailing slash) -> `302 /ui/proxy/<server>/` so relative links (`static/app.css`, `api/state`, `api/events`) resolve cleanly.

---

## 4. Formal Verification

Modeled in `spec/quint/webui.qnt` with invariants:
- `inv_no_unauth_access`: No request to `/ui`, `/ui/api/*`, or `/ui/proxy/*` succeeds without a live, unexpired, unrevoked session bound to `ALLOWED_GOOGLE_SUB`.
- `inv_single_sub_only`: Every active session in the store belongs exclusively to `ALLOWED_GOOGLE_SUB`.
- `inv_login_state_single_use`: A login `state` can never mint more than one session.
- `inv_cookie_never_leaked_upstream`: No proxied upstream request ever contains the gateway's `mcp_ui_session` cookie.
- `inv_proxy_only_online_with_ui`: Proxy requests only reach servers that are `Online` and advertise a `ui_url`.
