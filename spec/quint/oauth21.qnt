// -*- mode: Bluespec; -*-
// Formal Specification: OAuth 2.1 + Google OIDC Authorization Server
// Corresponds to: docs/spec/01-oauth21.md

module oauth21 {
  // ---------------------------------------------------------------------------
  // Types & Domain Constants
  // ---------------------------------------------------------------------------
  type ClientId = str
  type RedirectUri = str
  type Subject = str
  type Nonce = str
  type Challenge = str
  type Verifier = str
  type AuthReqId = int
  type CodeId = int
  type FamilyId = int
  type TokenId = int

  type Client = {
    id: ClientId,
    redirectUris: Set[RedirectUri],
  }

  type AuthRequest = {
    id: AuthReqId,
    clientId: ClientId,
    redirectUri: RedirectUri,
    challenge: Challenge,
    nonce: Nonce,
    expiresAt: int,
    consumed: bool,
  }

  type AuthCode = {
    id: CodeId,
    clientId: ClientId,
    redirectUri: RedirectUri,
    challenge: Challenge,
    subject: Subject,
    expiresAt: int,
    used: bool,
  }

  type TokenFamily = {
    id: FamilyId,
    clientId: ClientId,
    subject: Subject,
    revoked: bool,
  }

  type AccessToken = {
    id: TokenId,
    familyId: FamilyId,
    clientId: ClientId,
    subject: Subject,
    expiresAt: int,
    revoked: bool,
  }

  type RefreshToken = {
    id: TokenId,
    familyId: FamilyId,
    expiresAt: int,
    used: bool,
    revoked: bool,
  }

  // Finite model domain for simulation
  pure val ALLOWED_SUB: Subject = "google-sub-owner"
  pure val SUBJECTS: Set[Subject] = Set(ALLOWED_SUB, "google-sub-attacker")
  pure val CLIENT_IDS: Set[ClientId] = Set("client-a", "client-b")
  pure val REDIRECT_URIS: Set[RedirectUri] = Set("http://127.0.0.1:4321/cb", "https://evil.example/cb")
  pure val VERIFIERS: Set[Verifier] = Set("verifier-1", "verifier-2")

  pure val AUTH_REQ_TTL: int = 2
  pure val AUTH_CODE_TTL: int = 2
  pure val ACCESS_TTL: int = 3
  pure val REFRESH_TTL: int = 6

  // Abstract PKCE S256 hash function: injective mapping verifier -> challenge
  pure def s256(v: Verifier): Challenge =
    if (v == "verifier-1") "challenge-1" else "challenge-2"

  // ---------------------------------------------------------------------------
  // State Variables
  // ---------------------------------------------------------------------------
  var now: int
  var nextId: int
  var clients: ClientId -> Client
  var authRequests: AuthReqId -> AuthRequest
  var authCodes: CodeId -> AuthCode
  var families: FamilyId -> TokenFamily
  var accessTokens: TokenId -> AccessToken
  var refreshTokens: TokenId -> RefreshToken
  // Ghost state for tracking reuse detection & unauthorized access checks
  var reuseDetectedFamilies: Set[FamilyId]
  var codeIssuedFamilies: CodeId -> Set[FamilyId]

  // ---------------------------------------------------------------------------
  // Pure Helper Predicates
  // ---------------------------------------------------------------------------
  def isAccessTokenActive(tid: TokenId): bool = {
    if (not(tid.in(accessTokens.keys()))) false
    else {
      val at = accessTokens.get(tid)
      val fam = families.get(at.familyId)
      not(at.revoked) and not(fam.revoked) and now < at.expiresAt
    }
  }

  def isRefreshTokenValidForRotation(tid: TokenId, cid: ClientId): bool = {
    if (not(tid.in(refreshTokens.keys()))) false
    else {
      val rt = refreshTokens.get(tid)
      val fam = families.get(rt.familyId)
      fam.clientId == cid and not(fam.revoked) and not(rt.revoked) and not(rt.used) and now < rt.expiresAt
    }
  }

  // ---------------------------------------------------------------------------
  // Initial State
  // ---------------------------------------------------------------------------
  action init = all {
    now' = 0,
    nextId' = 1,
    clients' = Map(),
    authRequests' = Map(),
    authCodes' = Map(),
    families' = Map(),
    accessTokens' = Map(),
    refreshTokens' = Map(),
    reuseDetectedFamilies' = Set(),
    codeIssuedFamilies' = Map(),
  }

  // ---------------------------------------------------------------------------
  // Transitions
  // ---------------------------------------------------------------------------

  // 1. Dynamic Client Registration (POST /register)
  action registerClient(cid: ClientId, uri: RedirectUri): bool = all {
    not(cid.in(clients.keys())),
    uri == "http://127.0.0.1:4321/cb", // only valid loopback/https redirect URIs
    clients' = clients.put(cid, { id: cid, redirectUris: Set(uri) }),
    now' = now,
    nextId' = nextId,
    authRequests' = authRequests,
    authCodes' = authCodes,
    families' = families,
    accessTokens' = accessTokens,
    refreshTokens' = refreshTokens,
    reuseDetectedFamilies' = reuseDetectedFamilies,
    codeIssuedFamilies' = codeIssuedFamilies,
  }

  // 2. Authorization Request (GET /authorize) - enforces PKCE S256 & exact redirect_uri
  action startAuthorize(cid: ClientId, uri: RedirectUri, v: Verifier): bool = all {
    cid.in(clients.keys()),
    uri.in(clients.get(cid).redirectUris),
    val reqId = nextId
    val req: AuthRequest = {
      id: reqId,
      clientId: cid,
      redirectUri: uri,
      challenge: s256(v),
      nonce: "nonce",
      expiresAt: now + AUTH_REQ_TTL,
      consumed: false,
    }
    all {
      authRequests' = authRequests.put(reqId, req),
      nextId' = nextId + 1,
      now' = now,
      clients' = clients,
      authCodes' = authCodes,
      families' = families,
      accessTokens' = accessTokens,
      refreshTokens' = refreshTokens,
      reuseDetectedFamilies' = reuseDetectedFamilies,
      codeIssuedFamilies' = codeIssuedFamilies,
    }
  }

  // 3. Google OIDC Callback (GET /oauth/google/callback)
  // Verifies unconsumed, unexpired request, matching nonce, and ALLOWED_SUB allowlist.
  action googleCallback(reqId: AuthReqId, sub: Subject, nonceOk: bool): bool = all {
    reqId.in(authRequests.keys()),
    val req = authRequests.get(reqId)
    all {
      not(req.consumed),
      now < req.expiresAt,
      // Mark auth request consumed atomically
      authRequests' = authRequests.put(reqId, { ...req, consumed: true }),
      if (nonceOk and sub == ALLOWED_SUB) {
        val codeId = nextId
        val code: AuthCode = {
          id: codeId,
          clientId: req.clientId,
          redirectUri: req.redirectUri,
          challenge: req.challenge,
          subject: sub,
          expiresAt: now + AUTH_CODE_TTL,
          used: false,
        }
        all {
          authCodes' = authCodes.put(codeId, code),
          codeIssuedFamilies' = codeIssuedFamilies.put(codeId, Set()),
          nextId' = nextId + 1,
        }
      } else {
        // Reject: no auth code issued
        all {
          authCodes' = authCodes,
          codeIssuedFamilies' = codeIssuedFamilies,
          nextId' = nextId,
        }
      },
      now' = now,
      clients' = clients,
      families' = families,
      accessTokens' = accessTokens,
      refreshTokens' = refreshTokens,
      reuseDetectedFamilies' = reuseDetectedFamilies,
    }
  }

  // 4. Token Exchange: grant_type=authorization_code (POST /token)
  action exchangeAuthCode(codeId: CodeId, cid: ClientId, uri: RedirectUri, v: Verifier): bool = all {
    codeId.in(authCodes.keys()),
    val code = authCodes.get(codeId)
    all {
      not(code.used),
      now < code.expiresAt,
      code.clientId == cid,
      code.redirectUri == uri,
      s256(v) == code.challenge, // PKCE S256 verification
      val famId = nextId
      val atId = nextId + 1
      val rtId = nextId + 2
      val fam: TokenFamily = { id: famId, clientId: cid, subject: code.subject, revoked: false }
      val at: AccessToken = { id: atId, familyId: famId, clientId: cid, subject: code.subject, expiresAt: now + ACCESS_TTL, revoked: false }
      val rt: RefreshToken = { id: rtId, familyId: famId, expiresAt: now + REFRESH_TTL, used: false, revoked: false }
      all {
        authCodes' = authCodes.put(codeId, { ...code, used: true }),
        families' = families.put(famId, fam),
        accessTokens' = accessTokens.put(atId, at),
        refreshTokens' = refreshTokens.put(rtId, rt),
        codeIssuedFamilies' = codeIssuedFamilies.put(codeId, codeIssuedFamilies.get(codeId).union(Set(famId))),
        nextId' = nextId + 3,
        now' = now,
        clients' = clients,
        authRequests' = authRequests,
        reuseDetectedFamilies' = reuseDetectedFamilies,
      }
    }
  }

  // 5a. Token Refresh: normal rotation (POST /token grant_type=refresh_token)
  action refreshTokenRotate(rtId: TokenId, cid: ClientId): bool = all {
    isRefreshTokenValidForRotation(rtId, cid),
    val oldRt = refreshTokens.get(rtId)
    val fam = families.get(oldRt.familyId)
    val newAtId = nextId
    val newRtId = nextId + 1
    val newAt: AccessToken = {
      id: newAtId,
      familyId: fam.id,
      clientId: fam.clientId,
      subject: fam.subject,
      expiresAt: now + ACCESS_TTL,
      revoked: false,
    }
    val newRt: RefreshToken = {
      id: newRtId,
      familyId: fam.id,
      expiresAt: now + REFRESH_TTL,
      used: false,
      revoked: false,
    }
    all {
      refreshTokens' = refreshTokens.put(rtId, { ...oldRt, used: true }).put(newRtId, newRt),
      accessTokens' = accessTokens.put(newAtId, newAt),
      nextId' = nextId + 2,
      now' = now,
      clients' = clients,
      authRequests' = authRequests,
      authCodes' = authCodes,
      families' = families,
      reuseDetectedFamilies' = reuseDetectedFamilies,
      codeIssuedFamilies' = codeIssuedFamilies,
    }
  }

  // 5b. Token Refresh: REUSE DETECTION!
  // Presenting an already-used refresh token revokes the entire token family immediately.
  action refreshTokenReuseAttempt(rtId: TokenId, cid: ClientId): bool = all {
    rtId.in(refreshTokens.keys()),
    val rt = refreshTokens.get(rtId)
    val fam = families.get(rt.familyId)
    all {
      fam.clientId == cid,
      rt.used, // already rotated!
      families' = families.put(fam.id, { ...fam, revoked: true }),
      reuseDetectedFamilies' = reuseDetectedFamilies.union(Set(fam.id)),
      now' = now,
      nextId' = nextId,
      clients' = clients,
      authRequests' = authRequests,
      authCodes' = authCodes,
      accessTokens' = accessTokens,
      refreshTokens' = refreshTokens,
      codeIssuedFamilies' = codeIssuedFamilies,
    }
  }

  // 6a. Revoke Refresh Token (POST /revoke) -> revokes entire family
  action revokeRefreshToken(rtId: TokenId): bool = all {
    rtId.in(refreshTokens.keys()),
    val rt = refreshTokens.get(rtId)
    val fam = families.get(rt.familyId)
    all {
      families' = families.put(fam.id, { ...fam, revoked: true }),
      refreshTokens' = refreshTokens.put(rtId, { ...rt, revoked: true }),
      now' = now,
      nextId' = nextId,
      clients' = clients,
      authRequests' = authRequests,
      authCodes' = authCodes,
      accessTokens' = accessTokens,
      reuseDetectedFamilies' = reuseDetectedFamilies,
      codeIssuedFamilies' = codeIssuedFamilies,
    }
  }

  // 6b. Revoke Access Token (POST /revoke) -> revokes single access token
  action revokeAccessToken(atId: TokenId): bool = all {
    atId.in(accessTokens.keys()),
    val at = accessTokens.get(atId)
    all {
      accessTokens' = accessTokens.put(atId, { ...at, revoked: true }),
      now' = now,
      nextId' = nextId,
      clients' = clients,
      authRequests' = authRequests,
      authCodes' = authCodes,
      families' = families,
      refreshTokens' = refreshTokens,
      reuseDetectedFamilies' = reuseDetectedFamilies,
      codeIssuedFamilies' = codeIssuedFamilies,
    }
  }

  // 7. Advance logical clock
  action tick: bool = all {
    now < 12,
    now' = now + 1,
    nextId' = nextId,
    clients' = clients,
    authRequests' = authRequests,
    authCodes' = authCodes,
    families' = families,
    accessTokens' = accessTokens,
    refreshTokens' = refreshTokens,
    reuseDetectedFamilies' = reuseDetectedFamilies,
    codeIssuedFamilies' = codeIssuedFamilies,
  }

  // ---------------------------------------------------------------------------
  // Next-State Relation
  // ---------------------------------------------------------------------------
  action step = any {
    nondet cid = oneOf(CLIENT_IDS)
    nondet uri = oneOf(REDIRECT_URIS)
    registerClient(cid, uri),

    nondet cid = oneOf(CLIENT_IDS)
    nondet uri = oneOf(REDIRECT_URIS)
    nondet v = oneOf(VERIFIERS)
    startAuthorize(cid, uri, v),

    all {
      authRequests.keys().size() > 0,
      nondet reqId = oneOf(authRequests.keys())
      nondet sub = oneOf(SUBJECTS)
      nondet nonceOk = oneOf(Set(true, false))
      googleCallback(reqId, sub, nonceOk),
    },

    all {
      authCodes.keys().size() > 0,
      nondet codeId = oneOf(authCodes.keys())
      nondet cid = oneOf(CLIENT_IDS)
      nondet uri = oneOf(REDIRECT_URIS)
      nondet v = oneOf(VERIFIERS)
      exchangeAuthCode(codeId, cid, uri, v),
    },

    all {
      refreshTokens.keys().size() > 0,
      nondet rtId = oneOf(refreshTokens.keys())
      nondet cid = oneOf(CLIENT_IDS)
      refreshTokenRotate(rtId, cid),
    },

    all {
      refreshTokens.keys().size() > 0,
      nondet rtId = oneOf(refreshTokens.keys())
      nondet cid = oneOf(CLIENT_IDS)
      refreshTokenReuseAttempt(rtId, cid),
    },

    all {
      refreshTokens.keys().size() > 0,
      nondet rtId = oneOf(refreshTokens.keys())
      revokeRefreshToken(rtId),
    },

    all {
      accessTokens.keys().size() > 0,
      nondet atId = oneOf(accessTokens.keys())
      revokeAccessToken(atId),
    },

    tick,
  }

  // ---------------------------------------------------------------------------
  // Safety Invariants
  // ---------------------------------------------------------------------------

  // INV-1: Only the allowed Google sub can ever hold auth codes, families, or access tokens.
  val onlyAllowedSubjectHasTokens: bool = all {
    authCodes.keys().forall(id => authCodes.get(id).subject == ALLOWED_SUB),
    families.keys().forall(id => families.get(id).subject == ALLOWED_SUB),
    accessTokens.keys().forall(id => accessTokens.get(id).subject == ALLOWED_SUB),
  }

  // INV-2: Each authorization code can issue at most one token family (single-use).
  val codeSingleUse: bool =
    codeIssuedFamilies.keys().forall(cid => codeIssuedFamilies.get(cid).size() <= 1)

  // INV-3: Any family where refresh token reuse was detected must be revoked.
  val reuseRevokesEntireFamily: bool =
    reuseDetectedFamilies.forall(fid => fid.in(families.keys()) and families.get(fid).revoked)

  // INV-4: No access token belonging to a revoked family can be considered active.
  val revokedFamilyHasNoActiveTokens: bool =
    accessTokens.keys().forall(tid => {
      val at = accessTokens.get(tid)
      families.get(at.familyId).revoked implies not(isAccessTokenActive(tid))
    })

  // INV-5: Expired access tokens are never active.
  val expiredAccessTokenInactive: bool =
    accessTokens.keys().forall(tid => {
      val at = accessTokens.get(tid)
      (now >= at.expiresAt) implies not(isAccessTokenActive(tid))
    })

  // INV-6: Revoked or used refresh tokens can never be rotated again.
  val usedOrRevokedRefreshCannotRotate: bool =
    refreshTokens.keys().forall(tid => {
      val rt = refreshTokens.get(tid)
      val fam = families.get(rt.familyId)
      (rt.used or rt.revoked or fam.revoked) implies
        CLIENT_IDS.forall(cid => not(isRefreshTokenValidForRotation(tid, cid)))
    })

  val allInvariants: bool = all {
    onlyAllowedSubjectHasTokens,
    codeSingleUse,
    reuseRevokesEntireFamily,
    revokedFamilyHasNoActiveTokens,
    expiredAccessTokenInactive,
    usedOrRevokedRefreshCannotRotate,
  }

  // ---------------------------------------------------------------------------
  // Executable Scenario Tests (quint test)
  // ---------------------------------------------------------------------------
  run happyPathAndReuseDetectionTest =
    init
      .then(registerClient("client-a", "http://127.0.0.1:4321/cb"))
      .then(startAuthorize("client-a", "http://127.0.0.1:4321/cb", "verifier-1"))
      .then(googleCallback(1, ALLOWED_SUB, true))
      .then(exchangeAuthCode(2, "client-a", "http://127.0.0.1:4321/cb", "verifier-1"))
      .expect(isAccessTokenActive(4) and isRefreshTokenValidForRotation(5, "client-a"))
      // Rotate refresh token 5 -> issues access 6, refresh 7
      .then(refreshTokenRotate(5, "client-a"))
      .expect(isAccessTokenActive(6) and isRefreshTokenValidForRotation(7, "client-a"))
      // Attacker replays old refresh token 5 -> revokes entire family 3!
      .then(refreshTokenReuseAttempt(5, "client-a"))
      .expect(not(isAccessTokenActive(4)) and not(isAccessTokenActive(6)) and not(isRefreshTokenValidForRotation(7, "client-a")))

  run rejectUnallowedSubjectTest =
    init
      .then(registerClient("client-a", "http://127.0.0.1:4321/cb"))
      .then(startAuthorize("client-a", "http://127.0.0.1:4321/cb", "verifier-1"))
      .then(googleCallback(1, "google-sub-attacker", true))
      .expect(authCodes.keys().size() == 0 and allInvariants)
}
