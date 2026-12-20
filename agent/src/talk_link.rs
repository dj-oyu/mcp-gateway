//! The connection to mcp-talk (docs/spec/07-conversation.md §4.2). This machine calls out and opens
//! no port. It is off until `mcp-node-agent talk enable`, and `talk disable` works without the server.

use crate::attention::write_private;
use crate::codex::Codex;
use crate::hook::{door_file, home_dir};
use crate::http1::{HttpResponse, parse_http_url, send_http_request};
use crate::talk::{Image, Problem};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::net::Ipv4Addr;
use std::path::{Path, PathBuf};
use std::thread;
use std::time::Duration;

/// Longer than the server holds a call that has nothing to do.
const POLL: Duration = Duration::from_secs(40);
const CALL: Duration = Duration::from_secs(20);

#[derive(Serialize, Deserialize, Clone, PartialEq)]
pub struct Link {
    server: String,
    node: String,
    key: String,
}

#[derive(Deserialize, Default)]
#[serde(default)]
struct Ask {
    id: String,
    op: String,
    client: String,
    conversation: String,
    cursor: String,
    since: String,
    turn: String,
    item: String,
    n: usize,
}

#[derive(Debug)]
enum Reply {
    Json(Value),
    Image(Image),
}

fn link_file() -> PathBuf {
    door_file().with_file_name("talk.json")
}

fn read_link(file: &Path) -> Option<Link> {
    serde_json::from_slice(&std::fs::read(file).ok()?).ok()
}

/// The key travels without TLS, so only over WireGuard or within this machine.
fn checked_server(url: &str) -> Result<String, String> {
    let url = url.trim_end_matches('/');
    let host = parse_http_url(url)?.host;
    let private = match host.parse::<Ipv4Addr>() {
        Ok(ip) => ip.is_loopback() || (ip.octets()[0] == 100 && (64..128).contains(&ip.octets()[1])),
        Err(_) => host.ends_with(".ts.net"),
    };
    if private { Ok(url.to_string()) } else { Err(format!("{host} は Tailscale のアドレスではありません")) }
}

fn post(link: &Link, path: &str, body: &[u8], timeout: Duration) -> std::io::Result<HttpResponse> {
    post_as("application/json", link, path, body, timeout)
}

fn post_as(kind: &str, link: &Link, path: &str, body: &[u8], timeout: Duration) -> std::io::Result<HttpResponse> {
    let auth = format!("Bearer {}", link.key);
    let headers = [("Authorization", auth.as_str()), ("Content-Type", kind)];
    send_http_request("POST", &format!("{}{path}", link.server), &headers, body, timeout)
}

pub fn enable(server: &str, code: &str) -> Result<String, String> {
    let mut link = Link { server: checked_server(server)?, node: String::new(), key: String::new() };
    let r = post(&link, "/node/join", json!({"code": code}).to_string().as_bytes(), CALL)
        .map_err(|e| format!("{} につながりません（{e}）", link.server))?;
    let v: Value = serde_json::from_slice(&r.body).unwrap_or_default();
    let text = |k: &str| v[k].as_str().unwrap_or_default().to_string();
    (link.node, link.key) = (text("node"), text("key"));
    if r.status != 200 || link.key.is_empty() || link.node.is_empty() {
        return Err(format!("登録できません: {} {}", r.status, text("error")));
    }
    let file = link_file();
    let body = serde_json::to_vec(&link).map_err(|e| e.to_string())?;
    write_private(&file, &body).map_err(|e| format!("{} に書けません: {e}", file.display()))?;
    Ok(format!("この機器は「{}」として、離れた端末から会話を読めるようになりました。\n止めるには: mcp-node-agent talk disable", link.node))
}

pub fn disable() -> Result<String, String> {
    let file = link_file();
    let link = read_link(&file);
    match std::fs::remove_file(&file) {
        Err(e) if e.kind() != std::io::ErrorKind::NotFound => return Err(format!("{} を消せません: {e}", file.display())),
        Err(_) => return Ok("もともと無効です".to_string()),
        Ok(()) => {}
    }
    // Already off here. Telling the server only tidies its list.
    let told = link.and_then(|l| post(&l, "/node/leave", b"", Duration::from_secs(5)).ok()).is_some_and(|r| r.status == 200);
    Ok(if told { "止めました" } else { "止めました（mcp-talk の一覧には残っています。画面から外してください）" }.to_string())
}

pub fn status() -> String {
    match read_link(&link_file()) {
        Some(l) => format!("有効: 「{}」として {} につなぎます", l.node, l.server),
        None => "無効".to_string(),
    }
}

/// The apps of this machine. A connection is kept while questions keep coming.
#[derive(Default)]
struct Apps {
    codex: Option<Codex>,
}

impl Apps {
    fn codex<T>(&mut self, f: impl Fn(&mut Codex) -> Result<T, Problem>) -> Result<T, Problem> {
        if let Some(c) = &mut self.codex {
            match f(c) {
                Err(Problem::Offline(_)) => self.codex = None, // it may have been restarted
                r => return r,
            }
        }
        let mut c = Codex::connect()?;
        let r = f(&mut c);
        if !matches!(r, Err(Problem::Offline(_))) {
            self.codex = Some(c);
        }
        r
    }

    /// Everything that can be asked from outside is in this list.
    fn answer(&mut self, ask: &Ask) -> Result<Reply, Problem> {
        fn given(s: &str) -> Option<&str> {
            Some(s).filter(|s| !s.is_empty())
        }
        let (cursor, since, id) = (given(&ask.cursor), given(&ask.since), ask.conversation.as_str());
        let json = |v: serde_json::Result<Value>| v.map(Reply::Json).map_err(|e| Problem::Refused(e.to_string()));
        match (ask.client.as_str(), ask.op.as_str()) {
            ("codex", "conversations") => json(serde_json::to_value(self.codex(|c| c.conversations(cursor, &home_dir()))?)),
            ("codex", "history") => json(serde_json::to_value(self.codex(|c| c.history(id, cursor, since, &home_dir()))?)),
            ("codex", "image") => self.codex(|c| c.image(id, &ask.turn, &ask.item, ask.n)).map(Reply::Image),
            _ => Err(Problem::Refused("この機器の node agent では対応していません".to_string())),
        }
    }
}

fn envelope(p: Problem) -> Value {
    let (kind, why) = match p {
        Problem::Offline(why) => ("offline", why),
        Problem::Unsupported(why) => ("unsupported", format!("この版のアプリには対応していません: {why}")),
        Problem::Refused(why) => ("refused", why),
    };
    json!({"problem": {"kind": kind, "why": why}})
}

#[derive(Debug, PartialEq)]
enum Turn {
    Answered,
    Quiet,
    Removed,
    Failed(String),
}

/// One call to the server, and at most one answer. `enabled` is asked again before anything is done.
fn turn(link: &Link, enabled: impl Fn() -> bool, answer: impl FnOnce(&Ask) -> Result<Reply, Problem>) -> Turn {
    let r = match post(link, "/node/poll", b"", POLL) {
        Ok(r) => r,
        Err(e) => return Turn::Failed(e.to_string()),
    };
    match r.status {
        200 => {}
        204 => return Turn::Quiet,
        401 => return Turn::Removed,
        s => return Turn::Failed(format!("status {s}")),
    }
    let Ok(ask) = serde_json::from_slice::<Ask>(&r.body) else {
        return Turn::Failed("unreadable request".to_string());
    };
    if ask.id.is_empty() || !ask.id.bytes().all(|b| b.is_ascii_alphanumeric()) {
        return Turn::Failed("unreadable request".to_string());
    }
    if !enabled() {
        return Turn::Quiet;
    }
    let (kind, body) = match answer(&ask) {
        Ok(Reply::Image(i)) => (i.kind, i.body),
        Ok(Reply::Json(v)) => ("application/json", json!({"ok": v}).to_string().into_bytes()),
        Err(p) => ("application/json", envelope(p).to_string().into_bytes()),
    };
    match post_as(kind, link, &format!("/node/answer/{}", ask.id), &body, CALL) {
        Ok(_) => Turn::Answered, // a late answer is refused, and nobody waits for it
        Err(e) => Turn::Failed(e.to_string()),
    }
}

/// Runs in the background for as long as the agent does, and follows the file.
pub fn start() {
    thread::spawn(|| {
        let file = link_file();
        let mut apps = Apps::default();
        let (mut current, mut removed, mut failures) = (None, false, 0u32);
        loop {
            let link = read_link(&file);
            if link != current {
                match &link {
                    Some(l) => eprintln!("mcp-node-agent: talk is on (node={}, server={})", l.node, l.server),
                    None => eprintln!("mcp-node-agent: talk is off"),
                }
                (current, removed, failures, apps) = (link, false, 0, Apps::default());
            }
            let Some(l) = current.as_ref().filter(|_| !removed) else {
                thread::sleep(Duration::from_secs(3));
                continue;
            };
            match turn(l, || read_link(&file).as_ref() == Some(l), |ask| apps.answer(ask)) {
                Turn::Answered => failures = 0,
                Turn::Quiet => {
                    failures = 0;
                    apps = Apps::default();
                }
                Turn::Removed => {
                    eprintln!("mcp-node-agent: talk: {} no longer knows this machine, run `talk enable` again", l.server);
                    removed = true;
                }
                Turn::Failed(why) => {
                    if failures == 0 {
                        eprintln!("mcp-node-agent: talk: {why}, will keep trying");
                    }
                    failures += 1;
                    thread::sleep(Duration::from_secs(u64::from(failures.min(10)) * 3));
                }
            }
        }
    });
}

#[cfg(test)]
#[path = "talk_link_tests.rs"]
mod tests;
