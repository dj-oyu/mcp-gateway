// Formal model of Gateway Web Console & Google-OIDC-Gated UI Reverse Proxy.
module webui {
  type UserId = str
  type StateId = int
  type SessionId = int
  type ServerId = str

  pure val ALLOWED_SUB: UserId = "owner-sub"
  pure val OTHER_SUB: UserId = "attacker-sub"
  pure val SERVERS: Set[ServerId] = Set("broker", "pi-sandbox")

  type LoginState = {
    nonce: int,
    expiresAt: int,
    used: bool,
  }

  type UISession = {
    sub: UserId,
    expiresAt: int,
    revoked: bool,
  }

  type ServerState = {
    online: bool,
    hasUI: bool,
  }

  type ProxyRecord = {
    server: ServerId,
    sessionCookieSent: bool,
    callerSub: UserId,
  }

  var now: int
  var nextId: int
  var loginStates: StateId -> LoginState
  var sessions: SessionId -> UISession
  var servers: ServerId -> ServerState
  var grantedAccesses: Set[{ sid: SessionId, sub: UserId }]
  var proxyLog: Set[ProxyRecord]

  action init = all {
    now' = 0,
    nextId' = 1,
    loginStates' = Map(),
    sessions' = Map(),
    servers' = Map(
      "broker" -> { online: true, hasUI: true },
      "pi-sandbox" -> { online: true, hasUI: false }
    ),
    grantedAccesses' = Set(),
    proxyLog' = Set(),
  }

  action tick = all {
    now' = now + 1,
    nextId' = nextId,
    loginStates' = loginStates,
    sessions' = sessions,
    servers' = servers,
    grantedAccesses' = grantedAccesses,
    proxyLog' = proxyLog,
  }

  // Start Google OIDC login: mint single-use state with 10-tick TTL.
  action startLogin = all {
    nextId < 10,
    loginStates' = loginStates.put(nextId, {
      nonce: nextId,
      expiresAt: now + 10,
      used: false,
    }),
    nextId' = nextId + 1,
    now' = now,
    sessions' = sessions,
    servers' = servers,
    grantedAccesses' = grantedAccesses,
    proxyLog' = proxyLog,
  }

  // OIDC callback: consumes state; only ALLOWED_SUB mints a session.
  action finishLogin(stId: StateId, sub: UserId, nonceMatch: bool): bool = all {
    stId.in(loginStates.keys()),
    val st = loginStates.get(stId)
    all {
      not(st.used),
      now <= st.expiresAt,
      nonceMatch,
      loginStates' = loginStates.put(stId, { ...st, used: true }),
      if (sub == ALLOWED_SUB) all {
        sessions' = sessions.put(nextId, {
          sub: sub,
          expiresAt: now + 120,
          revoked: false,
        }),
        nextId' = nextId + 1,
      } else all {
        sessions' = sessions,
        nextId' = nextId,
      },
      now' = now,
      servers' = servers,
      grantedAccesses' = grantedAccesses,
      proxyLog' = proxyLog,
    }
  }

  action logout(sid: SessionId): bool = all {
    sid.in(sessions.keys()),
    val s = sessions.get(sid)
    all {
      not(s.revoked),
      sessions' = sessions.put(sid, { ...s, revoked: true }),
      now' = now,
      nextId' = nextId,
      loginStates' = loginStates,
      servers' = servers,
      grantedAccesses' = grantedAccesses,
      proxyLog' = proxyLog,
    }
  }

  action accessDashboard(sid: SessionId): bool = all {
    sid.in(sessions.keys()),
    val s = sessions.get(sid)
    all {
      not(s.revoked),
      now <= s.expiresAt,
      s.sub == ALLOWED_SUB,
      grantedAccesses' = grantedAccesses.union(Set({ sid: sid, sub: s.sub })),
      now' = now,
      nextId' = nextId,
      loginStates' = loginStates,
      sessions' = sessions,
      servers' = servers,
      proxyLog' = proxyLog,
    }
  }

  action proxyRequest(sid: SessionId, srv: ServerId): bool = all {
    sid.in(sessions.keys()),
    srv.in(servers.keys()),
    val s = sessions.get(sid)
    val target = servers.get(srv)
    all {
      not(s.revoked),
      now <= s.expiresAt,
      s.sub == ALLOWED_SUB,
      target.online,
      target.hasUI,
      // Gateway strips mcp_ui_session cookie before forwarding upstream.
      proxyLog' = proxyLog.union(Set({
        server: srv,
        sessionCookieSent: false,
        callerSub: s.sub,
      })),
      now' = now,
      nextId' = nextId,
      loginStates' = loginStates,
      sessions' = sessions,
      servers' = servers,
      grantedAccesses' = grantedAccesses,
    }
  }

  action toggleServer(srv: ServerId): bool = all {
    srv.in(servers.keys()),
    val target = servers.get(srv)
    all {
      servers' = servers.put(srv, { ...target, online: not(target.online) }),
      now' = now,
      nextId' = nextId,
      loginStates' = loginStates,
      sessions' = sessions,
      grantedAccesses' = grantedAccesses,
      proxyLog' = proxyLog,
    }
  }

  action step = any {
    tick,
    startLogin,
    nondet stId = loginStates.keys().oneOf()
    nondet sub = Set(ALLOWED_SUB, OTHER_SUB).oneOf()
    nondet nm = Set(true, false).oneOf()
    finishLogin(stId, sub, nm),
    nondet sid = sessions.keys().oneOf()
    logout(sid),
    nondet sid = sessions.keys().oneOf()
    accessDashboard(sid),
    nondet sid = sessions.keys().oneOf()
    nondet srv = SERVERS.oneOf()
    proxyRequest(sid, srv),
    nondet srv = SERVERS.oneOf()
    toggleServer(srv),
  }

  // --- Safety Invariants ---

  // Only ALLOWED_SUB can ever hold a session.
  val inv_single_sub_only =
    sessions.keys().forall(sid => sessions.get(sid).sub == ALLOWED_SUB)

  // Every granted dashboard access came from ALLOWED_SUB.
  val inv_no_unauth_access =
    grantedAccesses.forall(a => a.sub == ALLOWED_SUB and a.sid.in(sessions.keys()))

  // Upstream proxy never receives the gateway session cookie and only serves ALLOWED_SUB.
  val inv_cookie_never_leaked_upstream =
    proxyLog.forall(r => not(r.sessionCookieSent) and r.callerSub == ALLOWED_SUB)

  // Proxy only ever targets servers that advertise hasUI.
  val inv_proxy_only_ui_servers =
    proxyLog.forall(r => servers.get(r.server).hasUI)

  val allInvariants = and {
    inv_single_sub_only,
    inv_no_unauth_access,
    inv_cookie_never_leaked_upstream,
    inv_proxy_only_ui_servers,
  }

  // --- Tests ---
  run ownerLoginAndProxyTest = {
    init
      .then(startLogin)
      .then(finishLogin(1, ALLOWED_SUB, true))
      .then(accessDashboard(2))
      .then(proxyRequest(2, "broker"))
      .then(all {
        assert(allInvariants),
        assert(proxyLog.size() == 1),
        init,
      })
  }

  run attackerRejectedTest = {
    init
      .then(startLogin)
      .then(finishLogin(1, OTHER_SUB, true))
      .then(all {
        assert(sessions.keys().size() == 0),
        assert(allInvariants),
        init,
      })
  }
}
