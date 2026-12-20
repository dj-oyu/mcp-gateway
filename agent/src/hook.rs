//! `mcp-node-agent hook --client <name>`: started by an app's hook with the event as JSON on
//! stdin. It picks out what happened and hands only that to the resident agent. The app must
//! never notice it: no output, at most 500 ms, always exit code 0. See docs/spec/06-attention.md §5.4.

use crate::http1::send_http_request;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::BTreeMap;
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::process::exit;
use std::sync::mpsc;
use std::time::Duration;

const PATIENCE: Duration = Duration::from_millis(500);
const MAX_INPUT_BYTES: u64 = 32 * 1024 * 1024; // tool results can be large; they are not passed on
const MAX_FIELD_CHARS: usize = 80;

const BUILTIN: [(&str, &str); 3] = [
    ("claude-code", include_str!("../clients/claude-code.json")),
    ("codex", include_str!("../clients/codex.json")),
    ("antigravity", include_str!("../clients/antigravity.json")),
];

/// What the resident agent learns about one hook call. No prompts, arguments, output or paths.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Report {
    pub client: String,
    pub session: String,
    pub label: String,
    pub agent: String,  // subagent, empty for the main thread
    pub wait: String,   // what is waited for, usually a tool; "*" ends every wait of the agent
    pub kind: String,   // running | blocked | done | failed | closed
    pub resume: bool,   // running only: a tool went on, as opposed to a new prompt
    pub fallback: bool, // blocked only: ignored if a better report already said so
    pub lasting: bool,  // blocked only: the work goes on, and only the next prompt ends the wait
    pub needs: String,
    pub text: String,
}

/// How to read the hooks of one app. Places in the input are JSON pointers.
#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Table {
    session: Vec<String>, // the first one with a value counts
    folder: Vec<String>,
    event: String,
    #[serde(default)]
    agent: String,
    #[serde(default)]
    stdout: String, // for apps that insist on an answer
    rules: Vec<Rule>, // the first match counts
}

#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
struct Rule {
    event: Vec<String>,
    #[serde(default)]
    when: BTreeMap<String, Vec<String>>, // pointer -> accepted values; "" matches a missing one
    #[serde(default)]
    main_only: bool,
    kind: String,
    #[serde(default)]
    resume: bool,
    #[serde(default)]
    fallback: bool,
    #[serde(default)]
    lasting: bool,
    #[serde(default)]
    wait: String,
    #[serde(default)]
    needs: String,
    #[serde(default)]
    text: String,
}

/// Written by the resident agent at every start, readable by the user only.
#[derive(Debug, Serialize, Deserialize)]
pub struct Door {
    pub addr: String,
    pub token: String,
    pub clients_dir: String,
}

pub fn home_dir() -> String {
    ["USERPROFILE", "HOME"]
        .iter()
        .find_map(|k| std::env::var(k).ok().filter(|v| !v.is_empty()))
        .unwrap_or_default()
}

/// Not under %LOCALAPPDATA%: packaged desktop apps see a private copy of that folder.
pub fn door_file() -> PathBuf {
    match std::env::var("NODE_HOOK_FILE") {
        Ok(f) if !f.is_empty() => PathBuf::from(f),
        _ => Path::new(&home_dir()).join(".mcp-node-agent").join("hook.json"),
    }
}

pub fn valid_name(s: &str) -> bool {
    let ok = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    (1..=32).contains(&s.len()) && ok(s.as_bytes()[0]) && s.bytes().all(|b| ok(b) || b == b'-' || b == b'_')
}

fn read_table(path: &Path) -> Result<Table, String> {
    let raw = std::fs::read_to_string(path).map_err(|e| e.to_string())?;
    serde_json::from_str(raw.trim_start_matches('\u{feff}')).map_err(|e| e.to_string())
}

/// The table in `dir` if it is usable, else the built-in one.
pub fn load_table(client: &str, dir: &str) -> Option<Table> {
    if !valid_name(client) {
        return None;
    }
    if !dir.is_empty() {
        if let Ok(t) = read_table(&Path::new(dir).join(format!("{client}.json"))) {
            return Some(t);
        }
    }
    let (_, raw) = BUILTIN.iter().find(|(name, _)| *name == client)?;
    serde_json::from_str(raw).ok()
}

/// Names the tables in `dir` that cannot be read. The hook itself has nowhere to complain.
pub fn table_problems(dir: &str) -> Vec<String> {
    if dir.is_empty() {
        return Vec::new();
    }
    let entries = match std::fs::read_dir(dir) {
        Ok(e) => e,
        Err(e) => return vec![format!("{dir}: {e}")],
    };
    entries
        .flatten()
        .map(|e| e.path())
        .filter(|p| p.extension().is_some_and(|x| x == "json"))
        .filter_map(|p| read_table(&p).err().map(|e| format!("{}: {e}", p.display())))
        .collect()
}

/// A single value as short one-line text; objects and lists count as missing.
fn field(input: &Value, pointer: &str) -> String {
    let s = match input.pointer(pointer) {
        Some(Value::String(s)) => s.clone(),
        Some(v @ (Value::Bool(_) | Value::Number(_))) => v.to_string(),
        _ => return String::new(),
    };
    s.chars().map(|c| if c.is_control() { ' ' } else { c }).collect()
}

fn fill(template: &str, input: &Value) -> String {
    let mut out = String::new();
    let mut rest = template;
    while let Some((before, after)) = rest.split_once("{/") {
        let Some((name, tail)) = after.split_once('}') else {
            break;
        };
        out.push_str(before);
        out.extend(field(input, &format!("/{name}")).chars().take(MAX_FIELD_CHARS));
        rest = tail;
    }
    out + rest
}

pub fn folder_name(path: &str, home: &str) -> String {
    let trim = |s: &str| s.trim_end_matches(['/', '\\']).to_string();
    let path = trim(path);
    if !path.is_empty() && path.eq_ignore_ascii_case(&trim(home)) {
        return "ホーム".to_string();
    }
    path.rsplit(['/', '\\']).next().unwrap_or_default().to_string()
}

/// Turns the input of a hook into a report, or None if it says nothing about the state.
pub fn translate(table: &Table, client: &str, input: &Value, home: &str) -> Option<Report> {
    let first = |places: &[String]| places.iter().map(|p| field(input, p)).find(|v| !v.is_empty()).unwrap_or_default();
    let session = first(&table.session);
    if session.is_empty() || !input.pointer(&table.event).is_some_and(Value::is_string) {
        return None;
    }
    let event = field(input, &table.event);
    let mut agent = if table.agent.is_empty() { String::new() } else { field(input, &table.agent) };
    if agent == session {
        agent.clear();
    }
    let rule = table.rules.iter().find(|r| {
        r.event.contains(&event) && r.when.iter().all(|(place, values)| values.contains(&field(input, place)))
    })?;
    if rule.main_only && !agent.is_empty() {
        return None;
    }
    Some(Report {
        client: client.to_string(),
        session,
        label: folder_name(&first(&table.folder), home),
        agent,
        wait: fill(&rule.wait, input),
        kind: rule.kind.clone(),
        resume: rule.resume,
        fallback: rule.fallback,
        lasting: rule.lasting,
        needs: rule.needs.clone(),
        text: fill(&rule.text, input),
    })
}

/// Windows PowerShell 5.1 puts a byte order mark in front of what it pipes to a program.
fn parse_input(raw: &[u8]) -> Result<Value, String> {
    serde_json::from_slice(raw.strip_prefix(b"\xef\xbb\xbf").unwrap_or(raw)).map_err(|e| format!("stdin: {e}"))
}

fn report(client: &str) -> Result<String, String> {
    let door: Door = std::fs::read_to_string(door_file())
        .map_err(|e| format!("{}: {e} (is mcp-node-agent running with NODE_NAME set?)", door_file().display()))
        .and_then(|raw| serde_json::from_str(&raw).map_err(|e| e.to_string()))?;
    let table = load_table(client, &door.clients_dir).ok_or_else(|| format!("no table for client '{client}'"))?;

    let mut raw = Vec::new();
    std::io::stdin().take(MAX_INPUT_BYTES).read_to_end(&mut raw).map_err(|e| e.to_string())?;
    let input = parse_input(&raw)?;
    let Some(r) = translate(&table, client, &input, &home_dir()) else {
        return Ok("nothing to report".to_string());
    };
    let body = serde_json::to_vec(&r).map_err(|e| e.to_string())?;
    let auth = format!("Bearer {}", door.token);
    let headers = [("Content-Type", "application/json"), ("Authorization", auth.as_str())];
    let resp = send_http_request("POST", &format!("http://{}/hook", door.addr), &headers, &body, PATIENCE)
        .map_err(|e| format!("{}: {e}", door.addr))?;
    Ok(format!("{} -> {}", r.kind, resp.status))
}

/// Entry point of the subcommand. `--verbose` explains on stderr what happened, for setting up.
pub fn run(args: &[String]) -> ! {
    std::panic::set_hook(Box::new(|_| exit(0)));
    let client = args.iter().skip_while(|a| *a != "--client").nth(1).cloned().unwrap_or_default();
    let verbose = args.iter().any(|a| a == "--verbose");
    if let Some(t) = load_table(&client, "").filter(|t| !t.stdout.is_empty()) {
        let _ = std::io::stdout().write_all(t.stdout.as_bytes()).and_then(|()| std::io::stdout().flush());
    }
    let (tx, rx) = mpsc::channel();
    std::thread::spawn(move || tx.send(report(&client)));
    let outcome = rx.recv_timeout(PATIENCE).unwrap_or_else(|_| Err("gave up after 500 ms".to_string()));
    if verbose {
        eprintln!("mcp-node-agent hook: {}", outcome.unwrap_or_else(|e| format!("not sent: {e}")));
    }
    exit(0)
}

#[cfg(test)]
#[path = "hook_tests.rs"]
mod tests;
