# Go MCP Gateway 詳細仕様書 — 01. OAuth 2.1 認証・認可層

対応 Quint 仕様: [`spec/quint/oauth21.qnt`](../../spec/quint/oauth21.qnt)

## 1. 概要

Linux SBC 上の Go Gateway が単一の OAuth 2.1 Authorization Server 兼 Protected Resource として振る舞い、外部 MCP クライアント（Gemini CLI 等）の認証・認可を 24/365 維持する。
エンドユーザーの本人確認（Authentication）は **Google OIDC** に委譲し、設定された単一の `GW_ALLOWED_GOOGLE_SUB` に一致するアカウントのみにトークンを発行する。

ほかの AI エージェントの受信箱（`/agents/mcp`）には、発行者 `{issuer}/agents` の別の入口がある。Google のログインだけを共有し、トークンは互いに使えない。[08](./08-agent-mailbox.md) §3.3 を見ること。この文書は `/mcp` の入口だけを扱う。

## 2. エンドポイント仕様

### 2.1 メタデータディスカバリー
- **`GET /.well-known/oauth-protected-resource`** および **`GET /.well-known/oauth-protected-resource/mcp`** (RFC 9728 パス付きディスカバリー互換)
  - `resource`: `<GW_ISSUER_URL>/mcp`（`canonical_resource` 正規化: スキーム・ホスト小文字化、デフォルトポート `:443`/`:80` 除去、末尾 `/` 除去）
  - `authorization_servers`: `["<GW_ISSUER_URL>"]`
  - `bearer_methods_supported`: `["header"]`
- **`GET /.well-known/oauth-authorization-server`** (RFC 8414)
  - `issuer`: `<GW_ISSUER_URL>`
  - `authorization_endpoint`: `<GW_ISSUER_URL>/authorize`
  - `token_endpoint`: `<GW_ISSUER_URL>/token`
  - `registration_endpoint`: `<GW_ISSUER_URL>/register`
  - `revocation_endpoint`: `<GW_ISSUER_URL>/revoke`
  - `response_types_supported`: `["code"]`
  - `grant_types_supported`: `["authorization_code", "refresh_token"]`
  - `code_challenge_methods_supported`: `["S256"]`
  - `token_endpoint_auth_methods_supported`: `["none"]`

### 2.2 Dynamic Client Registration (`POST /register`, RFC 7591)
- リクエスト JSON: `client_name`, `redirect_uris`（必須・1 件以上）
- バリデーション:
  - すべての `redirect_uri` は `https://` または `http://127.0.0.1:<port>/...` / `http://localhost:<port>/...` のいずれかであること（フラグメント `#` 禁止）。
  - `token_endpoint_auth_method` は `"none"`（Public Client + PKCE 必須）のみ許可。
- レスポンス (`201 Created`): 生成した `client_id`（暗号論的乱数 24 bytes base64url）等を返却し `oauth_clients` に永続化する。

### 2.3 認可リクエスト (`GET /authorize`)
- 必須クエリパラメータ:
  - `response_type=code`
  - `client_id`（`oauth_clients` に存在すること）
  - `redirect_uri`（登録済み `redirect_uris` と **完全一致** すること）
  - `code_challenge`（43〜128 文字の base64url）
  - `code_challenge_method=S256`（`plain` や省略は **必ず拒否**）
  - `state`（任意だが推奨。指定時はコールバックにそのまま返却）
  - `resource`（任意。指定時は `<GW_ISSUER_URL>/mcp` と一致すること）
- 処理:
  1. パラメータ検証失敗時: `client_id` / `redirect_uri` が不正ならリダイレクトせず `400 Bad Request` を返す（Open Redirect 防止）。
  2. 暗号論的乱数で `internal_state` と `oidc_nonce` を生成し、`oauth_auth_requests`（TTL: 10 分）に保存。
  3. Google OIDC 認可エンドポイントへ `302 Found` リダイレクト（`scope=openid`, `state=internal_state`, `nonce=oidc_nonce`, `prompt=select_account`）。

### 2.4 Google OIDC コールバック (`GET /oauth/google/callback`)
- クエリ: `code`, `state`
- 処理:
  1. `oauth_auth_requests` から `state` を取得し、未消費 (`consumed=0`) かつ未期限切れであることを **原子的（トランザクション）に検証・消費** する。
  2. Google Token Endpoint と `code` を交換し、ID Token を取得。
  3. `coreos/go-oidc/v3` により ID Token を検証する:
     - 署名（Google JWKS）
     - `iss` (`https://accounts.google.com`)
     - `aud` (`GW_GOOGLE_CLIENT_ID`)
     - `exp`（現在時刻より未来）
     - `nonce`（保存済み `oidc_nonce` と完全一致）
  4. **単一アカウント検証**: `claims.Sub == GW_ALLOWED_GOOGLE_SUB` でなければ認可を拒否し、`error=access_denied` でクライアントへ戻す（トークンや認可コードは一切発行しない）。
  5. 認可コード（32 bytes 乱数）を発行し、その SHA-256 ハッシュを `oauth_auth_codes`（TTL: 5 分）に保存。
  6. クライアントの `redirect_uri` へ `?code=<code>&state=<client_state>` で `302 Found` リダイレクト。

### 2.5 トークンエンドポイント (`POST /token`)
`Content-Type: application/x-www-form-urlencoded`

#### A. `grant_type=authorization_code`
- 必須: `code`, `redirect_uri`, `client_id`, `code_verifier`
- 検証（単一トランザクション内）:
  1. `sha256(code)` が `oauth_auth_codes` に存在し、`used=0` かつ未期限切れであること。
     - **再利用検知**: すでに `used=1` の認可コードが再提示された場合、不正とみなし拒否する（さらに同一コードから発行されたファミリーが存在すれば失効可能）。
  2. `client_id` および `redirect_uri` がコード発行時と完全一致すること。
  3. **PKCE S256 検証**: `base64url_nopad(sha256(code_verifier)) == code_challenge` を定数時間比較（`subtle.ConstantTimeCompare`）で検証。
  4. コードを `used=1` に更新。
  5. 新規 `family_id` を `oauth_token_families` に作成し、Opaque Access Token（TTL: 1 時間）と Refresh Token（TTL: 30 日）を発行（DB には SHA-256 ハッシュのみ保存）。

#### B. `grant_type=refresh_token`（Refresh Token Rotation ＋ 再利用検知）
- 必須: `refresh_token`, `client_id`
- 検証（単一トランザクション内）:
  1. `sha256(refresh_token)` を `oauth_refresh_tokens` から検索。存在しない場合は `400 invalid_grant`。
  2. 紐づく `oauth_token_families` の `client_id` が一致すること。不一致なら `400 invalid_grant`。
  3. ファミリーが `revoked=1`、またはトークンが `revoked=1` または期限切れなら `400 invalid_grant`。
  4. **再利用検知（Reuse Detection）**: 対象リフレッシュトークンがすでに `used=1` だった場合:
     - **トークン漏洩とみなし、同一 `family_id` を即座に `revoked=1` に更新し、そのファミリーに属する全 Access Token / Refresh Token を一括失効させる。**
     - `400 invalid_grant` を返す。
  5. 正常時（`used=0`）:
     - 旧リフレッシュトークンを `used=1` にマーク。
     - 新しい Access Token（TTL: 1 時間）と新しい Refresh Token（TTL: 30 日、`parent_hash = 旧ハッシュ`）を同一 `family_id` で発行。
     - レスポンスに新しい `access_token`, `refresh_token`, `token_type: "Bearer"`, `expires_in: 3600` を返す。
  6. 例外: 戻り先がすべて Google のアカウント連携のクライアント（Gemini）には、同じ Refresh Token を返し、期限だけを 30 日延ばす。替えると 2 回目の更新で 4 に当たって切れるためである。

### 2.6 トークン失効 (`POST /revoke`, RFC 7009)
- 必須: `token`（Access Token または Refresh Token）
- 処理:
  - 該当トークンが Refresh Token の場合、紐づく `family_id` 全体を失効（Access / Refresh 双方を無効化）。
  - 該当トークンが Access Token の場合、その Access Token を `revoked=1` に更新。
  - RFC 7009 に従い、存在しないトークンに対しても `200 OK` を返す（トークン存在有無のオラクルを防ぐ）。

### 2.7 Bearer 認証ミドルウェア (`/mcp` 保護)
- `Authorization: Bearer <token>` ヘッダからトークンを抽出。
- `sha256(token)` を `oauth_access_tokens` と `oauth_token_families` に結合して検証:
  - トークンが存在し、`token.revoked == 0`、`family.revoked == 0`、`now < token.expires_at` であること。
- 失敗時は `401 Unauthorized` と `WWW-Authenticate: Bearer resource_metadata="<GW_ISSUER_URL>/.well-known/oauth-protected-resource"` を返す。

## 3. 機械検証される不変条件（`oauth21.qnt` との対応）

| Quint 不変条件名 | 意味 |
| :--- | :--- |
| `onlyAllowedSubjectHasTokens` | 許可済み単一 `sub` 以外のユーザーに紐づく Access/Refresh Token は絶対に存在しない |
| `codeSingleUse` | 一度交換された認可コードで 2 回目のトークン発行は絶対に成功しない |
| `pkceBindingEnforced` | `code_verifier` のハッシュが `code_challenge` と一致しない限りトークンは発行されない |
| `reuseRevokesEntireFamily` | 使用済み Refresh Token が再利用された場合、その `family_id` は必ず `revoked` になる |
| `revokedFamilyHasNoActiveTokens` | `revoked` されたファミリーに属する Access Token は認証ミドルウェアを絶対に通過しない |
| `noRawSecretsInStore` | ストアにはトークン／認可コードのハッシュのみが記録される（設計規約） |
