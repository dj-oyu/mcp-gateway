use super::*;
use std::cell::Cell;
use std::sync::Mutex;

const ID: &str = "0199-demo";

fn line(index: i64, kind: &str, more: Value) -> String {
    let mut v = json!({"step_index": index, "type": kind, "status": "DONE", "created_at": "2026-12-20T06:45:00Z"});
    v.as_object_mut().unwrap().extend(more.as_object().unwrap().clone());
    v.to_string() + "\n"
}

fn asked(index: i64, text: &str) -> String {
    let content = format!("<USER_REQUEST>\n{text}\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nsecret\n</ADDITIONAL_METADATA>");
    line(index, "USER_INPUT", json!({"content": content}))
}

#[test]
fn a_record_becomes_entries() {
    let raw = asked(0, "直して </USER_REQUEST> まで")
        + &line(1, "PLANNER_RESPONSE", json!({"thinking": "hidden", "content": "見ます", "tool_calls": [
            {"name": "run_command", "args": {"CommandLine": "\"npm test\""}},
            {"name": "edit_file", "args": {"Path": "a.css", "Target": "1", "Replacement": "2"}}]}))
        + &line(2, "GENERIC", json!({"content": "Created At: x\nCompleted At: y\nfailed", "status": "ERROR", "exit_code": 1}))
        + &line(3, "SYSTEM_MESSAGE", json!({"content": "internal"}))
        + &line(4, "GENERIC", json!({"content": "Created At: x\nok"}))
        + "not json\n"
        + &line(5, "SOMETHING_NEW", json!({"content": "?"}))
        + &line(6, "PLANNER_RESPONSE", json!({"content": "直しました"}))
        + &asked(7, "次")
        + &line(8, "PLANNER_RESPONSE", json!({"tool_calls": [{"name": "run_command", "args": {"CommandLine": "sleep"}}]}));
    let all = entries(&raw);
    let seen: Vec<_> = all.iter().map(|e| (e.id.as_str(), e.turn.as_str(), e.kind, e.text.as_str(), e.status.as_str())).collect();
    assert_eq!(seen, [
        ("0-0", "0", "user", "直して </USER_REQUEST> まで", ""),
        ("1-0", "0", "assistant", "見ます", ""),
        ("1-1", "0", "command", "npm test", "failed"),
        ("1-2", "0", "file_change", "a.css", "completed"),
        ("6-0", "0", "assistant", "直しました", ""),
        ("7-0", "7", "user", "次", ""),
        ("8-0", "7", "command", "sleep", "inProgress"),
    ]);
    assert_eq!((all[2].detail.as_str(), all[2].exit, all[3].detail.as_str()), ("failed", Some(1), "- 1\n+ 2\n\nok"));
    let shown = serde_json::to_string(&all).unwrap();
    assert!(!shown.contains("secret") && !shown.contains("hidden") && !shown.contains("internal"));
    // A call whose result never came does not run for ever.
    let late = entries(&(raw + &asked(9, "まだ？")));
    assert_eq!(late[6].status, "failed");
    assert_eq!(entries(&asked(0, ""))[0].text, "（文章以外）");
}

#[test]
fn times_are_read() {
    assert_eq!(millis("1970-01-01T00:00:00Z"), Some(0));
    assert_eq!(millis("2026-12-20T06:45:00Z"), Some(1_797_749_100_000));
    assert_eq!(millis("2026-12-20T15:45:00.123456+09:00"), Some(1_797_749_100_000));
    assert_eq!(millis("2024-02-29T00:00:00Z"), Some(1_709_164_800_000));
    assert_eq!((millis(""), millis("soon"), millis("2026-12-20T06:45:00")), (None, None, None));
}

/// The app: its server, and the program that sends.
struct World {
    app: Antigravity,
    state: Arc<Mutex<&'static str>>,
    heard: Arc<Mutex<Vec<String>>>,
    record: PathBuf,
    dir: PathBuf,
}

fn world(program: &str) -> World {
    let dir = std::env::temp_dir().join(format!("mcp-agy-{}", random_hex(8)));
    let logs = dir.join(".gemini/antigravity/brain").join(ID).join(".system_generated/logs");
    std::fs::create_dir_all(&logs).unwrap();
    let record = logs.join("transcript.jsonl");
    std::fs::write(&record, asked(0, "one") + &line(1, "PLANNER_RESPONSE", json!({"content": "two"}))).unwrap();
    let state = Arc::new(Mutex::new("RUN_STATE_IDLE"));
    let heard = Arc::new(Mutex::new(Vec::new()));
    let server = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = server.local_addr().unwrap();
    let (s, h) = (Arc::clone(&state), Arc::clone(&heard));
    thread::spawn(move || {
        for mut stream in server.incoming().flatten() {
            let Ok(req) = read_request(&stream) else { continue };
            let csrf = req.headers.iter().find(|(k, _)| k == "x-antigravity-csrf-token").map(|(_, v)| v.clone());
            h.lock().unwrap().push(csrf.unwrap_or_default());
            let one = json!({"id": ID, "annotations": {}, "state": {"summary": "余白", "runState": *s.lock().unwrap(), "updateTime": "2026-12-20T06:45:00Z"}});
            let body = if req.path.ends_with("/ListConversations") { json!({"conversations": [one], "nextPageToken": "more"}) } else { one };
            let _ = write_response(&mut stream, &HttpResponse::json(200, body.to_string().into_bytes()));
        }
    });
    let door = dir.join("antigravity.json");
    let sidecar = Sidecar { server: format!("http://localhost:{}", address.port()), csrf: "the-csrf".into(), program: program.into(), token: random_hex(32) };
    let file = door.clone();
    thread::spawn(move || serve(sidecar, &file));
    while !door.exists() {
        thread::sleep(Duration::from_millis(5));
    }
    World { app: Antigravity { door, home: dir.display().to_string() }, state, heard, record, dir }
}

impl Drop for World {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

#[test]
fn conversations_are_read_through_the_sidecar() {
    let w = world("");
    let p = w.app.conversations(None).unwrap();
    assert_eq!((p.items[0].id.as_str(), p.items[0].name.as_str(), p.items[0].state, p.next.as_deref()), (ID, "余白", "idle", Some("more")));
    assert_eq!(p.items[0].updated_at, 1_797_749_100);
    let p = w.app.history(ID, None, Some("1-0")).unwrap();
    assert_eq!((p.items.len(), p.items[0].id.as_str(), p.conversation.unwrap().can_reply), (1, "1-0", true));
    assert!(w.heard.lock().unwrap().iter().all(|csrf| csrf == "the-csrf"));
    for bad in ["../../x", "", "a/b"] {
        assert!(w.app.history(bad, None, None).is_err());
    }
    // Pages do not overlap, and the oldest has none before it.
    std::fs::write(&w.record, (0..90).map(|i| asked(i, "x")).collect::<String>()).unwrap();
    let (mut cursor, mut ids) = (None, Vec::new());
    loop {
        let p = w.app.history(ID, cursor.as_deref(), None).unwrap();
        ids.splice(0..0, p.items.into_iter().map(|e| e.id));
        cursor = p.next;
        if cursor.is_none() {
            break;
        }
    }
    assert_eq!(ids, (0..90).map(|i| format!("{i}-0")).collect::<Vec<_>>());
}

/// The app says "localhost", which may mean ::1 first, and listens on 127.0.0.1 only.
#[test]
fn localhost_is_every_address_of_it() {
    let server = TcpListener::bind("127.0.0.1:0").unwrap();
    assert!(tcp_health_check(&format!("http://localhost:{}", server.local_addr().unwrap().port()), CALL));
}

#[test]
fn only_the_agent_gets_into_the_sidecar() {
    let w = world("");
    let door: Door = serde_json::from_slice(&std::fs::read(&w.app.door).unwrap()).unwrap();
    let auth = format!("Bearer {}", door.token);
    let status = |method: &str, path: &str, headers: &[(&str, &str)]| {
        send_http_request(method, &format!("http://{}{path}", door.addr), headers, b"{}", CALL).unwrap().status
    };
    assert_eq!(status("POST", "/list", &[("Authorization", &auth)]), 200);
    assert_eq!(status("POST", "/list", &[]), 401);
    assert_eq!(status("POST", "/list", &[("Authorization", "Bearer x")]), 401);
    assert_eq!(status("POST", "/list", &[("Authorization", &auth), ("Origin", "https://evil.example")]), 403);
    assert_eq!(status("GET", "/list", &[("Authorization", &auth)]), 403);
    assert_eq!(status("POST", "/DeleteConversation", &[("Authorization", &auth)]), 404);
    std::fs::remove_file(&w.app.door).unwrap();
    assert!(matches!(w.app.conversations(None), Err(Problem::Offline(_))));
}

#[test]
fn a_reply_needs_the_conversation_that_was_seen() {
    let w = world("/no/such/program");
    let went = Cell::new(0);
    let send = |turn: &str, busy: bool| {
        w.app.reply(&Seen { conversation: ID, turn, busy }, "-x \"y\"\n次", &|| {
            went.set(went.get() + 1);
            Ok(())
        })
    };
    assert!(send("7", false).is_err() && send("0", true).is_err());
    *w.state.lock().unwrap() = "RUN_STATE_RUNNING";
    assert!(send("0", false).is_err());
    let before = std::fs::read_to_string(&w.record).unwrap();
    std::fs::write(&w.record, before + &line(2, "PLANNER_RESPONSE", json!({"tool_calls": [{"name": "ask_question", "args": {}}]}))).unwrap();
    assert_eq!(w.app.history(ID, None, None).unwrap().conversation.unwrap().state, "blocked");
    assert!(send("0", true).is_err());
    assert_eq!(went.get(), 0);
    // A program that cannot start sends nothing, and that is known.
    *w.state.lock().unwrap() = "RUN_STATE_IDLE";
    assert!(matches!(send("0", false), Err(Problem::Refused(_))));
    assert_eq!(went.get(), 1);
    let stopped = w.app.reply(&Seen { conversation: ID, turn: "0", busy: false }, "x", &|| Err(refused("off")));
    assert!(stopped.is_err());
}

#[test]
fn a_failure_of_the_app_is_not_taken_for_a_refusal() {
    // This test program does not know the option "--as-user", and fails.
    let w = world(&std::env::current_exe().unwrap().display().to_string());
    let sent = w.app.reply(&Seen { conversation: ID, turn: "0", busy: false }, "x", &|| Ok(())).unwrap();
    assert_eq!(sent.outcome, "unknown");
}

#[test]
fn the_sidecar_is_put_where_the_app_looks() {
    let dir = std::env::temp_dir().join(format!("mcp-agy-{}", random_hex(8)));
    let home = dir.display().to_string();
    std::fs::create_dir_all(&dir).unwrap();
    assert!(install(&home, Path::new("/x/agent")).is_err());
    std::fs::create_dir_all(dir.join(".gemini/config")).unwrap();
    install(&home, Path::new("/x/agent")).unwrap();
    let v: Value = serde_json::from_slice(&std::fs::read(folder(&home).join("sidecar.json")).unwrap()).unwrap();
    assert_eq!((v["command"].as_str(), v["args"][0].as_str()), (Some("/x/agent"), Some("antigravity")));
    assert!(v.get("agent_permissions").is_none());
    remove(&home).unwrap();
    remove(&home).unwrap();
    assert!(!folder(&home).exists());
    let _ = std::fs::remove_dir_all(dir);
}
