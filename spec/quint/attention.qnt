// -*- mode: Bluespec; -*-
// Formal Specification: Human-Attention Aggregation and Notification Delivery
// Corresponds to: docs/spec/06-attention.md

module attention {
  // ---------------------------------------------------------------------------
  // Types & Domain Constants
  // ---------------------------------------------------------------------------
  type SourceId = str
  type Principal = str
  type Kind = str       // "running" | "blocked" | "failed" | "done" | "info" | "closed"
  type ItemId = int
  type EventKey = { principal: Principal, id: int }
  type DeliveryKey = { item: ItemId, step: str } // step: "push" | "repush" | "clear"

  type Source = { state: Kind, stateAt: int }

  type Event = { source: SourceId, kind: Kind, at: int, receivedAt: int, result: str }

  type Item = {
    source: SourceId,
    event: EventKey,
    kind: Kind,
    openedAt: int,
    waitingSince: int, // inherited when a newer item supersedes this one
    open: bool,
    resolvedAt: int,
    resolution: str,   // "" | "resumed" | "human" | "superseded" | "closed" | "expired"
    resolvedBy: Principal,
  }

  type Delivery = {
    state: str,        // "queued" | "inflight" | "sent" | "failed" | "suppressed"
    attempted: bool,   // at least one HTTP attempt was started
    queuedAt: int,
  }

  // One incoming notification. `clean` is false when the content needs a warning (§4.1).
  type Input = {
    principal: Principal,
    id: int,
    source: SourceId,
    kind: Kind,
    at: int,
    clean: bool,
    withinLimits: bool,
  }

  type Core = {
    sources: SourceId -> Source,
    events: EventKey -> Event,
    items: ItemId -> Item,
    nextItem: ItemId,
  }

  pure val SOURCES: Set[SourceId] = Set("win11/codex/a", "device/printer/main")
  pure val OWNER: SourceId -> Principal =
    Map("win11/codex/a" -> "node", "device/printer/main" -> "device:printer")
  pure val SENDERS: Set[Principal] = Set("node", "device:printer")
  pure val HUMAN: Principal = "human"
  pure val SWEEPER: Principal = "sweeper"

  pure val OPENING: Set[Kind] = Set("blocked", "failed", "done")
  pure val KINDS: Set[Kind] = Set("running", "blocked", "failed", "done", "info", "closed")
  pure val EVENT_IDS: Set[int] = 1.to(8)

  // Abstract ticks standing in for 60 s / 30 min / 72 h / 90 days.
  pure val PUSH_AFTER: int = 1
  pure val REPUSH_AFTER: int = 2
  pure val DONE_EXPIRY: int = 3
  pure val RETENTION: int = 4
  pure val MAX_TIME: int = 12

  // ---------------------------------------------------------------------------
  // State Variables
  // ---------------------------------------------------------------------------
  var now: int
  var core: Core
  var deliveries: DeliveryKey -> Delivery

  // Ghost state (verification only; not stored by the implementation)
  var prev: Core                 // core before the latest action
  var lastAct: str               // "init" | "receive" | "human" | "sweep" | "other"
  var lastIn: Input
  var lastResult: str            // "accepted" | "accepted_with_warnings" | "rejected" | ""
  var resolvedIds: Set[ItemId]   // every item that was ever resolved
  var onPhone: Set[ItemId]       // notifications currently shown on the phone
  var lateAttempts: Set[DeliveryKey] // push/repush attempts started on a resolved item

  // ---------------------------------------------------------------------------
  // Pure transition rules (the part internal/store implements in one transaction)
  // ---------------------------------------------------------------------------
  pure def openItemsOf(c: Core, s: SourceId): Set[ItemId] =
    c.items.keys().filter(i => c.items.get(i).open and c.items.get(i).source == s)

  pure def resolveAll(c: Core, ids: Set[ItemId], why: str, by: Principal, t: int): Core =
    { ...c, items: c.items.keys().mapBy(i =>
        if (i.in(ids))
          { ...c.items.get(i), open: false, resolvedAt: t, resolution: why, resolvedBy: by }
        else c.items.get(i)) }

  pure def isDuplicate(c: Core, m: Input): bool =
    { principal: m.principal, id: m.id }.in(c.events.keys())

  // A future timestamp would make every later event look old, so it is clamped.
  pure def effectiveAt(m: Input, t: int): int = if (m.at > t) t else m.at

  pure def isStale(c: Core, m: Input, t: int): bool =
    m.source.in(c.sources.keys()) and effectiveAt(m, t) < c.sources.get(m.source).stateAt

  pure def resultOf(m: Input): str =
    if (not(m.withinLimits) or not(m.kind.in(KINDS)) or m.principal != OWNER.get(m.source)) "rejected"
    else if (m.clean) "accepted"
    else "accepted_with_warnings"

  pure def applyKind(c: Core, m: Input, t: int): Core = {
    val ids = openItemsOf(c, m.source)
    val moved = { ...c, sources: c.sources.put(m.source,
      { state: m.kind, stateAt: effectiveAt(m, t) }) }
    if (m.kind == "running") resolveAll(moved, ids, "resumed", m.principal, t)
    else if (m.kind == "closed") {
      // An unseen result must survive the end of its session.
      val blockedIds = ids.filter(i => c.items.get(i).kind == "blocked")
      resolveAll(moved, blockedIds, "closed", m.principal, t)
    } else {
      val since = ids.fold(t, (acc, i) =>
        if (c.items.get(i).waitingSince < acc) c.items.get(i).waitingSince else acc)
      val cleared = resolveAll(moved, ids, "superseded", m.principal, t)
      { ...cleared,
        nextItem: c.nextItem + 1,
        items: cleared.items.put(c.nextItem, {
          source: m.source,
          event: { principal: m.principal, id: m.id },
          kind: m.kind,
          openedAt: t,
          waitingSince: since,
          open: true,
          resolvedAt: -1,
          resolution: "",
          resolvedBy: "",
        }) }
    }
  }

  pure def ingest(c: Core, m: Input, t: int): Core =
    if (resultOf(m) == "rejected" or isDuplicate(c, m)) c
    else {
      val logged = { ...c, events: c.events.put({ principal: m.principal, id: m.id }, {
        source: m.source, kind: m.kind, at: effectiveAt(m, t), receivedAt: t, result: resultOf(m),
      }) }
      if (m.kind == "info") {
        // First contact through `info`: the source exists, but any dated state change may follow.
        if (m.source.in(c.sources.keys())) logged
        else { ...logged, sources: c.sources.put(m.source, { state: "running", stateAt: -1 }) }
      }
      else if (isStale(c, m, t)) logged
      else applyKind(logged, m, t)
    }

  // ---------------------------------------------------------------------------
  // Initial State
  // ---------------------------------------------------------------------------
  pure val EMPTY: Core = { sources: Map(), events: Map(), items: Map(), nextItem: 1 }
  pure val NO_INPUT: Input = {
    principal: "", id: 0, source: "", kind: "", at: 0, clean: true, withinLimits: true,
  }

  action init = all {
    now' = 0,
    core' = EMPTY,
    deliveries' = Map(),
    prev' = EMPTY,
    lastAct' = "init",
    lastIn' = NO_INPUT,
    lastResult' = "",
    resolvedIds' = Set(),
    onPhone' = Set(),
    lateAttempts' = Set(),
  }

  // ---------------------------------------------------------------------------
  // Transitions
  // ---------------------------------------------------------------------------
  action commitCore(nxt: Core, act: str, m: Input, result: str): bool = all {
    core' = nxt,
    prev' = core,
    lastAct' = act,
    lastIn' = m,
    lastResult' = result,
    resolvedIds' = resolvedIds.union(
      nxt.items.keys().filter(i => not(nxt.items.get(i).open))),
  }

  action commitDelivery(nxt: DeliveryKey -> Delivery): bool = all {
    deliveries' = nxt,
    commitCore(core, "other", NO_INPUT, ""),
    now' = now,
  }

  // 1. A notification arrives through any entrance (notify tool, POST /notify, node agent).
  action receive(m: Input): bool = all {
    commitCore(
      ingest(core, m, now), "receive", m,
      if (resultOf(m) != "rejected" and isDuplicate(core, m))
        core.events.get({ principal: m.principal, id: m.id }).result
      else resultOf(m)),
    now' = now,
    deliveries' = deliveries,
    onPhone' = onPhone,
    lateAttempts' = lateAttempts,
  }

  // 2. The human marks an item as resolved in the Web UI.
  action humanResolve(i: ItemId): bool = all {
    i.in(core.items.keys()),
    core.items.get(i).open,
    commitCore(resolveAll(core, Set(i), "human", HUMAN, now), "human", NO_INPUT, ""),
    now' = now,
    deliveries' = deliveries,
    onPhone' = onPhone,
    lateAttempts' = lateAttempts,
  }

  // 3. Expiry of old results and retention of history.
  action sweep: bool = {
    val expired = core.items.keys().filter(i => {
      val it = core.items.get(i)
      it.open and it.kind == "done" and now - it.openedAt >= DONE_EXPIRY
    })
    val c1 = resolveAll(core, expired, "expired", SWEEPER, now)
    val keptItems = c1.items.keys().filter(i =>
      c1.items.get(i).open or now - c1.items.get(i).resolvedAt < RETENTION)
    val keptEvents = c1.events.keys().filter(k =>
      now - c1.events.get(k).receivedAt < RETENTION
        or keptItems.exists(i => c1.items.get(i).event == k))
    all {
      core' = { ...c1,
        items: keptItems.mapBy(i => c1.items.get(i)),
        events: keptEvents.mapBy(k => c1.events.get(k)) },
      prev' = core,
      lastAct' = "sweep",
      lastIn' = NO_INPUT,
      lastResult' = "",
      resolvedIds' = resolvedIds.union(expired),
      deliveries' = deliveries.keys().filter(k => k.item.in(keptItems)).mapBy(k => deliveries.get(k)),
      onPhone' = onPhone,
      lateAttempts' = lateAttempts,
      now' = now,
    }
  }

  action tick: bool = all {
    now < MAX_TIME,
    now' = now + 1,
    deliveries' = deliveries,
    commitCore(core, "other", NO_INPUT, ""),
    onPhone' = onPhone,
    lateAttempts' = lateAttempts,
  }

  // --- Delivery worker ---
  def isOpen(i: ItemId): bool = i.in(core.items.keys()) and core.items.get(i).open
  def pushSteps(i: ItemId): Set[DeliveryKey] =
    Set({ item: i, step: "push" }, { item: i, step: "repush" }).filter(k => k.in(deliveries.keys()))

  // 4. Queue the first push once the grace period is over. Over budget -> suppressed, still listed.
  action queuePush(i: ItemId, withinBudget: bool): bool = {
    val k = { item: i, step: "push" }
    all {
      isOpen(i),
      not(k.in(deliveries.keys())),
      now - core.items.get(i).waitingSince >= PUSH_AFTER,
      commitDelivery(deliveries.put(k, {
        state: if (withinBudget) "queued" else "suppressed", attempted: false, queuedAt: now })),
      onPhone' = onPhone,
      lateAttempts' = lateAttempts,
    }
  }

  // 5. One stronger reminder, counted from the first push.
  action queueRepush(i: ItemId): bool = {
    val k = { item: i, step: "repush" }
    val p = { item: i, step: "push" }
    all {
      isOpen(i),
      core.items.get(i).kind == "blocked",
      p.in(deliveries.keys()),
      not(k.in(deliveries.keys())),
      not(deliveries.get(p).state.in(Set("queued", "inflight"))),
      now - deliveries.get(p).queuedAt >= REPUSH_AFTER,
      commitDelivery(deliveries.put(k, { state: "queued", attempted: false, queuedAt: now })),
      onPhone' = onPhone,
      lateAttempts' = lateAttempts,
    }
  }

  // 6. A resolved item that may have reached the phone gets a clear, after its pushes settle.
  action queueClear(i: ItemId): bool = {
    val k = { item: i, step: "clear" }
    all {
      not(isOpen(i)),
      not(k.in(deliveries.keys())),
      pushSteps(i).exists(p => deliveries.get(p).attempted),
      pushSteps(i).forall(p => not(deliveries.get(p).state.in(Set("queued", "inflight")))),
      commitDelivery(deliveries.put(k, { state: "queued", attempted: false, queuedAt: now })),
      onPhone' = onPhone,
      lateAttempts' = lateAttempts,
    }
  }

  // 7. Start an HTTP attempt. The worker re-checks the item right before sending.
  action startAttempt(k: DeliveryKey): bool = all {
    deliveries.get(k).state == "queued",
    k.step == "clear" or isOpen(k.item),
    commitDelivery(deliveries.put(k, { ...deliveries.get(k), state: "inflight", attempted: true })),
    lateAttempts' = if (k.step != "clear" and not(isOpen(k.item))) lateAttempts.union(Set(k)) else lateAttempts,
    onPhone' = onPhone,
  }

  // 8. Drop a queued push whose item was resolved meanwhile.
  action cancelQueued(k: DeliveryKey): bool = all {
    deliveries.get(k).state == "queued",
    k.step != "clear",
    not(isOpen(k.item)),
    commitDelivery(deliveries.put(k, { ...deliveries.get(k), state: "suppressed" })),
    onPhone' = onPhone,
    lateAttempts' = lateAttempts,
  }

  // 9. An attempt ends. `reached` is what really happened; the gateway only sees `outcome`.
  //    "queued" covers both a retry and a gateway crash in the middle of the request.
  action finishAttempt(k: DeliveryKey, outcome: str, reached: bool): bool = all {
    deliveries.get(k).state == "inflight",
    outcome == "sent" implies reached,
    commitDelivery(deliveries.put(k, { ...deliveries.get(k), state: outcome })),
    onPhone' =
      if (not(reached)) onPhone
      else if (k.step == "clear") onPhone.exclude(Set(k.item))
      else onPhone.union(Set(k.item)),
    lateAttempts' = lateAttempts,
  }

  // ---------------------------------------------------------------------------
  // Next-State Relation
  // ---------------------------------------------------------------------------
  action step = any {
    nondet p = oneOf(SENDERS)
    nondet id = oneOf(EVENT_IDS)
    nondet s = oneOf(SOURCES)
    nondet k = oneOf(KINDS.union(Set("unknown")))
    nondet drift = oneOf(Set(-2, -1, 0, 1, 2))
    nondet clean = oneOf(Set(true, false))
    nondet within = oneOf(Set(true, false))
    receive({ principal: p, id: id, source: s, kind: k, at: now + drift, clean: clean, withinLimits: within }),

    // Well-formed traffic, so that random runs reach deep states often enough.
    nondet id = oneOf(EVENT_IDS)
    nondet s = oneOf(SOURCES)
    nondet k = oneOf(KINDS)
    receive({ principal: OWNER.get(s), id: id, source: s, kind: k, at: now, clean: true, withinLimits: true }),

    all {
      core.items.keys().size() > 0,
      nondet i = oneOf(core.items.keys())
      nondet budget = oneOf(Set(true, false))
      any { humanResolve(i), queuePush(i, budget), queueRepush(i), queueClear(i) },
    },

    all {
      deliveries.keys().size() > 0,
      nondet k = oneOf(deliveries.keys())
      nondet outcome = oneOf(Set("sent", "failed", "queued"))
      nondet reached = oneOf(Set(true, false))
      any { startAttempt(k), cancelQueued(k), finishAttempt(k, outcome, reached) },
    },

    sweep,
    tick,
  }

  // ---------------------------------------------------------------------------
  // Safety Invariants
  // ---------------------------------------------------------------------------

  // INV-1: One source never shows two unresolved items.
  val atMostOneOpenItemPerSource: bool =
    SOURCES.forall(s => openItemsOf(core, s).size() <= 1)

  // INV-2: A source that is working again is not waiting for the human.
  val runningSourceHasNoOpenItem: bool =
    core.sources.keys().forall(s =>
      core.sources.get(s).state == "running" implies openItemsOf(core, s).size() == 0)

  val lastAccepted: bool = lastAct == "receive" and lastResult != "rejected"

  // INV-3: An event older than the current state is logged but changes nothing else.
  val staleEventNeverChangesState: bool =
    (lastAccepted and lastIn.source.in(prev.sources.keys())
      and lastIn.at < prev.sources.get(lastIn.source).stateAt)
    implies (core.sources == prev.sources and core.items == prev.items)

  // INV-4: Re-sending the same event changes nothing and returns the first result.
  val duplicateEventIsIdempotent: bool = {
    val k = { principal: lastIn.principal, id: lastIn.id }
    (lastAccepted and k.in(prev.events.keys()))
      implies (core == prev and lastResult == prev.events.get(k).result)
  }

  // INV-5: Progress reports never open or resolve an item.
  val infoNeverTouchesItems: bool =
    (lastAct == "receive" and lastIn.kind == "info") implies core.items == prev.items

  // INV-6: Closing a session never hides a failure or a result nobody has seen.
  val closeKeepsUnseenResult: bool =
    (lastAct == "receive" and lastIn.kind == "closed") implies
      prev.items.keys().forall(i =>
        prev.items.get(i).kind.in(Set("failed", "done")) implies core.items.get(i) == prev.items.get(i))

  // INV-7: No push attempt is ever started for a resolved item.
  val resolvedItemNeverPushed: bool = lateAttempts == Set()

  // INV-8: Only the human, the source's owner, or expiry of `done` resolves an item.
  val onlyOwnerOrHumanResolves: bool =
    core.items.keys().forall(i => {
      val it = core.items.get(i)
      not(it.open) implies or {
        it.resolution == "human" and it.resolvedBy == HUMAN,
        it.resolution.in(Set("resumed", "superseded", "closed")) and it.resolvedBy == OWNER.get(it.source),
        it.resolution == "expired" and it.resolvedBy == SWEEPER and it.kind == "done",
      }
    })

  // INV-9: Bad content alone never causes rejection.
  val identifiableNeverRejected: bool =
    (lastAct == "receive" and lastIn.withinLimits and lastIn.kind.in(KINDS)
      and lastIn.principal == OWNER.get(lastIn.source))
    implies lastResult != "rejected"

  // INV-10: An item leaves the list only by being resolved, and its event stays readable.
  val unresolvedNeverSilentlyLost: bool = and {
    1.to(core.nextItem - 1).forall(i => isOpen(i) or i.in(resolvedIds)),
    core.items.keys().forall(i => core.items.get(i).event.in(core.events.keys())),
  }

  // INV-11: Repeating a request must not restart the grace period (or the push never fires).
  val supersedeKeepsWaitingClock: bool =
    SOURCES.forall(s =>
      openItemsOf(prev, s).forall(i => openItemsOf(core, s).forall(j =>
        core.items.get(j).waitingSince == prev.items.get(i).waitingSince)))

  // INV-12: A wrong clock can never push a source's state into the future.
  val stateNeverFromFuture: bool =
    core.sources.keys().forall(s => core.sources.get(s).stateAt <= now)

  // INV-13: Once a clear was delivered, the notification does not come back.
  val clearedStaysCleared: bool =
    deliveries.keys().forall(k =>
      (k.step == "clear" and deliveries.get(k).state == "sent") implies not(k.item.in(onPhone)))

  // INV-14: Anything on the phone is known to have been attempted, so it can be cleared.
  val phoneAlwaysClearable: bool =
    onPhone.forall(i => i.in(core.items.keys()) implies
      pushSteps(i).exists(p => deliveries.get(p).attempted))

  val allInvariants: bool = all {
    atMostOneOpenItemPerSource,
    runningSourceHasNoOpenItem,
    staleEventNeverChangesState,
    duplicateEventIsIdempotent,
    infoNeverTouchesItems,
    closeKeepsUnseenResult,
    resolvedItemNeverPushed,
    onlyOwnerOrHumanResolves,
    identifiableNeverRejected,
    unresolvedNeverSilentlyLost,
    supersedeKeepsWaitingClock,
    stateNeverFromFuture,
    clearedStaysCleared,
    phoneAlwaysClearable,
  }

  // ---------------------------------------------------------------------------
  // Executable Scenario Tests (quint test)
  // ---------------------------------------------------------------------------
  pure val A: SourceId = "win11/codex/a"
  pure val PUSH1: DeliveryKey = { item: 1, step: "push" }
  pure val CLEAR1: DeliveryKey = { item: 1, step: "clear" }
  pure def msg(id: int, kind: Kind, at: int): Input =
    { principal: "node", id: id, source: A, kind: kind, at: at, clean: true, withinLimits: true }

  run answeredInTimeNeverRingsTest =
    init
      .then(receive(msg(1, "blocked", 0)))
      .expect(isOpen(1))
      .then(receive(msg(2, "running", 0)))
      .expect(not(isOpen(1)) and allInvariants)
      .then(tick)
      .then(queuePush(1, true))
      .fail()

  run resolveWhileSendingIsClearedTest =
    init
      .then(receive(msg(1, "blocked", 0)))
      .then(tick)
      .then(queuePush(1, true))
      .then(startAttempt(PUSH1))
      .then(humanResolve(1))
      // The push still reaches the phone, after the item was resolved.
      .then(finishAttempt(PUSH1, "sent", true))
      .expect(onPhone == Set(1) and allInvariants)
      .then(queueClear(1))
      .then(startAttempt(CLEAR1))
      .then(finishAttempt(CLEAR1, "sent", true))
      .expect(onPhone == Set() and allInvariants)

  run crashDuringPushStillClearsTest =
    init
      .then(receive(msg(1, "blocked", 0)))
      .then(tick)
      .then(queuePush(1, true))
      .then(startAttempt(PUSH1))
      // Delivered, but the gateway died before recording it.
      .then(finishAttempt(PUSH1, "queued", true))
      .then(humanResolve(1))
      .then(cancelQueued(PUSH1))
      .then(queueClear(1))
      .expect(CLEAR1.in(deliveries.keys()) and allInvariants)

  run repeatedRequestStillRingsTest =
    init
      .then(receive(msg(1, "blocked", 0)))
      .then(tick)
      .then(receive(msg(2, "blocked", 1)))
      .expect(not(isOpen(1)) and isOpen(2))
      .then(queuePush(2, true))
      .expect(allInvariants)

  run closedSessionKeepsResultTest =
    init
      .then(receive(msg(1, "done", 0)))
      .then(receive(msg(2, "closed", 0)))
      .expect(isOpen(1) and core.sources.get(A).state == "closed" and allInvariants)

  run lateAndDuplicateEventsTest =
    init
      .then(tick)
      .then(receive(msg(1, "blocked", 1)))
      .then(receive(msg(2, "running", 0)))
      .expect(isOpen(1) and core.events.keys().size() == 2)
      .then(receive(msg(1, "blocked", 1)))
      .expect(isOpen(1) and core.nextItem == 2 and allInvariants)

  run fastClockDoesNotHideResumeTest =
    init
      .then(receive(msg(1, "blocked", 2)))
      .then(receive(msg(2, "running", 0)))
      .expect(not(isOpen(1)) and allInvariants)

  run firstContactByInfoTest =
    init
      .then(receive(msg(1, "info", 0)))
      .expect(core.sources.get(A).state == "running" and core.items.keys().size() == 0)
      .then(receive(msg(2, "blocked", -1)))
      .expect(isOpen(1) and allInvariants)

  run foreignSenderCannotResolveTest =
    init
      .then(receive(msg(1, "blocked", 0)))
      .then(receive({ ...msg(2, "running", 0), principal: "device:printer" }))
      .expect(isOpen(1) and lastResult == "rejected" and allInvariants)
}
