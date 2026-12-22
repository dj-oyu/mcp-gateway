//! The conversations of Antigravity CLI, `agy` (docs/spec/07-conversation.md §5.8). They are only read:
//! it has no official way to say something in an open conversation but its own Remote Control.
//! It records them as the app does, in a folder of its own.

use crate::antigravity::{ASKING, entries, page};
use crate::codex::plain;
use crate::hook::{folder_name, home_dir};
use crate::merged::Work;
use crate::talk::{Conversation, Entry, Page, Problem};
use serde_json::Value;
use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

const CONVERSATIONS: usize = 30;
const MAX_NAME: usize = 80;
/// After that long without any trace of work, a message without an answer failed. The record does not say so.
const SILENCE: Duration = Duration::from_secs(180);

pub struct Agy {
    dir: PathBuf,
    home: String,
    /// The first words of the user, by conversation. They never change.
    first: HashMap<String, String>,
}

impl Default for Agy {
    fn default() -> Self {
        let home = home_dir();
        Agy { dir: Path::new(&home).join(".gemini/antigravity-cli"), home, first: HashMap::new() }
    }
}

struct Record {
    id: String,
    at: SystemTime,
}

impl Agy {
    fn transcript(&self, id: &str) -> PathBuf {
        self.dir.join("brain").join(id).join(".system_generated/logs/transcript.jsonl")
    }

    fn records(&self) -> Result<Vec<Record>, Problem> {
        let none = || Problem::Offline("この機器には、Antigravity の端末版（agy）の会話がありません".to_string());
        let folders = std::fs::read_dir(self.dir.join("brain")).map_err(|_| none())?;
        let mut all: Vec<Record> = folders.flatten().filter_map(|f| {
            let id = f.file_name().into_string().ok().filter(|id| plain(id).is_ok())?;
            let at = std::fs::metadata(self.transcript(&id)).ok()?.modified().ok()?;
            Some(Record { id, at })
        }).collect();
        if all.is_empty() {
            return Err(none());
        }
        all.sort_by(|a, b| b.at.cmp(&a.at).then_with(|| a.id.cmp(&b.id)));
        Ok(all)
    }

    fn entries(&self, id: &str) -> Vec<Entry> {
        std::fs::read(self.transcript(id)).map(|b| entries(&String::from_utf8_lossy(&b))).unwrap_or_default()
    }

    fn state(&self, r: &Record, all: impl FnOnce() -> Vec<Entry>) -> &'static str {
        if !held(&self.dir.join("presence").join(format!("{}.lock", r.id))) {
            return "closed";
        }
        let all = all();
        let Some(last) = all.last() else { return "idle" };
        let open = |e: &Entry| e.status == "inProgress";
        if open(last) {
            // A permission that is asked for looks like a command that runs.
            return if ASKING.contains(&last.text.as_str()) { "blocked" } else { "active" };
        }
        // It ends with words of the AI. Whatever else comes last is waiting for them.
        if last.kind == "assistant" || last.kind == "notice" {
            return "idle";
        }
        let traces = ["db", "db-wal"].map(|end| self.dir.join("conversations").join(format!("{}.{end}", r.id)));
        let last = traces.iter().filter_map(|p| std::fs::metadata(p).ok()?.modified().ok()).fold(r.at, SystemTime::max);
        if last.elapsed().unwrap_or_default() < SILENCE { "active" } else { "idle" }
    }

    fn describe(&mut self, r: &Record, known: &Known) -> Conversation {
        let mut name = title(&self.dir.join("annotations").join(format!("{}.pbtxt", r.id)));
        if name.is_empty() {
            name = known.names.get(&r.id).cloned().unwrap_or_default();
        }
        if name.is_empty() {
            if !self.first.contains_key(&r.id) {
                let said = self.entries(&r.id).into_iter().find(|e| e.kind == "user").map(|e| e.text).unwrap_or_default();
                self.first.insert(r.id.clone(), said.split_whitespace().collect::<Vec<_>>().join(" ").chars().take(MAX_NAME).collect());
            }
            name = self.first[&r.id].clone();
        }
        Conversation {
            client: "antigravity-cli",
            id: r.id.clone(),
            name,
            folder: known.folders.get(&r.id).map(|p| folder_name(p, &self.home)).unwrap_or_default(),
            state: self.state(r, || self.entries(&r.id)),
            work: Work::Unknown,
            updated_at: r.at.duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs() as i64),
            ..Conversation::default()
        }
    }

    pub fn conversations(&mut self, cursor: Option<&str>) -> Result<Page<Conversation>, Problem> {
        let start = match cursor {
            None => 0,
            Some(c) => c.parse::<usize>().map_err(|_| Problem::Refused("続きの指定が正しくありません".to_string()))?,
        };
        let (all, known) = (self.records()?, Known::read(&self.dir));
        let items = all.iter().skip(start).take(CONVERSATIONS).map(|r| self.describe(r, &known)).collect();
        let next = (all.len() > start.saturating_add(CONVERSATIONS)).then(|| (start + CONVERSATIONS).to_string());
        Ok(Page { items, next, conversation: None, waiting: Vec::new(), record: None })
    }

    pub fn history(&mut self, id: &str, cursor: Option<&str>, since: Option<&str>) -> Result<Page<Entry>, Problem> {
        plain(id)?;
        let record = self.records()?.into_iter().find(|r| r.id == id).ok_or_else(|| Problem::Refused("この会話はありません".to_string()))?;
        // Before the entries: "idle" must not arrive together with some from before the end.
        let now = cursor.is_none().then(|| self.describe(&record, &Known::read(&self.dir)));
        page(self.entries(id), now, cursor, since)
    }
}

/// What the program itself remembers of its conversations, for its own lists.
#[derive(Default)]
struct Known {
    names: HashMap<String, String>,
    folders: HashMap<String, String>,
}

impl Known {
    fn read(dir: &Path) -> Known {
        let json = |name: &str| std::fs::read(dir.join("cache").join(name)).ok().and_then(|b| serde_json::from_slice::<Value>(&b).ok()).unwrap_or_default();
        let mut known = Known::default();
        for (path, id) in json("last_conversations.json").as_object().into_iter().flatten() {
            known.folders.insert(id.as_str().unwrap_or_default().to_string(), path.clone());
        }
        for (id, c) in json("conversation_metadata.json")["conversations"].as_object().into_iter().flatten() {
            let s = &c["summary"];
            if let Some(name) = s["Title"].as_str() {
                known.names.insert(id.clone(), name.to_string());
            }
            if let Some(path) = s["WorkspaceURIs"][0].as_str().and_then(|u| u.strip_prefix("file://")) {
                known.folders.insert(id.clone(), path.to_string());
            }
        }
        known
    }
}

/// `title:"…"`, as its text format writes it: other than ASCII may come as octal bytes.
fn title(file: &Path) -> String {
    let raw = std::fs::read(file).unwrap_or_default();
    let Some(start) = raw.windows(6).position(|w| w == b"title:").map(|i| i + 6) else { return String::new() };
    let mut rest = raw[start..].iter().copied().skip_while(|b| *b == b' ').peekable();
    let mut out = Vec::new();
    if rest.next() != Some(b'"') {
        return String::new();
    }
    while let Some(b) = rest.next().filter(|b| *b != b'"') {
        if b != b'\\' {
            out.push(b);
            continue;
        }
        match rest.next() {
            Some(d @ b'0'..=b'7') => {
                let mut n = u32::from(d - b'0');
                for _ in 0..2 {
                    if let Some(d) = rest.next_if(|d| (b'0'..=b'7').contains(d)) {
                        n = n * 8 + u32::from(d - b'0');
                    }
                }
                out.push(n as u8);
            }
            Some(b'n' | b'r' | b't') => out.push(b' '),
            Some(c) => out.push(c),
            None => {}
        }
    }
    String::from_utf8_lossy(&out).trim().to_string()
}

/// Whether a program has the conversation open: it keeps a lock on this file, which stays behind.
#[cfg(target_os = "linux")]
fn held(file: &Path) -> bool {
    use std::os::unix::fs::MetadataExt;
    // Only looked at. Taking it, even for a moment, could get in the way of the program.
    let Ok(m) = std::fs::metadata(file) else { return false };
    locked(&std::fs::read_to_string("/proc/locks").unwrap_or_default(), m.ino())
}

#[cfg(any(target_os = "linux", test))]
fn locked(locks: &str, inode: u64) -> bool {
    locks.lines().any(|l| {
        let part: Vec<&str> = l.split_whitespace().collect();
        part.get(1) == Some(&"FLOCK") && part.get(5).and_then(|f| f.rsplit(':').next()) == Some(inode.to_string().as_str())
    })
}

#[cfg(not(target_os = "linux"))]
fn held(file: &Path) -> bool {
    std::fs::File::open(file).is_ok_and(|f| matches!(f.try_lock_shared(), Err(std::fs::TryLockError::WouldBlock)))
}

#[cfg(test)]
#[path = "agy_tests.rs"]
mod tests;
