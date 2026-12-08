// -*- mode: Bluespec; -*-
// Formal Specification: Host-level mcp-node-agent (conf.d hot-reload, health probing, Heartbeat/DELETE)
// Corresponds to: docs/spec/04-node-agent.md

module node_agent {
  // ---------------------------------------------------------------------------
  // Types & Domain Constants
  // ---------------------------------------------------------------------------
  type ServerName = str
  type Transport = str // "stdio" | "http_proxy"

  type ConfigEntry = {
    name: ServerName,
    transport: Transport,
    enabled: bool,
  }

  pure val T_STDIO: Transport = "stdio"
  pure val T_HTTP: Transport = "http_proxy"

  pure val SERVERS: Set[ServerName] = Set("esp32s3-hw", "esp-broker", "pi-sandbox")

  // ---------------------------------------------------------------------------
  // State Variables
  // ---------------------------------------------------------------------------
  // Desired configs currently in conf.d/*.json
  var configs: ServerName -> ConfigEntry
  // Whether the underlying process is currently alive (external for http_proxy, managed for stdio)
  var processAlive: ServerName -> bool
  // Whether mcp-node-agent currently manages a running stdio child process for this server
  var managedChild: Set[ServerName]
  // Whether this server is currently registered (mounted) in mcp-gateway
  var gatewayRegistered: Set[ServerName]
  // Ghost state: whether agent ever killed an external http_proxy process (must stay false!)
  var externalKilled: bool

  // ---------------------------------------------------------------------------
  // Pure Helpers
  // ---------------------------------------------------------------------------
  def isEnabled(name: ServerName): bool =
    name.in(configs.keys()) and configs.get(name).enabled

  def isStdio(name: ServerName): bool =
    name.in(configs.keys()) and configs.get(name).transport == T_STDIO

  // ---------------------------------------------------------------------------
  // Initial State
  // ---------------------------------------------------------------------------
  action init = all {
    configs' = Map(),
    processAlive' = SERVERS.mapBy(_ => false),
    managedChild' = Set(),
    gatewayRegistered' = Set(),
    externalKilled' = false,
  }

  // ---------------------------------------------------------------------------
  // Transitions
  // ---------------------------------------------------------------------------

  // 1. Add or enable a config file in conf.d/*.json (hot-reload, does NOT disturb other servers)
  action addOrEnableConfig(name: ServerName, transport: Transport): bool = all {
    not(isEnabled(name)),
    configs' = configs.put(name, { name: name, transport: transport, enabled: true }),
    // For stdio: agent spawns child process immediately; for http_proxy: external process unchanged
    if (transport == T_STDIO) {
      all {
        managedChild' = managedChild.union(Set(name)),
        processAlive' = processAlive.put(name, true),
      }
    } else {
      all {
        managedChild' = managedChild,
        processAlive' = processAlive,
      }
    },
    gatewayRegistered' = gatewayRegistered,
    externalKilled' = externalKilled,
  }

  // 2. Remove or disable a config file in conf.d/*.json (hot-reload)
  // Sends immediate DELETE to gateway, stops stdio child if managed, NEVER kills external HTTP process!
  action removeOrDisableConfig(name: ServerName): bool = all {
    name.in(configs.keys()),
    val wasStdio = name.in(managedChild)
    all {
      configs' = configs.keys().exclude(Set(name)).mapBy(k => configs.get(k)),
      gatewayRegistered' = gatewayRegistered.exclude(Set(name)), // immediate DELETE
      if (wasStdio) {
        all {
          managedChild' = managedChild.exclude(Set(name)),
          processAlive' = processAlive.put(name, false),
        }
      } else {
        // External HTTP process is NOT touched!
        all {
          managedChild' = managedChild,
          processAlive' = processAlive,
        }
      },
      externalKilled' = externalKilled,
    }
  }

  // 3. External HTTP server starts independently (e.g. user runs Start-CardputerStack.ps1)
  action externalHttpStarts(name: ServerName): bool = all {
    not(name.in(managedChild)),
    not(processAlive.get(name)),
    processAlive' = processAlive.put(name, true),
    configs' = configs,
    managedChild' = managedChild,
    gatewayRegistered' = gatewayRegistered,
    externalKilled' = externalKilled,
  }

  // 4. Process stops or crashes (external HTTP server closed, or stdio child crashed)
  // Agent detects failure and immediately sends DELETE to gateway.
  action processStopsOrCrashes(name: ServerName): bool = all {
    processAlive.get(name),
    processAlive' = processAlive.put(name, false),
    managedChild' = managedChild.exclude(Set(name)),
    gatewayRegistered' = gatewayRegistered.exclude(Set(name)), // immediate DELETE on health failure
    configs' = configs,
    externalKilled' = externalKilled,
  }

  // 5. Agent restarts a crashed stdio child (only if still enabled in conf.d as stdio)
  action restartCrashedStdio(name: ServerName): bool = all {
    isEnabled(name),
    isStdio(name),
    not(processAlive.get(name)),
    processAlive' = processAlive.put(name, true),
    managedChild' = managedChild.union(Set(name)),
    configs' = configs,
    gatewayRegistered' = gatewayRegistered,
    externalKilled' = externalKilled,
  }

  // 6. Agent health-check succeeds & sends Heartbeat (POST /internal/register) to mcp-gateway
  action sendHeartbeat(name: ServerName): bool = all {
    isEnabled(name),
    processAlive.get(name), // MUST be alive to register/heartbeat!
    gatewayRegistered' = gatewayRegistered.union(Set(name)),
    configs' = configs,
    processAlive' = processAlive,
    managedChild' = managedChild,
    externalKilled' = externalKilled,
  }

  // ---------------------------------------------------------------------------
  // Next-State Relation
  // ---------------------------------------------------------------------------
  action step = any {
    nondet name = oneOf(SERVERS)
    nondet tr = oneOf(Set(T_STDIO, T_HTTP))
    addOrEnableConfig(name, tr),

    all {
      configs.keys().size() > 0,
      nondet name = oneOf(configs.keys())
      removeOrDisableConfig(name),
    },

    nondet name = oneOf(SERVERS)
    externalHttpStarts(name),

    nondet name = oneOf(SERVERS)
    processStopsOrCrashes(name),

    nondet name = oneOf(SERVERS)
    restartCrashedStdio(name),

    nondet name = oneOf(SERVERS)
    sendHeartbeat(name),
  }

  // ---------------------------------------------------------------------------
  // Safety Invariants
  // ---------------------------------------------------------------------------

  // INV-1: No server absent from conf.d (or disabled) is registered in mcp-gateway.
  val unconfiguredNeverRegistered: bool =
    gatewayRegistered.forall(name => isEnabled(name))

  // INV-2: No down backend is registered in mcp-gateway.
  val downBackendNeverRegistered: bool =
    gatewayRegistered.forall(name => processAlive.get(name))

  // INV-3: Agent never kills an external HTTP process.
  val externalHttpNeverKilledByAgent: bool =
    not(externalKilled)

  // INV-4: Every managed stdio child corresponds to an enabled stdio config.
  val stdioChildMatchesConfig: bool =
    managedChild.forall(name => isEnabled(name) and isStdio(name))

  val allInvariants: bool = all {
    unconfiguredNeverRegistered,
    downBackendNeverRegistered,
    externalHttpNeverKilledByAgent,
    stdioChildMatchesConfig,
  }

  // ---------------------------------------------------------------------------
  // Executable Scenario Tests (quint test)
  // ---------------------------------------------------------------------------
  run addRemoveHotReloadAndExternalHttpTest =
    init
      // 1. Add stdio server esp32s3-hw -> child starts -> Heartbeat registers it
      .then(addOrEnableConfig("esp32s3-hw", T_STDIO))
      .then(sendHeartbeat("esp32s3-hw"))
      .expect("esp32s3-hw".in(gatewayRegistered) and "esp32s3-hw".in(managedChild))
      // 2. Add external HTTP server esp-broker BEFORE broker starts -> not registered yet
      .then(addOrEnableConfig("esp-broker", T_HTTP))
      .expect(not("esp-broker".in(gatewayRegistered)))
      // 3. User starts esp-broker externally -> agent detects health -> registers
      .then(externalHttpStarts("esp-broker"))
      .then(sendHeartbeat("esp-broker"))
      .expect("esp-broker".in(gatewayRegistered) and "esp32s3-hw".in(gatewayRegistered))
      // 4. Remove esp-broker config -> unregistered from gateway, external process STILL ALIVE, esp32s3-hw UNTOUCHED!
      .then(removeOrDisableConfig("esp-broker"))
      .expect(
        not("esp-broker".in(gatewayRegistered)) and
        processAlive.get("esp-broker") and
        "esp32s3-hw".in(gatewayRegistered) and
        allInvariants
      )
      // 5. Remove esp32s3-hw config -> unregistered AND stdio child stopped
      .then(removeOrDisableConfig("esp32s3-hw"))
      .expect(not("esp32s3-hw".in(gatewayRegistered)) and not("esp32s3-hw".in(managedChild)) and allInvariants)
}
