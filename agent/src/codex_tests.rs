use super::*;
use serde_json::json;
use std::io::BufRead;
use std::net::{TcpListener, TcpStream};
use std::sync::{Arc, Mutex};

type Seen = Arc<Mutex<Vec<Value>>>;

/// A stand-in for the app-server. `answer` returns the raw messages to send back for one request.
fn serve(answer: impl Fn(&Value) -> Vec<Value> + Send + 'static) -> (Codex, Seen) {
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = l.local_addr().unwrap();
    let seen = Seen::default();
    let log = Arc::clone(&seen);
    std::thread::spawn(move || {
        let (mut s, _) = l.accept().unwrap();
        let mut r = BufReader::new(s.try_clone().unwrap());
        let mut line = String::new();
        while r.read_line(&mut line).unwrap() > 2 {
            line.clear();
        }
        s.write_all(b"HTTP/1.1 101 Switching Protocols\r\n\r\n").unwrap();
        loop {
            let mut h = [0u8; 2];
            if r.read_exact(&mut h).is_err() {
                return;
            }
            assert!(h[1] & 0x80 != 0, "a client must mask its frames");
            let mut n = (h[1] & 0x7f) as usize;
            if n == 126 {
                let mut b = [0u8; 2];
                r.read_exact(&mut b).unwrap();
                n = u16::from_be_bytes(b) as usize;
            }
            let (mut mask, mut body) = ([0u8; 4], vec![0u8; n]);
            r.read_exact(&mut mask).unwrap();
            r.read_exact(&mut body).unwrap();
            body.iter_mut().enumerate().for_each(|(i, b)| *b ^= mask[i % 4]);
            let m: Value = serde_json::from_slice(&body).unwrap();
            log.lock().unwrap().push(m.clone());
            for out in answer(&m) {
                if out == json!("hang up") {
                    return;
                }
                let b = out.to_string().into_bytes();
                let mut f = vec![0x81, 126];
                f.extend((b.len() as u16).to_be_bytes());
                f.extend(b);
                s.write_all(&f).unwrap();
            }
        }
    });
    let s = TcpStream::connect(addr).unwrap();
    let c = Codex::over(s.try_clone().unwrap(), s, Duration::from_secs(5)).unwrap();
    (c, seen)
}

fn reply(m: &Value, result: Value) -> Vec<Value> {
    if m["id"].is_null() { vec![] } else { vec![json!({"id": m["id"], "result": result})] }
}

fn methods(seen: &Seen) -> Vec<String> {
    seen.lock().unwrap().iter().map(|m| m["method"].as_str().unwrap_or("(an answer)").to_string()).collect()
}

#[test]
fn lists_conversations_in_the_common_form() {
    let (mut c, seen) = serve(|m| match m["method"].as_str() {
        Some("thread/list") => {
            let t = |id: &str, status: Value, more: Value| {
                let mut v = json!({"id": id, "name": null, "preview": "最初の行\n次の行", "cwd": "/home/me/code/site",
                    "status": status, "updatedAt": 1_797_756_784, "canAcceptDirectInput": true});
                v.as_object_mut().unwrap().extend(more.as_object().unwrap().clone());
                v
            };
            // Noise that a real server mixes in. A permission request must stay for the human to answer.
            let mut out = vec![
                json!({"method": "account/updated", "params": {}}),
                // It may even carry the number of our own request.
                json!({"id": m["id"], "method": "item/commandExecution/requestApproval", "params": {}}),
                json!({"id": 1, "result": {"data": []}}), // late, for an earlier call
            ];
            out.extend(reply(m, json!({"nextCursor": "more", "data": [
                t("a", json!({"type": "idle"}), json!({"name": "名前"})),
                t("b", json!({"type": "active", "activeFlags": []}), json!({})),
                t("c", json!({"type": "active", "activeFlags": ["waitingOnApproval"]}), json!({})),
                t("d", json!({"type": "notLoaded"}), json!({"cwd": "/home/me"})),
                t("e", json!({"type": "idle"}), json!({"canAcceptDirectInput": false})),
                t("f", json!({"type": "something new"}), json!({})),
            ]})));
            out
        }
        _ => reply(m, json!({})),
    });
    let page = c.conversations(None, "/home/me").unwrap();
    let brief: Vec<String> = page.items.iter()
        .map(|c| format!("{} {} {} {} {}", c.id, c.name, c.folder, c.state, c.can_reply)).collect();
    assert_eq!(brief, [
        "a 名前 site idle true",
        "b 最初の行 site active true",
        "c 最初の行 site blocked false",
        "d 最初の行 ホーム closed false",
        "e 最初の行 site idle false",
        "f 最初の行 site closed false",
    ]);
    assert_eq!((page.next.as_deref(), page.items[0].updated_at), (Some("more"), 1_797_756_784));
    assert_eq!(methods(&seen), ["initialize", "initialized", "thread/list"], "reading never answers or changes anything");
}

#[test]
fn history_is_oldest_first_and_hides_reasoning() {
    let (mut c, seen) = serve(|m| reply(m, json!({"nextCursor": "older", "data": [
        {"turnId": "t1", "startedAtMs": 2000, "item": {"type": "agentMessage", "id": "i3", "text": "はい"}},
        {"turnId": "t1", "item": {"type": "reasoning", "id": "i2", "summary": ["SECRET"], "content": ["SECRET"]}},
        {"turnId": "t1", "startedAtMs": 1000, "item": {"type": "userMessage", "id": "i1",
            "content": [{"type": "text", "text": "これ何?"}, {"type": "localImage", "path": "/SECRET/a.png"}, {"type": "text", "text": "2つ目"}]}},
    ]})));
    let h = c.history("0199-abc", Some("cur"), None, "/h").unwrap();
    assert_eq!(serde_json::to_value(&h).unwrap(), json!({"next": "older", "items": [
        {"id": "i1", "turn": "t1", "kind": "user", "at": 1000, "text": "これ何?\n2つ目", "images": 1},
        {"id": "i3", "turn": "t1", "kind": "assistant", "at": 2000, "text": "はい"},
    ]}));
    let ask = seen.lock().unwrap()[2]["params"].clone();
    assert_eq!(ask, json!({"threadId": "0199-abc", "limit": 50, "sortDirection": "desc", "cursor": "cur"}));
    for bad in ["", "../x", "a b", &"a".repeat(130)] {
        assert!(matches!(c.history(bad, Some("c"), None, "/h"), Err(Problem::Refused(_))), "{bad}");
    }
    assert_eq!(seen.lock().unwrap().len(), 3, "a bad ID is never sent");
}

#[test]
fn every_kind_of_item() {
    for (item, want) in [
        (json!({"type": "commandExecution", "command": "ls", "aggregatedOutput": "a\n", "exitCode": 0, "status": "completed"}),
            "command completed [ls] [a\n]"),
        (json!({"type": "commandExecution", "command": "x", "aggregatedOutput": null, "exitCode": 2, "status": "failed"}),
            "command failed [x] [] exit=2"),
        (json!({"type": "fileChange", "status": "declined", "changes": [
            {"path": "/a/b.rs", "kind": {"type": "add"}, "diff": "+1"}, {"path": "/a/c.rs", "kind": {"type": "update"}, "diff": "-2"}]}),
            "file_change declined [追加 /a/b.rs\n変更 /a/c.rs] [/a/b.rs\n+1\n\n/a/c.rs\n-2]"),
        (json!({"type": "webSearch", "query": "猫"}), "tool  [Web 検索: 猫] []"),
        (json!({"type": "mcpToolCall", "server": "gw", "tool": "kv", "status": "completed", "arguments": {"k": "v"}}),
            "tool completed [gw / kv] [{\"k\":\"v\"}]"),
        (json!({"type": "dynamicToolCall", "namespace": null, "tool": "t", "status": "failed"}), "tool failed [t] []"),
        (json!({"type": "collabAgentToolCall", "tool": "spawn", "status": "completed", "prompt": "やって"}),
            "tool completed [サブエージェント: spawn] [やって]"),
        (json!({"type": "subAgentActivity", "kind": "started", "agentPath": "/x"}), "tool  [サブエージェント: started] []"),
        (json!({"type": "imageView", "path": "/SECRET/p.png"}), "tool  [画像を見た: p.png] [] images=1"),
        (json!({"type": "imageGeneration", "status": "completed", "savedPath": "/x/y.png"}), "tool completed [画像を作った] [] images=1"),
        (json!({"type": "imageGeneration", "status": "failed", "savedPath": null}), "tool failed [画像を作った] []"),
        (json!({"type": "plan", "text": "手順"}), "assistant  [手順] []"),
        (json!({"type": "contextCompaction"}), "notice  [会話が要約された] []"),
        (json!({"type": "userMessage", "content": [{"type": "image", "url": "data:x"}, {"type": "skill", "name": "s", "path": "/p"}, {"type": "audio"}]}),
            "user  [$s\n（音声）] [] images=1"),
        (json!({"type": "brandNew", "text": "x"}), "notice  [この版では表示できない項目: brandNew] []"),
    ] {
        let e = entry(&json!({"turnId": "t", "item": item})).unwrap();
        let mut got = format!("{} {} [{}] [{}]", e.kind, e.status, e.text, e.detail);
        if let Some(x) = e.exit.filter(|x| *x != 0) {
            got += &format!(" exit={x}");
        }
        if e.images > 0 {
            got += &format!(" images={}", e.images);
        }
        assert_eq!(got, want);
    }
    assert!(entry(&json!({"turnId": "t", "item": {"type": "reasoning"}})).is_none());
    assert!(entry(&json!({"turnId": "t"})).is_none(), "a broken entry is skipped");
}

#[test]
fn long_output_keeps_both_ends() {
    let out = format!("はじめ{}おわり", "あ".repeat(20_000));
    let e = entry(&json!({"turnId": "t", "item": {"type": "commandExecution", "command": "x", "aggregatedOutput": out}})).unwrap();
    assert!(e.cut && e.detail.starts_with("はじめ") && e.detail.ends_with("おわり") && e.detail.len() < 9_000);
    let e = entry(&json!({"turnId": "t", "item": {"type": "agentMessage", "text": "短い"}})).unwrap();
    assert!(!e.cut);
}

#[test]
fn problems_are_told_apart() {
    let (mut c, _) = serve(|m| match m["method"].as_str() {
        Some("thread/list") => vec![json!({"id": m["id"], "error": {"code": -32600, "message": "Invalid request: unknown variant `thread/list`, expected one of"}})],
        Some("thread/items/list") => vec![json!({"id": m["id"], "error": {"code": -32601, "message": "thread/items/list is not supported yet"}})],
        _ => reply(m, json!({})),
    });
    assert!(matches!(c.conversations(None, "/h"), Err(Problem::Unsupported(_))), "another version of Codex");
    assert!(matches!(c.history("a", Some("c"), None, "/h"), Err(Problem::Refused(_))), "only this conversation");

    let (mut c, _) = serve(|m| if m["method"] == "thread/list" { vec![json!("hang up")] } else { reply(m, json!({})) });
    let t = std::time::Instant::now();
    assert!(matches!(c.conversations(None, "/h"), Err(Problem::Offline(_))));
    assert!(t.elapsed() < Duration::from_secs(3), "a closed connection is noticed at once");
}

#[test]
fn the_newest_page_tells_the_state_and_can_start_where_the_reader_is() {
    let (mut c, seen) = serve(|m| match m["method"].as_str() {
        Some("thread/read") => reply(m, json!({"thread": {"id": "a", "name": "名前", "cwd": "/home/me/x", "status": {"type": "active", "activeFlags": []}}})),
        _ => {
            let item = |id: &str| json!({"turnId": "t", "item": {"type": "agentMessage", "id": id, "text": id}});
            reply(m, json!({"data": [item("i3"), item("i2"), item("i1")]}))
        }
    });
    let mut ids = |since| {
        let h = c.history("a", None, since, "/home/me").unwrap();
        let state = h.conversation.unwrap();
        assert_eq!((state.state, state.folder.as_str()), ("active", "x"));
        h.items.iter().map(|e| e.id.clone()).collect::<Vec<_>>().join(" ")
    };
    assert_eq!((ids(None), ids(Some("i2")), ids(Some("gone"))), ("i1 i2 i3".to_string(), "i2 i3".to_string(), "i1 i2 i3".to_string()));
    assert_eq!(methods(&seen)[2..4], ["thread/read", "thread/items/list"], "the state is asked first");
}

#[test]
fn only_pictures_named_in_the_record_can_be_read() {
    let dir = std::env::temp_dir().join(format!("talk-img-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let file = |name: &str, body: &[u8]| {
        let p = dir.join(name);
        std::fs::write(&p, body).unwrap();
        p.to_string_lossy().into_owned()
    };
    let png = b"\x89PNG\r\n\x1a\nrest";
    let (good, secret) = (file("a.txt", png), file("key.png", b"-----BEGIN KEY-----"));
    let (svg, gone) = (file("c.svg", b"<svg onload='x'/>"), dir.join("gone.png").to_string_lossy().into_owned());
    let huge = file("huge.png", png);
    std::fs::File::options().write(true).open(&huge).unwrap().set_len(MAX_IMAGE as u64 + 1).unwrap();
    let content: Vec<Value> = [good.as_str(), &secret, &svg, &gone, &huge, &dir.to_string_lossy(), "a.png", "//evil.example/s/a.png", "\\\\evil.example\\s\\a.png"]
        .iter().map(|p| json!({"type": "localImage", "path": p}))
        .chain([json!({"type": "text", "text": "x"})])
        .chain(["data:image/png;base64,iVBORw0KGgo=", "data:image/png;base64,iVBO*", "https://example.com/a.png"].iter().map(|u| json!({"type": "image", "url": u})))
        .chain([json!({"type": "image", "fileId": "f"})])
        .collect();
    let (mut c, seen) = serve(move |m| reply(m, json!({"data": [
        {"turnId": "t", "item": {"type": "agentMessage", "id": "other", "text": "x"}},
        {"turnId": "t", "item": {"type": "userMessage", "id": "i_1", "content": content}},
    ]})));
    assert_eq!(c.image("a", "t", "i_1", 0).unwrap(), Image { kind: "image/png", body: png.to_vec() }, "known by its content, not its name");
    assert_eq!(c.image("a", "t", "i_1", 9).unwrap().body, png[..8]);
    for n in [1, 2, 3, 4, 5, 6, 7, 8, 10, 11, 12, 13, 99] {
        assert!(matches!(c.image("a", "t", "i_1", n), Err(Problem::Refused(_))), "{n}");
    }
    // A folder is told from a file before it is opened, as a pipe would be.
    assert!(matches!(c.image("a", "t", "i_1", 5), Err(Problem::Refused(why)) if why.contains("消えています")));
    assert!(c.image("a", "t", "other", 0).is_err() && c.image("a", "t", "missing", 0).is_err());
    assert_eq!(seen.lock().unwrap()[2]["params"], json!({"threadId": "a", "turnId": "t", "itemIds": ["i_1"]}));
    let n = seen.lock().unwrap().len();
    for (t, i) in [("../t", "i"), ("t", "/etc/passwd"), ("", "i"), ("t", "")] {
        assert!(c.image("a", t, i, 0).is_err());
    }
    assert_eq!(seen.lock().unwrap().len(), n, "a bad ID is never sent");
    std::fs::remove_dir_all(&dir).unwrap();
}

#[test]
fn base64() {
    for (s, want) in [("", ""), ("TQ==", "M"), ("TWE=", "Ma"), ("TWFu", "Man"), ("TWFuTQ", "ManM")] {
        assert_eq!(from_base64(s).unwrap(), want.as_bytes());
    }
    assert_eq!(from_base64("+/+/").unwrap(), [0xFB, 0xFF, 0xBF]);
    for bad in ["T", "TW u", "TWFuT", "あ"] {
        assert!(from_base64(bad).is_none(), "{bad}");
    }
}

#[test]
fn network_paths_are_never_opened() {
    for bad in ["", "a.png", "./a.png", "https://example.com/a.png"] {
        assert!(!on_this_machine(Path::new(bad)), "{bad}");
    }
    assert!(on_this_machine(&std::env::temp_dir()));
    #[cfg(windows)]
    for bad in [r"\\evil\s\a.png", "//evil/s/a.png", r"\\?\UNC\evil\s\a.png", r"\\.\pipe\x", r"C:a.png", r"\a.png"] {
        assert!(!on_this_machine(Path::new(bad)), "{bad}");
        assert!(matches!(load(bad), Err(Problem::Refused(why)) if why.contains("保存されていない")), "{bad}");
    }
}
