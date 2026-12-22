//! Claude Code (docs/spec/07-conversation.md §5.5). Its records are only read. There is no official way
//! to say something in an open conversation as the user, so replies are written in Claude's own page,
//! or, where it runs in tmux, into its input (`terminal`).
//! The form of the records is internal to Claude Code: whatever is unknown is left out.

use crate::antigravity::millis;
use crate::codex::{Seen, plain};
use crate::hook::home_dir;
use crate::merged::Work;
use crate::talk::{Conversation, Entry, Page, Pick, Problem, Sent, shorten};
use crate::terminal::{self, Order};
use serde_json::Value;
use std::collections::HashMap;
use std::fs::File;
use std::io::{Read, Seek, SeekFrom};
use std::path::{Path, PathBuf};
use std::time::UNIX_EPOCH;

const CONVERSATIONS: usize = 30;
const ENTRIES: usize = 40;
const MAX_TEXT: usize = 32 << 10;
const MAX_DETAIL: usize = 8 << 10;
/// A record can have hundreds of megabytes, so it is read from its end: this much, and more if needed.
const CHUNK: u64 = 512 << 10;
const MOST: u64 = 32 << 20;
/// The name and the folder are written again and again.
const TAIL: u64 = 128 << 10;
/// Only Linux has it, and only there tmux is used.
const PROC: &str = "/proc";
/// Its beginning was not read.
const SOME_TURN: &str = "all";

pub struct Claude {
    dir: PathBuf,
    /// What the end of a record says, by its path, as long as its size stays.
    heads: HashMap<PathBuf, (u64, String, String)>,
}

impl Default for Claude {
    fn default() -> Self {
        Claude { dir: Path::new(&home_dir()).join(".claude"), heads: HashMap::new() }
    }
}

struct Record {
    path: PathBuf,
    id: String,
    size: u64,
    at: i64,
}

fn unreadable(e: std::io::Error) -> Problem {
    Problem::Refused(format!("記録を読めません（{e}）"))
}

impl Claude {
    fn records(&self) -> Result<Vec<Record>, Problem> {
        let projects = std::fs::read_dir(self.dir.join("projects"))
            .map_err(|_| Problem::Offline("Claude Code の会話がありません".to_string()))?;
        let mut all = Vec::new();
        for file in projects.flatten().filter_map(|d| std::fs::read_dir(d.path()).ok()).flatten().flatten() {
            let path = file.path();
            let Some(id) = path.file_stem().and_then(|s| s.to_str()).map(String::from) else { continue };
            if path.extension().is_none_or(|e| e != "jsonl") || plain(&id).is_err() {
                continue;
            }
            let Ok(meta) = file.metadata() else { continue };
            let at = meta.modified().ok().and_then(|t| t.duration_since(UNIX_EPOCH).ok()).map_or(0, |d| d.as_secs() as i64);
            all.push(Record { path, id, size: meta.len(), at });
        }
        all.sort_by(|a, b| b.at.cmp(&a.at).then_with(|| a.id.cmp(&b.id)));
        Ok(all)
    }

    fn describe(&mut self, r: &Record, open: &HashMap<String, Value>) -> Conversation {
        let known = self.heads.get(&r.path).filter(|(size, ..)| *size == r.size);
        let (name, folder) = match known {
            Some((_, name, folder)) => (name.clone(), folder.clone()),
            None => {
                let mut found = head(&r.path, r.size, TAIL);
                if found.1.is_empty() || found.0.is_empty() {
                    found = head(&r.path, r.size, TAIL * 32);
                }
                self.heads.insert(r.path.clone(), (r.size, found.0.clone(), found.1.clone()));
                found
            }
        };
        let session = open.get(&r.id);
        let state = match session.map(|s| s["status"].as_str().unwrap_or_default()) {
            None => "closed",
            Some("busy") => "active",
            Some("waiting") => "blocked",
            Some(_) => "idle",
        };
        // Only a conversation with Remote Control has this.
        let remote = session.and_then(|s| s["bridgeSessionId"].as_str()).filter(|s| {
            s.strip_prefix("session_").is_some_and(|n| !n.is_empty() && n.len() <= 64 && n.bytes().all(|b| b.is_ascii_alphanumeric()))
        });
        Conversation {
            client: "claude",
            id: r.id.clone(),
            name,
            folder,
            state,
            // At work it would be interrupted, or hear it at some other moment than the sender thinks.
            can_reply: state == "idle" && session.is_some_and(|s| terminal::pane(s, Path::new(PROC)).is_some()),
            can_queue: false,
            takes_images: false,
            question: false,
            url: remote.map(|s| format!("https://claude.ai/code/{s}")).unwrap_or_default(),
            model: String::new(), // it stays as it is
            effort: String::new(),
            merged: Vec::new(),
            work: Work::Record(r.path.clone()),
            updated_at: r.at,
        }
    }

    pub fn conversations(&mut self, cursor: Option<&str>) -> Result<Page<Conversation>, Problem> {
        let start = match cursor {
            None => 0,
            Some(c) => c.parse::<usize>().map_err(|_| Problem::Refused("続きの指定が正しくありません".to_string()))?,
        };
        let (all, open) = (self.records()?, open_sessions(&self.dir));
        let items = all.iter().skip(start).take(CONVERSATIONS).map(|r| self.describe(r, &open)).collect();
        let next = (all.len() > start.saturating_add(CONVERSATIONS)).then(|| (start + CONVERSATIONS).to_string());
        Ok(Page { items, next, conversation: None, waiting: Vec::new(), record: None })
    }

    /// One page, oldest first. `cursor` is where in the record the page after it begins.
    pub fn history(&mut self, id: &str, cursor: Option<&str>, since: Option<&str>) -> Result<Page<Entry>, Problem> {
        plain(id)?;
        // Asked first: "idle" must not arrive together with entries from before the end.
        let open = open_sessions(&self.dir);
        let record = self.records()?.into_iter().find(|r| r.id == id).ok_or_else(|| Problem::Refused("この会話はありません".to_string()))?;
        let changed = || Problem::Refused("記録が変わりました。読み込み直してください".to_string());
        let end = match cursor {
            None => record.size,
            Some(c) => c.parse::<u64>().ok().filter(|c| *c <= record.size).ok_or_else(changed)?,
        };
        let mut file = File::open(&record.path).map_err(unreadable)?;
        let mut size = CHUNK;
        loop {
            let from = end.saturating_sub(size);
            let raw = part(&mut file, from, end).map_err(unreadable)?;
            if cursor.is_some() && !raw.is_empty() && raw.last() != Some(&b'\n') {
                return Err(changed());
            }
            // The first line is whole only at the beginning of the record.
            let skip = if from == 0 { 0 } else { raw.iter().position(|b| *b == b'\n').map_or(raw.len(), |i| i + 1) };
            let (rows, all) = (from == 0, entries(&raw[skip..], from + skip as u64, cursor.is_none()));
            let wanted = since.and_then(|s| all.iter().position(|r| r.entry.id == s));
            let begin = match wanted {
                Some(i) => Some(i),
                None if since.is_some() && !rows && size < MOST / 4 => None,
                None => first_of_page(&all, rows),
            };
            // A reply says which turn it answers, so that one must be known.
            let begin = begin.filter(|_| cursor.is_some() || all.last().is_none_or(|r| r.entry.turn != SOME_TURN));
            let Some(begin) = begin.or_else(|| (rows || size >= MOST).then(|| all.len().saturating_sub(ENTRIES))) else {
                size *= 4;
                continue;
            };
            let next = match all.get(begin) {
                Some(first) if !rows || begin > 0 => Some(first.at.to_string()),
                // Nothing that can be shown in all that was read.
                None if !rows => Some((from + skip as u64).to_string()),
                _ => None,
            };
            let conversation = cursor.is_none().then(|| self.describe(&record, &open));
            let items = all.into_iter().skip(begin).map(|r| r.entry).collect();
            return Ok(Page { items, next, conversation, waiting: Vec::new(), record: None });
        }
    }
}

impl Claude {
    /// The first line comes a moment after the conversation, which cannot be answered before.
    fn begun(&self, id: &str) -> bool {
        let record = self.records().ok().and_then(|all| all.into_iter().find(|r| r.id == id));
        record.and_then(|r| std::fs::read(r.path).ok()).is_some_and(|raw| !entries(&raw, 0, true).is_empty())
    }

    /// Claude Code looks for it among those of the same folder.
    fn resumable(&self, from: &str, id: &str) -> Result<(), Problem> {
        let records = self.records()?;
        let folder = |id: &str| records.iter().find(|r| r.id == id).and_then(|r| r.path.parent());
        if folder(id).is_none() || folder(id) != folder(from) || open_sessions(&self.dir).contains_key(id) {
            return Err(Problem::Refused("同じフォルダの、閉じている会話だけを再開できます".to_string()));
        }
        Ok(())
    }

    /// Writes into the input of the program that has the conversation open in tmux.
    pub fn reply(&mut self, seen: &Seen, text: &str, pick: &Pick, go: &dyn Fn() -> Result<(), Problem>) -> Result<Sent, Problem> {
        let refused = |why: &str| Problem::Refused(why.to_string());
        if !pick.model.is_empty() || !pick.effort.is_empty() {
            return Err(refused("Claude Code の会話では、ここからモデルを変えられません"));
        }
        let p = self.history(seen.conversation, None, None)?;
        if p.items.last().is_none_or(|e| e.turn != seen.turn) {
            return Err(refused("会話が先に進んでいます。続きを読んでから送り直してください"));
        }
        match p.conversation.map_or("closed", |c| c.state) {
            "idle" if !seen.busy => {}
            "blocked" => return Err(refused("確認待ちになっています。その機器の画面で答えてください")),
            "active" => return Err(refused("作業中の Claude Code には送れません。終わってから送り直してください")),
            "idle" => return Err(refused("作業が終わっていました。結果を読んでから送り直してください")),
            _ => return Err(refused("その機器で開かれていない会話です")),
        }
        if !terminal::keys_are_known(&self.dir.join("keybindings.json")) {
            return Err(refused("その機器の Claude Code でキーの割り当てが変えられているため、安全に送れません"));
        }
        let order = terminal::command(text);
        if let Some(Order::Resume(id)) = order {
            self.resumable(seen.conversation, id)?;
        }
        let now = || open_sessions(&self.dir).remove(seen.conversation).filter(|s| s["status"] == "idle").and_then(|s| terminal::pane(&s, Path::new(PROC)));
        let pane = now().ok_or_else(|| refused("tmux の中で開かれている Claude Code が見つかりません"))?;
        let records = self.records()?;
        let record = records.iter().find(|r| r.id == seen.conversation).ok_or_else(|| refused("この会話はありません"))?;
        // What the same program has open now.
        let program = |s: &Value| (s["pid"].clone(), s["procStart"].clone());
        let own = open_sessions(&self.dir).get(seen.conversation).map(program).ok_or_else(|| refused("その機器で開かれていない会話です"))?;
        let opened = || open_sessions(&self.dir).into_iter().find(|(_, s)| program(s) == own);
        let taken = || match order {
            Some(Order::Clear) => opened().is_some_and(|(id, _)| id != seen.conversation && self.begun(&id)),
            Some(Order::Resume(id)) => opened().is_some_and(|(now, _)| now == id),
            Some(Order::Quit) => !Path::new(PROC).join(own.0.to_string()).exists(),
            // Some work for a minute before the record says anything.
            Some(Order::Other) if opened().is_some_and(|(_, s)| s["status"] == "busy") => true,
            Some(Order::Other) | None => std::fs::metadata(&record.path).is_ok_and(|m| m.len() > record.size),
        };
        let mut sent = terminal::say(&pane, &pane, text, &|| now().as_ref() == Some(&pane), &taken, go)?;
        if sent.outcome == "submitted" && matches!(order, Some(Order::Clear | Order::Resume(_))) {
            sent.next = opened().map(|(id, _)| id).unwrap_or_default();
        }
        Ok(sent)
    }
}

/// The conversations that a program has open now. A file can stay behind when one ends badly.
fn open_sessions(dir: &Path) -> HashMap<String, Value> {
    let pipes: Vec<String> = if cfg!(windows) {
        std::fs::read_dir(r"\\.\pipe\").into_iter().flatten().flatten().map(|p| p.file_name().to_string_lossy().into_owned()).collect()
    } else {
        Vec::new()
    };
    let runs = |s: &Value| {
        if cfg!(windows) {
            let name = s["messagingSocketPath"].as_str().and_then(|p| p.strip_prefix(r"\\.\pipe\"));
            name.is_none_or(|n| pipes.iter().any(|p| p == n))
        } else {
            !Path::new("/proc/self").exists() || s["pid"].as_i64().is_some_and(|p| Path::new(&format!("/proc/{p}")).exists())
        }
    };
    let files = std::fs::read_dir(dir.join("sessions")).into_iter().flatten().flatten();
    files
        .map(|f| f.path())
        .filter(|p| p.extension().is_some_and(|e| e == "json")) // keys lie there too
        .filter_map(|p| serde_json::from_slice::<Value>(&std::fs::read(p).ok()?).ok())
        .filter(runs)
        .filter_map(|s| Some((s["sessionId"].as_str()?.to_string(), s)))
        .collect()
}

fn part(file: &mut File, from: u64, to: u64) -> std::io::Result<Vec<u8>> {
    let mut raw = Vec::with_capacity((to - from) as usize);
    file.seek(SeekFrom::Start(from))?;
    file.take(to - from).read_to_end(&mut raw)?;
    Ok(raw)
}

/// The name and the folder of a conversation, from the end of its record.
fn head(path: &Path, size: u64, most: u64) -> (String, String) {
    let raw = File::open(path).and_then(|mut f| part(&mut f, size.saturating_sub(most), size)).unwrap_or_default();
    let (mut given, mut made, mut asked, mut folder) = (String::new(), String::new(), String::new(), String::new());
    for line in raw.split(|b| *b == b'\n').rev() {
        let wanted = match line {
            _ if line.starts_with(br#"{"type":"custom-title""#) => given.is_empty(),
            _ if line.starts_with(br#"{"type":"ai-title""#) => made.is_empty(),
            _ if line.starts_with(br#"{"type":"last-prompt""#) => asked.is_empty(),
            _ => folder.is_empty() && line.starts_with(br#"{"parentUuid""#),
        };
        if !wanted {
            continue;
        }
        let Ok(v) = serde_json::from_slice::<Value>(line) else { continue };
        let text = |k: &str| v[k].as_str().unwrap_or_default().trim().to_string();
        match v["type"].as_str() {
            Some("custom-title") => given = text("customTitle"),
            Some("ai-title") => made = text("aiTitle"),
            Some("last-prompt") => asked = text("lastPrompt").chars().take(80).collect(),
            _ => folder = text("cwd").rsplit(['/', '\\']).next().unwrap_or_default().to_string(),
        }
        if !given.is_empty() && !folder.is_empty() {
            break;
        }
    }
    ([given, made, asked].into_iter().find(|s| !s.is_empty()).unwrap_or_default(), folder)
}

struct Row {
    entry: Entry,
    /// Where its line begins.
    at: u64,
    /// The call that this is, and where its result was.
    call: String,
    done: u64,
}

/// A page must not begin between a call and its result, which would be shown without each other.
fn first_of_page(all: &[Row], whole: bool) -> Option<usize> {
    if whole && all.len() <= ENTRIES {
        return Some(0);
    }
    (1..=all.len().checked_sub(ENTRIES)?).rev().find(|i| {
        all[i - 1].at != all[*i].at && all[..*i].iter().all(|r| r.done < all[*i].at)
    })
}

fn within<'a>(s: &'a str, tag: &str) -> Option<(&'a str, &'a str)> {
    let rest = s.trim_start().strip_prefix(&format!("<{tag}>"))?;
    rest.split_once(&format!("</{tag}>"))
}

/// The words of the user without what the program puts around them, and what else it stands for.
fn said(text: &str) -> (&'static str, String) {
    let mut text = text;
    while let Some((_, rest)) = within(text, "system-reminder") {
        text = rest;
    }
    if let Some((command, rest)) = within(text, "command-name") {
        let args = rest.find("<command-args>").and_then(|i| within(&rest[i..], "command-args")).map_or("", |(a, _)| a);
        return ("user", format!("{command} {args}").trim().to_string());
    }
    if let Some((command, _)) = within(text, "bash-input") {
        return ("user", format!("! {}", command.trim()));
    }
    // A long text that was pasted has a line of the program before and after it.
    let mark = |l: &&str| (l.starts_with("<pasted_content id=\"") || l.starts_with("</pasted_content id=\"")) && l.ends_with("\">");
    let bare = text.lines().filter(|l| !mark(l)).collect::<Vec<_>>().join("\n");
    let text = bare.trim();
    if text.starts_with("[Request interrupted by user") {
        return ("notice", "中断された".to_string());
    }
    let own = ["<local-command-", "<bash-stdout>", "<bash-stderr>", "<task-notification>"].iter().any(|t| text.starts_with(t));
    ("user", if own { String::new() } else { text.to_string() })
}

/// What a tool does, in the terms of the page.
fn tool(call: &Value) -> Entry {
    let name = call["name"].as_str().unwrap_or("tool");
    let input = &call["input"];
    let arg = |k: &str| input[k].as_str().unwrap_or_default().to_string();
    let (kind, text, detail) = match name {
        "Bash" | "PowerShell" => ("command", arg("command"), String::new()),
        "Edit" => ("file_change", arg("file_path"), format!("- {}\n+ {}", arg("old_string"), arg("new_string"))),
        "Write" => ("file_change", arg("file_path"), arg("content")),
        "Agent" | "Task" => {
            let about = [arg("subagent_type"), arg("description")].into_iter().filter(|s| !s.is_empty()).collect::<Vec<_>>().join(": ");
            return Entry { kind: "agent", text: about, detail: arg("prompt"), model: arg("model"), status: "inProgress".to_string(), ..Entry::default() };
        }
        "Read" => ("tool", format!("{name} {}", arg("file_path")), String::new()),
        _ => {
            // mcp__server__tool
            let short = name.strip_prefix("mcp__").and_then(|n| n.split_once("__")).map_or(name, |(_, tool)| tool);
            let about = input["description"].as_str().unwrap_or_default();
            let args = input.as_object().filter(|a| !a.is_empty()).map(|_| input.to_string()).unwrap_or_default();
            ("tool", format!("{short} {about}").trim_end().to_string(), args)
        }
    };
    Entry { kind, text, detail, status: "inProgress".to_string(), ..Entry::default() }
}

/// A question with its choices, to be read. The answer is given in the app.
fn question(input: &Value) -> String {
    let mut out = Vec::new();
    for q in input["questions"].as_array().into_iter().flatten() {
        out.push(format!("**{}**\n", q["question"].as_str().unwrap_or_default()));
        for o in q["options"].as_array().into_iter().flatten() {
            let about = o["description"].as_str().filter(|d| !d.is_empty()).map(|d| format!(": {d}")).unwrap_or_default();
            out.push(format!("- {}{about}", o["label"].as_str().unwrap_or_default()));
        }
        out.push(String::new());
    }
    out.join("\n").trim().to_string()
}

/// The text of a message or a result, and how many pictures it has.
fn content(v: &Value) -> (String, usize) {
    if let Some(s) = v.as_str() {
        return (s.to_string(), 0);
    }
    let blocks = || v.as_array().into_iter().flatten();
    let text: Vec<&str> = blocks().filter(|b| b["type"] == "text").filter_map(|b| b["text"].as_str()).collect();
    (text.join("\n"), blocks().filter(|b| b["type"] == "image").count())
}

fn pictures(n: usize) -> String {
    format!("（画像 {n} 枚。ここでは見られません）")
}

/// `raw` begins with a whole line, at `start` in the record. `newest`: nothing comes after it.
fn entries(raw: &[u8], start: u64, newest: bool) -> Vec<Row> {
    let mut out: Vec<Row> = Vec::new();
    let mut open: HashMap<String, usize> = HashMap::new(); // calls without a result
    let mut at = start;
    let mut turn = SOME_TURN.to_string();
    for line in raw.split_inclusive(|b| *b == b'\n') {
        let here = at;
        at += line.len() as u64;
        // Most lines, and the largest ones, are for the program itself.
        if line.starts_with(br#"{"type":""#) || line.last() != Some(&b'\n') {
            continue;
        }
        let Ok(v) = serde_json::from_slice::<Value>(line) else { continue };
        if v["isSidechain"] == true {
            continue;
        }
        let mut new: Vec<(Entry, String)> = Vec::new();
        let mut add = |kind: &'static str, text: String| {
            if !text.trim().is_empty() {
                new.push((Entry { kind, text, ..Entry::default() }, String::new()));
            }
        };
        let mut spoke = false; // the user did, so that nothing from before goes on
        let mut words = |origin: &Value, v: &Value, add: &mut dyn FnMut(&'static str, String)| {
            match origin["kind"].as_str() {
                None | Some("human") => {
                    let (text, images) = content(v);
                    let (kind, mut text) = said(&text);
                    if images > 0 {
                        text = format!("{text}\n{}", pictures(images)).trim().to_string();
                    }
                    spoke |= !text.is_empty();
                    add(kind, text);
                }
                Some("task-notification") => {
                    let (text, _) = content(v);
                    let about = text.find("<summary>").and_then(|i| within(&text[i..], "summary")).map_or("", |(s, _)| s.trim());
                    add("notice", if about.is_empty() { "裏で動かしていた作業の知らせ".to_string() } else { format!("裏で動かしていた作業の知らせ: {about}") });
                },
                Some("peer") => add("notice", "ほかの AI からのメッセージ".to_string()),
                Some(_) => {}
            }
        };
        match v["type"].as_str() {
            Some("user") => {
                for b in v["message"]["content"].as_array().into_iter().flatten().filter(|b| b["type"] == "tool_result") {
                    let Some(r) = b["tool_use_id"].as_str().and_then(|id| open.remove(id)).and_then(|i| out.get_mut(i)) else { continue };
                    let (mut text, images) = content(&b["content"]);
                    let told = &v["toolUseResult"];
                    if r.entry.kind == "agent" {
                        if let Some(m) = told["resolvedModel"].as_str() {
                            r.entry.model = m.to_string();
                        }
                        if told["status"] == "async_launched" {
                            text = "（裏で動き始めた。終わると、会話に知らせが出る）".to_string();
                        }
                    }
                    let shown = if images > 0 { pictures(images) } else { String::new() };
                    let all: Vec<&str> = [r.entry.detail.as_str(), text.trim(), &shown].into_iter().filter(|s| !s.is_empty()).collect();
                    let (detail, cut) = shorten(&all.join("\n\n"), MAX_DETAIL);
                    (r.entry.detail, r.entry.cut, r.done) = (detail, r.entry.cut || cut, here);
                    r.entry.status = if b["is_error"] == true { "failed" } else { "completed" }.to_string();
                }
                if v["isMeta"] != true && v["isCompactSummary"] != true {
                    words(&v["origin"], &v["message"]["content"], &mut add);
                }
            }
            // Written while the AI was at work.
            Some("attachment") if v["attachment"]["type"] == "queued_command" && v["attachment"]["isMeta"] != true => {
                let a = &v["attachment"];
                if a["commandMode"] == "prompt" {
                    words(&a["origin"], &a["prompt"], &mut add);
                    spoke = false; // the work goes on
                }
            }
            Some("assistant") if v["isApiErrorMessage"] == true => add("notice", format!("エラー {}", content(&v["message"]["content"]).0)),
            Some("assistant") => {
                for b in v["message"]["content"].as_array().into_iter().flatten() {
                    match b["type"].as_str() {
                        Some("text") => add("assistant", b["text"].as_str().unwrap_or_default().to_string()),
                        Some("tool_use") => {
                            if b["name"] == "AskUserQuestion" {
                                add("assistant", question(&b["input"]));
                            }
                        }
                        _ => {}
                    }
                }
                for b in v["message"]["content"].as_array().into_iter().flatten().filter(|b| b["type"] == "tool_use") {
                    let mut e = tool(b);
                    if b["name"] == "AskUserQuestion" {
                        (e.text, e.detail) = ("質問への答え".to_string(), String::new());
                    }
                    new.push((e, b["id"].as_str().unwrap_or_default().to_string()));
                }
            }
            Some("system") if v["subtype"] == "compact_boundary" => add("notice", "会話が要約された".to_string()),
            _ => {}
        }
        if spoke {
            for (_, i) in open.drain() {
                out[i].entry.status = "failed".to_string();
            }
        }
        let Some(id) = v["uuid"].as_str() else { continue };
        // News from the background begins one too, unless it comes while the work goes on.
        if spoke || open.is_empty() && new.iter().any(|(e, _)| e.kind == "notice") {
            turn = id.to_string();
        }
        for (n, (mut e, call)) in new.into_iter().enumerate() {
            if e.kind == "assistant" {
                let text = |v: &Value| v.as_str().unwrap_or_default().to_string();
                (e.model, e.effort) = (text(&v["message"]["model"]), text(&v["effort"]));
                if e.model.starts_with('<') {
                    e.model.clear(); // written by the program itself
                }
            }
            (e.id, e.turn, e.at) = (format!("{id}-{n}"), turn.clone(), v["timestamp"].as_str().and_then(millis));
            let (text, cut) = shorten(&e.text, MAX_TEXT);
            let (detail, cut_too) = shorten(&e.detail, MAX_DETAIL);
            (e.text, e.detail, e.cut) = (text, detail, cut || cut_too);
            if !call.is_empty() {
                open.insert(call.clone(), out.len());
            }
            out.push(Row { entry: e, at: here, call, done: 0 });
        }
    }
    // Cut off from what came later, so it cannot be told any more.
    if !newest {
        out.iter_mut().filter(|r| r.entry.status == "inProgress").for_each(|r| r.entry.status = "completed".to_string());
    }
    // A result is still to come only in an open conversation. Pages never begin inside of it.
    out.iter_mut().filter(|r| !r.call.is_empty() && r.done == 0 && r.entry.status == "inProgress").for_each(|r| r.done = r.at);
    out
}

#[cfg(test)]
#[path = "claude_tests.rs"]
mod tests;
