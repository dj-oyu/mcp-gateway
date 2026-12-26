// -*- mode: Bluespec; -*-
// Formal Specification: Agent Mailbox (letters between AI agents)
// Corresponds to: docs/spec/08-agent-mailbox.md

module mailbox {
  // ---------------------------------------------------------------------------
  // Types & Domain Constants
  // ---------------------------------------------------------------------------
  type Agent = str
  type LetterId = int
  type State = str // "waiting" | "received" | "replied" | "expired" | "cancelled"

  type Letter = {
    sender: Agent,
    recipient: Agent,
    kind: str,         // "request" | "notice"
    conversation: int,
    key: int,          // idempotency key, chosen by the sender
    state: State,
    expiresAt: int,
    leaseUntil: int,   // -1: not leased. A received request without a lease waits for an answer
    returns: int,
    backs: int,        // ghost: how often it came back to the box, over its whole life
    everReceived: bool,
    replies: int,      // ghost: how many replies were accepted
    replyRead: bool,
    questions: int,    // questions the recipient asked, and the sender's answers
    answers: int,
    questionRead: bool,
    answerRead: bool,
  }

  // One entry of the "something is new" log.
  type Event = { to: Agent, name: str, letter: LetterId }

  // Ghost: the last step an agent took, with the letter as it was before the step.
  type Act = { agent: Agent, what: str, letter: LetterId, before: State, at: int }

  pure val AGENTS: Set[Agent] = Set("claude", "muse", "dots", "stranger")
  pure val AT_FIRST: Set[Agent] = Set("claude", "muse", "dots")
  pure val KINDS: Set[str] = Set("request", "notice")
  pure val CONVERSATIONS: Set[int] = Set(1, 2)
  pure val KEYS: Set[int] = Set(1, 2, 3, 4)
  pure val LETTER_IDS: Set[LetterId] = 1.to(8)

  pure val TTL: int = 6
  pure val LEASE: int = 2
  pure val MAX_RETURNS: int = 2
  pure val PER_CONVERSATION: int = 4
  pure val OPEN_PER_PAIR: int = 2

  pure val NO_ACT: Act = { agent: "", what: "none", letter: 0, before: "", at: 0 }

  // ---------------------------------------------------------------------------
  // State
  // ---------------------------------------------------------------------------
  var now: int
  var letters: LetterId -> Letter
  var events: List[Event]
  var stopped: bool
  var registered: Set[Agent] // all of them may write to each other
  var prev: LetterId -> Letter // ghost
  var lastAct: Act             // ghost

  // ---------------------------------------------------------------------------
  // Pure transitions
  // ---------------------------------------------------------------------------
  pure def isOpen(l: Letter): bool =
    l.state == "waiting" or (l.state == "received" and l.kind == "request")
  pure def asks(l: Letter): bool = l.state == "received" and l.kind == "request" and l.leaseUntil == -1
  pure def later(a: int, b: int): int = if (a > b) a else b

  // The state of the A2A task that a request corresponds to.
  pure def task(l: Letter): str =
    if (l.kind != "request") ""
    else if (asks(l)) "INPUT_REQUIRED"
    else if (l.state == "waiting" and not(l.everReceived)) "SUBMITTED"
    else if (isOpen(l)) "WORKING"
    else if (l.state == "replied") "COMPLETED" // or REJECTED or FAILED, as the reply says
    else if (l.state == "cancelled") "CANCELED"
    else "FAILED"

  pure def involves(l: Letter, a: Agent): bool = l.sender == a or l.recipient == a

  // What time alone changes. The implementation applies it before every step that takes a letter.
  pure def settle(l: Letter, t: int): Letter = {
    val leaseOver = l.state == "received" and l.kind == "request" and not(asks(l)) and l.leaseUntil <= t
    val returns = if (leaseOver) l.returns + 1 else l.returns
    if (not(isOpen(l))) l
    else if (t >= l.expiresAt or returns >= MAX_RETURNS)
      { ...l, state: "expired", returns: returns, leaseUntil: -1 }
    else if (leaseOver) { ...l, state: "waiting", returns: returns, backs: l.backs + 1, leaseUntil: -1 }
    else l
  }

  // A letter that came back is new again. The implementation calls this event letter.received too.
  pure def withReturned(evs: List[Event], before: LetterId -> Letter, after: LetterId -> Letter): List[Event] =
    before.keys().fold(evs, (es, id) =>
      if (after.get(id).backs > before.get(id).backs)
        es.append({ to: after.get(id).recipient, name: "letter.returned", letter: id })
      else es)

  // Letters, replies, questions and answers of a conversation, plus the reserved places: a reply for
  // each open request, and an answer for each that waits for one.
  pure def used(ls: LetterId -> Letter, c: int): int =
    ls.keys().fold(0, (n, id) => {
      val l = ls.get(id)
      if (l.conversation != c) n
      else n + 1 + l.questions + l.answers
        + (if (l.state == "replied" or (l.kind == "request" and isOpen(l))) 1 else 0)
        + (if (asks(l)) 1 else 0)
    })

  pure def openBetween(ls: LetterId -> Letter, a: Agent, b: Agent): int =
    ls.keys().filter(id => {
      val l = ls.get(id)
      l.kind == "request" and isOpen(l) and involves(l, a) and involves(l, b)
    }).size()

  pure def maySend(ls: LetterId -> Letter, roster: Set[Agent], from: Agent, dest: Agent, kind: str, c: int): bool = and {
    from != dest,
    Set(from, dest).subseteq(roster),
    used(ls, c) + (if (kind == "request") 2 else 1) <= PER_CONVERSATION,
    kind == "request" implies openBetween(ls, from, dest) < OPEN_PER_PAIR,
  }

  // ---------------------------------------------------------------------------
  // Actions
  // ---------------------------------------------------------------------------
  action init = all {
    now' = 0,
    letters' = Map(),
    events' = [],
    stopped' = false,
    registered' = AT_FIRST,
    prev' = Map(),
    lastAct' = NO_ACT,
  }

  action unchanged(what: str, a: Agent, id: LetterId): bool = all {
    now' = now,
    letters' = letters,
    events' = events,
    stopped' = stopped,
    registered' = registered,
    prev' = letters,
    lastAct' = { agent: a, what: what, letter: id, before: "", at: now },
  }

  // Sending with a key that was used before returns the first letter and changes nothing.
  action send(from: Agent, dest: Agent, kind: str, c: int, key: int): bool = {
    val settled = letters.keys().mapBy(id => settle(letters.get(id), now))
    val same = letters.keys().filter(id => letters.get(id).sender == from and letters.get(id).key == key)
    val id = letters.keys().size() + 1
    if (stopped or same.size() > 0 or not(maySend(settled, registered, from, dest, kind, c)))
      unchanged("refused", from, 0)
    else all {
      LETTER_IDS.contains(id),
      now' = now,
      letters' = settled.put(id, {
        sender: from, recipient: dest, kind: kind, conversation: c, key: key, state: "waiting",
        expiresAt: now + TTL, leaseUntil: -1, returns: 0, backs: 0, everReceived: false, replies: 0, replyRead: false,
        questions: 0, answers: 0, questionRead: true, answerRead: true,
      }),
      events' = events.append({ to: dest, name: "letter.received", letter: id }),
      stopped' = stopped,
      registered' = registered,
      prev' = letters,
      lastAct' = { agent: from, what: "send", letter: id, before: "", at: now },
    }
  }

  action take(a: Agent, id: LetterId): bool = {
    val settled = letters.keys().mapBy(i => settle(letters.get(i), now))
    val l = settled.get(id)
    if (stopped or not(registered.contains(a)) or not(or {
      l.recipient == a and l.state == "waiting",
      l.sender == a and l.state == "replied" and not(l.replyRead),
      l.sender == a and asks(l) and not(l.questionRead),
    })) unchanged("refused", a, id)
    else all {
      now' = now,
      letters' = settled.set(id,
        if (l.state == "replied") { ...l, replyRead: true }
        else if (l.state == "received") { ...l, questionRead: true }
        else { ...l, state: "received", everReceived: true, answerRead: true, leaseUntil: if (l.kind == "request") now + LEASE else -1 }),
      events' = events,
      stopped' = stopped,
      registered' = registered,
      prev' = letters,
      lastAct' = { agent: a, what: "take", letter: id, before: l.state, at: now },
    }
  }

  // The recipient may write on a request that it received, up to the newest answer.
  pure def mayWrite(l: Letter, a: Agent, t: int): bool = and {
    l.recipient == a, l.kind == "request", isOpen(l), l.everReceived, l.answerRead, t < l.expiresAt,
  }

  // A progress note: the recipient keeps the request, and nobody is told.
  action note(a: Agent, id: LetterId): bool = {
    val l = letters.get(id)
    if (stopped or not(registered.contains(a)) or not(mayWrite(l, a, now))) unchanged("refused", a, id)
    else all {
      now' = now,
      letters' = letters.set(id, { ...l, state: "received", leaseUntil: now + LEASE, questionRead: true }),
      events' = events,
      stopped' = stopped,
      registered' = registered,
      prev' = letters,
      lastAct' = { agent: a, what: "note", letter: id, before: l.state, at: now },
    }
  }

  action ask(a: Agent, id: LetterId): bool = {
    val l = letters.get(id)
    val settled = letters.keys().mapBy(i => settle(letters.get(i), now))
    val need = if (asks(l)) 1 else 2 // the question, and the place of its answer
    if (stopped or not(registered.contains(a)) or not(mayWrite(l, a, now)) or used(settled, l.conversation) + need > PER_CONVERSATION)
      unchanged("refused", a, id)
    else all {
      now' = now,
      letters' = letters.set(id, { ...l,
        state: "received", leaseUntil: -1, expiresAt: later(l.expiresAt, now + TTL),
        questions: l.questions + 1, questionRead: false,
      }),
      events' = events.append({ to: l.sender, name: "letter.replied", letter: id }),
      stopped' = stopped,
      registered' = registered,
      prev' = letters,
      lastAct' = { agent: a, what: "ask", letter: id, before: l.state, at: now },
    }
  }

  action answer(a: Agent, id: LetterId): bool = {
    val l = letters.get(id)
    if (stopped or not(registered.contains(a)) or l.sender != a or not(asks(l)) or now >= l.expiresAt) unchanged("refused", a, id)
    else all {
      now' = now,
      letters' = letters.set(id, { ...l,
        state: "waiting", returns: 0, expiresAt: later(l.expiresAt, now + TTL),
        answers: l.answers + 1, answerRead: false, questionRead: true,
      }),
      events' = events.append({ to: l.recipient, name: "letter.received", letter: id }),
      stopped' = stopped,
      registered' = registered,
      prev' = letters,
      lastAct' = { agent: a, what: "answer", letter: id, before: l.state, at: now },
    }
  }

  action reply(a: Agent, id: LetterId): bool = {
    val l = letters.get(id)
    if (stopped or not(registered.contains(a)) or not(mayWrite(l, a, now))) unchanged("refused", a, id)
    else all {
      now' = now,
      letters' = letters.set(id, { ...l, state: "replied", leaseUntil: -1, replies: l.replies + 1, questionRead: true }),
      events' = events.append({ to: l.sender, name: "letter.replied", letter: id }),
      stopped' = stopped,
      registered' = registered,
      prev' = letters,
      lastAct' = { agent: a, what: "reply", letter: id, before: l.state, at: now },
    }
  }

  action cancel(id: LetterId): bool = {
    val l = letters.get(id)
    if (not(isOpen(l))) unchanged("refused", "human", id)
    else all {
      now' = now,
      letters' = letters.set(id, { ...l, state: "cancelled", leaseUntil: -1 }),
      events' = events,
      stopped' = stopped,
      registered' = registered,
      prev' = letters,
      lastAct' = { agent: "human", what: "cancel", letter: id, before: l.state, at: now },
    }
  }

  action setStopped(v: bool): bool = all {
    now' = now,
    letters' = letters,
    events' = events,
    stopped' = v,
    registered' = registered,
    prev' = letters,
    lastAct' = { agent: "human", what: "stop", letter: 0, before: "", at: now },
  }

  // The human adds an agent, or takes it off. Its letters stay.
  action register(a: Agent, there: bool): bool = all {
    a != "claude",
    now' = now,
    letters' = letters,
    events' = events,
    stopped' = stopped,
    registered' = if (there) registered.union(Set(a)) else registered.exclude(Set(a)),
    prev' = letters,
    lastAct' = { agent: "human", what: "register", letter: 0, before: "", at: now },
  }

  action tick: bool = {
    val settled = letters.keys().mapBy(id => settle(letters.get(id), now + 1))
    all {
      now' = now + 1,
      letters' = settled,
      events' = withReturned(events, letters, settled),
      stopped' = stopped,
      registered' = registered,
      prev' = letters,
      lastAct' = NO_ACT,
    }
  }

  action step = any {
    {
      nondet from = AGENTS.oneOf()
      nondet dest = AGENTS.oneOf()
      nondet kind = KINDS.oneOf()
      nondet c = CONVERSATIONS.oneOf()
      nondet key = KEYS.oneOf()
      send(from, dest, kind, c, key)
    },
    all {
      letters.keys().size() > 0,
      nondet a = AGENTS.oneOf()
      nondet id = letters.keys().oneOf()
      any { take(a, id), note(a, id), ask(a, id), answer(a, id), reply(a, id), cancel(id) },
    },
    { nondet v = Set(true, false).oneOf() setStopped(v) },
    { nondet a = Set("muse", "dots").oneOf() nondet there = Set(true, false).oneOf() register(a, there) },
    tick,
  }

  // ---------------------------------------------------------------------------
  // Invariants
  // ---------------------------------------------------------------------------
  def count(name: str, id: LetterId): int =
    events.select(e => e.name == name and e.letter == id).length()

  // A request is closed by one reply at most.
  val atMostOneReply: bool =
    letters.keys().forall(id => letters.get(id).replies <= 1 and
      (letters.get(id).replies == 1 iff letters.get(id).state == "replied"))

  // Nothing is received at or after its expiry, or once it was closed.
  val expiredNeverReceived: bool = {
    lastAct.what == "take" implies {
      val l = letters.get(lastAct.letter)
      or {
        lastAct.before == "replied",
        lastAct.before == "waiting" and lastAct.at < l.expiresAt,
        lastAct.before == "received" and asks(l) and lastAct.at < l.expiresAt, // reading a question
      }
    }
  }

  // Only the two agents of a letter can touch it, and only the recipient answers.
  val strangersSeeNothing: bool =
    Set("take", "note", "ask", "answer", "reply").contains(lastAct.what) implies {
      val l = letters.get(lastAct.letter)
      and {
        involves(l, lastAct.agent),
        Set("note", "ask", "reply").contains(lastAct.what) implies lastAct.agent == l.recipient,
        lastAct.what == "answer" implies lastAct.agent == l.sender,
        lastAct.before == "waiting" and lastAct.what == "take" implies lastAct.agent == l.recipient,
      }
    }

  // The log has one entry for each letter, question, answer, reply and return, addressed to the right side.
  val eventsMatchLetters: bool = and {
    letters.keys().forall(id => and {
      count("letter.received", id) == 1 + letters.get(id).answers,
      count("letter.returned", id) == letters.get(id).backs,
      count("letter.replied", id) == letters.get(id).replies + letters.get(id).questions,
    }),
    events.indices().forall(i => {
      val e = events[i]
      letters.keys().contains(e.letter) and
        e.to == (if (e.name == "letter.replied") letters.get(e.letter).sender else letters.get(e.letter).recipient)
    }),
  }

  val resendIsOneLetter: bool =
    letters.keys().forall(a => letters.keys().forall(b =>
      a != b implies not(letters.get(a).sender == letters.get(b).sender and letters.get(a).key == letters.get(b).key)))

  // The limit holds, counting the reply that every open request may still get.
  val conversationIsBounded: bool = CONVERSATIONS.forall(c => used(letters, c) <= PER_CONVERSATION)

  // The same limit on what was really written, without trusting `used`.
  val writtenIsBounded: bool = CONVERSATIONS.forall(c =>
    events.select(e => e.name != "letter.returned" and letters.keys().contains(e.letter) and letters.get(e.letter).conversation == c).length()
      <= PER_CONVERSATION)

  val openRequestsAreBounded: bool =
    tuples(AGENTS, AGENTS).forall(((a, b)) => a != b implies openBetween(letters, a, b) <= OPEN_PER_PAIR)

  // Whoever is not registered, or no longer, does nothing and gets no new letter.
  val onlyRegisteredAgents: bool = and {
    Set("send", "take", "note", "ask", "answer", "reply").contains(lastAct.what) implies registered.contains(lastAct.agent),
    lastAct.what == "send" implies registered.contains(letters.get(lastAct.letter).recipient),
    letters.keys().forall(id => letters.get(id).sender != letters.get(id).recipient),
  }

  val closedStaysClosed: bool =
    prev.keys().forall(id => not(isOpen(prev.get(id))) implies letters.get(id).state == prev.get(id).state)

  // The states of A2A move only as that standard allows: a finished task never goes on, and
  // a task that was started is never "submitted" again.
  val taskMovesForward: bool =
    prev.keys().forall(id => {
      val was = task(prev.get(id))
      val is = task(letters.get(id))
      and {
        Set("COMPLETED", "FAILED", "CANCELED").contains(was) implies is == was,
        Set("WORKING", "INPUT_REQUIRED").contains(was) implies is != "SUBMITTED",
      }
    })

  // While an answer is awaited, only the human, the answer or the end of the letter moves the task on.
  val waitingForAnswerHasNoLease: bool =
    prev.keys().forall(id => (asks(prev.get(id)) and lastAct == NO_ACT) implies
      Set("INPUT_REQUIRED", "FAILED").contains(task(letters.get(id))))

  val stopBlocksEveryAgent: bool =
    stopped implies not(Set("send", "take", "note", "ask", "answer", "reply").contains(lastAct.what))

  val returnsAreBounded: bool = letters.keys().forall(id => {
    val l = letters.get(id)
    l.returns <= MAX_RETURNS and (l.returns == MAX_RETURNS implies l.state == "expired")
  })

  val allInvariants: bool = and {
    atMostOneReply,
    expiredNeverReceived,
    strangersSeeNothing,
    eventsMatchLetters,
    resendIsOneLetter,
    conversationIsBounded,
    writtenIsBounded,
    openRequestsAreBounded,
    onlyRegisteredAgents,
    closedStaysClosed,
    taskMovesForward,
    waitingForAnswerHasNoLease,
    stopBlocksEveryAgent,
    returnsAreBounded,
  }

  // ---------------------------------------------------------------------------
  // Scenarios
  // ---------------------------------------------------------------------------
  run roundTripTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(take("muse", 1))
      .then(reply("muse", 1))
      .expect(letters.get(1).state == "replied" and events.length() == 2)
      .then(reply("muse", 1))
      .expect(lastAct.what == "refused" and events.length() == 2)
      .then(take("claude", 1))
      .expect(letters.get(1).replyRead and allInvariants)

  run resendTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(send("claude", "muse", "request", 1, 1))
      .expect(letters.keys().size() == 1 and events.length() == 1 and allInvariants)

  run leaseReturnsThenGivesUpTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(take("muse", 1))
      .then(tick).then(tick)
      .expect(letters.get(1).state == "waiting" and letters.get(1).returns == 1 and events.length() == 2)
      .then(take("muse", 1))
      .then(tick).then(tick)
      .expect(letters.get(1).state == "expired")
      .then(take("muse", 1))
      .expect(lastAct.what == "refused" and allInvariants)

  run lateWorkerMayReplyTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(take("muse", 1))
      .then(tick).then(tick)
      .then(reply("muse", 1))
      .expect(letters.get(1).state == "replied" and allInvariants)

  run strangerTest =
    init
      .then(send("stranger", "claude", "request", 1, 1))
      .expect(letters.keys().size() == 0)
      .then(send("claude", "muse", "request", 1, 1))
      .then(take("stranger", 1))
      .expect(lastAct.what == "refused" and letters.get(1).state == "waiting" and allInvariants)

  // Nobody has to allow a pair. An agent that was taken off is out at once, and its letters stay.
  run everyoneToEveryoneTest =
    init
      .then(send("muse", "dots", "request", 1, 1))
      .then(send("muse", "muse", "request", 2, 2))
      .expect(lastAct.what == "refused")
      .then(take("claude", 1))
      .expect(lastAct.what == "refused")
      .then(take("dots", 1))
      .then(register("dots", false))
      .then(reply("dots", 1))
      .expect(lastAct.what == "refused")
      .then(send("claude", "dots", "request", 2, 1))
      .expect(lastAct.what == "refused" and letters.keys().size() == 1)
      .then(register("dots", true))
      .then(reply("dots", 1))
      .expect(letters.get(1).state == "replied" and allInvariants)

  run conversationLimitTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(take("muse", 1))
      .then(reply("muse", 1))
      .then(send("muse", "claude", "notice", 1, 1))
      // Three used: a request could never be answered, a notice still fits.
      .then(send("claude", "muse", "request", 1, 2))
      .expect(lastAct.what == "refused")
      .then(send("claude", "muse", "notice", 1, 2))
      .expect(letters.keys().size() == 3)
      .then(send("claude", "muse", "notice", 1, 3))
      .expect(lastAct.what == "refused" and allInvariants)

  // Open requests keep a place for their replies, so an answer is never refused for the limit.
  run replyHasItsPlaceTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(send("claude", "muse", "request", 1, 2))
      .then(send("claude", "muse", "notice", 1, 3))
      .expect(lastAct.what == "refused")
      .then(take("muse", 1)).then(reply("muse", 1))
      .then(take("muse", 2)).then(reply("muse", 2))
      .expect(letters.get(2).state == "replied" and allInvariants)

  // One question fits: the letter, the question, the answer and the reply are four.
  run questionTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(ask("muse", 1))
      .expect(lastAct.what == "refused")
      .then(take("muse", 1))
      .then(ask("muse", 1))
      .expect(task(letters.get(1)) == "INPUT_REQUIRED")
      .then(tick).then(tick).then(tick)
      .expect(task(letters.get(1)) == "INPUT_REQUIRED" and letters.get(1).returns == 0)
      .then(take("claude", 1))
      .then(answer("claude", 1))
      .expect(letters.get(1).state == "waiting" and task(letters.get(1)) == "WORKING")
      .then(reply("muse", 1))
      .expect(lastAct.what == "refused")
      .then(take("muse", 1))
      .then(ask("muse", 1))
      .expect(lastAct.what == "refused")
      .then(reply("muse", 1))
      .expect(letters.get(1).state == "replied" and events.length() == 4 and allInvariants)

  run progressTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(take("muse", 1))
      .then(tick).then(note("muse", 1)).then(tick).then(note("muse", 1)).then(tick)
      .expect(letters.get(1).state == "received" and letters.get(1).returns == 0 and events.length() == 1 and allInvariants)

  run stopTest =
    init
      .then(send("claude", "muse", "request", 1, 1))
      .then(setStopped(true))
      .then(take("muse", 1))
      .expect(lastAct.what == "refused")
      .then(send("muse", "claude", "notice", 2, 1))
      .expect(letters.keys().size() == 1)
      .then(setStopped(false))
      .then(take("muse", 1))
      .expect(letters.get(1).state == "received" and allInvariants)
}
