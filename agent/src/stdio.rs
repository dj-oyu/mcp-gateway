use serde_json::{Value, json};
use std::collections::{BTreeMap, HashMap};
use std::io::{BufRead, BufReader, Write};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicI64, Ordering};
use std::sync::{Arc, Mutex, mpsc};
use std::thread;
use std::time::Duration;

type PendingMap = Arc<Mutex<HashMap<i64, mpsc::SyncSender<Value>>>>;

/// RAII guard that unconditionally removes an entry from the pending map on drop
/// (timeout, error, or normal completion), guaranteeing zero memory leaks.
struct PendingGuard {
    pending: PendingMap,
    id: i64,
}

impl Drop for PendingGuard {
    fn drop(&mut self) {
        if let Ok(mut map) = self.pending.lock() {
            map.remove(&self.id);
        }
    }
}

pub struct StdioBackend {
    child: Mutex<Option<Child>>,
    stdin: Mutex<Box<dyn Write + Send>>,
    pending: PendingMap,
    next_id: AtomicI64,
    alive: Arc<AtomicBool>,
    initialized: Mutex<bool>,
}

impl StdioBackend {
    pub fn spawn(
        command: &str,
        args: &[String],
        env: &BTreeMap<String, String>,
    ) -> Result<Self, String> {
        let mut child = Command::new(command)
            .args(args)
            .envs(env)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit())
            .spawn()
            .map_err(|e| format!("spawn {command}: {e}"))?;

        let stdin: ChildStdin = child
            .stdin
            .take()
            .ok_or_else(|| "missing child stdin".to_string())?;
        let stdout = child
            .stdout
            .take()
            .ok_or_else(|| "missing child stdout".to_string())?;

        Ok(Self::from_pipes(Box::new(stdin), stdout, Some(child)))
    }

    pub fn from_pipes<R: std::io::Read + Send + 'static>(
        stdin: Box<dyn Write + Send>,
        stdout: R,
        child: Option<Child>,
    ) -> Self {
        let pending: PendingMap = Arc::new(Mutex::new(HashMap::new()));
        let alive = Arc::new(AtomicBool::new(true));

        let reader_pending = Arc::clone(&pending);
        let reader_alive = Arc::clone(&alive);
        thread::spawn(move || {
            let mut reader = BufReader::new(stdout);
            let mut line = String::new();
            loop {
                line.clear();
                match reader.read_line(&mut line) {
                    Ok(0) | Err(_) => break,
                    Ok(_) => {
                        let trimmed = line.trim();
                        if trimmed.is_empty() {
                            continue;
                        }
                        if let Ok(val) = serde_json::from_str::<Value>(trimmed) {
                            if let Some(id) = val.get("id").and_then(|v| v.as_i64()) {
                                let tx = reader_pending
                                    .lock()
                                    .ok()
                                    .and_then(|mut map| map.remove(&id));
                                if let Some(tx) = tx {
                                    let _ = tx.try_send(val);
                                }
                            }
                        }
                    }
                }
            }
            reader_alive.store(false, Ordering::SeqCst);
            // Drop all pending senders so waiting callers wake up immediately.
            if let Ok(mut map) = reader_pending.lock() {
                map.clear();
            }
        });

        Self {
            child: Mutex::new(child),
            stdin: Mutex::new(stdin),
            pending,
            next_id: AtomicI64::new(1),
            alive,
            initialized: Mutex::new(false),
        }
    }

    pub fn is_alive(&self) -> bool {
        self.alive.load(Ordering::SeqCst)
    }

    pub fn ensure_initialized(&self, timeout: Duration) -> Result<(), String> {
        let mut init_guard = self.initialized.lock().map_err(|_| "lock poisoned")?;
        if *init_guard {
            return Ok(());
        }
        let _ = self.rpc_call(
            "initialize",
            json!({
                "protocolVersion": "2025-03-26",
                "capabilities": {},
                "clientInfo": { "name": "mcp-node-agent", "version": "0.1.0" }
            }),
            timeout,
        )?;
        let _ = self.notify("notifications/initialized");
        *init_guard = true;
        Ok(())
    }

    fn notify(&self, method: &str) -> Result<(), String> {
        let mut payload =
            serde_json::to_vec(&json!({ "jsonrpc": "2.0", "method": method }))
                .map_err(|e| e.to_string())?;
        payload.push(b'\n');
        let mut w = self.stdin.lock().map_err(|_| "stdin lock poisoned")?;
        w.write_all(&payload).map_err(|e| e.to_string())?;
        w.flush().map_err(|e| e.to_string())
    }

    pub fn rpc_call(&self, method: &str, params: Value, timeout: Duration) -> Result<Value, String> {
        if !self.is_alive() {
            return Err("stdio backend is not alive".to_string());
        }
        let id = self.next_id.fetch_add(1, Ordering::SeqCst);
        let (tx, rx) = mpsc::sync_channel::<Value>(1);

        {
            let mut map = self.pending.lock().map_err(|_| "pending lock poisoned")?;
            if !self.is_alive() {
                return Err("stdio backend closed".to_string());
            }
            map.insert(id, tx);
        }
        let _guard = PendingGuard {
            pending: Arc::clone(&self.pending),
            id,
        };

        let mut payload = serde_json::to_vec(&json!({
            "jsonrpc": "2.0",
            "id": id,
            "method": method,
            "params": params
        }))
        .map_err(|e| e.to_string())?;
        payload.push(b'\n');

        {
            let mut w = self.stdin.lock().map_err(|_| "stdin lock poisoned")?;
            w.write_all(&payload).map_err(|e| e.to_string())?;
            w.flush().map_err(|e| e.to_string())?;
        }

        let resp = rx
            .recv_timeout(timeout)
            .map_err(|e| format!("stdio rpc {method} failed: {e}"))?;

        if let Some(err) = resp.get("error") {
            return Err(format!("rpc error: {err}"));
        }
        Ok(resp.get("result").cloned().unwrap_or(Value::Null))
    }

    pub fn handle_jsonrpc_http(&self, body: &[u8]) -> (u16, Vec<u8>) {
        let Ok(req) = serde_json::from_slice::<Value>(body) else {
            return (
                400,
                serde_json::to_vec(&json!({"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"}}))
                    .unwrap_or_default(),
            );
        };
        let id = req.get("id").cloned();
        let method = req.get("method").and_then(|v| v.as_str()).unwrap_or("");
        let params = req.get("params").cloned().unwrap_or_else(|| json!({}));

        if id.is_none() || id.as_ref().is_some_and(Value::is_null) {
            return (202, Vec::new());
        }
        let id_val = id.unwrap();

        let timeout = Duration::from_secs(30);
        let result = match method {
            "initialize" => self.ensure_initialized(timeout).map(|()| {
                json!({
                    "protocolVersion": "2025-03-26",
                    "capabilities": { "tools": {}, "resources": {} },
                    "serverInfo": { "name": "mcp-node-agent-stdio", "version": "0.1.0" }
                })
            }),
            "tools/list" | "resources/list" | "tools/call" | "resources/read" => self
                .ensure_initialized(timeout)
                .and_then(|()| self.rpc_call(method, params, timeout)),
            _ => Err(format!("unsupported method: {method}")),
        };

        let resp_json = match result {
            Ok(res) => json!({ "jsonrpc": "2.0", "id": id_val, "result": res }),
            Err(msg) => json!({
                "jsonrpc": "2.0",
                "id": id_val,
                "error": { "code": -32000, "message": msg }
            }),
        };
        (200, serde_json::to_vec(&resp_json).unwrap_or_default())
    }
}

impl Drop for StdioBackend {
    fn drop(&mut self) {
        self.alive.store(false, Ordering::SeqCst);
        if let Ok(mut guard) = self.child.lock() {
            if let Some(mut child) = guard.take() {
                let _ = child.kill();
                let _ = child.wait();
            }
        }
    }
}
