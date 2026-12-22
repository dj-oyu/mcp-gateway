//! Which conversations are done, because their work is in the main branch (docs/spec/07-conversation.md §5.7).
//! GitHub is asked through `gh` and its sign-in on this machine: a squashed merge cannot be seen with git.
//! Everything slow happens in the background. What is not known is never called merged.

use crate::antigravity::millis;
use crate::talk::Conversation;
use serde_json::Value;
use std::collections::{BTreeSet, HashMap, HashSet};
use std::fs::File;
use std::io::{BufRead, BufReader, Read, Seek, SeekFrom};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::{Arc, Mutex, PoisonError};
use std::thread;
use std::time::{Duration, Instant};

/// Asked again only while somebody looks at the list.
const EVERY: Duration = Duration::from_secs(5 * 60);
/// Something new in the list does not wait that long.
const SOON: Duration = Duration::from_secs(20);
const GH: Duration = Duration::from_secs(30);
const MOST: u64 = 4 << 20;

/// Where the pull requests of a conversation can be found.
#[derive(Clone, Debug, Default, PartialEq)]
pub enum Work {
    #[default]
    Unknown,
    /// A record of Claude Code, which names them itself.
    Record(PathBuf),
    /// Codex tells only the branch. One merged before the conversation began (in seconds) is not its own.
    Branch { repo: String, branch: String, since: i64 },
}

impl Work {
    pub fn branch(git: &Value, since: i64) -> Work {
        let branch = git["branch"].as_str().unwrap_or_default().to_string();
        match repo_of(git["originUrl"].as_str().unwrap_or_default()) {
            Some(repo) if !matches!(branch.as_str(), "" | "HEAD" | "main" | "master") => Work::Branch { repo, branch, since },
            _ => Work::Unknown,
        }
    }
}

/// It becomes an argument of a program, so nothing but a plain owner/name passes.
fn plain_repo(s: &str) -> bool {
    let part = |p: &str| !p.is_empty() && !p.starts_with(['-', '.']) && p.bytes().all(|b| b.is_ascii_alphanumeric() || b"-_.".contains(&b));
    s.len() <= 200 && s.split_once('/').is_some_and(|(owner, name)| part(owner) && part(name))
}

fn repo_of(url: &str) -> Option<String> {
    let rest = ["https://github.com/", "git@github.com:", "ssh://git@github.com/"].iter().find_map(|p| url.strip_prefix(p))?;
    let repo = rest.trim_end_matches('/').trim_end_matches(".git").to_string();
    plain_repo(&repo).then_some(repo)
}

#[derive(Clone, Copy, PartialEq, Debug)]
enum Fate {
    Open,
    Merged(i64),
    /// Given up: neither keeps a conversation open nor finishes it.
    Closed,
}

#[derive(Clone)]
struct Pull {
    number: u64,
    branch: String,
    fate: Fate,
}

type Pulls = BTreeSet<(String, u64)>;

#[derive(Default)]
struct Known {
    /// How far each record was read, and what it named.
    records: HashMap<PathBuf, (u64, Pulls)>,
    repos: HashMap<String, Vec<Pull>>,
    /// Also those that gave no answer, which are not asked at once again.
    tried: HashSet<String>,
    started: Option<Instant>,
    running: bool,
}

impl Known {
    /// The merged pull requests, newest first. Empty unless the work is done.
    fn merged(&self, work: &Work) -> Vec<u64> {
        let fates: Option<Vec<(u64, Fate)>> = match work {
            Work::Unknown => None,
            Work::Record(path) => self.records.get(path).and_then(|(_, named)| {
                named.iter().map(|(repo, n)| self.repos.get(repo)?.iter().find(|p| p.number == *n).map(|p| (*n, p.fate))).collect()
            }),
            Work::Branch { repo, branch, since } => self.repos.get(repo).map(|all| {
                all.iter().filter(|p| p.branch == *branch && !matches!(p.fate, Fate::Merged(at) if at < *since)).map(|p| (p.number, p.fate)).collect()
            }),
        };
        let fates = fates.unwrap_or_default();
        if fates.iter().any(|(_, f)| *f == Fate::Open) {
            return Vec::new();
        }
        let mut done: Vec<u64> = fates.iter().filter(|(_, f)| matches!(f, Fate::Merged(_))).map(|(n, _)| *n).collect();
        done.sort_unstable_by(|a, b| b.cmp(a));
        done
    }

    fn unseen(&self, work: &Work) -> bool {
        match work {
            Work::Unknown => false,
            Work::Record(path) => !self.records.contains_key(path),
            Work::Branch { repo, .. } => !self.tried.contains(repo),
        }
    }
}

type Ask = fn(&str) -> Option<Vec<Pull>>;

pub struct Merged {
    known: Arc<Mutex<Known>>,
    ask: Ask,
}

impl Default for Merged {
    fn default() -> Self {
        Merged { known: Arc::default(), ask: gh }
    }
}

impl Merged {
    /// Marks what is known to be done. It never waits: what is found out later shows the next time.
    pub fn note(&self, items: &mut [Conversation]) {
        let mut known = self.known.lock().unwrap_or_else(PoisonError::into_inner);
        for c in items.iter_mut() {
            c.merged = known.merged(&c.work);
        }
        let works: Vec<Work> = items.iter().map(|c| c.work.clone()).filter(|w| *w != Work::Unknown).collect();
        let wait = if works.iter().any(|w| known.unseen(w)) { SOON } else { EVERY };
        if works.is_empty() || known.running || known.started.is_some_and(|t| t.elapsed() < wait) {
            return;
        }
        (known.running, known.started) = (true, Some(Instant::now()));
        let (shared, ask) = (Arc::clone(&self.known), self.ask);
        thread::spawn(move || {
            refresh(&shared, &works, ask);
            shared.lock().unwrap_or_else(PoisonError::into_inner).running = false;
        });
    }
}

fn refresh(shared: &Mutex<Known>, works: &[Work], ask: Ask) {
    let lock = || shared.lock().unwrap_or_else(PoisonError::into_inner);
    let mut repos = BTreeSet::new();
    for work in works {
        match work {
            Work::Unknown => {}
            Work::Branch { repo, .. } => drop(repos.insert(repo.clone())),
            Work::Record(path) => {
                let (mut from, mut named) = lock().records.get(path).cloned().unwrap_or_default();
                if let Err(e) = read_on(path, &mut from, &mut named) {
                    eprintln!("mcp-node-agent: talk: {}: {e}", path.display());
                }
                let mut known = lock();
                // What is merged stays merged, so nobody has to be asked about it again.
                let settled = |(repo, n): &(String, u64)| known.repos.get(repo).is_some_and(|all| all.iter().any(|p| p.number == *n && matches!(p.fate, Fate::Merged(_))));
                repos.extend(named.iter().filter(|p| !settled(p)).map(|(repo, _)| repo.clone()));
                known.records.insert(path.clone(), (from, named));
            }
        }
    }
    for repo in repos {
        let answer = ask(&repo);
        let mut known = lock();
        known.tried.insert(repo.clone());
        if let Some(all) = answer {
            known.repos.insert(repo, all);
        }
    }
}

/// Reads what was added to a record. It can have hundreds of megabytes, so each part is read once.
fn read_on(path: &Path, from: &mut u64, named: &mut Pulls) -> std::io::Result<()> {
    let mut file = File::open(path)?;
    if file.metadata()?.len() < *from {
        (*from, *named) = (0, Pulls::new()); // written anew
    }
    file.seek(SeekFrom::Start(*from))?;
    let (mut file, mut line) = (BufReader::with_capacity(1 << 20, file), Vec::new());
    loop {
        line.clear();
        let n = file.read_until(b'\n', &mut line)?;
        if line.last() != Some(&b'\n') {
            return Ok(()); // the end, or a line that is still being written
        }
        *from += n as u64;
        if line.starts_with(br#"{"type":"pr-link""#) {
            let v: Value = serde_json::from_slice(&line).unwrap_or_default();
            let (repo, n) = (v["prRepository"].as_str().unwrap_or_default(), v["prNumber"].as_u64());
            let here = v["prUrl"].as_str().is_some_and(|u| u.starts_with("https://github.com/"));
            if let Some(n) = n.filter(|_| here && plain_repo(repo)) {
                named.insert((repo.to_string(), n));
            }
        }
    }
}

fn pulls(raw: &[u8]) -> Option<Vec<Pull>> {
    let all: Vec<Value> = serde_json::from_slice(raw).ok()?;
    Some(all.iter().filter_map(|p| {
        let fate = match p["state"].as_str()? {
            "MERGED" => Fate::Merged(millis(p["mergedAt"].as_str()?)? / 1000),
            "CLOSED" => Fate::Closed,
            _ => Fate::Open,
        };
        Some(Pull { number: p["number"].as_u64()?, branch: p["headRefName"].as_str().unwrap_or_default().to_string(), fate })
    }).collect())
}

/// None if `gh` is missing, not signed in, too slow, or may not see the repository.
fn gh(repo: &str) -> Option<Vec<Pull>> {
    let mut cmd = Command::new("gh");
    cmd.args(["pr", "list", "--repo", repo, "--state", "all", "--limit", "500", "--json", "number,state,headRefName,mergedAt"])
        .env("GH_PROMPT_DISABLED", "1").env("GH_NO_UPDATE_NOTIFIER", "1")
        .stdin(Stdio::null()).stdout(Stdio::piped()).stderr(Stdio::null());
    #[cfg(windows)]
    std::os::windows::process::CommandExt::creation_flags(&mut cmd, 0x0800_0000); // no console window
    let mut child = cmd.spawn().ok()?;
    let out = child.stdout.take()?;
    let reader = thread::spawn(move || {
        let mut raw = Vec::new();
        out.take(MOST).read_to_end(&mut raw).map(|_| raw)
    });
    let until = Instant::now() + GH;
    let ok = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status.success(),
            Ok(None) if Instant::now() < until => thread::sleep(Duration::from_millis(50)),
            _ => {
                let _ = child.kill();
                let _ = child.wait();
                break false;
            }
        }
    };
    let raw = reader.join().ok()?.ok()?;
    if ok { pulls(&raw) } else { None }
}

#[cfg(test)]
#[path = "merged_tests.rs"]
mod tests;
