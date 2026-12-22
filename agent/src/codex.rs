//! Reads and continues the conversations of Codex through its app-server
//! (docs/spec/07-conversation.md §3).
//!
//! The same connection could run commands and write files. Only the methods in `Method` are ever
//! sent. Of the requests from the server, only questions are ever answered, with what a human chose.
//! Permissions are left for the human at the terminal.

use crate::hook::{folder_name, home_dir};
use crate::merged::Work;
use crate::talk::{Answer, Choice, Conversation, Entry, Image, Model, Page, Part, Pick, Problem, Question, Rules, Sent, Waiting, shorten};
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
const MAX_MESSAGE: usize = 32 << 10;
/// Marks what was sent from here in the record of Codex.
const OURS: &str = "web-";
/// The only request of the server that is looked at, and the news that it is settled.
const ASKS: &str = "item/tool/requestUserInput";
const SETTLED: &str = "serverRequest/resolved";
/// Who joins while a question is open is asked too, at once.
const ASKED: Duration = Duration::from_secs(3);
/// What the terminal of Codex sends for an answer of one's own.
const OTHER: &str = "None of the above";
/// Questions that the work does not wait for are entries of the history. Their answers are
/// messages in this envelope, by which the terminal and the desktop app know them.
const REPLY: (&str, &str) = ("<send_user_message_question_reply>", "</send_user_message_question_reply>");
const LATER: &str = "request_user_input_async";
const PAGES: usize = 10;

#[derive(Clone, Copy)]
enum Method {
    Initialize,
    ThreadList,
    ItemsList,
    ThreadRead,
    ItemsRead,
    TurnsList,
    ThreadResume,
    ThreadUnsubscribe,
    TurnStart,
    TurnSteer,
    TurnInterrupt,
    QueueList,
    QueueAdd,
    QueueDelete,
    ModelList,
}

impl Method {
    fn name(self) -> &'static str {
        match self {
            Method::Initialize => "initialize",
            Method::ThreadList => "thread/list",
            Method::ItemsList => "thread/items/list",
            Method::ThreadRead => "thread/read",
            Method::ItemsRead => "thread/items/read",
            Method::TurnsList => "thread/turns/list",
            Method::ThreadResume => "thread/resume",
            Method::ThreadUnsubscribe => "thread/unsubscribe",
            Method::TurnStart => "turn/start",
            Method::TurnSteer => "turn/steer",
            Method::TurnInterrupt => "turn/interrupt",
            Method::QueueList => "thread/queue/list",
            Method::QueueAdd => "thread/queue/add",
            Method::QueueDelete => "thread/queue/delete",
            Method::ModelList => "model/list",
        }
    }
}

/// What the sender looked at. A reply belongs to that moment and to no other.
pub struct Seen<'a> {
    pub conversation: &'a str,
    pub turn: &'a str,
    /// Codex was at work.
    pub busy: bool,
}

/// A message: words, pictures of this machine by their paths, or both.
pub struct Say<'a> {
    pub text: &'a str,
    pub images: &'a [String],
}

impl<'a> From<&'a str> for Say<'a> {
    fn from(text: &'a str) -> Self {
        Say { text, images: &[] }
    }
}

impl Say<'_> {
    /// In the order in which the terminal of Codex sends them.
    fn input(&self) -> Result<Value, Problem> {
        let mut all: Vec<Value> = self.images.iter().map(|p| json!({"type": "localImage", "path": p})).collect();
        if all.is_empty() || !self.text.trim().is_empty() {
            sendable(self.text)?;
            all.push(json!({"type": "text", "text": self.text, "text_elements": []}));
        }
        Ok(Value::Array(all))
    }
}

type Writer = Arc<Mutex<Box<dyn Write + Send>>>;

pub struct Codex {
    out: Writer,
    answers: Receiver<Value>,
    heard: Receiver<Value>,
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
        let (tell, heard) = channel();
        let back = Arc::clone(&out);
        // Ends with the connection. Dropping `tx` is what tells a waiting call.
        thread::spawn(move || {
            while let Ok(Some(m)) = read_message(&mut r, &mut |p| send(&back, 0xA, p)) {
                let Ok(v) = serde_json::from_slice::<Value>(&m) else { break };
                let sent = match v["method"].as_str() {
                    Some(ASKS | SETTLED) => tell.send(v),
                    Some(_) => continue,
                    None => tx.send(v),
                };
                if sent.is_err() {
                    break;
                }
            }
        });
        let mut c = Codex { out, answers, heard, last_id: 0, timeout, proxy: None };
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
        Ok(Page { items: list(&r)?.iter().map(|t| conversation(t, home)).collect(), next: next(&r), conversation: None, waiting: Vec::new(), record: None })
    }

    /// One page, oldest first. `next` leads to the page before it. The newest page also says how the
    /// conversation is, and starts at the entry `since` if that is still on it.
    pub fn history(&mut self, id: &str, cursor: Option<&str>, since: Option<&str>, home: &str) -> Result<Page<Entry>, Problem> {
        plain(id)?;
        // Asked first: "idle" must not arrive together with entries from before the end.
        let (mut conversation, mut waiting, mut record) = (None, Vec::new(), None);
        if cursor.is_none() {
            let r = self.call(Method::ThreadRead, json!({"threadId": id, "includeTurns": false}))?;
            let mut now = self::conversation(&r["thread"], home);
            if let Some(w) = self.waiting(id)? {
                waiting = w;
                now.can_queue = now.state == "closed" && r["thread"]["canAcceptDirectInput"] != false;
            }
            record = r["thread"]["path"].as_str().map(String::from);
            conversation = Some(now);
        }
        let ask = json!({"threadId": id, "limit": ENTRIES, "sortDirection": "desc", "cursor": cursor});
        let r = self.call(Method::ItemsList, ask)?;
        let mut items: Vec<Entry> = list(&r)?.iter().rev().filter_map(entry).collect();
        if let Some(i) = items.iter().position(|e| Some(e.id.as_str()) == since) {
            items.drain(..i);
        }
        Ok(Page { items, next: next(&r), conversation, waiting, record })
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

    /// What Codex may do in this conversation without asking. Only joining tells, so this joins
    /// without changing anything, and leaves again.
    pub fn rules(&mut self, id: &str) -> Result<Rules, Problem> {
        plain(id)?;
        if self.state(id)?.state == "closed" {
            return Err(closed()); // joining would open it
        }
        let r = self.call(Method::ThreadResume, json!({"threadId": id, "excludeTurns": true}))?;
        self.leave(id);
        Ok(rules(&r))
    }

    /// What Codex offers on this machine.
    pub fn models(&mut self) -> Result<Vec<Model>, Problem> {
        let r = self.call(Method::ModelList, json!({"limit": 100}))?;
        let shown = list(&r)?.iter().filter(|m| m["hidden"] != true);
        Ok(shown.map(|m| Model {
            id: text(&m["model"]),
            name: text(&m["displayName"]),
            efforts: m["supportedReasoningEfforts"].as_array().into_iter().flatten().map(|e| text(&e["reasoningEffort"])).collect(),
            effort: text(&m["defaultReasoningEffort"]),
        }).collect())
    }

    fn state(&mut self, id: &str) -> Result<Conversation, Problem> {
        let r = self.call(Method::ThreadRead, json!({"threadId": id, "includeTurns": false}))?;
        Ok(conversation(&r["thread"], ""))
    }

    /// Sends a message, or adds it to the work in progress. `go` is asked last, right before the one
    /// call that counts: an error before it means that nothing was sent.
    pub fn reply<'a>(&mut self, seen: &Seen, say: impl Into<Say<'a>>, pick: &Pick, key: &str, go: &dyn Fn() -> Result<(), Problem>) -> Result<Sent, Problem> {
        let input = say.into().input()?;
        let state = self.check(seen)?;
        let mut ask = json!({"threadId": seen.conversation, "input": input, "clientUserMessageId": format!("{OURS}{key}")});
        let method = match (state.state, seen.busy) {
            ("blocked", _) => return Err(Problem::Refused("確認待ちになっています。その機器の画面で答えてください".to_string())),
            (_, false) if state.state != "idle" => return Err(Problem::Refused("作業が始まっていました。続きを読んでから送り直してください".to_string())),
            (_, true) if state.state != "active" => return Err(Problem::Refused("作業が終わっていました。結果を読んでから送り直してください".to_string())),
            _ if !state.can_reply => return Err(Problem::Refused("この会話には、外から文章を送れません".to_string())),
            (_, true) => {
                ask["expectedTurnId"] = json!(seen.turn);
                Method::TurnSteer
            }
            (_, false) => Method::TurnStart,
        };
        pick.check(seen.busy, || self.models())?;
        // Codex keeps them for the turns that follow.
        for (k, v) in [("model", pick.model), ("effort", pick.effort)] {
            if !v.is_empty() {
                ask[k] = json!(v);
            }
        }
        go()?;
        self.once(method, ask)
    }

    /// What waits for its turn. None if this version of Codex has no such thing.
    fn waiting(&mut self, id: &str) -> Result<Option<Vec<Waiting>>, Problem> {
        let r = match self.call(Method::QueueList, json!({"threadId": id})) {
            Err(Problem::Offline(why)) => return Err(Problem::Offline(why)),
            Err(_) => return Ok(None),
            Ok(r) => r,
        };
        let said = |w: &Value| {
            let all = w["input"].as_array().into_iter().flatten();
            all.map(|c| match c["type"].as_str() {
                Some("image" | "localImage") => "（画像）",
                _ => c["text"].as_str().unwrap_or("（文章以外）"),
            }).collect::<Vec<_>>().join("\n")
        };
        Ok(r["data"].as_array().map(|all| all.iter().map(|w| Waiting {
            id: text(&w["id"]),
            text: shorten(&said(w), MAX_DETAIL).0,
            web: w["clientUserMessageId"].as_str().is_some_and(|c| c.starts_with(OURS)),
        }).collect()))
    }

    /// Leaves a message for the app that has the conversation open, like the desktop app with its own
    /// server. Codex takes it up after the work in progress, or when the conversation is opened.
    pub fn queue<'a>(&mut self, seen: &Seen, say: impl Into<Say<'a>>, key: &str, go: &dyn Fn() -> Result<(), Problem>) -> Result<Sent, Problem> {
        let input = say.into().input()?;
        let state = self.at_turn(seen)?;
        if state.state != "closed" {
            return Err(Problem::Refused("この会話は、その機器で開かれました。続きを読んでから送り直してください".to_string()));
        }
        if self.waiting(seen.conversation)?.is_none() {
            return Err(closed());
        }
        go()?;
        self.once(Method::QueueAdd, json!({"threadId": seen.conversation, "input": input, "clientUserMessageId": format!("{OURS}{key}")}))
    }

    /// Takes back a message that was sent from elsewhere and still waits.
    pub fn unqueue(&mut self, id: &str, item: &str, go: &dyn Fn() -> Result<(), Problem>) -> Result<Sent, Problem> {
        let over = || Problem::Refused("この文章は、もう順番待ちにありません。会話に出ているか確かめてください".to_string());
        plain(id)?;
        plain(item)?;
        if !self.waiting(id)?.is_some_and(|all| all.iter().any(|w| w.id == item && w.web)) {
            return Err(over());
        }
        go()?;
        match self.call(Method::QueueDelete, json!({"threadId": id, "queuedSubmissionId": item})) {
            Ok(r) if r["deleted"] == true => Ok(Sent { outcome: "submitted", why: String::new() }),
            Ok(_) => Err(over()),
            Err(Problem::Offline(why)) => Ok(Sent { outcome: "unknown", why: format!("Codex から返事がありません（{why}）") }),
            Err(other) => Err(other),
        }
    }

    /// Ends the work that the sender saw. An open permission prompt ends with it, unanswered.
    pub fn stop(&mut self, seen: &Seen, go: &dyn Fn() -> Result<(), Problem>) -> Result<Sent, Problem> {
        if !matches!(self.check(seen)?.state, "active" | "blocked") {
            return Err(Problem::Refused("作業はもう終わっています".to_string()));
        }
        go()?;
        self.once(Method::TurnInterrupt, json!({"threadId": seen.conversation, "turnId": seen.turn}))
    }

    /// The question that the conversation waits with.
    pub fn question(&mut self, id: &str) -> Result<Option<Question>, Problem> {
        plain(id)?;
        let state = self.state(id)?;
        if !state.question {
            return if matches!(state.state, "idle" | "active") { self.open_question(id) } else { Ok(None) };
        }
        let found = self.asked(id);
        self.leave(id);
        Ok(found?.map(|r| question(&r["params"])))
    }

    /// The questions of the last turn that nobody has answered: of the first entry that has any.
    /// With a new turn the human has moved on, and the terminal drops them too.
    fn open_question(&mut self, id: &str) -> Result<Option<Question>, Problem> {
        let (mut cursor, mut turn) = (None, Value::Null);
        let (mut answered, mut asked) = (Vec::new(), Vec::new());
        'all: for _ in 0..PAGES {
            let ask = json!({"threadId": id, "limit": ENTRIES, "sortDirection": "desc", "cursor": cursor});
            let r = self.call(Method::ItemsList, ask)?;
            for e in list(&r)? {
                if turn.is_null() {
                    turn = e["turnId"].clone();
                }
                if e["turnId"] != turn {
                    break 'all;
                }
                answered.extend(replies(&e["item"]).iter().map(|a| text(&a["questionItemId"])));
                asked.push(later(e));
            }
            cursor = next(&r);
            if cursor.is_none() {
                break;
            }
        }
        Ok(asked.into_iter().rev().flatten().find_map(|mut q| {
            q.parts.retain(|p| !answered.contains(&q.id) && !answered.contains(&question_id(&q.id, &p.id)));
            (!q.parts.is_empty()).then_some(q)
        }))
    }

    /// Answers the question `item`, if it is still open and the answers fit it.
    pub fn answer(&mut self, seen: &Seen, item: &str, answers: &[Answer], key: &str, go: &dyn Fn() -> Result<(), Problem>) -> Result<Sent, Problem> {
        let over = || Problem::Refused("この質問は、もう終わっています".to_string());
        let state = self.check(seen)?;
        if !state.question {
            let open = if state.state == "blocked" { None } else { self.open_question(seen.conversation)? };
            let q = open.filter(|q| q.id == item && q.turn == seen.turn).ok_or_else(over)?;
            return self.reply(seen, envelope(&q, answers)?.as_str(), &Pick { model: "", effort: "" }, key, go);
        }
        let found = self.asked(seen.conversation);
        let sent = found.and_then(|r| {
            let r = r.filter(|r| r["params"]["itemId"] == item && r["params"]["turnId"] == seen.turn).ok_or_else(over)?;
            let result = fitting(&question(&r["params"]), answers)?;
            let settled = |v: &Value| v["method"] == SETTLED && v["params"]["threadId"] == seen.conversation && v["params"]["requestId"] == r["id"];
            if self.heard.try_iter().any(|v| settled(&v)) {
                return Err(over());
            }
            go()?;
            // Nothing answers an answer. What tells is that the question is settled.
            let until = Instant::now() + self.timeout;
            let mut told = send(&self.out, 0x1, json!({"id": r["id"], "result": result}).to_string().as_bytes()).is_ok();
            while told {
                match self.heard.recv_timeout(until.saturating_duration_since(Instant::now())) {
                    Ok(v) if settled(&v) => return Ok(Sent { outcome: "submitted", why: String::new() }),
                    Ok(_) => {}
                    Err(_) => told = false,
                }
            }
            Ok(Sent { outcome: "unknown", why: "Codex から返事がありません".to_string() })
        });
        self.leave(seen.conversation);
        sent
    }

    /// Joins, which makes Codex ask here as well. The caller leaves again.
    fn asked(&mut self, id: &str) -> Result<Option<Value>, Problem> {
        while self.heard.try_recv().is_ok() {} // of an earlier visit
        self.call(Method::ThreadResume, json!({"threadId": id, "excludeTurns": true}))?;
        let until = Instant::now() + ASKED.min(self.timeout);
        while let Ok(v) = self.heard.recv_timeout(until.saturating_duration_since(Instant::now())) {
            if v["method"] == ASKS && v["params"]["threadId"] == id {
                return Ok(Some(v));
            }
        }
        Ok(None)
    }

    fn leave(&mut self, id: &str) {
        let _ = self.call(Method::ThreadUnsubscribe, json!({"threadId": id}));
    }

    /// The conversation must be open on this machine and still at the turn that the sender saw.
    fn check(&mut self, seen: &Seen) -> Result<Conversation, Problem> {
        let state = self.at_turn(seen)?;
        if state.state == "closed" { Err(closed()) } else { Ok(state) }
    }

    fn at_turn(&mut self, seen: &Seen) -> Result<Conversation, Problem> {
        plain(seen.conversation)?;
        plain(seen.turn)?;
        let state = self.state(seen.conversation)?;
        let ask = json!({"threadId": seen.conversation, "limit": 1, "sortDirection": "desc", "itemsView": "notLoaded"});
        let r = self.call(Method::TurnsList, ask)?;
        if list(&r)?.first().is_none_or(|t| t["id"] != seen.turn) {
            return Err(Problem::Refused("会話が先に進んでいます。続きを読んでから送り直してください".to_string()));
        }
        Ok(state)
    }

    /// Never tried again. Without an answer nobody knows whether it happened.
    fn once(&mut self, method: Method, params: Value) -> Result<Sent, Problem> {
        match self.call(method, params) {
            Ok(_) => Ok(Sent { outcome: "submitted", why: String::new() }),
            Err(Problem::Offline(why)) => Ok(Sent { outcome: "unknown", why: format!("Codex から返事がありません（{why}）") }),
            Err(other) => Err(other),
        }
    }
}

pub fn sendable(text: &str) -> Result<(), Problem> {
    let odd = |c: char| c.is_control() && c != '\n' && c != '\t';
    if text.trim().is_empty() || text.len() > MAX_MESSAGE || text.contains(odd) {
        return Err(Problem::Refused("文章が空か、長すぎるか、使えない文字が入っています".to_string()));
    }
    Ok(())
}

fn question(p: &Value) -> Question {
    let all = |v: &Value| v.as_array().cloned().unwrap_or_default();
    let part = |q: &Value| {
        let choices: Vec<Choice> = all(&q["options"]).iter().map(|o| Choice { label: text(&o["label"]), about: text(&o["description"]) }).collect();
        Part {
            id: text(&q["id"]),
            title: text(&q["header"]),
            text: text(&q["question"]),
            free: choices.is_empty() || q["isOther"] == true,
            choices,
            secret: q["isSecret"] != false,
        }
    };
    Question { id: text(&p["itemId"]), turn: text(&p["turnId"]), waits: true, parts: all(&p["questions"]).iter().map(part).collect() }
}

fn later(e: &Value) -> Option<Question> {
    let asked = e["item"]["questions"].as_array().filter(|q| !q.is_empty())?;
    let part = |(i, q): (usize, &Value)| {
        let options = q["options"].as_array().cloned().unwrap_or_default();
        let choices = options.iter().map(|o| Choice { label: text(o), about: String::new() }).collect();
        Part { id: i.to_string(), title: String::new(), text: text(&q["title"]), choices, free: true, secret: false }
    };
    Some(Question { id: text(&e["item"]["id"]), turn: text(&e["turnId"]), waits: false, parts: asked.iter().enumerate().map(part).collect() })
}

/// The name that every app of Codex gives to one part of an entry.
fn question_id(item: &str, part: &str) -> String {
    json!([LATER, item, part.parse::<usize>().unwrap_or_default()]).to_string()
}

/// The answers in a message, if it is nothing but answers.
fn replies(item: &Value) -> Vec<Value> {
    let [only] = item["content"].as_array().map_or(&[][..], Vec::as_slice) else { return Vec::new() };
    let inside = only["text"].as_str().and_then(|t| t.trim().strip_prefix(REPLY.0)?.strip_suffix(REPLY.1));
    match inside.and_then(|j| serde_json::from_str(j).ok()) {
        Some(Value::Array(all)) if all.iter().all(|a| a["questionItemId"].is_string()) => all,
        Some(one) if one["questionItemId"].is_string() => vec![one],
        _ => Vec::new(),
    }
}

fn envelope(q: &Question, answers: &[Answer]) -> Result<String, Problem> {
    let refuse = || Problem::Refused("答えが質問と合いません。読み込み直してください".to_string());
    let mut all = Vec::new();
    for p in &q.parts {
        let Some(a) = answers.iter().find(|a| a.id == p.id) else { continue };
        let said = match (a.choice.as_str(), a.note.trim()) {
            (choice, "") if p.choices.iter().any(|c| c.label == choice) => choice,
            ("", note) => {
                sendable(note)?;
                note
            }
            _ => return Err(refuse()),
        };
        let end = (0..=p.text.len().min(512)).rev().find(|i| p.text.is_char_boundary(*i)).unwrap_or(0);
        let asked = p.text[..end].replace(['\n', '\r'], " ");
        all.push(json!({"answer": said, "question": asked, "questionItemId": question_id(&q.id, &p.id)}));
    }
    if all.is_empty() || all.len() != answers.len() {
        return Err(refuse());
    }
    Ok(format!("{}\n{}\n{}", REPLY.0, Value::Array(all), REPLY.1))
}

/// The answers as the terminal of Codex would send them: one for every part, and only what it offers.
fn fitting(q: &Question, answers: &[Answer]) -> Result<Value, Problem> {
    let refuse = || Problem::Refused("答えが質問と合いません。読み込み直してください".to_string());
    if q.parts.is_empty() || q.parts.len() != answers.len() {
        return Err(refuse());
    }
    let mut out = serde_json::Map::new();
    for p in &q.parts {
        let a = answers.iter().find(|a| a.id == p.id).ok_or_else(refuse)?;
        let said: Vec<String> = match (a.choice.as_str(), a.note.trim()) {
            _ if p.secret => return Err(Problem::Refused("この質問には、その機器の画面で答えてください".to_string())),
            (choice, "") if p.choices.iter().any(|c| c.label == choice) => vec![choice.to_string()],
            ("", note) if p.free => {
                sendable(note)?;
                let other = (!p.choices.is_empty()).then(|| OTHER.to_string());
                other.into_iter().chain([format!("user_note: {note}")]).collect()
            }
            _ => return Err(refuse()),
        };
        out.insert(p.id.clone(), json!({"answers": said}));
    }
    Ok(json!({"answers": out}))
}

fn closed() -> Problem {
    Problem::Refused("この会話は、その機器で開かれていません".to_string())
}

/// "other" is for what this version does not know. The page warns about it.
fn rules(r: &Value) -> Rules {
    let sandbox = &r["sandbox"];
    let access = match sandbox["type"].as_str() {
        Some("dangerFullAccess") => "all",
        Some("workspaceWrite") => "folder",
        Some("readOnly") => "read",
        _ => "other",
    };
    Rules {
        access,
        network: access == "all" || sandbox["networkAccess"] == true || sandbox["networkAccess"] == "enabled",
        ask: match r["approvalPolicy"].as_str() {
            Some("never") => "never",
            Some("on-request") => "request",
            Some("untrusted") => "always",
            _ => "other",
        },
        asks_human: r["approvalsReviewer"] == "user",
    }
}

pub fn plain(id: &str) -> Result<(), Problem> {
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

pub fn from_base64(s: &str) -> Option<Vec<u8>> {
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
        question: status["activeFlags"].as_array().is_some_and(|f| f.iter().any(|f| f == "waitingOnUserInput")),
        can_reply: matches!(state, "idle" | "active") && t["canAcceptDirectInput"] != false,
        can_queue: false, // only known after asking
        takes_images: true,
        url: String::new(),
        model: text(&t["model"]),
        effort: text(&t["reasoningEffort"]),
        merged: Vec::new(),
        work: Work::branch(&t["gitInfo"], t["createdAt"].as_i64().unwrap_or(i64::MAX)),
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
            let said: Vec<String> = replies(i).iter().map(|a| format!("> {}\n{}", text(&a["question"]), text(&a["answer"]))).collect();
            ("user", if said.is_empty() { parts.join("\n") } else { said.join("\n\n") }, String::new())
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
        "collabAgentToolCall" if i["tool"] == "spawnAgent" => {
            let prompt = text(&i["prompt"]);
            ("agent", prompt.lines().next().unwrap_or_default().chars().take(80).collect(), prompt)
        }
        "collabAgentToolCall" => {
            let what = match i["tool"].as_str() {
                Some("wait") => "終わるのを待つ".to_string(),
                Some("sendInput" | "sendMessage" | "followupTask") => "追加の指示".to_string(),
                Some("closeAgent" | "interruptAgent") => "止める".to_string(),
                _ => text(&i["tool"]),
            };
            ("tool", format!("サブエージェント: {what}"), text(&i["prompt"]))
        }
        "subAgentActivity" => {
            // Their names are paths, such as /root/reviewer.
            let path = text(&i["agentPath"]);
            let name = path.rsplit('/').next().unwrap_or_default();
            match i["kind"].as_str() {
                Some("started") => ("agent", name.to_string(), String::new()),
                Some("interacted") => ("tool", format!("サブエージェント {name}: やり取り"), String::new()),
                Some("completed") => ("tool", format!("サブエージェント {name}: 終わった"), String::new()),
                Some("interrupted") => ("tool", format!("サブエージェント {name}: 中断された"), String::new()),
                other => ("tool", format!("サブエージェント {name}: {}", other.unwrap_or_default()), String::new()),
            }
        }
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
        asks: later(e).is_some() || !replies(i).is_empty(),
        web: i["clientId"].as_str().is_some_and(|c| c.starts_with(OURS)),
        cut: cut_text || cut_detail,
        model: if kind == "agent" { text(&i["model"]) } else { String::new() },
        effort: if kind == "agent" { text(&i["reasoningEffort"]) } else { String::new() },
    })
}

#[cfg(test)]
#[path = "codex_tests.rs"]
mod tests;
