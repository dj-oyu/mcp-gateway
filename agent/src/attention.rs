//! Receives the reports of app hooks on a loopback port, decides which of them change the state
//! of a session, and forwards those to the gateway. See docs/spec/06-attention.md §5.4.

use crate::hook::{Door, Report, table_problems, valid_name};
use crate::http1::{HttpRequest, HttpResponse, read_request, send_http_request, write_response};
use serde_json::json;
use std::collections::{HashMap, VecDeque};
use std::hash::{BuildHasher, RandomState};
use std::io::Write;
use std::net::{SocketAddr, TcpListener};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Condvar, Mutex, MutexGuard, OnceLock, PoisonError};
use std::thread;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

const DEFAULT_ADDR: &str = "127.0.0.1:9801";
const MAX_QUEUE: usize = 256;
const MAX_SOURCES: usize = 512;
const MAX_WAITS: usize = 32;
/// The gateway shows a silent session as "unknown" after two hours.
const KEEPALIVE_SECS: u64 = 30 * 60;
const MAX_BACKOFF: Duration = Duration::from_secs(60);

#[derive(Debug, Clone)]
pub struct HookConfig {
    pub addr: SocketAddr,
    node: String,
    clients_dir: String,
    file: PathBuf,
}

impl HookConfig {
    /// None while the PC has no name: the hooks are optional.
    pub fn parse(node: &str, addr: &str, clients_dir: &str, file: impl AsRef<Path>) -> Result<Option<Self>, String> {
        if node.is_empty() {
            return Ok(None);
        }
        if !valid_name(node) || node == "mcp" || node == "device" {
            return Err(format!("NODE_NAME '{node}': use up to 32 of a-z 0-9 - _ (not 'mcp' or 'device')"));
        }
        let raw = if addr.is_empty() { DEFAULT_ADDR } else { addr };
        let addr: SocketAddr = raw.parse().map_err(|_| format!("NODE_HOOK_ADDR '{raw}' is not <ip>:<port>"))?;
        if !addr.ip().is_loopback() {
            return Err(format!("NODE_HOOK_ADDR '{raw}' must be a loopback address"));
        }
        Ok(Some(Self { addr, node: node.into(), clients_dir: clients_dir.into(), file: file.as_ref().into() }))
    }
}

// --- deciding what is news ---

struct Event {
    kind: String,
    needs: String,
    text: String,
    label: String,
    at: u64,
}

#[derive(Clone)]
struct Wait {
    agent: String,
    tool: String,
    needs: String,
    text: String,
    lasting: bool,
}

#[derive(Default)]
struct Session {
    label: String,
    kind: String, // last one sent; empty after a restart of this process
    waits: Vec<Wait>,
    shown: String, // text of the wait the human sees
    sent_at: u64,
    used: u64,
}

/// The last state of every session, so that a hook per tool call does not become a message per
/// tool call. Apps do not report that a prompt was answered; it is inferred from what runs next.
#[derive(Default)]
struct Tracker {
    sessions: HashMap<String, Session>,
    ticks: u64,
}

fn source_key(r: &Report) -> String {
    format!("{}/{}", r.client, r.session)
}

impl Tracker {
    fn apply(&mut self, r: &Report, now: u64) -> Option<Event> {
        let key = source_key(r);
        if !self.sessions.contains_key(&key) && self.sessions.len() >= MAX_SOURCES {
            let oldest = self.sessions.iter().min_by_key(|(_, s)| s.used).map(|(k, _)| k.clone());
            self.sessions.remove(&oldest.unwrap_or_default());
        }
        self.ticks += 1;
        let s = self.sessions.entry(key).or_default();
        s.used = self.ticks;
        if s.label.is_empty() {
            s.label = r.label.clone();
        }
        let (kind, needs, text) = s.next(r, now)?;
        s.sent_at = now.max(s.sent_at);
        if kind != "info" {
            s.kind = kind.clone();
        }
        s.shown = if kind == "blocked" { text.clone() } else { String::new() };
        Some(Event { kind, needs, text, label: s.label.clone(), at: s.sent_at })
    }

    #[cfg(test)]
    fn len(&self) -> usize {
        self.sessions.len()
    }
}

impl Session {
    /// The kind, needs and text to send, if any.
    fn next(&mut self, r: &Report, now: u64) -> Option<(String, String, String)> {
        let waiting = !self.waits.is_empty();
        let main = r.agent.is_empty();
        match r.kind.as_str() {
            "blocked" => {
                if waiting && r.fallback {
                    return None;
                }
                if self.waits.len() == MAX_WAITS {
                    self.waits.remove(0);
                }
                self.waits.push(Wait { agent: r.agent.clone(), tool: r.wait.clone(), needs: r.needs.clone(), text: r.text.clone(), lasting: r.lasting });
                if waiting {
                    return None; // the human sees this session already
                }
            }
            "running" if r.resume && r.wait == "*" => self.waits.retain(|w| w.lasting || w.agent != r.agent),
            "running" if r.resume => {
                // Only the tool that asked proves that it was answered; others run in parallel.
                let same = |w: &Wait| !w.lasting && w.agent == r.agent && (w.tool == r.wait || w.tool.is_empty());
                if let Some(i) = self.waits.iter().position(same) {
                    self.waits.remove(i);
                }
            }
            // A subagent may still wait while the main thread is prompted or finishes.
            "done" => {
                self.waits.retain(|w| w.lasting || !w.agent.is_empty());
                for w in self.waits.iter_mut().filter(|w| w.lasting && main) {
                    w.text = format!("{}。{}", r.text, w.text.rsplit('。').next().unwrap_or_default()); // news, once
                }
            }
            "running" => self.waits.retain(|w| !w.agent.is_empty()),
            _ => self.waits.clear(),
        }

        if let Some(w) = self.waits.first() {
            let news = self.kind != "blocked" || w.text != self.shown;
            return news.then(|| ("blocked".to_string(), w.needs.clone(), w.text.clone()));
        }
        if r.kind == "running" && !waiting {
            if self.kind == "running" {
                let due = now >= self.sent_at + KEEPALIVE_SECS;
                return due.then(|| ("info".to_string(), String::new(), "作業を続けています".to_string()));
            }
            // Late reports: subagents outlive the answer, tools outlive an interrupt.
            if r.resume && (!main || r.wait == "*" || self.kind == "closed") {
                return None;
            }
        }
        (r.kind != self.kind).then(|| (r.kind.clone(), r.needs.clone(), r.text.clone()))
    }
}

// --- delivery ---

struct Pending {
    id: String,
    source: String,
    kind: String,
    body: Vec<u8>,
}

/// Events on their way to the gateway, in RAM only.
#[derive(Default)]
struct Outbox {
    queue: Mutex<VecDeque<Pending>>,
    filled: Condvar,
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

impl Outbox {
    /// When full, gives up progress first, then what a newer event of the session replaced.
    fn push(&self, p: Pending) {
        let mut q = lock(&self.queue);
        if q.len() >= MAX_QUEUE {
            let replaced = |i: usize| q.iter().skip(i + 1).any(|later| later.source == q[i].source);
            let victim = (0..q.len())
                .find(|&i| q[i].kind == "info")
                .or_else(|| (0..q.len()).find(|&i| replaced(i)))
                .unwrap_or(0);
            q.remove(victim);
            eprintln!("mcp-node-agent: attention queue is full, dropped one event");
        }
        q.push_back(p);
        self.filled.notify_one();
    }

    /// Waits for the oldest event. It stays queued until `done`.
    fn front(&self) -> (String, String, Vec<u8>) {
        let q = lock(&self.queue);
        let q = self.filled.wait_while(q, |q| q.is_empty()).unwrap_or_else(PoisonError::into_inner);
        (q[0].id.clone(), q[0].kind.clone(), q[0].body.clone())
    }

    fn done(&self, id: &str) {
        lock(&self.queue).retain(|p| p.id != id);
    }

    #[cfg(test)]
    fn ids(&self) -> Vec<String> {
        lock(&self.queue).iter().map(|p| p.id.clone()).collect()
    }
}

/// The standard library has no random API. SipHash with a key from the operating system's
/// generator is unpredictable to anyone who does not know the key.
pub fn random_hex(bytes: usize) -> String {
    let key = RandomState::new();
    let mut out: String = (0..bytes.div_ceil(8)).map(|i| format!("{:016x}", key.hash_one(i))).collect();
    out.truncate(bytes * 2);
    out
}

pub fn same_secret(a: &str, b: &str) -> bool {
    a.len() == b.len() && a.bytes().zip(b.bytes()).fold(0, |d, (x, y)| d | (x ^ y)) == 0
}

pub struct HookService {
    node: String,
    events_url: String,
    gateway_auth: String,
    token: String,
    tracker: Mutex<Tracker>,
    outbox: Outbox,
}

impl HookService {
    fn new(node: &str, gateway_url: &str, internal_token: &str, token: String) -> Arc<Self> {
        Arc::new(Self {
            node: node.to_string(),
            events_url: format!("{gateway_url}/internal/attention/events"),
            gateway_auth: format!("Bearer {internal_token}"),
            token,
            tracker: Mutex::default(),
            outbox: Outbox::default(),
        })
    }

    /// Web pages can reach loopback ports too, hence the checks besides the token.
    fn handle(&self, req: &HttpRequest) -> HttpResponse {
        let header = |name: &str| req.headers.iter().find(|(k, _)| k == name).map_or("", |(_, v)| v.as_str());
        let host = header("host");
        let host = host.rsplit_once(':').map_or(host, |(h, _)| h);
        if !["127.0.0.1", "localhost", "[::1]"].contains(&host) || req.headers.iter().any(|(k, _)| k == "origin") {
            return HttpResponse::text(403, "forbidden\n");
        }
        let token = header("authorization").strip_prefix("Bearer ").unwrap_or_default();
        if !same_secret(token, &self.token) {
            return HttpResponse::text(401, "unauthorized\n");
        }
        if req.method != "POST" || req.path != "/hook" {
            return HttpResponse::text(404, "not found\n");
        }
        let Ok(r) = serde_json::from_slice::<Report>(&req.body) else {
            return HttpResponse::text(400, "not a report\n");
        };
        let known = ["running", "blocked", "done", "failed", "closed"].contains(&r.kind.as_str());
        if !known || !valid_name(&r.client) || r.session.is_empty() || r.session.chars().count() > 128 {
            return HttpResponse::text(400, "not a report\n");
        }
        let now = SystemTime::now().duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs());
        // Queued under the same lock, so that the order of decisions is the order of delivery.
        let mut tracker = lock(&self.tracker);
        if let Some(e) = tracker.apply(&r, now) {
            let id = random_hex(16);
            let mut body = json!({
                "id": id,
                "source": {"node": self.node, "client": r.client, "session": r.session, "label": e.label},
                "kind": e.kind,
                "occurred_at": e.at,
            });
            for (key, value) in [("needs", e.needs), ("text", e.text)] {
                if !value.is_empty() {
                    body[key] = json!(value);
                }
            }
            self.outbox.push(Pending { id, source: source_key(&r), kind: e.kind, body: body.to_string().into_bytes() });
        }
        HttpResponse::text(202, "")
    }

    /// Sends one event at a time, forever. The order matters more than speed.
    fn deliver(&self, first_backoff: Duration) {
        let headers = [("Content-Type", "application/json"), ("Authorization", self.gateway_auth.as_str())];
        let mut backoff = first_backoff;
        loop {
            let (id, kind, body) = self.outbox.front();
            let problem = match send_http_request("POST", &self.events_url, &headers, &body, Duration::from_secs(10)) {
                Ok(resp) if resp.status == 429 || resp.status >= 500 => format!("status {}", resp.status),
                Ok(resp) => {
                    // Both cases are for a person to fix; trying again would not help.
                    let answer = String::from_utf8_lossy(&resp.body);
                    if resp.status != 202 {
                        eprintln!("mcp-node-agent: gateway refused a '{kind}' event ({}): {}", resp.status, answer.trim());
                    } else if answer.contains("accepted_with_warnings") {
                        eprintln!("mcp-node-agent: gateway accepted a '{kind}' event with warnings: {}", answer.trim());
                    }
                    self.outbox.done(&id);
                    backoff = first_backoff;
                    continue;
                }
                Err(e) => e.to_string(),
            };
            if backoff == first_backoff {
                eprintln!("mcp-node-agent: cannot deliver attention events, will keep trying: {problem}");
            }
            thread::sleep(backoff);
            backoff = (backoff * 2).min(MAX_BACKOFF);
        }
    }
}

static SERVICE: OnceLock<Arc<HookService>> = OnceLock::new();

/// Puts a notice about a conversation on the human's list. Without hooks there is no list.
pub fn tell(session: &str, label: &str, text: &str) {
    if let Some(s) = SERVICE.get() {
        s.outbox.push(notice(&s.node, session, label, text));
    }
}

fn notice(node: &str, session: &str, label: &str, text: &str) -> Pending {
    let id = random_hex(16);
    let now = SystemTime::now().duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs());
    let body = json!({
        "id": id,
        "source": {"node": node, "client": "talk", "session": session, "label": label},
        "kind": "done", "needs": "info", "text": text, "occurred_at": now,
    });
    Pending { id, source: format!("talk/{session}"), kind: "done".to_string(), body: body.to_string().into_bytes() }
}

/// Replaces a file that only this user may read.
pub fn write_private(file: &Path, body: &[u8]) -> std::io::Result<()> {
    if let Some(dir) = file.parent() {
        std::fs::create_dir_all(dir)?;
    }
    let tmp = file.with_extension("tmp");
    let _ = std::fs::remove_file(&tmp);
    let mut options = std::fs::OpenOptions::new();
    options.write(true).create_new(true);
    // On Windows the profile folder is already closed to other users.
    #[cfg(unix)]
    std::os::unix::fs::OpenOptionsExt::mode(&mut options, 0o600);
    options.open(&tmp)?.write_all(body)?;
    std::fs::rename(&tmp, file)
}

/// Runs the hook door in the background. Its failures never stop the agent's main work.
pub fn start(cfg: HookConfig, gateway_url: &str, internal_token: &str) {
    for p in table_problems(&cfg.clients_dir) {
        eprintln!("mcp-node-agent: ignoring hook table {p}");
    }
    if internal_token.is_empty() {
        eprintln!("mcp-node-agent: GW_INTERNAL_TOKEN is empty, the gateway will refuse attention events");
    }
    let token = random_hex(32);
    let service = HookService::new(&cfg.node, gateway_url, internal_token, token.clone());
    let sender = Arc::clone(&service);
    let _ = SERVICE.set(Arc::clone(&service));
    thread::spawn(move || sender.deliver(Duration::from_secs(2)));
    thread::spawn(move || {
        let mut complained = false;
        let listener = loop {
            match TcpListener::bind(cfg.addr) {
                Ok(l) => break l,
                Err(e) if !complained => {
                    eprintln!("mcp-node-agent: hook port {} unavailable, will keep trying: {e}", cfg.addr);
                    complained = true;
                }
                Err(_) => {}
            }
            thread::sleep(Duration::from_secs(10));
        };
        // Written after the port is ours, so that it never points at someone else.
        let addr = listener.local_addr().unwrap_or(cfg.addr).to_string();
        let door = Door { addr: addr.clone(), token, clients_dir: cfg.clients_dir.clone() };
        // Lets hooks find the port and the token. Replaced at every start.
        if let Err(e) = serde_json::to_vec(&door).map_err(Into::into).and_then(|b| write_private(&cfg.file, &b)) {
            eprintln!("mcp-node-agent: hooks are off, cannot write {}: {e}", cfg.file.display());
            return;
        }
        eprintln!("mcp-node-agent hooks on {addr} (node={}, file={})", cfg.node, cfg.file.display());
        for mut stream in listener.incoming().flatten() {
            let service = Arc::clone(&service);
            thread::spawn(move || {
                let _ = stream.set_read_timeout(Some(Duration::from_secs(5)));
                let _ = stream.set_write_timeout(Some(Duration::from_secs(5)));
                if let Ok(req) = read_request(&stream) {
                    let _ = write_response(&mut stream, &service.handle(&req));
                }
            });
        }
    });
}

#[cfg(test)]
#[path = "attention_tests.rs"]
mod tests;
