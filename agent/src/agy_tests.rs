use super::*;
use serde_json::json;
use std::fs::{File, create_dir_all, write};

struct Home(Agy);

impl Home {
    fn new() -> Home {
        let dir = std::env::temp_dir().join(format!("mcp-agy-{}", crate::attention::random_hex(8)));
        for d in ["brain", "presence", "annotations", "cache", "conversations"] {
            create_dir_all(dir.join(d)).unwrap();
        }
        Home(Agy { dir, home: "/home/u".to_string(), first: HashMap::new() })
    }
    fn talk(&self, id: &str, steps: &[Value], age: u64) {
        let file = self.0.transcript(id);
        create_dir_all(file.parent().unwrap()).unwrap();
        let lines = steps.iter().enumerate().map(|(i, s)| {
            let mut v = json!({"step_index": i, "status": "DONE", "created_at": "2026-12-20T06:45:00Z"});
            v.as_object_mut().unwrap().extend(s.as_object().unwrap().clone());
            v.to_string() + "\n"
        });
        write(&file, lines.collect::<String>()).unwrap();
        File::options().write(true).open(&file).unwrap().set_modified(SystemTime::now() - Duration::from_secs(age)).unwrap();
    }
    /// As long as it is kept, a program has it open.
    fn open(&self, id: &str) -> File {
        let f = File::create(self.0.dir.join(format!("presence/{id}.lock"))).unwrap();
        f.lock().unwrap();
        f
    }
    fn state(&mut self, id: &str) -> &'static str {
        self.0.history(id, None, None).unwrap().conversation.unwrap().state
    }
}

impl Drop for Home {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0.dir);
    }
}

fn asked() -> Value {
    json!({"type": "USER_INPUT", "content": "<USER_REQUEST>\n  直して\n  ください\n</USER_REQUEST>\n<ADDITIONAL_METADATA>secret</ADDITIONAL_METADATA>"})
}
fn says() -> Value {
    json!({"type": "PLANNER_RESPONSE", "content": "直しました"})
}
fn calls(name: &str) -> Value {
    json!({"type": "PLANNER_RESPONSE", "tool_calls": [{"name": name, "args": {"CommandLine": "ls"}}]})
}

#[test]
fn conversations_are_listed_newest_first() {
    let mut h = Home::new();
    h.talk("a", &[asked(), says()], 50);
    h.talk("b", &[asked()], 10);
    h.talk("c", &[asked()], 30);
    write(h.0.dir.join("annotations/a.pbtxt"), "title:\"\\350\\241\\250\\\"1\\\"\"  archived:false").unwrap();
    write(h.0.dir.join("cache/conversation_metadata.json"), json!({"conversations": {"c": {"summary": {"Title": "題名", "WorkspaceURIs": ["file:///home/u/site"]}}}}).to_string()).unwrap();
    write(h.0.dir.join("cache/last_conversations.json"), json!({"/home/u/app": "b"}).to_string()).unwrap();
    let p = h.0.conversations(None).unwrap();
    let seen: Vec<_> = p.items.iter().map(|c| (c.id.as_str(), c.name.as_str(), c.folder.as_str(), c.state, c.can_reply)).collect();
    assert_eq!(seen, [("b", "直して ください", "app", "closed", false), ("c", "題名", "site", "closed", false), ("a", "表\"1\"", "", "closed", false)]);
    assert!(p.next.is_none());
    assert!(p.items.iter().all(|c| c.client == "antigravity-cli"));
}

#[test]
fn there_are_more_than_one_page() {
    let mut h = Home::new();
    for i in 0..CONVERSATIONS + 2 {
        h.talk(&format!("n{i}"), &[asked()], i as u64 * 10);
    }
    let p = h.0.conversations(None).unwrap();
    assert_eq!((p.items.len(), p.next.as_deref()), (CONVERSATIONS, Some("30")));
    assert_eq!(h.0.conversations(p.next.as_deref()).unwrap().items.len(), 2);
}

#[test]
fn the_state_is_that_of_the_program() {
    let mut h = Home::new();
    h.talk("a", &[asked(), says()], 5);
    assert_eq!(h.state("a"), "closed");
    let lock = h.open("a");
    assert_eq!(h.state("a"), "idle");
    h.talk("a", &[asked()], 5);
    assert_eq!(h.state("a"), "active");
    // Out of quota, for example.
    h.talk("a", &[asked()], 600);
    assert_eq!(h.state("a"), "idle");
    // The AI still thinks: the record says nothing, but its database grows.
    write(h.0.dir.join("conversations/a.db-wal"), "x").unwrap();
    assert_eq!(h.state("a"), "active");
    h.talk("a", &[asked(), calls("run_command")], 600);
    assert_eq!(h.state("a"), "active");
    h.talk("a", &[asked(), calls("ask_question")], 600);
    assert_eq!(h.state("a"), "blocked");
    drop(lock); // the file stays
    assert_eq!(h.state("a"), "closed");
}

#[test]
fn history_comes_in_pages_and_nothing_outside_is_read() {
    let mut h = Home::new();
    let steps: Vec<Value> = (0..30).flat_map(|_| [asked(), says()]).collect();
    h.talk("a", &steps, 5);
    let p = h.0.history("a", None, None).unwrap();
    let next = p.next.clone().unwrap();
    assert_eq!(p.items.last().unwrap().text, "直しました");
    assert!(!p.items.iter().any(|e| e.text.contains("secret")));
    let q = h.0.history("a", Some(&next), None).unwrap();
    assert!(q.conversation.is_none() && q.next.is_none() && p.items.len() + q.items.len() == 60);
    let last = p.items.last().unwrap().id.clone();
    assert_eq!(h.0.history("a", None, Some(&last)).unwrap().items.len(), 1);
    for id in ["../a", "none", ""] {
        assert!(h.0.history(id, None, None).is_err(), "{id}");
    }
}

#[test]
fn without_the_program_there_is_nothing() {
    let mut h = Home::new();
    assert!(matches!(h.0.conversations(None), Err(Problem::Offline(_))));
}

#[test]
fn locks_are_told_apart() {
    let locks = "1: FLOCK  ADVISORY  WRITE 1816070 b3:02:5521 0 EOF\n2: POSIX  ADVISORY  WRITE 9 b3:02:77 0 EOF\n";
    assert!(locked(locks, 5521));
    assert!(!locked(locks, 521) && !locked(locks, 77) && !locked("", 5521));
}
