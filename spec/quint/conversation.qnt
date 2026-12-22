// -*- mode: Bluespec; -*-
// Formal Specification: Replying to Conversations from Other Devices
// Corresponds to: docs/spec/07-conversation.md

module conversation {
  // ---------------------------------------------------------------------------
  // Types & Domain Constants
  // ---------------------------------------------------------------------------
  type KeyId = int      // passkey
  type SessionId = int  // signed-in browser
  type NodeId = str
  type ConvId = str
  type MsgId = int      // chosen by the browser, so that a repeated request is recognized

  // `turn` changes whenever the conversation moves on, also when another one takes its place.
  type Conv = {
    state: str,        // "idle" | "active" | "blocked" (a permission dialog) | "gone" (a shell, or unloaded)
    turn: int,
    box: List[MsgId],  // text in the input line of a terminal; DRAFT is typed by the human there
  }

  type Passkey = { live: bool, approvedBy: KeyId } // approvedBy CONSOLE: enrolled with a code from the host
  type Session = { live: bool, key: KeyId, verifiedAt: int }

  type Msg = {
    conv: ConvId,
    content: int,
    seenTurn: int,     // what the sender was looking at
    session: SessionId,
    acceptedAt: int,
    // "queued" | "handed" | "submitted" | "refused" | "left" | "expired" | "cancelled" | "unknown"
    state: str,
  }

  type Job = { id: MsgId, conv: ConvId, content: int, seenTurn: int, receivedAt: int, pasted: bool }

  type Node = {
    enabled: bool,           // switched on the machine itself
    inbox: Set[Job],         // RAM
    ledger: Set[MsgId],      // disk; written before anything is done
    reports: MsgId -> str,   // RAM; not yet delivered to the server
  }

  // What really happened on a machine, with the circumstances (verification only).
  type Submission = {
    id: MsgId, conv: ConvId, content: int, node: NodeId, at: int,
    enabled: bool, stateBefore: str, turnBefore: int, seenTurn: int, boxBefore: List[MsgId],
  }

  type State = {
    now: int,
    // server (mcp-talk)
    code: int,               // end of life of the console code, or NONE
    keys: KeyId -> Passkey,
    sessions: SessionId -> Session,
    msgs: MsgId -> Msg,
    nodeKeys: Set[NodeId],   // machines whose key is accepted
    // machines
    nodes: NodeId -> Node,
    convs: ConvId -> Conv,
    // ghost
    subs: List[Submission],
    consoleCodes: int,       // codes ever made on the host
    consoleKeys: int,        // passkeys ever enrolled with them
    sentFresh: Set[MsgId],   // accepted from a live session that was verified just now
    approvedOk: bool,        // no passkey was ever approved by a stale or signed-out browser
    handedOk: bool,          // no message was ever handed out that should not have been
    compromised: bool,       // the server itself is in the hands of an attacker
  }

  pure val NODES: Set[NodeId] = Set("pyramid", "desk")
  pure val CONVS: Set[ConvId] = Set("pyramid/codex", "pyramid/claude", "desk/codex")
  pure val NODE_OF: ConvId -> NodeId =
    Map("pyramid/codex" -> "pyramid", "pyramid/claude" -> "pyramid", "desk/codex" -> "desk")
  pure val TERMINAL: Set[ConvId] = Set("pyramid/claude") // reached through tmux, the others through an API
  pure val KEYS: Set[KeyId] = Set(1, 2)
  pure val SESSIONS: Set[SessionId] = Set(1, 2)
  pure val MSGS: Set[MsgId] = Set(1, 2, 3)

  pure val CONSOLE: KeyId = 0
  pure val DRAFT: MsgId = 0
  pure val NONE: int = -1

  // Abstract ticks: 10 min / 5 min / 60 s / 10 s.
  pure val CODE_LIFE: int = 1
  pure val VERIFY_WINDOW: int = 1
  pure val QUEUE_TTL: int = 1
  pure val NODE_HOLD: int = 1
  pure val MAX_TIME: int = 8

  var s: State

  // ---------------------------------------------------------------------------
  // Initial State: nothing enrolled, machines have not joined
  // ---------------------------------------------------------------------------
  pure val IDLE_NODE: Node = { enabled: false, inbox: Set(), ledger: Set(), reports: Map() }
  pure val EMPTY: State = {
    now: 0,
    code: NONE,
    keys: Map(),
    sessions: Map(),
    msgs: Map(),
    nodeKeys: Set(),
    nodes: NODES.mapBy(_ => IDLE_NODE),
    convs: CONVS.mapBy(_ => { state: "idle", turn: 0, box: [] }),
    subs: [],
    consoleCodes: 0,
    consoleKeys: 0,
    sentFresh: Set(),
    approvedOk: true,
    handedOk: true,
    compromised: false,
  }

  // A shortcut for random runs: one passkey, both machines joined.
  pure val READY: State = { ...EMPTY,
    keys: Map(1 -> { live: true, approvedBy: CONSOLE }),
    nodeKeys: NODES,
    nodes: NODES.mapBy(_ => { ...IDLE_NODE, enabled: true }),
    consoleCodes: 1,
    consoleKeys: 1,
  }

  action init = any { s' = EMPTY, s' = READY }

  // ---------------------------------------------------------------------------
  // Pure rules
  // ---------------------------------------------------------------------------
  pure def sessionOk(st: State, b: SessionId): bool =
    b.in(st.sessions.keys()) and st.sessions.get(b).live

  pure def fresh(st: State, b: SessionId): bool =
    sessionOk(st, b) and st.now - st.sessions.get(b).verifiedAt <= VERIFY_WINDOW

  // Says the same as `fresh`, in other words, for the ghost variables only. Sharing the definition
  // would hide a mistake in it.
  pure def confirmedJustNow(st: State, b: SessionId): bool =
    st.sessions.get(b).live and st.keys.get(st.sessions.get(b).key).live
      and (st.sessions.get(b).verifiedAt).to(st.sessions.get(b).verifiedAt + VERIFY_WINDOW).contains(st.now)

  // Signing out also withdraws what has not left the server yet.
  pure def endSessions(st: State, gone: Set[SessionId]): State = { ...st,
    sessions: st.sessions.keys().mapBy(b =>
      if (b.in(gone)) { ...st.sessions.get(b), live: false } else st.sessions.get(b)),
    msgs: st.msgs.keys().mapBy(i => {
      val m = st.msgs.get(i)
      if (m.session.in(gone) and m.state == "queued") { ...m, state: "cancelled" } else m
    }),
  }

  pure def setNode(st: State, n: NodeId, nd: Node): State = { ...st, nodes: st.nodes.put(n, nd) }
  pure def setConv(st: State, c: ConvId, cv: Conv): State = { ...st, convs: st.convs.put(c, cv) }

  pure def jobDone(nd: Node, j: Job, outcome: str): Node = { ...nd,
    inbox: nd.inbox.exclude(Set(j)), reports: nd.reports.put(j.id, outcome) }

  pure def record(st: State, n: NodeId, j: Job): State = {
    val c = st.convs.get(j.conv)
    { ...st, subs: st.subs.append({
      id: j.id, conv: j.conv, content: j.content, node: n, at: st.now, enabled: st.nodes.get(n).enabled,
      stateBefore: c.state, turnBefore: c.turn, seenTurn: j.seenTurn, boxBefore: c.box }) }
  }

  // What the machine checks by itself, whoever sent the job.
  pure def mayStart(st: State, n: NodeId, j: Job): bool = and {
    st.nodes.get(n).enabled,
    not(j.id.in(st.nodes.get(n).ledger)),
    st.now - j.receivedAt <= NODE_HOLD,
    NODE_OF.get(j.conv) == n,
    st.convs.get(j.conv).turn == j.seenTurn,
  }

  // ---------------------------------------------------------------------------
  // Passkeys and sessions
  // ---------------------------------------------------------------------------

  // 1. Somebody with a shell on the host makes a one-time code.
  action makeCode: bool = s' = { ...s, code: s.now + CODE_LIFE, consoleCodes: s.consoleCodes + 1 }

  // 2. A passkey is enrolled with that code ...
  action enrollWithCode(k: KeyId): bool = all {
    not(k.in(s.keys.keys())),
    s.code != NONE,
    s.now <= s.code,
    s' = { ...s, code: NONE, consoleKeys: s.consoleKeys + 1,
      keys: s.keys.put(k, { live: true, approvedBy: CONSOLE }) },
  }

  // 3. ... or approved by a browser that has just used an enrolled one.
  action enrollApproved(k: KeyId, b: SessionId): bool = all {
    not(k.in(s.keys.keys())),
    fresh(s, b),
    s' = { ...s, approvedOk: s.approvedOk and confirmedJustNow(s, b),
      keys: s.keys.put(k, { live: true, approvedBy: s.sessions.get(b).key }) },
  }

  // 4. Sign in, or confirm again before sending.
  action usePasskey(b: SessionId, k: KeyId): bool = all {
    k.in(s.keys.keys()),
    s.keys.get(k).live,
    b.in(s.sessions.keys()) implies (s.sessions.get(b).live and s.sessions.get(b).key == k),
    s' = { ...s, sessions: s.sessions.put(b, { live: true, key: k, verifiedAt: s.now }) },
  }

  action signOut(b: SessionId): bool = all {
    sessionOk(s, b),
    s' = endSessions(s, Set(b)),
  }

  action revokeKey(k: KeyId): bool = all {
    k.in(s.keys.keys()),
    s' = endSessions(
      { ...s, keys: s.keys.put(k, { ...s.keys.get(k), live: false }) },
      s.sessions.keys().filter(b => s.sessions.get(b).key == k)),
  }

  // ---------------------------------------------------------------------------
  // Server: accept, hand out, learn the outcome
  // ---------------------------------------------------------------------------

  // 5. The browser sends. The same ID again changes nothing, whatever it carries.
  action send(b: SessionId, i: MsgId, c: ConvId, content: int, seen: int): bool = all {
    fresh(s, b),
    if (i.in(s.msgs.keys())) s' = s
    else s' = { ...s,
      msgs: s.msgs.put(i, { conv: c, content: content, seenTurn: seen, session: b,
        acceptedAt: s.now, state: "queued" }),
      sentFresh: if (confirmedJustNow(s, b)) s.sentFresh.union(Set(i)) else s.sentFresh,
    }
  }

  // 6. A machine asks for its messages. Each is handed out once; the answer may get lost.
  action handOut(n: NodeId, i: MsgId, arrives: bool): bool = {
    val m = s.msgs.get(i)
    all {
      n.in(s.nodeKeys),
      m.state == "queued",
      NODE_OF.get(m.conv) == n,
      s.now - m.acceptedAt <= QUEUE_TTL,
      s' = { ...s,
        msgs: s.msgs.put(i, { ...m, state: "handed" }),
        nodes: if (not(arrives)) s.nodes else s.nodes.put(n, { ...s.nodes.get(n),
          inbox: s.nodes.get(n).inbox.union(Set({
            id: i, conv: m.conv, content: m.content, seenTurn: m.seenTurn, receivedAt: s.now, pasted: false })) }),
        handedOk: s.handedOk and n.in(s.nodeKeys) and NODE_OF.get(m.conv) == n
          and sessionOk(s, m.session) and s.now - m.acceptedAt <= QUEUE_TTL,
      },
    }
  }

  // 7. Not picked up in time: never delivered later.
  action expire(i: MsgId): bool = all {
    s.msgs.get(i).state == "queued",
    s.now - s.msgs.get(i).acceptedAt > QUEUE_TTL,
    s' = { ...s, msgs: s.msgs.put(i, { ...s.msgs.get(i), state: "expired" }) },
  }

  // 8. Handed out, but no word back. Shown as unknown; never queued again.
  action giveUp(i: MsgId): bool = all {
    s.msgs.get(i).state == "handed",
    s' = { ...s, msgs: s.msgs.put(i, { ...s.msgs.get(i), state: "unknown" }) },
  }

  // 9. The outcome arrives, possibly late.
  action report(n: NodeId, i: MsgId): bool = all {
    n.in(s.nodeKeys),
    i.in(s.nodes.get(n).reports.keys()),
    i.in(s.msgs.keys()),
    s.msgs.get(i).state.in(Set("handed", "unknown")),
    NODE_OF.get(s.msgs.get(i).conv) == n,
    s' = { ...s, msgs: s.msgs.put(i, { ...s.msgs.get(i), state: s.nodes.get(n).reports.get(i) }) },
  }

  action joinNode(n: NodeId): bool =
    s' = { ...s, nodeKeys: s.nodeKeys.union(Set(n)), nodes: s.nodes.put(n, { ...s.nodes.get(n), enabled: true }) }
  // Removing a machine takes back what still waits for it.
  action revokeNode(n: NodeId): bool = s' = { ...s, nodeKeys: s.nodeKeys.exclude(Set(n)),
    msgs: s.msgs.keys().mapBy(i => {
      val m = s.msgs.get(i)
      if (NODE_OF.get(m.conv) == n and m.state == "queued") { ...m, state: "cancelled" } else m
    }),
  }

  // ---------------------------------------------------------------------------
  // Machine
  // ---------------------------------------------------------------------------

  // 10. An API can start or extend a turn in one step, and knows which turn it talks to.
  action submitApi(n: NodeId, j: Job): bool = {
    val c = s.convs.get(j.conv)
    all {
      not(j.conv.in(TERMINAL)),
      mayStart(s, n, j),
      c.state.in(Set("idle", "active")),
      s' = setConv(
        setNode(record(s, n, j), n, jobDone(
          { ...s.nodes.get(n), ledger: s.nodes.get(n).ledger.union(Set(j.id)) }, j, "submitted")),
        j.conv,
        if (c.state == "idle") { ...c, state: "active", turn: c.turn + 1 } else c),
    }
  }

  // 11. A terminal needs two steps. First the text, only into an empty input line ...
  action paste(n: NodeId, j: Job): bool = {
    val c = s.convs.get(j.conv)
    val nd = s.nodes.get(n)
    all {
      j.conv.in(TERMINAL),
      not(j.pasted),
      mayStart(s, n, j),
      c.state == "idle",
      c.box == [],
      s' = setConv(
        setNode(s, n, { ...nd, ledger: nd.ledger.union(Set(j.id)),
          inbox: nd.inbox.exclude(Set(j)).union(Set({ ...j, pasted: true })) }),
        j.conv, { ...c, box: c.box.append(j.id) }),
    }
  }

  // `enabled` and `turn` are already implied by the rest; they stay as a second line of defence.
  // 12. ... then the key that sends, after looking again. It is not Enter: where a permission is
  // asked, and in a shell, it means nothing.
  action pressSend(n: NodeId, j: Job): bool = {
    val c = s.convs.get(j.conv)
    all {
      j.pasted,
      s.nodes.get(n).enabled,
      s.now - j.receivedAt <= NODE_HOLD,
      c.state == "idle",
      c.turn == j.seenTurn,
      c.box == [j.id],
      s' = setConv(
        setNode(record(s, n, j), n, jobDone(s.nodes.get(n), j, "submitted")),
        j.conv, { state: "active", turn: c.turn + 1, box: [] }),
    }
  }

  // The app was faster than the key. Nothing comes of it, and nobody can tell from outside.
  action pressInVain(n: NodeId, j: Job): bool = all {
    j.pasted,
    s.nodes.get(n).enabled,
    s.convs.get(j.conv).state != "idle",
    s' = setNode(s, n, jobDone(s.nodes.get(n), j, "unknown")),
  }

  // 13. Any reason not to go on. Pasted text stays where it is, and the sender is told so.
  action refuse(n: NodeId, j: Job): bool =
    s' = setNode(s, n, jobDone(s.nodes.get(n), j, if (j.pasted) "left" else "refused"))

  // 14. Switched off on the machine: works without the server.
  action disable(n: NodeId): bool = {
    val nd = s.nodes.get(n)
    s' = setNode(s, n, { ...nd, enabled: false, inbox: Set(),
      reports: nd.inbox.fold(nd.reports, (acc, j) => acc.put(j.id, if (j.pasted) "left" else "refused")) })
  }

  // 15. The agent dies at any point. Only the ledger survives.
  action crash(n: NodeId): bool =
    s' = setNode(s, n, { ...s.nodes.get(n), inbox: Set(), reports: Map() })

  // ---------------------------------------------------------------------------
  // The world: the human at the terminal, the app, time, and an attacker
  // ---------------------------------------------------------------------------
  action world(c: ConvId): bool = {
    val cv = s.convs.get(c)
    any {
      all { cv.state == "idle", cv.turn < 4, s' = setConv(s, c, { state: "active", turn: cv.turn + 1, box: [] }) },
      all { cv.state == "idle", cv.box.length() < 2, c.in(TERMINAL),
            s' = setConv(s, c, { ...cv, box: cv.box.append(DRAFT) }) },
      all { cv.state == "idle", cv.box != [], s' = setConv(s, c, { ...cv, box: [] }) },
      all { cv.state == "active", s' = setConv(s, c, { ...cv, state: "blocked" }) },
      all { cv.state == "blocked", s' = setConv(s, c, { ...cv, state: "active" }) },
      all { cv.state == "active", s' = setConv(s, c, { ...cv, state: "idle" }) },
      all { cv.state != "gone", s' = setConv(s, c, { ...cv, state: "gone" }) },
      all { cv.state == "gone", cv.turn < 4, s' = setConv(s, c, { state: "idle", turn: cv.turn + 1, box: [] }) },
    }
  }

  action tick: bool = all { s.now < MAX_TIME, s' = { ...s, now: s.now + 1 } }

  // 16. Whoever owns the server can hand any machine any job, as often as they like.
  action forge(n: NodeId, i: MsgId, c: ConvId, seen: int): bool =
    s' = { ...setNode(s, n, { ...s.nodes.get(n), inbox: s.nodes.get(n).inbox.union(Set({
      id: i, conv: c, content: 1, seenTurn: seen, receivedAt: s.now, pasted: false })) }), compromised: true }

  // ---------------------------------------------------------------------------
  // Next-State Relation
  // ---------------------------------------------------------------------------
  action onJob(n: NodeId): bool = all {
    s.nodes.get(n).inbox != Set(),
    nondet j = oneOf(s.nodes.get(n).inbox)
    any { submitApi(n, j), paste(n, j), pressSend(n, j), pressInVain(n, j), refuse(n, j) },
  }

  action onMessage(n: NodeId): bool = all {
    s.msgs.keys() != Set(),
    nondet i = oneOf(s.msgs.keys())
    nondet arrives = oneOf(Set(true, true, false))
    any { handOut(n, i, arrives), expire(i), giveUp(i), report(n, i) },
  }

  action account: bool = {
    nondet b = oneOf(SESSIONS)
    nondet k = oneOf(KEYS)
    any { makeCode, enrollWithCode(k), enrollApproved(k, b), usePasskey(b, k), signOut(b), revokeKey(k) }
  }

  // Everything but the attacker.
  action honest = {
    nondet n = oneOf(NODES)
    nondet b = oneOf(SESSIONS)
    nondet i = oneOf(MSGS)
    nondet c = oneOf(CONVS)
    nondet content = oneOf(Set(1, 2))
    nondet lag = oneOf(Set(0, 1))
    any {
      account,
      usePasskey(b, 1),
      send(b, i, c, content, s.convs.get(c).turn),
      send(b, i, c, content, s.convs.get(c).turn - lag),
      onMessage(n),
      onMessage(n),
      onJob(n),
      onJob(n),
      any { joinNode(n), revokeNode(n), disable(n), crash(n) },
      world(c),
      tick,
    }
  }

  action step = {
    nondet n = oneOf(NODES)
    nondet i = oneOf(MSGS)
    nondet c = oneOf(CONVS)
    any { honest, honest, honest, honest, honest, honest, forge(n, i, c, s.convs.get(c).turn) }
  }

  // Only what happens around a reply, so that random runs reach the rare interleavings.
  // Use with --init=initReady --step=focused.
  action initReady = s' = { ...READY, sessions: Map(1 -> { live: true, key: 1, verifiedAt: 0 }) }
  action focused = {
    nondet n = oneOf(NODES)
    nondet i = oneOf(MSGS)
    nondet c = oneOf(CONVS)
    nondet content = oneOf(Set(1, 2))
    any {
      usePasskey(1, 1),
      send(1, i, c, content, s.convs.get(c).turn),
      send(1, i, "pyramid/claude", content, s.convs.get("pyramid/claude").turn),
      onMessage("pyramid"),
      onMessage(n),
      onJob("pyramid"),
      onJob("pyramid"),
      onJob(n),
      world("pyramid/claude"),
      world(c),
      any { crash(n), disable(n), joinNode(n), revokeNode(n), signOut(1), revokeKey(1) },
      tick,
    }
  }

  // ---------------------------------------------------------------------------
  // Safety Invariants
  // ---------------------------------------------------------------------------
  val submitted: Set[MsgId] = s.subs.foldl(Set(), (acc, x) => acc.union(Set(x.id)))
  def everySub(p: Submission => bool): bool = s.subs.foldl(true, (acc, x) => acc and p(x))

  // --- Hold even when the server belongs to an attacker ---

  // INV-1: One message is carried out at most once, on one machine.
  val atMostOncePerNode: bool =
    s.subs.indices().forall(a => s.subs.indices().forall(b =>
      (s.subs[a].id == s.subs[b].id and s.subs[a].node == s.subs[b].node) implies a == b))

  // INV-2: A machine only touches its own conversations.
  val onlyOwnConversations: bool = everySub(x => NODE_OF.get(x.conv) == x.node)

  // INV-3: A machine that was switched off does nothing.
  val disabledNodeIsSilent: bool = everySub(x => x.enabled)

  // INV-4: A reply is never taken for the answer to a permission dialog, nor for a shell command.
  val neverAnswersDialogOrShell: bool = everySub(x => x.stateBefore.in(Set("idle", "active")))

  // INV-5: Keys are pressed in a terminal only while it waits for input.
  val terminalOnlyWhenIdle: bool =
    everySub(x => x.conv.in(TERMINAL) implies x.stateBefore == "idle")

  // INV-6: Exactly the message is sent, not mixed with a draft or an older text.
  val exactlyTheMessage: bool =
    everySub(x => x.conv.in(TERMINAL) implies x.boxBefore == [x.id])

  // INV-7: Nothing is ever added to what the human is typing.
  val draftIsLeftAlone: bool = TERMINAL.forall(c => {
    val typed = s.convs.get(c).box
    typed.length() > 0 and typed[0] == DRAFT implies typed.indices().forall(x => typed[x] == DRAFT)
  })

  // INV-8: The reply belongs to what its sender saw.
  val replyMatchesWhatWasSeen: bool = everySub(x => x.turnBefore == x.seenTurn)

  // --- Hold as long as the server is honest ---

  // INV-9: Nothing happens without a passkey used just before.
  val onlyVerifiedSender: bool = s.compromised or submitted.subseteq(s.sentFresh)

  // INV-10: Only to the right machine, in time, and not after signing out or revoking.
  val handedOutProperly: bool = s.handedOk

  // INV-11: The message that was accepted is the one that is carried out, in the same conversation.
  val sameMessageSameConversation: bool = s.compromised or
    everySub(x => x.id.in(s.msgs.keys()) and s.msgs.get(x.id).conv == x.conv
      and s.msgs.get(x.id).content == x.content)

  // INV-12: An old message is never carried out when a machine comes back.
  val neverLate: bool = s.compromised or
    everySub(x => x.at - s.msgs.get(x.id).acceptedAt <= QUEUE_TTL + NODE_HOLD)

  // INV-13: What the screen says is true. "unknown" is the only state that promises nothing.
  val shownOutcomeIsTrue: bool = s.compromised or
    s.msgs.keys().forall(i => {
      val st = s.msgs.get(i).state
      and {
        st == "submitted" implies i.in(submitted),
        st.in(Set("queued", "refused", "left", "expired", "cancelled")) implies not(i.in(submitted)),
      }
    })

  // --- Passkeys ---

  // INV-14: Each console code enrolls one passkey at most.
  val codeWorksOnce: bool = s.consoleKeys <= s.consoleCodes

  // INV-15: Every passkey goes back to the host itself.
  val everyPasskeyApproved: bool = s.approvedOk and
    s.keys.keys().forall(k => {
      val by = s.keys.get(k).approvedBy
      by == CONSOLE or (by != k and by.in(s.keys.keys()))
    })

  // INV-16: A revoked passkey leaves no browser signed in and nothing waiting.
  val revokedKeyIsPowerless: bool =
    s.sessions.keys().forall(b =>
      not(s.keys.get(s.sessions.get(b).key).live) implies and {
        not(s.sessions.get(b).live),
        s.msgs.keys().forall(i => s.msgs.get(i).session == b implies s.msgs.get(i).state != "queued"),
      })

  val allInvariants: bool = all {
    atMostOncePerNode,
    onlyOwnConversations,
    disabledNodeIsSilent,
    neverAnswersDialogOrShell,
    terminalOnlyWhenIdle,
    exactlyTheMessage,
    draftIsLeftAlone,
    replyMatchesWhatWasSeen,
    onlyVerifiedSender,
    handedOutProperly,
    sameMessageSameConversation,
    neverLate,
    shownOutcomeIsTrue,
    codeWorksOnce,
    everyPasskeyApproved,
    revokedKeyIsPowerless,
  }

  // Reachable on purpose: random runs must get here often, or the invariants say little.
  val sawApiSubmit: bool = s.subs.select(x => not(x.conv.in(TERMINAL))).length() > 0
  val sawTerminalSubmit: bool = s.subs.select(x => x.conv.in(TERMINAL)).length() > 0
  val sawLeft: bool = s.msgs.keys().exists(i => s.msgs.get(i).state == "left")
  val sawUnknownButDone: bool = s.msgs.keys().exists(i => s.msgs.get(i).state == "unknown" and i.in(submitted))
  val sawForgedSubmit: bool = s.compromised and s.subs.length() > 0

  // ---------------------------------------------------------------------------
  // Executable Scenario Tests (quint test)
  // ---------------------------------------------------------------------------
  pure val P: NodeId = "pyramid"
  pure val CX: ConvId = "pyramid/codex"
  pure val CC: ConvId = "pyramid/claude"
  pure def job(i: MsgId, c: ConvId, at: int): Job =
    { id: i, conv: c, content: 1, seenTurn: 0, receivedAt: at, pasted: false }
  pure def pasted(i: MsgId, c: ConvId, at: int): Job = { ...job(i, c, at), pasted: true }
  action ready: bool = s' = READY
  action convIs(c: ConvId, cv: Conv): bool = s' = setConv(s, c, cv)

  run replyReachesCodexTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CX, 1, 0))
      .then(handOut(P, 1, true))
      .then(submitApi(P, job(1, CX, 0)))
      .then(report(P, 1))
      .expect(s.msgs.get(1).state == "submitted" and s.convs.get(CX).state == "active" and allInvariants)

  run replyReachesTerminalTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CC, 1, 0))
      .then(handOut(P, 1, true))
      .then(paste(P, job(1, CC, 0)))
      .then(pressSend(P, pasted(1, CC, 0)))
      .then(report(P, 1))
      .expect(s.msgs.get(1).state == "submitted" and allInvariants)

  run oldConfirmationIsNotEnoughTest =
    ready.then(usePasskey(1, 1)).then(tick).then(tick).then(send(1, 1, CX, 1, 0)).fail()

  run strangerCannotEnrollTest = init.then(enrollWithCode(2)).fail()

  run codeWorksOnceTest =
    ready.then(makeCode).then(enrollWithCode(2)).then(enrollWithCode(3)).fail()

  run dialogBetweenPasteAndKeyTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CC, 1, 0))
      .then(handOut(P, 1, true))
      .then(paste(P, job(1, CC, 0)))
      // The human at the terminal was faster, and the app now asks for permission.
      .then(convIs(CC, { state: "blocked", turn: 1, box: [] }))
      .then(pressSend(P, pasted(1, CC, 0)))
      .fail()

  run keyOnDialogDoesNothingTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CC, 1, 0))
      .then(handOut(P, 1, true))
      .then(paste(P, job(1, CC, 0)))
      .then(convIs(CC, { state: "blocked", turn: 1, box: [] }))
      .then(pressInVain(P, pasted(1, CC, 0)))
      .then(report(P, 1))
      .expect(s.msgs.get(1).state == "unknown" and s.subs == [] and allInvariants)

  run draftIsNeverSentAlongTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CC, 1, 0))
      .then(handOut(P, 1, true))
      .then(convIs(CC, { state: "idle", turn: 0, box: [DRAFT] }))
      .then(paste(P, job(1, CC, 0)))
      .fail()

  run movedOnConversationRefusesTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CX, 1, 0))
      .then(handOut(P, 1, true))
      .then(convIs(CX, { state: "idle", turn: 1, box: [] }))
      .then(submitApi(P, job(1, CX, 0)))
      .fail()

  run offlineMachineGetsNothingOldTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CX, 1, 0))
      .then(tick)
      .then(tick)
      .then(handOut(P, 1, true))
      .fail()

  run crashAfterSubmitIsUnknownTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CX, 1, 0))
      .then(handOut(P, 1, true))
      .then(submitApi(P, job(1, CX, 0)))
      .then(crash(P))
      .then(giveUp(1))
      .expect(s.msgs.get(1).state == "unknown" and sawUnknownButDone and allInvariants)

  run stolenServerCannotRepeatTest =
    ready
      .then(forge(P, 1, CX, 0))
      .then(submitApi(P, job(1, CX, 0)))
      .then(forge(P, 1, CX, 1))
      .then(submitApi(P, { ...job(1, CX, 0), seenTurn: 1 }))
      .fail()

  run switchedOffMachineIgnoresStolenServerTest =
    ready
      .then(disable(P))
      .then(forge(P, 1, CX, 0))
      .then(submitApi(P, job(1, CX, 0)))
      .fail()

  run signingOutWithdrawsTest =
    ready
      .then(usePasskey(1, 1))
      .then(send(1, 1, CX, 1, 0))
      .then(revokeKey(1))
      .expect(s.msgs.get(1).state == "cancelled" and allInvariants)
      .then(handOut(P, 1, true))
      .fail()
}
