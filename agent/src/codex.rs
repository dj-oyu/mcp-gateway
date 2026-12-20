//! Reads the conversations of Codex through its app-server (docs/spec/07-conversation.md §3).
//!
//! The same connection could run commands and write files. Only the methods in `Method` are ever
//! sent, and requests from the server (permissions) are left for the human at the terminal.

use crate::hook::{folder_name, home_dir};
use crate::talk::{Conversation, Entry, Image, Page, Problem, shorten};
use crate::ws::{handshake, read_message, write_frame};
use serde_json::{Value, json};
use std::io::{BufReader, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::mpsc::{Receiver, channel};
use std::sync::{Arc, Mutex, PoisonError};
use std::thread;
use std::time::{Duration, Instant};

const TIMEOUT: Duration = Duration::from_secs(20);
const CONVERSATIONS: usize = 30;
const ENTRIES: usize = 50;
const MAX_TEXT: usize = 64 << 10;
const MAX_DETAIL: usize = 8 << 10;
const MAX_IMAGE: usize = 10 << 20;

#[derive(Clone, Copy)]
enum Method {
    Initialize,
    ThreadList,
    ItemsList,
    ThreadRead,
    ItemsRead,
}

impl Method {
    fn name(self) -> &'static str {
        match self {
            Method::Initialize => "initialize",
            Method::ThreadList => "thread/list",
            Method::ItemsList => "thread/items/list",
            Method::ThreadRead => "thread/read",
            Method::ItemsRead => "thread/items/read",
        }
    }
}

type Writer = Arc<Mutex<Box<dyn Write + Send>>>;

pub struct Codex {
    out: Writer,
    answers: Receiver<Value>,
    last_id: u64,
    timeout: Duration,
    proxy: Option<Child>,
}

impl Drop for Codex {
    fn drop(&mut self) {
        if let Some(p) = &mut self.proxy {
            let _ = p.kill();
            let _ = p.wait();
        }
    }
}

fn offline(e: impl std::fmt::Display) -> Problem {
    Problem::Offline(e.to_string())
}

fn send(out: &Writer, opcode: u8, body: &[u8]) -> std::io::Result<()> {
    write_frame(&mut *out.lock().unwrap_or_else(PoisonError::into_inner), opcode, body)
}

/// A service has a shorter PATH than the user's shell.
fn program() -> PathBuf {
    if let Some(p) = std::env::var_os("NODE_CODEX").filter(|p| !p.is_empty()) {
        return p.into();
    }
    let name = format!("codex{}", std::env::consts::EXE_SUFFIX);
    let path = std::env::var_os("PATH").unwrap_or_default();
    let local = std::env::var_os("LOCALAPPDATA").map(|d| Path::new(&d).join("Microsoft/WinGet/Links"));
    std::env::split_paths(&path)
        .chain([Path::new(&home_dir()).join(".local/bin")])
        .chain(local)
        .map(|d| d.join(&name))
        .find(|f| f.is_file())
        .unwrap_or_else(|| name.into())
}

impl Codex {
    /// Joins the app-server that already runs. Never starts one.
    pub fn connect() -> Result<Codex, Problem> {
        let mut cmd = Command::new(program());
        cmd.args(["app-server", "proxy"]).stdin(Stdio::piped()).stdout(Stdio::piped()).stderr(Stdio::null());
        #[cfg(windows)]
        std::os::windows::process::CommandExt::creation_flags(&mut cmd, 0x0800_0000); // no console window
        let mut proxy = cmd.spawn().map_err(|e| Problem::Offline(format!("codex を起動できません（{e}）")))?;
        let (Some(r), Some(w)) = (proxy.stdout.take(), proxy.stdin.take()) else {
            return Err(offline("no pipes"));
        };
        // A proxy that hangs in the handshake is killed, which ends the read below.
        let proxy = Arc::new(Mutex::new(Some(proxy)));
        let (done, waiting) = channel::<()>();
        let guard = Arc::clone(&proxy);
        let watch = thread::spawn(move || {
            if waiting.recv_timeout(TIMEOUT).is_err()
                && let Some(p) = guard.lock().unwrap_or_else(PoisonError::into_inner).as_mut()
            {
                let _ = p.kill();
            }
        });
        let joined = Codex::over(r, w, TIMEOUT);
        let _ = done.send(());
        let _ = watch.join();
        let mut child = proxy.lock().unwrap_or_else(PoisonError::into_inner).take();
        match joined {
            Ok(mut c) => {
                c.proxy = child;
                Ok(c)
            }
            Err(e) => {
                if let Some(p) = &mut child {
                    let _ = p.kill();
                    let _ = p.wait();
                }
                Err(match e {
                    Problem::Offline(why) => Problem::Offline(format!("常駐サーバーが動いていないようです（{why}）")),
                    other => other,
                })
            }
        }
    }

    fn over(r: impl Read + Send + 'static, mut w: impl Write + Send + 'static, timeout: Duration) -> Result<Codex, Problem> {
        let mut r = BufReader::new(r);
        handshake(&mut r, &mut w).map_err(offline)?;
        let out: Writer = Arc::new(Mutex::new(Box::new(w)));
        let (tx, answers) = channel();
        let back = Arc::clone(&out);
        // Ends with the connection. Dropping `tx` is what tells a waiting call.
        thread::spawn(move || {
            while let Ok(Some(m)) = read_message(&mut r, &mut |p| send(&back, 0xA, p)) {
                let Ok(v) = serde_json::from_slice::<Value>(&m) else { break };
                if v.get("method").is_none() && tx.send(v).is_err() {
                    break;
                }
            }
        });
        let mut c = Codex { out, answers, last_id: 0, timeout, proxy: None };
        c.call(Method::Initialize, json!({
            "clientInfo": {"name": "mcp-node-agent", "version": env!("CARGO_PKG_VERSION")},
            "capabilities": {"experimentalApi": true},
        }))?;
        send(&c.out, 0x1, json!({"method": "initialized"}).to_string().as_bytes()).map_err(offline)?;
        Ok(c)
    }

    fn call(&mut self, method: Method, params: Value) -> Result<Value, Problem> {
        self.last_id += 1;
        let body = json!({"id": self.last_id, "method": method.name(), "params": params}).to_string();
        send(&self.out, 0x1, body.as_bytes()).map_err(offline)?;
        let until = Instant::now() + self.timeout;
        loop {
            let left = until.saturating_duration_since(Instant::now());
            let mut v = self.answers.recv_timeout(left).map_err(offline)?;
            if v["id"] != self.last_id {
                continue; // the answer to a call that was given up
            }
            if let Some(e) = v.get("error") {
                let why: String = e["message"].as_str().unwrap_or("error").chars().take(120).collect();
                return Err(if why.contains("unknown variant") || why.contains("missing field") {
                    Problem::Unsupported(why)
                } else {
                    Problem::Refused(why)
                });
            }
            return Ok(v["result"].take());
        }
    }

    /// The most recently used first.
    pub fn conversations(&mut self, cursor: Option<&str>, home: &str) -> Result<Page<Conversation>, Problem> {
        let r = self.call(Method::ThreadList, json!({"limit": CONVERSATIONS, "sortKey": "updated_at", "cursor": cursor}))?;
        Ok(Page { items: list(&r)?.iter().map(|t| conversation(t, home)).collect(), next: next(&r), conversation: None })
    }

    /// One page, oldest first. `next` leads to the page before it. The newest page also says how the
    /// conversation is, and starts at the entry `since` if that is still on it.
    pub fn history(&mut self, id: &str, cursor: Option<&str>, since: Option<&str>, home: &str) -> Result<Page<Entry>, Problem> {
        plain(id)?;
        // Asked first: "idle" must not arrive together with entries from before the end.
        let conversation = match cursor {
            Some(_) => None,
            None => {
                let r = self.call(Method::ThreadRead, json!({"threadId": id, "includeTurns": false}))?;
                Some(conversation(&r["thread"], home))
            }
        };
        let ask = json!({"threadId": id, "limit": ENTRIES, "sortDirection": "desc", "cursor": cursor});
        let r = self.call(Method::ItemsList, ask)?;
        let mut items: Vec<Entry> = list(&r)?.iter().rev().filter_map(entry).collect();
        if let Some(i) = items.iter().position(|e| Some(e.id.as_str()) == since) {
            items.drain(..i);
        }
        Ok(Page { items, next: next(&r), conversation })
    }

    /// Picture number `n` of one entry. Only what the record of Codex names can be reached.
    pub fn image(&mut self, id: &str, turn: &str, item: &str, n: usize) -> Result<Image, Problem> {
        for part in [id, turn, item] {
            plain(part)?;
        }
        let r = self.call(Method::ItemsRead, json!({"threadId": id, "turnId": turn, "itemIds": [item]}))?;
        let found = list(&r)?.iter().map(|e| &e["item"]).find(|i| i["id"] == item);
        let Some(source) = found.and_then(|i| pictures(i).get(n).copied()) else {
            return Err(Problem::Refused("この画像は見つかりません".to_string()));
        };
        load(source.unwrap_or_default())
    }
}

fn plain(id: &str) -> Result<(), Problem> {
    if (1..=128).contains(&id.len()) && id.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_') {
        return Ok(());
    }
    Err(Problem::Refused("ID が正しくありません".to_string()))
}

/// Where the pictures of an item are: paths and data URLs. None for a picture kept elsewhere.
fn pictures(item: &Value) -> Vec<Option<&str>> {
    match item["type"].as_str().unwrap_or_default() {
        "userMessage" => item["content"].as_array().into_iter().flatten().filter_map(|c| match c["type"].as_str()? {
            "image" => Some(c["url"].as_str()),
            "localImage" => Some(c["path"].as_str()),
            _ => None,
        }).collect(),
        "imageView" => vec![item["path"].as_str()],
        "imageGeneration" => item["savedPath"].as_str().map(Some).into_iter().collect(),
        _ => Vec::new(),
    }
}

fn load(source: &str) -> Result<Image, Problem> {
    let refuse = |why: &str| Problem::Refused(why.to_string());
    let body = if let Some(data) = source.strip_prefix("data:") {
        let (_, data) = data.split_once(";base64,").ok_or_else(|| refuse("この形式の画像は表示できません"))?;
        if data.len() / 4 * 3 > MAX_IMAGE {
            return Err(refuse("画像が大きすぎます（10 MiB まで）"));
        }
        from_base64(data).ok_or_else(|| refuse("画像が壊れています"))?
    } else {
        let path = Path::new(source);
        if !on_this_machine(path) {
            return Err(refuse("この機器に保存されていない画像です"));
        }
        // Checked before opening: a pipe or a device would never end.
        if !std::fs::metadata(path).is_ok_and(|m| m.is_file()) {
            return Err(refuse("画像は、この機器からもう消えています"));
        }
        let mut body = Vec::new();
        std::fs::File::open(path)
            .and_then(|f| f.take(MAX_IMAGE as u64 + 1).read_to_end(&mut body))
            .map_err(|e| Problem::Refused(format!("画像を読めません（{e}）")))?;
        if body.len() > MAX_IMAGE {
            return Err(refuse("画像が大きすぎます（10 MiB まで）"));
        }
        body
    };
    // The name of a file proves nothing. This also leaves out SVG, which can hold scripts.
    let kind = match body.as_slice() {
        [0x89, b'P', b'N', b'G', b'\r', b'\n', 0x1A, b'\n', ..] => "image/png",
        [0xFF, 0xD8, 0xFF, ..] => "image/jpeg",
        [b'G', b'I', b'F', b'8', b'7' | b'9', b'a', ..] => "image/gif",
        [b'R', b'I', b'F', b'F', _, _, _, _, b'W', b'E', b'B', b'P', ..] => "image/webp",
        _ => return Err(refuse("この形式の画像は表示できません")),
    };
    Ok(Image { kind, body })
}

/// Opening a network path on Windows would send the user's credentials to that host.
fn on_this_machine(path: &Path) -> bool {
    #[cfg(windows)]
    {
        use std::path::{Component, Prefix};
        let Some(Component::Prefix(p)) = path.components().next() else { return false };
        path.is_absolute() && matches!(p.kind(), Prefix::Disk(_) | Prefix::VerbatimDisk(_))
    }
    #[cfg(not(windows))]
    path.is_absolute()
}

fn from_base64(s: &str) -> Option<Vec<u8>> {
    let s = s.trim_end_matches('=').as_bytes();
    let mut out = Vec::with_capacity(s.len() / 4 * 3 + 2);
    for four in s.chunks(4) {
        let mut n = 0u32;
        for i in 0..4 {
            let six = match four.get(i).copied() {
                Some(b @ b'A'..=b'Z') => b - b'A',
                Some(b @ b'a'..=b'z') => b - b'a' + 26,
                Some(b @ b'0'..=b'9') => b - b'0' + 52,
                Some(b'+') => 62,
                Some(b'/') => 63,
                None => 0,
                _ => return None,
            };
            n = n << 6 | u32::from(six);
        }
        if four.len() == 1 {
            return None;
        }
        out.extend(&n.to_be_bytes()[1..four.len()]);
    }
    Some(out)
}

fn list(r: &Value) -> Result<&Vec<Value>, Problem> {
    r["data"].as_array().ok_or_else(|| Problem::Unsupported("the answer has no data".to_string()))
}

fn next(r: &Value) -> Option<String> {
    r["nextCursor"].as_str().map(str::to_string)
}

fn text(v: &Value) -> String {
    v.as_str().unwrap_or_default().to_string()
}

fn conversation(t: &Value, home: &str) -> Conversation {
    let status = &t["status"];
    let state = match status["type"].as_str() {
        Some("idle") => "idle",
        Some("active") if status["activeFlags"].as_array().is_some_and(|f| !f.is_empty()) => "blocked",
        Some("active") => "active",
        _ => "closed",
    };
    let first_line = t["preview"].as_str().unwrap_or_default().trim().lines().next().unwrap_or_default();
    Conversation {
        client: "codex",
        id: text(&t["id"]),
        name: t["name"].as_str().filter(|n| !n.is_empty()).unwrap_or(first_line).chars().take(80).collect(),
        folder: folder_name(t["cwd"].as_str().unwrap_or_default(), home),
        state,
        can_reply: matches!(state, "idle" | "active") && t["canAcceptDirectInput"] != false,
        updated_at: t["updatedAt"].as_i64().unwrap_or_default(),
    }
}

/// None for what is not shown: the model's reasoning, and entries that make no sense.
fn entry(e: &Value) -> Option<Entry> {
    let i = &e["item"];
    let kind_of_item = i["type"].as_str()?;
    let label = |first: &str, rest: &Value| match rest.as_str() {
        Some(r) if !r.is_empty() => format!("{first}: {r}"),
        _ => first.to_string(),
    };
    let compact = |v: &Value| if v.is_null() { String::new() } else { v.to_string() };
    let (kind, shown, detail) = match kind_of_item {
        "reasoning" => return None,
        "userMessage" => {
            let mut parts = Vec::new();
            for c in i["content"].as_array()? {
                match c["type"].as_str().unwrap_or_default() {
                    "text" => parts.push(text(&c["text"])),
                    "image" | "localImage" => {}
                    "skill" => parts.push(format!("${}", text(&c["name"]))),
                    "mention" => parts.push(format!("@{}", text(&c["name"]))),
                    "audio" | "localAudio" => parts.push("（音声）".to_string()),
                    other => parts.push(format!("（{other}）")),
                }
            }
            ("user", parts.join("\n"), String::new())
        }
        "agentMessage" | "plan" => ("assistant", text(&i["text"]), String::new()),
        "commandExecution" => ("command", text(&i["command"]), text(&i["aggregatedOutput"])),
        "fileChange" => {
            let changes = i["changes"].as_array()?;
            let names: Vec<String> = changes.iter().map(|c| {
                let what = match c["kind"]["type"].as_str() {
                    Some("add") => "追加",
                    Some("delete") => "削除",
                    _ => "変更",
                };
                format!("{what} {}", text(&c["path"]))
            }).collect();
            let diffs: Vec<String> = changes.iter().map(|c| format!("{}\n{}", text(&c["path"]), text(&c["diff"]))).collect();
            ("file_change", names.join("\n"), diffs.join("\n\n"))
        }
        "webSearch" => ("tool", label("Web 検索", &i["query"]), String::new()),
        "mcpToolCall" => ("tool", format!("{} / {}", text(&i["server"]), text(&i["tool"])), compact(&i["arguments"])),
        "dynamicToolCall" => ("tool", text(&i["tool"]), compact(&i["arguments"])),
        "collabAgentToolCall" => ("tool", label("サブエージェント", &i["tool"]), text(&i["prompt"])),
        "subAgentActivity" => ("tool", label("サブエージェント", &i["kind"]), String::new()),
        "imageView" => ("tool", label("画像を見た", &json!(folder_name(&text(&i["path"]), ""))), String::new()),
        "imageGeneration" => ("tool", "画像を作った".to_string(), String::new()),
        "contextCompaction" => ("notice", "会話が要約された".to_string(), String::new()),
        // Codex adds kinds often. Say so rather than hide that something happened.
        other => ("notice", format!("この版では表示できない項目: {other}"), String::new()),
    };
    let (shown, cut_text) = shorten(&shown, MAX_TEXT);
    let (detail, cut_detail) = shorten(&detail, MAX_DETAIL);
    Some(Entry {
        id: text(&i["id"]),
        turn: text(&e["turnId"]),
        kind,
        at: [&e["startedAtMs"], &i["startedAtMs"]].iter().find_map(|v| v.as_i64()),
        text: shown,
        detail,
        status: text(&i["status"]),
        exit: i["exitCode"].as_i64(),
        images: pictures(i).len(),
        cut: cut_text || cut_detail,
    })
}

#[cfg(test)]
#[path = "codex_tests.rs"]
mod tests;
