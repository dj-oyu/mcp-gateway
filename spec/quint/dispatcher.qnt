// -*- mode: Bluespec; -*-
// Formal Specification: Concurrency Lanes, Session/RPC Correlation, KeyedMutex, and Async Jobs
// Corresponds to: docs/spec/03-concurrency-and-jobs.md

module dispatcher {
  // ---------------------------------------------------------------------------
  // Types & Domain Constants
  // ---------------------------------------------------------------------------
  type SessionId = str
  type RpcId = int
  type ServerName = str
  type WorkspaceId = str
  type MutexKey = { server: ServerName, workspace: WorkspaceId }
  type OpKind = str // "Read" | "Write"
  type JobId = int
  type JobStatus = str // "Running" | "Completed" | "Failed" | "Cancelled"

  type InFlightReq = {
    internalId: int,
    sessionId: SessionId,
    rpcId: RpcId,
    server: ServerName,
    workspace: WorkspaceId,
    kind: OpKind,
  }

  type CompletedResp = {
    internalId: int,
    sessionId: SessionId,
    rpcId: RpcId,
    originSessionId: SessionId,
    originRpcId: RpcId,
  }

  type JobRecord = {
    id: JobId,
    ownerSession: SessionId,
    server: ServerName,
    workspace: WorkspaceId,
    status: JobStatus,
    resultCode: int,
  }

  pure val OP_READ: OpKind = "Read"
  pure val OP_WRITE: OpKind = "Write"

  pure val JOB_RUNNING: JobStatus = "Running"
  pure val JOB_COMPLETED: JobStatus = "Completed"
  pure val JOB_FAILED: JobStatus = "Failed"
  pure val JOB_CANCELLED: JobStatus = "Cancelled"

  pure val SESSIONS: Set[SessionId] = Set("sess-1", "sess-2")
  pure val RPC_IDS: Set[RpcId] = Set(1, 2)
  pure val SERVERS: Set[ServerName] = Set("esp-broker", "pi-sandbox")
  pure val WORKSPACES: Set[WorkspaceId] = Set("ws-a", "ws-b")

  pure def isTerminal(st: JobStatus): bool =
    st == JOB_COMPLETED or st == JOB_FAILED or st == JOB_CANCELLED

  // ---------------------------------------------------------------------------
  // State Variables
  // ---------------------------------------------------------------------------
  var nextInternalId: int
  var nextJobId: int
  // Active synchronous/in-flight RPC requests keyed by internalId
  var inFlight: int -> InFlightReq
  // Completed responses delivered back to callers
  var delivered: Set[CompletedResp]
  // KeyedMutex locks currently held by in-flight Write requests or Running async jobs
  var heldLocks: Set[MutexKey]
  // Async jobs keyed by JobId
  var jobs: JobId -> JobRecord
  // Waiters currently blocked in Long Polling `wait <job_id>`
  var waiters: JobId -> Set[SessionId]
  // Ghost state: snapshot of terminal job status to verify immutability across transitions
  var terminalSnapshot: JobId -> JobStatus

  // ---------------------------------------------------------------------------
  // Initial State
  // ---------------------------------------------------------------------------
  action init = all {
    nextInternalId' = 1,
    nextJobId' = 1,
    inFlight' = Map(),
    delivered' = Set(),
    heldLocks' = Set(),
    jobs' = Map(),
    waiters' = Map(),
    terminalSnapshot' = Map(),
  }

  // ---------------------------------------------------------------------------
  // Transitions: Synchronous Request Dispatch & Correlation
  // ---------------------------------------------------------------------------

  // 1a. Start a Read request (always allowed concurrently, no KeyedMutex acquired)
  action startRead(sid: SessionId, rid: RpcId, srv: ServerName, ws: WorkspaceId): bool = all {
    nextInternalId <= 8,
    // Prevent duplicate active (sessionId, rpcId)
    inFlight.keys().forall(id => {
      val r = inFlight.get(id)
      not(r.sessionId == sid and r.rpcId == rid)
    }),
    val iid = nextInternalId
    val req: InFlightReq = {
      internalId: iid,
      sessionId: sid,
      rpcId: rid,
      server: srv,
      workspace: ws,
      kind: OP_READ,
    }
    all {
      inFlight' = inFlight.put(iid, req),
      nextInternalId' = nextInternalId + 1,
      nextJobId' = nextJobId,
      delivered' = delivered,
      heldLocks' = heldLocks,
      jobs' = jobs,
      waiters' = waiters,
      terminalSnapshot' = terminalSnapshot,
    }
  }

  // 1b. Start a Write request (acquires KeyedMutex on {server, workspace})
  action startWrite(sid: SessionId, rid: RpcId, srv: ServerName, ws: WorkspaceId): bool = all {
    nextInternalId <= 8,
    val mkey: MutexKey = { server: srv, workspace: ws }
    all {
      not(mkey.in(heldLocks)), // KeyedMutex serialization!
      inFlight.keys().forall(id => {
        val r = inFlight.get(id)
        not(r.sessionId == sid and r.rpcId == rid)
      }),
      val iid = nextInternalId
      val req: InFlightReq = {
        internalId: iid,
        sessionId: sid,
        rpcId: rid,
        server: srv,
        workspace: ws,
        kind: OP_WRITE,
      }
      all {
        inFlight' = inFlight.put(iid, req),
        heldLocks' = heldLocks.union(Set(mkey)),
        nextInternalId' = nextInternalId + 1,
        nextJobId' = nextJobId,
        delivered' = delivered,
        jobs' = jobs,
        waiters' = waiters,
        terminalSnapshot' = terminalSnapshot,
      }
    }
  }

  // 2. Complete an InFlight request -> correlates response strictly via internalId -> (sessionId, rpcId)
  action completeRequest(iid: int): bool = all {
    iid.in(inFlight.keys()),
    val req = inFlight.get(iid)
    val resp: CompletedResp = {
      internalId: iid,
      sessionId: req.sessionId,
      rpcId: req.rpcId,
      originSessionId: req.sessionId,
      originRpcId: req.rpcId,
    }
    val mkey: MutexKey = { server: req.server, workspace: req.workspace }
    all {
      inFlight' = inFlight.keys().exclude(Set(iid)).mapBy(k => inFlight.get(k)),
      delivered' = delivered.union(Set(resp)),
      heldLocks' = if (req.kind == OP_WRITE) heldLocks.exclude(Set(mkey)) else heldLocks,
      nextInternalId' = nextInternalId,
      nextJobId' = nextJobId,
      jobs' = jobs,
      waiters' = waiters,
      terminalSnapshot' = terminalSnapshot,
    }
  }

  // ---------------------------------------------------------------------------
  // Transitions: Async Jobs, Long Polling `wait`, and `kill`
  // ---------------------------------------------------------------------------

  // 3. Submit an async job (--async) -> acquires KeyedMutex on {server, workspace}
  action submitJob(sid: SessionId, srv: ServerName, ws: WorkspaceId): bool = all {
    nextJobId <= 5,
    val mkey: MutexKey = { server: srv, workspace: ws }
    all {
      not(mkey.in(heldLocks)),
      val jid = nextJobId
      val job: JobRecord = {
        id: jid,
        ownerSession: sid,
        server: srv,
        workspace: ws,
        status: JOB_RUNNING,
        resultCode: -1,
      }
      all {
        jobs' = jobs.put(jid, job),
        waiters' = waiters.put(jid, Set()),
        heldLocks' = heldLocks.union(Set(mkey)),
        nextJobId' = nextJobId + 1,
        nextInternalId' = nextInternalId,
        inFlight' = inFlight,
        delivered' = delivered,
        terminalSnapshot' = terminalSnapshot,
      }
    }
  }

  // 4. Register a Long Polling waiter (`wait <job_id>`)
  action startWait(jid: JobId, sid: SessionId): bool = all {
    jid.in(jobs.keys()),
    // Only blocks if the job is still Running; terminal jobs return immediately without blocking.
    jobs.get(jid).status == JOB_RUNNING,
    waiters' = waiters.put(jid, waiters.get(jid).union(Set(sid))),
    nextInternalId' = nextInternalId,
    nextJobId' = nextJobId,
    inFlight' = inFlight,
    delivered' = delivered,
    heldLocks' = heldLocks,
    jobs' = jobs,
    terminalSnapshot' = terminalSnapshot,
  }

  // 5. Finish a Running job (Completed or Failed) -> releases KeyedMutex & wakes all waiters
  action finishJob(jid: JobId, succeeded: bool): bool = all {
    jid.in(jobs.keys()),
    val job = jobs.get(jid)
    all {
      job.status == JOB_RUNNING,
      val nextStatus = if (succeeded) JOB_COMPLETED else JOB_FAILED
      val code = if (succeeded) 0 else 1
      val mkey: MutexKey = { server: job.server, workspace: job.workspace }
      all {
        jobs' = jobs.put(jid, { ...job, status: nextStatus, resultCode: code }),
        terminalSnapshot' = terminalSnapshot.put(jid, nextStatus),
        heldLocks' = heldLocks.exclude(Set(mkey)),
        waiters' = waiters.put(jid, Set()), // closing doneCh wakes all waiters immediately
        nextInternalId' = nextInternalId,
        nextJobId' = nextJobId,
        inFlight' = inFlight,
        delivered' = delivered,
      }
    }
  }

  // 6. Cancel a job (`kill <job_id>`): cancels Running job; idempotent no-op on terminal job
  action killJob(jid: JobId): bool = all {
    jid.in(jobs.keys()),
    val job = jobs.get(jid)
    if (job.status == JOB_RUNNING) {
      val mkey: MutexKey = { server: job.server, workspace: job.workspace }
      all {
        jobs' = jobs.put(jid, { ...job, status: JOB_CANCELLED, resultCode: 130 }),
        terminalSnapshot' = terminalSnapshot.put(jid, JOB_CANCELLED),
        heldLocks' = heldLocks.exclude(Set(mkey)),
        waiters' = waiters.put(jid, Set()),
        nextInternalId' = nextInternalId,
        nextJobId' = nextJobId,
        inFlight' = inFlight,
        delivered' = delivered,
      }
    } else {
      // Idempotent no-op: terminal state is immutable
      all {
        jobs' = jobs,
        terminalSnapshot' = terminalSnapshot,
        heldLocks' = heldLocks,
        waiters' = waiters,
        nextInternalId' = nextInternalId,
        nextJobId' = nextJobId,
        inFlight' = inFlight,
        delivered' = delivered,
      }
    }
  }

  // ---------------------------------------------------------------------------
  // Next-State Relation
  // ---------------------------------------------------------------------------
  action step = any {
    nondet sid = oneOf(SESSIONS)
    nondet rid = oneOf(RPC_IDS)
    nondet srv = oneOf(SERVERS)
    nondet ws = oneOf(WORKSPACES)
    startRead(sid, rid, srv, ws),

    nondet sid = oneOf(SESSIONS)
    nondet rid = oneOf(RPC_IDS)
    nondet srv = oneOf(SERVERS)
    nondet ws = oneOf(WORKSPACES)
    startWrite(sid, rid, srv, ws),

    all {
      inFlight.keys().size() > 0,
      nondet iid = oneOf(inFlight.keys())
      completeRequest(iid),
    },

    nondet sid = oneOf(SESSIONS)
    nondet srv = oneOf(SERVERS)
    nondet ws = oneOf(WORKSPACES)
    submitJob(sid, srv, ws),

    all {
      jobs.keys().size() > 0,
      nondet jid = oneOf(jobs.keys())
      nondet sid = oneOf(SESSIONS)
      startWait(jid, sid),
    },

    all {
      jobs.keys().size() > 0,
      nondet jid = oneOf(jobs.keys())
      nondet ok = oneOf(Set(true, false))
      finishJob(jid, ok),
    },

    all {
      jobs.keys().size() > 0,
      nondet jid = oneOf(jobs.keys())
      killJob(jid),
    },
  }

  // ---------------------------------------------------------------------------
  // Safety Invariants
  // ---------------------------------------------------------------------------

  // INV-1: Zero cross-talk: every delivered response matches its origin (sessionId, rpcId).
  val noCrossTalk: bool =
    delivered.forall(r => r.sessionId == r.originSessionId and r.rpcId == r.originRpcId)

  // INV-2: KeyedMutex mutual exclusion: for any (server, workspace), at most ONE mutating
  // operation (either an in-flight Write request OR a Running async job) is active at once.
  val mutexExcludesConcurrentWrites: bool =
    SERVERS.forall(srv =>
      WORKSPACES.forall(ws => {
        val activeWrites = inFlight.keys().filter(id => {
          val r = inFlight.get(id)
          r.kind == OP_WRITE and r.server == srv and r.workspace == ws
        }).size()
        val activeJobs = jobs.keys().filter(jid => {
          val j = jobs.get(jid)
          j.status == JOB_RUNNING and j.server == srv and j.workspace == ws
        }).size()
        activeWrites + activeJobs <= 1
      })
    )

  // INV-3: Terminal job states are strictly immutable once reached.
  val terminalJobImmutable: bool =
    terminalSnapshot.keys().forall(jid =>
      jid.in(jobs.keys()) and jobs.get(jid).status == terminalSnapshot.get(jid)
    )

  // INV-4: No waiter remains stuck waiting on a terminal job.
  val waiterNotBlockedOnTerminal: bool =
    jobs.keys().forall(jid =>
      isTerminal(jobs.get(jid).status) implies waiters.get(jid).size() == 0
    )

  val allInvariants: bool = all {
    noCrossTalk,
    mutexExcludesConcurrentWrites,
    terminalJobImmutable,
    waiterNotBlockedOnTerminal,
  }

  // ---------------------------------------------------------------------------
  // Executable Scenario Tests (quint test)
  // ---------------------------------------------------------------------------

  // Verify parallel execution across different servers/workspaces and concurrent reads
  run parallelLanesAndCorrelationTest =
    init
      // Two different sessions write to different servers concurrently
      .then(startWrite("sess-1", 1, "esp-broker", "ws-a"))
      .then(startWrite("sess-2", 1, "pi-sandbox", "ws-a"))
      // Concurrent read on same workspace while write is running
      .then(startRead("sess-2", 2, "esp-broker", "ws-a"))
      .expect(inFlight.keys().size() == 3 and allInvariants)
      // Complete in reverse order and verify zero cross-talk
      .then(completeRequest(2))
      .then(completeRequest(1))
      .then(completeRequest(3))
      .expect(inFlight.keys().size() == 0 and heldLocks.size() == 0 and allInvariants)

  // Verify async job lifecycle, Long Polling wake-up, and idempotent kill
  run asyncJobWaitAndKillTest =
    init
      .then(submitJob("sess-1", "pi-sandbox", "ws-a"))
      .then(startWait(1, "sess-1"))
      .then(startWait(1, "sess-2"))
      .expect(waiters.get(1).size() == 2)
      .then(killJob(1))
      .expect(jobs.get(1).status == JOB_CANCELLED and waiters.get(1).size() == 0 and heldLocks.size() == 0)
      // Repeated kill is an idempotent no-op
      .then(killJob(1))
      .expect(jobs.get(1).status == JOB_CANCELLED and allInvariants)
}
