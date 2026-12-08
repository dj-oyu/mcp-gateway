// -*- mode: Bluespec; -*-
// Formal Specification: Dynamic Discovery, Heartbeat/TTL, and /mcp Tool Catalog
// Corresponds to: docs/spec/02-discovery-and-vfs.md

module registry {
  // ---------------------------------------------------------------------------
  // Types & Domain Constants
  // ---------------------------------------------------------------------------
  type ServerName = str
  type ToolName = str
  type ServerState = str // "Pending" | "Online" | "Degraded"

  // Represents /mcp/tools/<name> (prefix == "") or /mcp/tools/<server>:<tool> (prefix == server)
  type ExposedToolKey = {
    prefix: str,
    tool: ToolName,
  }

  type ExposedToolEntry = {
    key: ExposedToolKey,
    server: ServerName,
    tool: ToolName,
  }

  type ServerRecord = {
    name: ServerName,
    state: ServerState,
    expiresAt: int,
    tools: Set[ToolName],
  }

  pure val STATE_PENDING: ServerState = "Pending"
  pure val STATE_ONLINE: ServerState = "Online"
  pure val STATE_DEGRADED: ServerState = "Degraded"

  pure val SERVERS: Set[ServerName] = Set("esp-broker", "pi-sandbox", "aux-worker")
  pure val ALL_TOOLS: Set[ToolName] = Set("status", "build", "flash", "pi_run")
  pure val TOOL_SETS: Set[Set[ToolName]] = Set(
    Set("status", "build", "flash"),
    Set("status", "pi_run"),
    Set("build"),
  )
  pure val TTL_VALUES: Set[int] = Set(2, 3)

  // ---------------------------------------------------------------------------
  // State Variables
  // ---------------------------------------------------------------------------
  var now: int
  var servers: ServerName -> ServerRecord

  // ---------------------------------------------------------------------------
  // Pure Catalog Derivation Functions (/mcp VFS view)
  // ---------------------------------------------------------------------------

  // Only Online and unexpired servers are mounted into /mcp/tools
  def isMounted(name: ServerName): bool =
    name.in(servers.keys()) and {
      val s = servers.get(name)
      s.state == STATE_ONLINE and now < s.expiresAt
    }

  def mountedServers: Set[ServerName] =
    servers.keys().filter(name => isMounted(name))

  def ownersOfTool(t: ToolName): Set[ServerName] =
    mountedServers.filter(name => t.in(servers.get(name).tools))

  def exposedKeyFor(s: ServerName, t: ToolName): ExposedToolKey =
    if (ownersOfTool(t).size() > 1) { prefix: s, tool: t }
    else { prefix: "", tool: t }

  // The unified /mcp/tools catalog view
  def exposedCatalog: Set[ExposedToolEntry] =
    mountedServers.map(s =>
      servers.get(s).tools.map(t => {
        key: exposedKeyFor(s, t),
        server: s,
        tool: t,
      })
    ).flatten()

  // ---------------------------------------------------------------------------
  // Initial State
  // ---------------------------------------------------------------------------
  action init = all {
    now' = 0,
    servers' = Map(),
  }

  // ---------------------------------------------------------------------------
  // Transitions
  // ---------------------------------------------------------------------------

  // 1. Register or Heartbeat (POST /internal/register)
  // New server starts as Pending (async probe); existing Online server extends TTL without losing catalog.
  action registerOrHeartbeat(name: ServerName, ttl: int): bool = all {
    ttl >= 2,
    if (name.in(servers.keys()) and now < servers.get(name).expiresAt) {
      val existing = servers.get(name)
      val nextState = if (existing.state == STATE_DEGRADED) STATE_PENDING else existing.state
      servers' = servers.put(name, { ...existing, state: nextState, expiresAt: now + ttl })
    } else {
      servers' = servers.put(name, {
        name: name,
        state: STATE_PENDING,
        expiresAt: now + ttl,
        tools: Set(),
      })
    },
    now' = now,
  }

  // 2. Async Probe Succeeds (initialize + tools/list completed within timeout)
  // Only updates the target server; never touches other servers.
  action probeSuccess(name: ServerName, discoveredTools: Set[ToolName]): bool = all {
    name.in(servers.keys()),
    val s = servers.get(name)
    all {
      s.state == STATE_PENDING,
      now < s.expiresAt,
      servers' = servers.put(name, { ...s, state: STATE_ONLINE, tools: discoveredTools }),
      now' = now,
    }
  }

  // 3. Async Probe Fails / Times Out -> transitions only that server to Degraded
  action probeTimeout(name: ServerName): bool = all {
    name.in(servers.keys()),
    val s = servers.get(name)
    all {
      s.state == STATE_PENDING,
      now < s.expiresAt,
      servers' = servers.put(name, { ...s, state: STATE_DEGRADED, tools: Set() }),
      now' = now,
    }
  }

  // 4. Explicit Unregister (DELETE /internal/register/{name})
  action unregister(name: ServerName): bool = all {
    name.in(servers.keys()),
    servers' = servers.keys().exclude(Set(name)).mapBy(k => servers.get(k)),
    now' = now,
  }

  // 5. Clock Tick & Sweeper (unmounts expired servers)
  action tickAndSweep: bool = all {
    now < 12,
    val nextNow = now + 1
    val liveKeys = servers.keys().filter(k => nextNow < servers.get(k).expiresAt)
    all {
      now' = nextNow,
      servers' = liveKeys.mapBy(k => servers.get(k)),
    }
  }

  // ---------------------------------------------------------------------------
  // Next-State Relation
  // ---------------------------------------------------------------------------
  action step = any {
    nondet name = oneOf(SERVERS)
    nondet ttl = oneOf(TTL_VALUES)
    registerOrHeartbeat(name, ttl),

    all {
      servers.keys().size() > 0,
      nondet name = oneOf(servers.keys())
      nondet tools = oneOf(TOOL_SETS)
      probeSuccess(name, tools),
    },

    all {
      servers.keys().size() > 0,
      nondet name = oneOf(servers.keys())
      probeTimeout(name),
    },

    all {
      servers.keys().size() > 0,
      nondet name = oneOf(servers.keys())
      unregister(name),
    },

    tickAndSweep,
  }

  // ---------------------------------------------------------------------------
  // Safety Invariants
  // ---------------------------------------------------------------------------

  // INV-1: No expired server is ever mounted in /mcp/tools.
  val expiredServerNotMounted: bool =
    servers.keys().forall(name =>
      (now >= servers.get(name).expiresAt) implies not(isMounted(name))
    )

  // INV-2: Pending or Degraded servers never expose tools in /mcp/tools.
  val onlyOnlineServersMounted: bool =
    exposedCatalog.forall(e =>
      e.server.in(servers.keys()) and
      servers.get(e.server).state == STATE_ONLINE and
      now < servers.get(e.server).expiresAt
    )

  // INV-3: Every exposed tool key in /mcp/tools is globally unique (no ambiguity on collision).
  val uniqueExposedToolNames: bool =
    exposedCatalog.forall(e1 =>
      exposedCatalog.forall(e2 =>
        (e1.key == e2.key) implies (e1.server == e2.server and e1.tool == e2.tool)
      )
    )

  // INV-4: If two mounted servers share a tool name, neither exposes it unqualified.
  val collisionsAreQualified: bool =
    ALL_TOOLS.forall(t =>
      (ownersOfTool(t).size() > 1) implies
        exposedCatalog.forall(e => (e.tool == t) implies (e.key.prefix == e.server))
    )

  // INV-5: Every tool of every mounted server appears in /mcp/tools.
  val mountedToolsComplete: bool =
    mountedServers.forall(s =>
      servers.get(s).tools.forall(t =>
        exposedCatalog.exists(e => e.server == s and e.tool == t)
      )
    )

  val allInvariants: bool = all {
    expiredServerNotMounted,
    onlyOnlineServersMounted,
    uniqueExposedToolNames,
    collisionsAreQualified,
    mountedToolsComplete,
  }

  // ---------------------------------------------------------------------------
  // Executable Scenario Tests (quint test)
  // ---------------------------------------------------------------------------
  run collisionAndExpiryResolutionTest =
    init
      // Register esp-broker and pi-sandbox, both having "status"
      .then(registerOrHeartbeat("esp-broker", 3))
      .then(probeSuccess("esp-broker", Set("status", "flash")))
      .expect(exposedCatalog.contains({ key: { prefix: "", tool: "status" }, server: "esp-broker", tool: "status" }))
      .then(registerOrHeartbeat("pi-sandbox", 2))
      .then(probeSuccess("pi-sandbox", Set("status", "pi_run")))
      // Now "status" collides -> both must be qualified with server prefix!
      .expect(
        exposedCatalog.contains({ key: { prefix: "esp-broker", tool: "status" }, server: "esp-broker", tool: "status" }) and
        exposedCatalog.contains({ key: { prefix: "pi-sandbox", tool: "status" }, server: "pi-sandbox", tool: "status" }) and
        not(exposedCatalog.contains({ key: { prefix: "", tool: "status" }, server: "esp-broker", tool: "status" }))
      )
      // Tick twice -> pi-sandbox (ttl=2) expires, esp-broker (ttl=3) remains online
      .then(tickAndSweep)
      .then(tickAndSweep)
      // Collision resolved automatically: esp-broker's "status" returns to unqualified!
      .expect(
        not(isMounted("pi-sandbox")) and
        isMounted("esp-broker") and
        exposedCatalog.contains({ key: { prefix: "", tool: "status" }, server: "esp-broker", tool: "status" }) and
        allInvariants
      )

  run probeTimeoutIsolationTest =
    init
      .then(registerOrHeartbeat("esp-broker", 3))
      .then(probeSuccess("esp-broker", Set("flash")))
      .then(registerOrHeartbeat("pi-sandbox", 3))
      .then(probeTimeout("pi-sandbox"))
      .expect(isMounted("esp-broker") and not(isMounted("pi-sandbox")) and allInvariants)
}
