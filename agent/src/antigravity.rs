//! Antigravity (docs/spec/07-conversation.md §5.4). The app itself starts `mcp-node-agent antigravity`
//! as a sidecar, its official way for programs of the user. Only the sidecar can send as the user, and
//! the credentials that the app gives it stay in it. The resident agent asks it through a loopback port.

use crate::attention::{random_hex, same_secret, write_private};
use crate::codex::{Seen, plain, sendable};
use crate::hook::{door_file, home_dir};
use crate::http1::{HttpRequest, HttpResponse, read_request, send_http_request, tcp_health_check, write_response};
use crate::merged::Work;
use crate::talk::{Conversation, Entry, Model, Page, Pick, Problem, Sent, shorten};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::VecDeque;
use std::net::TcpListener;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

const CONVERSATIONS: usize = 30;
const ENTRIES: usize = 40;
const MAX_TEXT: usize = 32 << 10;
const MAX_DETAIL: usize = 8 << 10;
const CALL: Duration = Duration::from_secs(8);
/// The app only puts the message in its queue, which is quick.
const SEND: Duration = Duration::from_secs(12);
const SIDECAR: &str = "mcp-talk";
/// What agentapi takes besides IDs of models, of which the app offers no list.
const MODELS: [(&str, &str); 3] = [("pro", "Pro"), ("flash", "Flash"), ("flash_lite", "Flash Lite")];

#[derive(Serialize, Deserialize)]
struct Door {
    addr: String,
    token: String,
}

fn door() -> PathBuf {
    door_file().with_file_name("antigravity.json")
}

fn refused(why: impl Into<String>) -> Problem {
    Problem::Refused(why.into())
}

// --- The sidecar ---

struct Sidecar {
    server: String,
    csrf: String,
    program: String,
    token: String,
}

impl Sidecar {
    /// Web pages can reach loopback ports too, hence the checks besides the token.
    fn handle(&self, req: &HttpRequest) -> HttpResponse {
        let header = |name: &str| req.headers.iter().find(|(k, _)| k == name).map_or("", |(_, v)| v.as_str());
        if !header("host").starts_with("127.0.0.1:") || !header("origin").is_empty() || req.method != "POST" {
            return HttpResponse::text(403, "forbidden\n");
        }
        if !same_secret(header("authorization").strip_prefix("Bearer ").unwrap_or_default(), &self.token) {
            return HttpResponse::text(401, "unauthorized\n");
        }
        let Ok(q) = serde_json::from_slice::<Value>(&req.body) else {
            return HttpResponse::text(400, "not JSON\n");
        };
        // Nothing else of what the app could do can be reached from here.
        match req.path.as_str() {
            "/list" => self.ask("ListConversations", &json!({"pageSize": CONVERSATIONS, "pageToken": q["next"].as_str().unwrap_or_default()})),
            "/get" => self.ask("GetConversation", &json!({"conversationId": q["id"]})),
            "/send" => self.send(q["id"].as_str().unwrap_or_default(), q["text"].as_str().unwrap_or_default(), None),
            // Apart, so that a sidecar from before this does not send with another model than asked for.
            "/send-with-model" => self.send(q["id"].as_str().unwrap_or_default(), q["text"].as_str().unwrap_or_default(), Some(q["model"].as_str().unwrap_or_default())),
            _ => HttpResponse::text(404, "not found\n"),
        }
    }

    fn ask(&self, method: &str, body: &Value) -> HttpResponse {
        let url = format!("{}/product.v1.ConversationService/{method}", self.server);
        let headers = [
            ("Content-Type", "application/json"),
            ("Connect-Protocol-Version", "1"),
            ("x-antigravity-csrf-token", self.csrf.as_str()),
        ];
        match send_http_request("POST", &url, &headers, body.to_string().as_bytes(), CALL) {
            Ok(r) => HttpResponse::json(r.status, r.body),
            Err(e) => HttpResponse::text(502, &e.to_string()),
        }
    }

    /// 200: the app took it. 409: it was never started. 504: nobody knows.
    fn send(&self, id: &str, text: &str, model: Option<&str>) -> HttpResponse {
        if model.is_some_and(|m| !MODELS.iter().any(|(id, _)| *id == m)) {
            return HttpResponse::text(409, "このモデルは選べません");
        }
        if plain(id).is_err() || id.starts_with('-') || sendable(text).is_err() {
            return HttpResponse::text(409, "ID か文章が正しくありません");
        }
        let mut cmd = Command::new(if self.program.is_empty() { "agentapi" } else { &self.program });
        if !self.program.is_empty() {
            cmd.arg("agentapi");
        }
        cmd.args(arguments(id, text, model)).stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null());
        #[cfg(windows)]
        std::os::windows::process::CommandExt::creation_flags(&mut cmd, 0x0800_0000); // no console window
        let mut child = match cmd.spawn() {
            Ok(c) => c,
            Err(e) => return HttpResponse::text(409, &format!("agentapi を起動できません（{e}）")),
        };
        let until = Instant::now() + SEND;
        loop {
            match child.try_wait() {
                Ok(Some(s)) if s.success() => return HttpResponse::json(200, b"{}".to_vec()),
                Ok(Some(s)) => return HttpResponse::text(504, &format!("agentapi が失敗しました（{s}）")),
                Ok(None) if Instant::now() < until => thread::sleep(Duration::from_millis(30)),
                _ => {
                    let _ = child.kill();
                    let _ = child.wait();
                    return HttpResponse::text(504, "agentapi が時間内に終わりません");
                }
            }
        }
    }
}

/// What agentapi is called with. A model comes before the text, which may look like an option too.
fn arguments(id: &str, text: &str, model: Option<&str>) -> Vec<String> {
    let model = model.map(|m| format!("--model={m}"));
    ["send-message", "--as-user"].into_iter().map(String::from).chain(model).chain([id.to_string(), text.to_string()]).collect()
}

fn serve(sidecar: Sidecar, file: &Path) -> Result<(), String> {
    let listener = TcpListener::bind("127.0.0.1:0").map_err(|e| e.to_string())?;
    let addr = listener.local_addr().map_err(|e| e.to_string())?.to_string();
    let body = serde_json::to_vec(&Door { addr, token: sidecar.token.clone() }).map_err(|e| e.to_string())?;
    write_private(file, &body).map_err(|e| format!("{}: {e}", file.display()))?;
    let sidecar = Arc::new(sidecar);
    for stream in listener.incoming().flatten() {
        let sidecar = Arc::clone(&sidecar);
        thread::spawn(move || {
            let mut stream = stream;
            let _ = stream.set_read_timeout(Some(Duration::from_secs(10)));
            let _ = stream.set_write_timeout(Some(Duration::from_secs(10)));
            if let Ok(req) = read_request(&stream) {
                let _ = write_response(&mut stream, &sidecar.handle(&req));
            }
        });
    }
    Ok(())
}

/// The folder in which the app looks for sidecars. The user turns this one on in the app.
fn folder(home: &str) -> PathBuf {
    Path::new(home).join(".gemini/config/sidecars").join(SIDECAR)
}

fn install(home: &str, exe: &Path) -> Result<String, String> {
    if !Path::new(home).join(".gemini/config").is_dir() {
        return Err("Antigravity の設定フォルダ（~/.gemini/config）がありません".to_string());
    }
    let file = folder(home).join("sidecar.json");
    let config = json!({
        "display_name": "会話ページ（mcp-talk）",
        "description": "自分のスマホの会話ページから、この機器の Antigravity の会話を読み、返信するための窓口です。mcp-node-agent だけが使います。",
        "command": exe,
        "args": ["antigravity"],
        "restart_policy": "always",
    });
    let body = serde_json::to_vec_pretty(&config).map_err(|e| e.to_string())?;
    write_private(&file, &body).map_err(|e| format!("{} に書けません: {e}", file.display()))?;
    Ok(format!("{} を置きました。\nAntigravity の Automations で「会話ページ（mcp-talk）」をオンにすると使えます。", file.display()))
}

fn remove(home: &str) -> Result<String, String> {
    let dir = folder(home);
    match std::fs::remove_file(dir.join("sidecar.json")) {
        Err(e) if e.kind() != std::io::ErrorKind::NotFound => return Err(format!("{} を消せません: {e}", dir.display())),
        _ => {}
    }
    let _ = std::fs::remove_dir(&dir); // only if nothing else is in it
    Ok("取り除きました".to_string())
}

pub fn run(args: &[String]) -> i32 {
    let env = |k: &str| std::env::var(k).unwrap_or_default();
    let done = match args.first().map(String::as_str) {
        Some("install") => std::env::current_exe().map_err(|e| e.to_string()).and_then(|exe| install(&home_dir(), &exe)),
        Some("remove") => remove(&home_dir()),
        None if !env("ANTIGRAVITY_LS_ADDRESS").is_empty() => {
            let server = format!("http://{}", env("ANTIGRAVITY_LS_ADDRESS"));
            // The app may go away without ending its sidecars.
            let watched = server.clone();
            thread::spawn(move || {
                let mut missed = 0;
                while missed < 3 {
                    thread::sleep(Duration::from_secs(10));
                    missed = if tcp_health_check(&watched, Duration::from_secs(3)) { 0 } else { missed + 1 };
                }
                std::process::exit(0);
            });
            let sidecar = Sidecar { server, csrf: env("ANTIGRAVITY_CSRF_TOKEN"), program: env("ANTIGRAVITY_AGENTAPI_EXE"), token: random_hex(32) };
            serve(sidecar, &door()).map(|()| String::new())
        }
        _ => Err("usage: mcp-node-agent antigravity install | remove（引数なしでは Antigravity が起動します）".to_string()),
    };
    match done {
        Ok(text) => {
            println!("{text}");
            0
        }
        Err(why) => {
            eprintln!("{why}");
            1
        }
    }
}

// --- The resident agent ---

pub struct Antigravity {
    door: PathBuf,
    home: String,
}

impl Default for Antigravity {
    fn default() -> Self {
        Antigravity { door: door(), home: home_dir() }
    }
}

impl Antigravity {
    fn call(&self, path: &str, body: &Value) -> Result<HttpResponse, Problem> {
        let away = || Problem::Offline("Antigravity のアプリが動いていないか、Automations の「会話ページ（mcp-talk）」がオフです".to_string());
        let door: Door = std::fs::read(&self.door).ok().and_then(|b| serde_json::from_slice(&b).ok()).ok_or_else(away)?;
        let auth = format!("Bearer {}", door.token);
        let headers = [("Authorization", auth.as_str()), ("Content-Type", "application/json")];
        let url = format!("http://{}{path}", door.addr);
        match send_http_request("POST", &url, &headers, body.to_string().as_bytes(), SEND + Duration::from_secs(3)) {
            Ok(r) if [401, 403, 502].contains(&r.status) => Err(away()),
            Ok(r) => Ok(r),
            // A connection that broke after a message left says nothing about the message.
            Err(e) if path.starts_with("/send") && e.kind() != std::io::ErrorKind::ConnectionRefused => Ok(HttpResponse::text(504, &e.to_string())),
            Err(_) => Err(away()),
        }
    }

    fn read(&self, path: &str, body: &Value) -> Result<Value, Problem> {
        let r = self.call(path, body)?;
        let v: Value = serde_json::from_slice(&r.body).unwrap_or_default();
        match r.status {
            200 => Ok(v),
            404 if v["code"] == "not_found" => Err(refused("この会話はありません")),
            404 | 501 => Err(Problem::Unsupported(format!("status {}", r.status))),
            s => Err(refused(format!("Antigravity が断りました（{s} {}）", v["message"].as_str().unwrap_or_default()))),
        }
    }

    pub fn conversations(&self, cursor: Option<&str>) -> Result<Page<Conversation>, Problem> {
        let r = self.read("/list", &json!({"next": cursor.unwrap_or_default()}))?;
        let items = r["conversations"].as_array().into_iter().flatten().map(conversation).collect();
        let next = r["nextPageToken"].as_str().filter(|s| !s.is_empty()).map(String::from);
        Ok(Page { items, next, conversation: None, waiting: Vec::new(), record: None })
    }

    fn record(&self, id: &str) -> Result<Vec<Entry>, Problem> {
        plain(id)?;
        let file = Path::new(&self.home).join(".gemini/antigravity/brain").join(id).join(".system_generated/logs/transcript.jsonl");
        match std::fs::read(&file) {
            Ok(b) => Ok(entries(&String::from_utf8_lossy(&b))),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(Vec::new()), // nothing was said yet
            Err(e) => Err(refused(format!("記録を読めません（{e}）"))),
        }
    }

    pub fn history(&self, id: &str, cursor: Option<&str>, since: Option<&str>) -> Result<Page<Entry>, Problem> {
        plain(id)?;
        // Asked first: "idle" must not arrive together with entries from before the end.
        let mut now = match cursor {
            None => Some(conversation(&self.read("/get", &json!({"id": id}))?)),
            Some(_) => None,
        };
        let all = self.record(id)?;
        if let Some(c) = &mut now
            && c.state == "active"
            && all.last().is_some_and(|e| e.status == "inProgress" && ASKING.contains(&e.text.as_str()))
        {
            (c.state, c.can_reply) = ("blocked", false);
        }
        if let Some(c) = &mut now {
            c.model = all.iter().rev().find(|e| e.kind == "assistant" && !e.model.is_empty()).map(|e| e.model.clone()).unwrap_or_default();
        }
        page(all, now, cursor, since)
    }

    pub fn models(&self) -> Vec<Model> {
        MODELS.iter().map(|(id, name)| Model { id: id.to_string(), name: name.to_string(), efforts: Vec::new(), effort: String::new() }).collect()
    }

    /// The app itself decides when a message is taken up while it works.
    pub fn reply(&self, seen: &Seen, text: &str, pick: &Pick, go: &dyn Fn() -> Result<(), Problem>) -> Result<Sent, Problem> {
        sendable(text)?;
        pick.check(seen.busy, || Ok(self.models()))?;
        let p = self.history(seen.conversation, None, None)?;
        let state = p.conversation.map_or("closed", |c| c.state);
        if p.items.last().is_none_or(|e| e.turn != seen.turn) {
            return Err(refused("会話が先に進んでいます。続きを読んでから送り直してください"));
        }
        match (state, seen.busy) {
            ("idle", false) | ("active", true) => {}
            ("blocked", _) => return Err(refused("確認待ちになっています。その機器の画面で答えてください")),
            ("active", false) => return Err(refused("作業が始まっていました。続きを読んでから送り直してください")),
            _ => return Err(refused("作業が終わっていました。結果を読んでから送り直してください")),
        }
        let path = if pick.model.is_empty() { "/send" } else { "/send-with-model" };
        go()?;
        // Never tried again from here on.
        let r = match self.call(path, &json!({"id": seen.conversation, "text": text, "model": pick.model})) {
            Err(Problem::Offline(why)) => return Err(refused(why)), // it never left
            r => r?,
        };
        let why = String::from_utf8_lossy(&r.body).trim().to_string();
        match r.status {
            200 => Ok(Sent::done()),
            409 => Err(refused(why)),
            404 => Err(refused("モデルを変えるには、その機器の Antigravity を起動し直してください")),
            _ => Ok(Sent::unknown(why)),
        }
    }
}

/// One page, oldest first. `cursor` is the entry that the page after it begins with.
pub fn page(mut all: Vec<Entry>, now: Option<Conversation>, cursor: Option<&str>, since: Option<&str>) -> Result<Page<Entry>, Problem> {
    if let Some(c) = cursor {
        let end = all.iter().position(|e| e.id == c).ok_or_else(|| refused("記録が変わりました。読み込み直してください"))?;
        all.truncate(end);
    }
    let mut start = all.len().saturating_sub(ENTRIES);
    if cursor.is_none()
        && let Some(i) = since.and_then(|s| all[start..].iter().position(|e| e.id == s))
    {
        start += i;
    }
    let items = all.split_off(start);
    let next = if start > 0 { items.first().map(|e| e.id.clone()) } else { None };
    Ok(Page { items, next, conversation: now, waiting: Vec::new(), record: None })
}

/// While one of these waits, only the screen of the app can answer.
pub const ASKING: [&str; 2] = ["ask_question", "ask_custom_permission"];

fn conversation(c: &Value) -> Conversation {
    let text = |v: &Value| v.as_str().unwrap_or_default().to_string();
    let title = text(&c["annotations"]["title"]);
    let state = match c["state"]["runState"].as_str() {
        Some("RUN_STATE_RUNNING" | "RUN_STATE_CANCELLING") => "active",
        _ => "idle", // left out when it has the first value
    };
    Conversation {
        client: "antigravity",
        id: text(&c["id"]),
        name: if title.is_empty() { text(&c["state"]["summary"]) } else { title },
        folder: String::new(),
        state,
        can_reply: true,
        can_queue: false,
        takes_images: false, // agentapi has only words
        question: false,
        url: String::new(),
        model: String::new(), // only its record tells
        effort: String::new(),
        merged: Vec::new(),
        work: Work::Unknown, // nothing tells its branch
        updated_at: c["state"]["updateTime"].as_str().and_then(millis).unwrap_or_default() / 1000,
    }
}

/// Milliseconds of a time like 2026-12-20T06:45:00.123Z or 2026-12-20T06:45:00+09:00.
pub fn millis(s: &str) -> Option<i64> {
    let n = |a: usize, b: usize| s.get(a..b)?.parse::<i64>().ok();
    let (y, m, d) = (n(0, 4)?, n(5, 7)?, n(8, 10)?);
    let clock = n(11, 13)? * 3600 + n(14, 16)? * 60 + n(17, 19)?;
    let rest = s.get(19..)?;
    let zone = rest.find(['Z', '+', '-']).map(|i| &rest[i..])?;
    let offset = match zone.as_bytes().first()? {
        b'Z' => 0,
        sign => {
            let o = zone.get(1..3)?.parse::<i64>().ok()? * 3600 + zone.get(4..6)?.parse::<i64>().ok()? * 60;
            if *sign == b'-' { -o } else { o }
        }
    };
    let (y, m) = if m <= 2 { (y - 1, m + 9) } else { (y, m - 3) }; // the year begins in March
    let days = y * 365 + y.div_euclid(4) - y.div_euclid(100) + y.div_euclid(400) + (m * 153 + 2) / 5 + d - 1 - 719_468;
    Some((days * 86400 + clock - offset) * 1000)
}

/// What a tool of the app does, in the terms of the page.
fn tool(call: &Value) -> Entry {
    let name = call["name"].as_str().unwrap_or("tool").to_string();
    // Some versions write every argument as JSON within a string.
    let arg = |k: &str| {
        let raw = call["args"][k].as_str().unwrap_or_default();
        serde_json::from_str::<String>(raw).unwrap_or_else(|_| raw.to_string())
    };
    let (kind, text, detail) = match name.as_str() {
        "run_command" => ("command", arg("CommandLine"), String::new()),
        "edit_file" => ("file_change", arg("Path"), format!("- {}\n+ {}", arg("Target"), arg("Replacement"))),
        "write_file" => ("file_change", arg("Path"), arg("Content")),
        "read_file" => ("tool", format!("{name} {}", arg("Path")), String::new()),
        "invoke_subagent" => {
            let about = [arg("TypeName"), arg("Role")].into_iter().filter(|s| !s.is_empty()).collect::<Vec<_>>().join(": ");
            let model = arg("Model");
            return Entry { kind: "agent", text: about, detail: arg("Prompt"), model, status: "inProgress".to_string(), ..Entry::default() };
        }
        _ => ("tool", name, call["args"].as_object().filter(|a| !a.is_empty()).map(|_| call["args"].to_string()).unwrap_or_default()),
    };
    Entry { kind, text, detail, status: "inProgress".to_string(), ..Entry::default() }
}

fn inside<'a>(s: &'a str, tag: &str) -> Option<&'a str> {
    let rest = &s[s.find(&format!("<{tag}>"))? + tag.len() + 2..];
    Some(rest[..rest.rfind(&format!("</{tag}>"))?].trim())
}

fn notice(text: &str) -> Entry {
    Entry { kind: "notice", text: text.trim().to_string(), ..Entry::default() }
}

/// The record has one line for each step. The results of the calls of a step follow it in their order.
/// Steps that are unknown are left out, and so is what the AI only thinks.
pub fn entries(raw: &str) -> Vec<Entry> {
    let mut out: Vec<Entry> = Vec::new();
    let mut turn = "start".to_string();
    let mut open: VecDeque<usize> = VecDeque::new(); // calls without a result
    for step in raw.lines().filter_map(|l| serde_json::from_str::<Value>(l).ok()) {
        let Some(index) = step["step_index"].as_i64() else { continue };
        let content = step["content"].as_str().unwrap_or_default();
        let error = step["error"].as_str().unwrap_or_default();
        let trimmed = step["truncated_fields"].as_array().is_some_and(|f| !f.is_empty());
        let failed = step["status"] == "ERROR" || step["status"] == "INVALID";
        let kind = step["type"].as_str().unwrap_or_default();
        if kind == "GENERIC" {
            let Some(e) = open.pop_front().and_then(|i| out.get_mut(i)) else { continue };
            // It begins with when it ran.
            let said: Vec<&str> = content.lines().skip_while(|l| l.starts_with("Created At:") || l.starts_with("Completed At:")).collect();
            let said = said.join("\n");
            let all: Vec<&str> = [e.detail.as_str(), said.trim(), error].into_iter().filter(|s| !s.is_empty()).collect();
            let (detail, cut) = shorten(&all.join("\n\n"), MAX_DETAIL);
            (e.detail, e.cut) = (detail, e.cut || cut || trimmed);
            e.exit = step["exit_code"].as_i64();
            e.status = if failed { "failed" } else { "completed" }.to_string();
            continue;
        }
        let mut new: Vec<Entry> = Vec::new();
        match kind {
            "USER_INPUT" => {
                turn = index.to_string();
                let said = inside(content, "USER_REQUEST").unwrap_or(content);
                new.push(Entry { kind: "user", text: if said.is_empty() { "（文章以外）" } else { said }.to_string(), ..Entry::default() });
            }
            "PLANNER_RESPONSE" => {
                if !content.trim().is_empty() {
                    let model = step["model"].as_str().unwrap_or_default().to_string();
                    new.push(Entry { kind: "assistant", text: content.to_string(), model, ..Entry::default() });
                }
                new.extend(step["tool_calls"].as_array().into_iter().flatten().map(tool));
                if failed {
                    new.push(notice(&format!("AI の応答が失敗しました {error}")));
                }
            }
            "CHECKPOINT" => new.push(notice("会話が要約された")),
            "ERROR_MESSAGE" => new.push(notice(&format!("エラー {}", if error.is_empty() { content } else { error }))),
            _ => continue,
        }
        // The work went on without the results that are still missing.
        for i in open.drain(..) {
            out[i].status = "failed".to_string();
        }
        for (n, mut e) in new.into_iter().enumerate() {
            (e.id, e.turn, e.at) = (format!("{index}-{n}"), turn.clone(), step["created_at"].as_str().and_then(millis));
            let (text, cut) = shorten(&e.text, MAX_TEXT);
            let (detail, cut_too) = shorten(&e.detail, MAX_DETAIL);
            (e.text, e.detail, e.cut) = (text, detail, cut || cut_too || trimmed);
            if e.status == "inProgress" {
                open.push_back(out.len());
            }
            out.push(e);
        }
    }
    out
}

#[cfg(test)]
#[path = "antigravity_tests.rs"]
mod tests;
