use super::*;
use crate::attention::random_hex;
use serde_json::json;
use std::io::Write;

fn pull(number: u64, branch: &str, fate: Fate) -> Pull {
    Pull { number, branch: branch.to_string(), fate }
}

fn link(repo: &str, n: u64) -> String {
    format!("{{\"type\":\"pr-link\",\"sessionId\":\"s\",\"prNumber\":{n},\"prUrl\":\"https://github.com/{repo}/pull/{n}\",\"prRepository\":\"{repo}\"}}\n")
}

struct Record(PathBuf);

impl Record {
    fn new(text: &str) -> Record {
        let r = Record(std::env::temp_dir().join(format!("mcp-merged-{}.jsonl", random_hex(8))));
        std::fs::write(&r.0, text).unwrap();
        r
    }
    fn add(&self, text: &str) {
        std::fs::OpenOptions::new().append(true).open(&self.0).unwrap().write_all(text.as_bytes()).unwrap();
    }
    fn work(&self) -> Work {
        Work::Record(self.0.clone())
    }
}

impl Drop for Record {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(&self.0);
    }
}

fn github(repo: &str) -> Option<Vec<Pull>> {
    match repo {
        "me/a" => Some(vec![pull(1, "one", Fate::Merged(100)), pull(2, "two", Fate::Merged(200)), pull(3, "three", Fate::Open), pull(4, "four", Fate::Closed),
            pull(5, "again", Fate::Merged(100)), pull(6, "again", Fate::Open)]),
        "me/b" => Some(vec![pull(1, "x", Fate::Merged(100))]),
        _ => None,
    }
}

fn found(work: &Work) -> Vec<u64> {
    let known = Mutex::new(Known::default());
    refresh(&known, std::slice::from_ref(work), github);
    known.into_inner().unwrap().merged(work)
}

#[test]
fn a_conversation_is_done_when_nothing_of_it_is_open() {
    let of = |pulls: &[(&str, u64)]| found(&Record::new(&pulls.iter().map(|(r, n)| link(r, *n)).collect::<String>()).work());
    assert_eq!(of(&[("me/a", 1), ("me/a", 2), ("me/a", 1)]), [2, 1]);
    assert_eq!(of(&[("me/a", 1), ("me/b", 1)]), [1, 1], "in two repositories");
    assert_eq!(of(&[("me/a", 1), ("me/a", 4)]), [1], "one was given up");
    assert!(of(&[("me/a", 1), ("me/a", 3)]).is_empty(), "one is open");
    assert!(of(&[("me/a", 4)]).is_empty(), "nothing was merged");
    assert!(of(&[("me/a", 1), ("me/a", 99)]).is_empty(), "one is not known");
    assert!(of(&[("me/a", 1), ("no/answer", 1)]).is_empty(), "one repository cannot be read");
    assert!(of(&[]).is_empty());
}

#[test]
fn codex_tells_only_the_branch() {
    let of = |branch: &str, since: i64| found(&Work::branch(&json!({"branch": branch, "originUrl": "https://github.com/me/a.git"}), since));
    assert_eq!(of("one", 50), [1]);
    assert!(of("one", 150).is_empty(), "merged before the conversation began");
    assert!(of("three", 50).is_empty());
    assert!(of("again", 50).is_empty(), "the branch has a new pull request");
    assert!(of("nothing", 50).is_empty());
    let work = |branch: Value, url: &str| Work::branch(&json!({"branch": branch, "originUrl": url}), 0);
    for branch in [json!("main"), json!("master"), json!("HEAD"), json!(""), json!(null)] {
        assert_eq!(work(branch, "https://github.com/me/a"), Work::Unknown);
    }
    for url in ["git@github.com:me/a.git", "https://github.com/me/a", "https://github.com/me/a/", "ssh://git@github.com/me/a.git"] {
        assert!(matches!(work(json!("x"), url), Work::Branch { repo, .. } if repo == "me/a"), "{url}");
    }
    for url in ["https://example.com/me/a", "https://github.com/me", "https://github.com/-R/a", "https://github.com/me/a b", "https://github.com/me/a/b", "https://github.com/../a", ""] {
        assert_eq!(work(json!("x"), url), Work::Unknown, "{url}");
    }
    assert_eq!(Work::branch(&Value::Null, 0), Work::Unknown);
}

#[test]
fn a_record_is_read_on_from_where_it_ended() {
    let r = Record::new(&("{\"type\":\"user\",\"text\":\"{\\\"type\\\":\\\"pr-link\\\"\"}\n".to_string() + &link("me/a", 1)));
    let (mut from, mut named) = (0, Pulls::new());
    let half = link("me/a", 2);
    r.add(&half[..40]);
    read_on(&r.0, &mut from, &mut named).unwrap();
    assert_eq!(named.iter().map(|p| p.1).collect::<Vec<_>>(), [1], "a line that is not finished waits");
    named.clear(); // shows that the beginning is not read again
    r.add(&half[40..]);
    r.add(&link("-x/a", 7));
    r.add(&link("me/a", 8).replace("https://github.com/", "https://example.com/"));
    read_on(&r.0, &mut from, &mut named).unwrap();
    assert_eq!(named.iter().map(|p| p.1).collect::<Vec<_>>(), [2]);
    std::fs::write(&r.0, link("me/a", 3)).unwrap();
    read_on(&r.0, &mut from, &mut named).unwrap();
    assert_eq!(named.iter().map(|p| p.1).collect::<Vec<_>>(), [3], "written anew");
}

#[test]
fn what_is_settled_is_not_asked_again() {
    fn never(_: &str) -> Option<Vec<Pull>> {
        panic!("asked again")
    }
    let r = Record::new(&link("me/a", 1));
    let known = Mutex::new(Known::default());
    refresh(&known, &[r.work()], github);
    refresh(&known, &[r.work()], never);
    // No answer now does not undo what was known.
    let open = Record::new(&(link("me/a", 1) + &link("me/a", 3)));
    refresh(&known, &[open.work()], |_| None);
    let known = known.into_inner().unwrap();
    assert_eq!((known.merged(&r.work()), known.merged(&open.work())), (vec![1], vec![]));
}

#[test]
fn the_list_does_not_wait() {
    fn slow(repo: &str) -> Option<Vec<Pull>> {
        thread::sleep(Duration::from_millis(400));
        github(repo)
    }
    let r = Record::new(&link("me/a", 1));
    let merged = Merged { known: Arc::default(), ask: slow };
    let mut items = [Conversation { work: r.work(), ..Conversation::default() }];
    let begun = Instant::now();
    merged.note(&mut items);
    assert!(items[0].merged.is_empty() && begun.elapsed() < Duration::from_millis(300));
    while merged.known.lock().unwrap().running {
        assert!(begun.elapsed() < Duration::from_secs(20));
        thread::sleep(Duration::from_millis(20));
    }
    merged.note(&mut items);
    assert_eq!(items[0].merged, [1]);
    assert!(!merged.known.lock().unwrap().running, "not asked again so soon");
    let told = serde_json::to_string(&items[0]).unwrap();
    assert!(told.contains("\"merged\":[1]") && !told.contains("mcp-merged"), "the path stays here: {told}");
}

#[test]
fn answers_of_gh_are_read() {
    let raw = br#"[{"number":3,"state":"MERGED","headRefName":"x","mergedAt":"2026-12-20T06:45:00Z"},{"number":4,"state":"OPEN","headRefName":"y","mergedAt":null},{"number":5,"state":"CLOSED","headRefName":"z"},{"number":6,"state":"MERGED","mergedAt":null}]"#;
    let all: Vec<_> = pulls(raw).unwrap().into_iter().map(|p| (p.number, p.fate)).collect();
    assert_eq!(all, [(3, Fate::Merged(1_797_749_100)), (4, Fate::Open), (5, Fate::Closed)]);
    assert!(pulls(b"not signed in").is_none());
}
