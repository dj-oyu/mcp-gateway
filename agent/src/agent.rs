use crate::config::{AgentConfig, ServerConfig, load_conf_dir};
use crate::http1::{
    HttpRequest, HttpResponse, proxy_http_stream, send_http_request, tcp_health_check,
    write_response,
};
use crate::stdio::StdioBackend;
use serde_json::json;
use std::collections::BTreeMap;
use std::net::TcpStream;
use std::sync::{Arc, Mutex};
use std::time::Duration;

pub type StdioSpawner = Arc<
    dyn Fn(&str, &[String], &BTreeMap<String, String>) -> Result<Arc<StdioBackend>, String>
        + Send
        + Sync,
>;

struct ManagedEntry {
    cfg: ServerConfig,
    stdio: Option<Arc<StdioBackend>>,
    registered: bool,
}

pub struct NodeAgent {
    cfg: AgentConfig,
    spawner: StdioSpawner,
    entries: Mutex<BTreeMap<String, ManagedEntry>>,
}

impl NodeAgent {
    pub fn new(cfg: AgentConfig) -> Self {
        let spawner: StdioSpawner =
            Arc::new(|cmd, args, env| StdioBackend::spawn(cmd, args, env).map(Arc::new));
        Self::with_spawner(cfg, spawner)
    }

    pub fn with_spawner(cfg: AgentConfig, spawner: StdioSpawner) -> Self {
        Self {
            cfg,
            spawner,
            entries: Mutex::new(BTreeMap::new()),
        }
    }

    /// Hot-reloads conf.d/*.json without disturbing unchanged running servers.
    pub fn reconcile(&self) {
        let desired = load_conf_dir(&self.cfg.conf_dir);

        // 1. Remove deleted, disabled, or modified entries (immediate DELETE; drops stdio child only)
        let mut removed = Vec::new();
        if let Ok(mut map) = self.entries.lock() {
            let keys: Vec<String> = map.keys().cloned().collect();
            for name in keys {
                let keep = desired
                    .get(&name)
                    .is_some_and(|want| want.enabled && want == &map[&name].cfg);
                if !keep {
                    if let Some(entry) = map.remove(&name) {
                        removed.push((name, entry));
                    }
                }
            }
        }

        for (name, entry) in removed {
            if entry.registered {
                self.send_unregister(&name);
            }
            // Dropping `entry.stdio` kills & reaps managed stdio child; external HTTP is untouched.
            drop(entry);
            eprintln!("mcp-node-agent: removed backend '{name}'");
        }

        // 2. Add new enabled entries
        for (name, want) in desired {
            if !want.enabled {
                continue;
            }
            let already_exists = self
                .entries
                .lock()
                .ok()
                .is_some_and(|m| m.contains_key(&name));
            if already_exists {
                continue;
            }

            let stdio = if want.transport == "stdio" {
                match (self.spawner)(&want.command, &want.args, &want.env) {
                    Ok(s) => Some(s),
                    Err(e) => {
                        eprintln!("mcp-node-agent: failed to start stdio '{name}': {e}");
                        continue;
                    }
                }
            } else {
                None
            };

            if let Ok(mut map) = self.entries.lock() {
                map.insert(
                    name.clone(),
                    ManagedEntry {
                        cfg: want.clone(),
                        stdio,
                        registered: false,
                    },
                );
                eprintln!(
                    "mcp-node-agent: mounted backend '{name}' ({})",
                    want.transport
                );
            }
        }
    }

    /// Checks local health for each backend and sends Heartbeat or immediate DELETE.
    pub fn sync_heartbeats(&self) {
        let names: Vec<String> = self
            .entries
            .lock()
            .ok()
            .map(|m| m.keys().cloned().collect())
            .unwrap_or_default();

        for name in names {
            let snapshot = self.entries.lock().ok().and_then(|m| {
                m.get(&name)
                    .map(|e| (e.cfg.clone(), e.stdio.clone(), e.registered))
            });
            let Some((cfg, stdio, was_registered)) = snapshot else {
                continue;
            };

            let direct = cfg.transport == "http_direct";
            let healthy = match cfg.transport.as_str() {
                "stdio" => stdio.as_ref().is_some_and(|s| s.is_alive()),
                "http_proxy" => {
                    cfg.target_url.starts_with("http://")
                        && tcp_health_check(&cfg.target_url, Duration::from_millis(1500))
                }
                "http_direct" => {
                    let target = if cfg.health_url.is_empty() {
                        &cfg.advertise_url
                    } else {
                        &cfg.health_url
                    };
                    tcp_health_check(target, Duration::from_millis(1500))
                }
                _ => false,
            };

            let direct_token = if direct && healthy {
                cfg.load_backend_token()
            } else {
                None
            };
            if healthy && (!direct || cfg.env_file.is_empty() || direct_token.is_some()) {
                let adv_url = if direct {
                    cfg.advertise_url.clone()
                } else {
                    format!("{}/mcp/{}", self.cfg.advertise_base_url, cfg.name)
                };
                let ui_adv = if direct && !cfg.advertise_ui_url.is_empty() {
                    Some(cfg.advertise_ui_url.clone())
                } else if cfg.ui_url.is_empty() {
                    None
                } else {
                    Some(format!("{}/ui/{}", self.cfg.advertise_base_url, cfg.name))
                };
                match self.send_register(
                    &cfg.name,
                    &adv_url,
                    ui_adv.as_deref(),
                    direct_token.as_deref(),
                    cfg.effective_ttl(),
                ) {
                    Ok(()) => {
                        if let Ok(mut m) = self.entries.lock() {
                            if let Some(e) = m.get_mut(&name) {
                                e.registered = true;
                            }
                        }
                    }
                    Err(e) => {
                        eprintln!("mcp-node-agent: heartbeat failed for '{name}': {e}");
                    }
                }
            } else {
                if was_registered {
                    self.send_unregister(&name);
                    if let Ok(mut m) = self.entries.lock() {
                        if let Some(e) = m.get_mut(&name) {
                            e.registered = false;
                        }
                    }
                }
                // Auto-restart crashed stdio child
                if cfg.transport == "stdio" {
                    if let Ok(restarted) = (self.spawner)(&cfg.command, &cfg.args, &cfg.env) {
                        if let Ok(mut m) = self.entries.lock() {
                            if let Some(e) = m.get_mut(&name) {
                                e.stdio = Some(restarted);
                            }
                        }
                        eprintln!("mcp-node-agent: restarted crashed stdio backend '{name}'");
                    }
                }
            }
        }
    }

    pub fn handle_connection(&self, req: &HttpRequest, stream: &mut TcpStream) {
        if let Some(rest) = req.path.strip_prefix("/ui/") {
            if !self.cfg.internal_token.is_empty() {
                let want = format!("Bearer {}", self.cfg.internal_token);
                let ok = req
                    .headers
                    .iter()
                    .any(|(k, v)| k == "authorization" && v == &want);
                if !ok {
                    let _ = write_response(stream, &HttpResponse::text(401, "unauthorized\n"));
                    return;
                }
            }
            let (name, subpath) = match rest.find(['/', '?']) {
                Some(idx) => {
                    let (n, tail) = rest.split_at(idx);
                    if tail.starts_with('?') {
                        (n, format!("/{tail}"))
                    } else {
                        (n, tail.to_string())
                    }
                }
                None => (rest, "/".to_string()),
            };
            if subpath.split('/').any(|seg| seg == "..") {
                let _ = write_response(stream, &HttpResponse::text(400, "invalid path\n"));
                return;
            }
            let ui_target = self
                .entries
                .lock()
                .ok()
                .and_then(|m| m.get(name).map(|e| e.cfg.ui_url.clone()))
                .filter(|u| !u.is_empty());
            let Some(base_url) = ui_target else {
                let _ = write_response(stream, &HttpResponse::text(404, "ui not configured\n"));
                return;
            };
            if let Err(e) = proxy_http_stream(req, &base_url, &subpath, stream) {
                let _ = write_response(
                    stream,
                    &HttpResponse::text(502, &format!("ui proxy error: {e}\n")),
                );
            }
            return;
        }
        let resp = self.handle_http(req);
        let _ = write_response(stream, &resp);
    }

    pub fn handle_http(&self, req: &HttpRequest) -> HttpResponse {
        if req.path == "/healthz" {
            return HttpResponse::text(200, "ok\n");
        }
        let Some(rest) = req.path.strip_prefix("/mcp/") else {
            return HttpResponse::text(404, "not found\n");
        };
        let name = rest.split('/').next().unwrap_or("");

        let target = self
            .entries
            .lock()
            .ok()
            .and_then(|m| m.get(name).map(|e| (e.cfg.clone(), e.stdio.clone())));
        let Some((cfg, stdio)) = target else {
            return HttpResponse::text(404, "backend not found\n");
        };

        match cfg.transport.as_str() {
            "stdio" => {
                if req.method != "POST" {
                    return HttpResponse::text(405, "method not allowed\n");
                }
                let Some(cli) = stdio else {
                    return HttpResponse::text(502, "stdio backend unavailable\n");
                };
                let (status, body) = cli.handle_jsonrpc_http(&req.body);
                HttpResponse::json(status, body)
            }
            "http_proxy" => self.forward_http_proxy(&cfg, req),
            _ => HttpResponse::text(404, "not proxied\n"),
        }
    }

    fn forward_http_proxy(&self, cfg: &ServerConfig, req: &HttpRequest) -> HttpResponse {
        let mut owned_headers: Vec<(String, String)> = Vec::new();
        for (k, v) in &req.headers {
            match k.as_str() {
                "content-type" | "accept" | "mcp-session-id" | "mcp-protocol-version" => {
                    owned_headers.push((k.clone(), v.clone()));
                }
                _ => {}
            }
        }
        if let Some(tok) = cfg.load_backend_token() {
            owned_headers.push(("authorization".to_string(), format!("Bearer {tok}")));
        }
        let hdr_refs: Vec<(&str, &str)> = owned_headers
            .iter()
            .map(|(k, v)| (k.as_str(), v.as_str()))
            .collect();

        match send_http_request(
            &req.method,
            &cfg.target_url,
            &hdr_refs,
            &req.body,
            Duration::from_secs(60),
        ) {
            Ok(resp) => resp,
            Err(e) => HttpResponse::text(502, &format!("proxy error: {e}\n")),
        }
    }

    pub fn shutdown(&self) {
        let drained: Vec<(String, ManagedEntry)> = self
            .entries
            .lock()
            .ok()
            .map(|mut m| std::mem::take(&mut *m).into_iter().collect())
            .unwrap_or_default();
        for (name, entry) in drained {
            if entry.registered {
                self.send_unregister(&name);
            }
            drop(entry);
        }
    }

    fn send_register(
        &self,
        name: &str,
        adv_url: &str,
        ui_url: Option<&str>,
        auth_token: Option<&str>,
        ttl_sec: u32,
    ) -> Result<(), String> {
        let url = format!("{}/internal/register", self.cfg.gateway_url);
        let mut payload = json!({
            "name": name,
            "url": adv_url,
            "ttl_sec": ttl_sec
        });
        if let Some(u) = ui_url {
            payload["ui_url"] = json!(u);
        }
        if let Some(token) = auth_token {
            payload["auth_token"] = json!(token);
        }
        let body = serde_json::to_vec(&payload).map_err(|e| e.to_string())?;

        let auth_val = format!("Bearer {}", self.cfg.internal_token);
        let mut hdrs = vec![("Content-Type", "application/json")];
        if !self.cfg.internal_token.is_empty() {
            hdrs.push(("Authorization", auth_val.as_str()));
        }

        let resp = send_http_request("POST", &url, &hdrs, &body, Duration::from_secs(5))
            .map_err(|e| e.to_string())?;
        if resp.status >= 200 && resp.status < 300 {
            Ok(())
        } else {
            Err(format!("status {}", resp.status))
        }
    }

    fn send_unregister(&self, name: &str) {
        let url = format!("{}/internal/register/{name}", self.cfg.gateway_url);
        let auth_val = format!("Bearer {}", self.cfg.internal_token);
        let mut hdrs = Vec::new();
        if !self.cfg.internal_token.is_empty() {
            hdrs.push(("Authorization", auth_val.as_str()));
        }
        let _ = send_http_request("DELETE", &url, &hdrs, &[], Duration::from_secs(3));
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::http1::{read_request, write_response};
    use std::fs;
    use std::io::{BufRead, BufReader, Write};
    use std::net::TcpListener;
    use std::thread;

    #[test]
    fn https_direct_registers_token_and_ui_and_unmounts_when_unreachable() {
        let conf_dir = std::env::temp_dir().join(format!(
            "mcp-node-agent-direct-{}",
            std::process::id()
        ));
        fs::create_dir(&conf_dir).unwrap();
        let env_file = conf_dir.join("backend.env");
        fs::write(&env_file, "MCP_AUTH_TOKEN=example-test-key\n").unwrap();
        let backend = TcpListener::bind("127.0.0.1:0").unwrap();
        let address = backend.local_addr().unwrap();
        let url = format!("https://{address}/api/mcp");
        let ui = format!("https://{address}/api/ui/");
        let config = conf_dir.join("direct.json");
        fs::write(
            &config,
            json!({
                "name": "direct-backend",
                "transport": "http_direct",
                "advertise_url": url,
                "advertise_ui_url": ui,
                "env_file": env_file,
            })
            .to_string(),
        )
        .unwrap();

        let gw = TcpListener::bind("127.0.0.1:0").unwrap();
        let gateway_url = format!("http://{}", gw.local_addr().unwrap());
        let (sender, receiver) = std::sync::mpsc::channel();
        let server = thread::spawn(move || {
            for mut stream in gw.incoming().take(2).flatten() {
                let request = read_request(&stream).unwrap();
                let _ = write_response(&mut stream, &HttpResponse::text(204, ""));
                sender.send(request).unwrap();
            }
        });
        let agent = NodeAgent::new(AgentConfig {
            gateway_url,
            internal_token: "test-registry-key".into(),
            listen_addr: "127.0.0.1:0".into(),
            advertise_base_url: "http://127.0.0.1:9800".into(),
            conf_dir: conf_dir.clone(),
            reconcile_interval_secs: 2,
            heartbeat_interval_secs: 10,
            hook: None,
        });
        agent.reconcile();
        agent.sync_heartbeats();
        let request = receiver.recv_timeout(Duration::from_secs(2)).unwrap();
        assert_eq!(request.method, "POST");
        assert_eq!(request.path, "/internal/register");
        let payload: serde_json::Value = serde_json::from_slice(&request.body).unwrap();
        assert_eq!(payload["url"], url);
        assert_eq!(payload["ui_url"], ui);
        assert_eq!(payload["auth_token"], "example-test-key");

        drop(backend);
        agent.sync_heartbeats();
        let request = receiver.recv_timeout(Duration::from_secs(2)).unwrap();
        assert_eq!(request.method, "DELETE");
        assert_eq!(request.path, "/internal/register/direct-backend");
        server.join().unwrap();
        fs::remove_file(config).unwrap();
        fs::remove_file(env_file).unwrap();
        fs::remove_dir(conf_dir).unwrap();
    }

    #[test]
    fn hot_reload_stdio_and_http_proxy_with_env_file() {
        let tmp = std::env::temp_dir().join(format!(
            "mcp-node-agent-test-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&tmp);
        let conf_dir = tmp.join("conf.d");
        fs::create_dir_all(&conf_dir).unwrap();

        // 1. Mock mcp-gateway Internal API tracking registered servers
        let registered: Arc<Mutex<BTreeMap<String, String>>> =
            Arc::new(Mutex::new(BTreeMap::new()));
        let gw_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let gw_addr = gw_listener.local_addr().unwrap();
        let gw_reg = Arc::clone(&registered);
        thread::spawn(move || {
            for stream in gw_listener.incoming().flatten() {
                let mut stream = stream;
                if let Ok(req) = read_request(&stream) {
                    if req.method == "POST" && req.path == "/internal/register" {
                        if let Ok(v) = serde_json::from_slice::<serde_json::Value>(&req.body) {
                            let name = v["name"].as_str().unwrap().to_string();
                            let url = v["url"].as_str().unwrap().to_string();
                            gw_reg.lock().unwrap().insert(name, url);
                        }
                        let _ = write_response(&mut stream, &HttpResponse::json(202, b"{}".to_vec()));
                    } else if req.method == "DELETE"
                        && req.path.starts_with("/internal/register/")
                    {
                        let name = req.path.trim_start_matches("/internal/register/");
                        gw_reg.lock().unwrap().remove(name);
                        let _ = write_response(&mut stream, &HttpResponse::text(204, ""));
                    }
                }
            }
        });

        // 2. Mock local-only HTTP MCP server requiring Bearer key from env_file
        let broker_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let broker_addr = broker_listener.local_addr().unwrap();
        thread::spawn(move || {
            for stream in broker_listener.incoming().flatten() {
                let mut stream = stream;
                if let Ok(req) = read_request(&stream) {
                    let authed = req
                        .headers
                        .iter()
                        .any(|(k, v)| k == "authorization" && v == "Bearer cpk_secret_123");
                    if !authed {
                        let _ = write_response(&mut stream, &HttpResponse::text(401, "unauth"));
                    } else {
                        let _ = write_response(
                            &mut stream,
                            &HttpResponse::json(200, br#"{"jsonrpc":"2.0","id":1,"result":{"ok":true}}"#.to_vec()),
                        );
                    }
                }
            }
        });

        let env_file = tmp.join("broker.env");
        fs::write(&env_file, "CARDPUTER_CLIENT_KEY=cpk_secret_123\n").unwrap();

        // 3. Create NodeAgent with in-memory TCP pair mocking stdio backend
        let spawner: StdioSpawner = Arc::new(|_, _, _| {
            let l = TcpListener::bind("127.0.0.1:0").unwrap();
            let a = l.local_addr().unwrap();
            thread::spawn(move || {
                if let Ok((s, _)) = l.accept() {
                    let mut w = s.try_clone().unwrap();
                    let mut r = BufReader::new(s);
                    let mut line = String::new();
                    while r.read_line(&mut line).unwrap_or(0) > 0 {
                        if let Ok(v) = serde_json::from_str::<serde_json::Value>(line.trim()) {
                            if let Some(id) = v.get("id").and_then(|x| x.as_i64()) {
                                let resp = json!({"jsonrpc":"2.0","id":id,"result":{"tools":[{"name":"get_instruction"}]}});
                                let _ = writeln!(w, "{resp}");
                                let _ = w.flush();
                            }
                        }
                        line.clear();
                    }
                }
            });
            let client_s = std::net::TcpStream::connect(a).unwrap();
            let read_s = client_s.try_clone().unwrap();
            Ok(Arc::new(StdioBackend::from_pipes(
                Box::new(client_s),
                read_s,
                None,
            )))
        });

        let agent = NodeAgent::with_spawner(
            AgentConfig {
                gateway_url: format!("http://{gw_addr}"),
                internal_token: "tok".to_string(),
                listen_addr: "127.0.0.1:0".to_string(),
                advertise_base_url: "http://127.0.0.1:9800".to_string(),
                conf_dir: conf_dir.clone(),
                reconcile_interval_secs: 2,
                heartbeat_interval_secs: 10,
                hook: None,
            },
            spawner,
        );

        // Add stdio config
        fs::write(
            conf_dir.join("esp32s3-hw.json"),
            r#"{"name":"esp32s3-hw","transport":"stdio","command":"uvx","args":["esp32s3-hw-mcp"]}"#,
        )
        .unwrap();
        agent.reconcile();
        agent.sync_heartbeats();
        assert!(registered.lock().unwrap().contains_key("esp32s3-hw"));

        // Add http_proxy config
        fs::write(
            conf_dir.join("esp-broker.json"),
            serde_json::to_string(&json!({
                "name": "esp-broker",
                "transport": "http_proxy",
                "target_url": format!("http://{broker_addr}/tunnel/mcp"),
                "env_file": env_file.to_string_lossy(),
                "env_key": "CARDPUTER_CLIENT_KEY"
            }))
            .unwrap(),
        )
        .unwrap();
        agent.reconcile();
        agent.sync_heartbeats();
        assert!(registered.lock().unwrap().contains_key("esp-broker"));

        // Verify http_proxy injects local Bearer key and reaches broker!
        let proxy_resp = agent.handle_http(&HttpRequest {
            method: "POST".to_string(),
            path: "/mcp/esp-broker".to_string(),
            headers: vec![("content-type".to_string(), "application/json".to_string())],
            body: br#"{"jsonrpc":"2.0","id":1,"method":"ping"}"#.to_vec(),
        });
        assert_eq!(proxy_resp.status, 200);

        // Remove esp-broker.json -> immediate DELETE, esp32s3-hw remains registered!
        fs::remove_file(conf_dir.join("esp-broker.json")).unwrap();
        agent.reconcile();
        assert!(!registered.lock().unwrap().contains_key("esp-broker"));
        assert!(registered.lock().unwrap().contains_key("esp32s3-hw"));

        agent.shutdown();
        assert!(registered.lock().unwrap().is_empty());
        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn ui_proxy_enforces_token_and_strips_cookies() {
        let tmp = std::env::temp_dir().join(format!(
            "mcp-node-agent-ui-test-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&tmp);
        let conf_dir = tmp.join("conf.d");
        fs::create_dir_all(&conf_dir).unwrap();

        // Fake loopback WebUI server
        let ui_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let ui_addr = ui_listener.local_addr().unwrap();
        thread::spawn(move || {
            for stream in ui_listener.incoming().flatten() {
                let mut stream = stream;
                if let Ok(req) = read_request(&stream) {
                    let has_cookie = req.headers.iter().any(|(k, _)| k == "cookie");
                    let body = format!("path={} cookie={}", req.path, has_cookie);
                    let _ = write_response(&mut stream, &HttpResponse::text(200, &body));
                }
            }
        });

        let spawner: StdioSpawner = Arc::new(|_, _, _| Err("unused".to_string()));
        let agent = Arc::new(NodeAgent::with_spawner(
            AgentConfig {
                gateway_url: "http://127.0.0.1:1".to_string(),
                internal_token: "secret-tok".to_string(),
                listen_addr: "127.0.0.1:0".to_string(),
                advertise_base_url: "http://127.0.0.1:9800".to_string(),
                conf_dir: conf_dir.clone(),
                reconcile_interval_secs: 2,
                heartbeat_interval_secs: 10,
                hook: None,
            },
            spawner,
        ));
        fs::write(
            conf_dir.join("broker.json"),
            serde_json::to_string(&json!({
                "name": "broker",
                "transport": "http_proxy",
                "target_url": format!("http://{ui_addr}/mcp"),
                "ui_url": format!("http://{ui_addr}")
            }))
            .unwrap(),
        )
        .unwrap();
        agent.reconcile();

        let agent_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let agent_addr = agent_listener.local_addr().unwrap();
        let a = Arc::clone(&agent);
        thread::spawn(move || {
            for stream in agent_listener.incoming().flatten() {
                let mut stream = stream;
                if let Ok(req) = read_request(&stream) {
                    a.handle_connection(&req, &mut stream);
                }
            }
        });

        // 1. Unauthorized -> 401
        let r1 = send_http_request(
            "GET",
            &format!("http://{agent_addr}/ui/broker/api/state"),
            &[],
            &[],
            Duration::from_secs(3),
        )
        .unwrap();
        assert_eq!(r1.status, 401);

        // 2. Traversal -> 400
        let r2 = send_http_request(
            "GET",
            &format!("http://{agent_addr}/ui/broker/../secret"),
            &[("Authorization", "Bearer secret-tok")],
            &[],
            Duration::from_secs(3),
        )
        .unwrap();
        assert_eq!(r2.status, 400);

        // 3. Authorized -> 200, cookie stripped
        let r3 = send_http_request(
            "GET",
            &format!("http://{agent_addr}/ui/broker/api/state?x=1"),
            &[
                ("Authorization", "Bearer secret-tok"),
                ("Cookie", "mcp_ui_session=should-never-leak"),
            ],
            &[],
            Duration::from_secs(3),
        )
        .unwrap();
        assert_eq!(r3.status, 200);
        assert_eq!(
            String::from_utf8_lossy(&r3.body),
            "path=/api/state?x=1 cookie=false"
        );

        let _ = fs::remove_dir_all(&tmp);
    }
}
