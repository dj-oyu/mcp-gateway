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
                t("a", json!({"type": "idle"}), json!({"name": "名前", "createdAt": 7, "gitInfo": {"branch": "feat/x", "originUrl": "git@github.com:me/a.git", "sha": "0"}})),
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
    assert_eq!(page.items[0].work, crate::merged::Work::Branch { repo: "me/a".to_string(), branch: "feat/x".to_string(), since: 7 });
    assert_eq!(page.items[1].work, crate::merged::Work::Unknown);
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
        (json!({"type": "subAgentActivity", "kind": "started", "agentPath": "/x"}), "agent  [x] []"),
        (json!({"type": "subAgentActivity", "kind": "started", "agentPath": "/root/reviewer", "model": "small", "reasoningEffort": "low"}), "agent  [reviewer] [] by small low"),
        (json!({"type": "subAgentActivity", "kind": "completed", "agentPath": "/root/reviewer"}), "tool  [サブエージェント reviewer: 終わった] []"),
        (json!({"type": "collabAgentToolCall", "tool": "spawnAgent", "status": "completed", "prompt": "調べて\n全部", "model": "small"}), "agent completed [調べて] [調べて\n全部] by small "),
        (json!({"type": "collabAgentToolCall", "tool": "wait", "status": "completed"}), "tool completed [サブエージェント: 終わるのを待つ] []"),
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
        if !e.model.is_empty() {
            got += &format!(" by {} {}", e.model, e.effort);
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
    assert_eq!(methods(&seen)[2..4], ["thread/read", "thread/queue/list"], "the state is asked first");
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

/// Codex with one conversation "a" in the given state, whose last turn is "t2".
fn open(status: Value) -> (Codex, Seen) {
    serve(move |m| match m["method"].as_str() {
        Some("thread/read") => reply(m, json!({"thread": {"id": "a", "cwd": "/x", "status": status, "canAcceptDirectInput": true}})),
        Some("thread/turns/list") => reply(m, json!({"data": [{"id": "t2", "status": "completed"}]})),
        Some("thread/resume") => reply(m, json!({"approvalPolicy": "on-request", "approvalsReviewer": "user", "sandbox": {"type": "workspaceWrite", "networkAccess": false}})),
        _ => reply(m, json!({})),
    })
}
fn at<'a>(turn: &'a str, busy: bool) -> super::Seen<'a> {
    super::Seen { conversation: "a", turn, busy }
}

#[test]
fn a_reply_carries_the_text_and_nothing_else() {
    let sent = |r: Result<Sent, Problem>| r.is_ok_and(|s| s.outcome == "submitted");
    let text = "/quit\n!rm -rf x\t{\"cwd\":1}";
    let input = json!([{"type": "text", "text": text, "text_elements": []}]);

    let (mut c, seen) = open(json!({"type": "idle"}));
    assert!(sent(c.reply(&at("t2", false), text, &Pick { model: "", effort: "" }, "K1", &|| Ok(()))));
    let last = seen.lock().unwrap().last().unwrap().clone();
    assert_eq!((&last["method"], &last["params"]), (&json!("turn/start"), &json!({"threadId": "a", "input": input, "clientUserMessageId": "web-K1"})));

    let (mut c, seen) = open(json!({"type": "active", "activeFlags": []}));
    assert!(sent(c.reply(&at("t2", true), text, &Pick { model: "", effort: "" }, "K2", &|| Ok(()))));
    let last = seen.lock().unwrap().last().unwrap().clone();
    assert_eq!((&last["method"], &last["params"]), (&json!("turn/steer"), &json!({"threadId": "a", "input": input, "clientUserMessageId": "web-K2", "expectedTurnId": "t2"})));
    assert!(sent(c.stop(&at("t2", true), &|| Ok(()))));
    let last = seen.lock().unwrap().last().unwrap().clone();
    assert_eq!((&last["method"], &last["params"]), (&json!("turn/interrupt"), &json!({"threadId": "a", "turnId": "t2"})));
}

#[test]
fn pictures_go_with_the_words_or_alone() {
    let images = ["/p/1.jpg".to_string(), "/p/2.jpg".to_string()];
    let picture = |p: &str| json!({"type": "localImage", "path": p});
    let words = json!({"type": "text", "text": "見て", "text_elements": []});
    let none = Pick { model: "", effort: "" };
    let input = |seen: &Seen| seen.lock().unwrap().last().unwrap()["params"]["input"].clone();
    for (text, want) in [
        ("見て", json!([picture("/p/1.jpg"), picture("/p/2.jpg"), words])),
        (" \n", json!([picture("/p/1.jpg"), picture("/p/2.jpg")])),
    ] {
        let say = || super::Say { text, images: &images };
        let (mut c, seen) = open(json!({"type": "idle"}));
        assert!(c.reply(&at("t2", false), say(), &none, "K", &|| Ok(())).is_ok());
        assert_eq!((methods(&seen).last().unwrap().as_str(), input(&seen)), ("turn/start", want.clone()));
        let (mut c, seen) = open(json!({"type": "active", "activeFlags": []}));
        assert!(c.reply(&at("t2", true), say(), &none, "K", &|| Ok(())).is_ok());
        assert_eq!((methods(&seen).last().unwrap().as_str(), input(&seen)), ("turn/steer", want.clone()));
        let (mut c, seen) = elsewhere(json!({"type": "notLoaded"}), true, true);
        assert!(c.queue(&at("t2", false), say(), "K", &|| Ok(())).is_ok());
        assert_eq!((methods(&seen).last().unwrap().as_str(), input(&seen)), ("thread/queue/add", want));
    }
    let (mut c, seen) = open(json!({"type": "idle"}));
    let odd = super::Say { text: "a\u{1b}[201~", images: &images };
    assert!(c.reply(&at("t2", false), odd, &none, "K", &|| Ok(())).is_err() && !methods(&seen).iter().any(|m| m == "turn/start"));
}

#[test]
fn nothing_is_sent_unless_everything_is_as_the_sender_saw_it() {
    let idle = || json!({"type": "idle"});
    let active = || json!({"type": "active", "activeFlags": []});
    let asks = || json!({"type": "active", "activeFlags": ["waitingOnApproval"]});
    let closed = || json!({"type": "notLoaded"});
    let long = "あ".repeat(11_000);
    let changes = |seen: &Seen| methods(seen).iter().any(|m| m.starts_with("turn/") || m == "thread/resume");
    for (what, status, turn, busy, text) in [
        ("moved on", idle(), "t1", false, "x"),
        ("moved on while busy", active(), "t1", true, "x"),
        ("began to work", active(), "t2", false, "x"),
        ("finished", idle(), "t2", true, "x"),
        ("asks for permission", asks(), "t2", true, "y"),
        ("asks for permission, seen idle", asks(), "t2", false, "y"),
        ("not open", closed(), "t2", false, "x"),
        ("empty", idle(), "t2", false, " \n "),
        ("too long", idle(), "t2", false, long.as_str()),
        ("control characters", idle(), "t2", false, "a\u{1b}[201~"),
        ("odd turn", idle(), "../t2", false, "x"),
    ] {
        let (mut c, seen) = open(status);
        let asked = std::cell::Cell::new(false);
        let r = c.reply(&at(turn, busy), text, &Pick { model: "", effort: "" }, "K", &|| {
            asked.set(true);
            Ok(())
        });
        assert!(matches!(r, Err(Problem::Refused(_))) && !asked.get() && !changes(&seen), "{what}");
    }
    for (what, status, turn) in [("idle", idle(), "t2"), ("another turn", active(), "t1"), ("not open", closed(), "t2")] {
        let (mut c, seen) = open(status);
        assert!(c.stop(&at(turn, true), &|| Ok(())).is_err() && !changes(&seen), "stop: {what}");
    }
    // Stopping is how an unwanted question is turned down from afar.
    let (mut c, seen) = open(asks());
    assert!(c.stop(&at("t2", true), &|| Ok(())).is_ok() && methods(&seen).last().unwrap() == "turn/interrupt");
    // The last word before the call is with `go`.
    let (mut c, seen) = open(active());
    let no = || Err(Problem::Refused("no".to_string()));
    assert!(c.reply(&at("t2", true), "x", &Pick { model: "", effort: "" }, "K", &no).is_err() && c.stop(&at("t2", true), &no).is_err() && !changes(&seen));
}

#[test]
fn without_an_answer_it_may_have_been_sent() {
    let (mut c, seen) = serve(|m| match m["method"].as_str() {
        Some("thread/read") => reply(m, json!({"thread": {"id": "a", "status": {"type": "idle"}}})),
        Some("thread/turns/list") => reply(m, json!({"data": [{"id": "t2"}]})),
        Some("turn/start") => vec![json!("hang up")],
        _ => reply(m, json!({})),
    });
    assert_eq!(c.reply(&at("t2", false), "x", &Pick { model: "", effort: "" }, "K", &|| Ok(())).ok().unwrap().outcome, "unknown");
    assert_eq!(methods(&seen).iter().filter(|m| *m == "turn/start").count(), 1);
    // Refused by Codex itself: it was not.
    let (mut c, _) = serve(|m| match m["method"].as_str() {
        Some("thread/read") => reply(m, json!({"thread": {"id": "a", "status": {"type": "idle"}}})),
        Some("thread/turns/list") => reply(m, json!({"data": [{"id": "t2"}]})),
        Some("turn/start") => vec![json!({"id": m["id"], "error": {"message": "thread not found"}})],
        _ => reply(m, json!({})),
    });
    assert!(matches!(c.reply(&at("t2", false), "x", &Pick { model: "", effort: "" }, "K", &|| Ok(())), Err(Problem::Refused(_))));
}

#[test]
fn rules_are_read_without_changing_them() {
    let (mut c, seen) = open(json!({"type": "idle"}));
    assert_eq!(c.rules("a").ok().unwrap(), Rules { access: "folder", network: false, ask: "request", asks_human: true });
    assert_eq!(methods(&seen)[2..], ["thread/read", "thread/resume", "thread/unsubscribe"]);
    assert_eq!(seen.lock().unwrap()[3]["params"], json!({"threadId": "a", "excludeTurns": true}));
    let (mut c, seen) = open(json!({"type": "notLoaded"}));
    assert!(c.rules("a").is_err() && methods(&seen).last().unwrap() == "thread/read", "joining would open it");

    let all = rules(&json!({"approvalPolicy": "never", "approvalsReviewer": "auto_review", "sandbox": {"type": "dangerFullAccess"}}));
    assert_eq!(all, Rules { access: "all", network: true, ask: "never", asks_human: false });
    let new = rules(&json!({"approvalPolicy": {"granular": {}}, "sandbox": {"type": "new", "networkAccess": "enabled"}}));
    assert_eq!(new, Rules { access: "other", network: true, ask: "other", asks_human: false });
}

#[test]
fn what_came_from_another_device_is_marked() {
    let e = |client: Value| entry(&json!({"turnId": "t", "item": {"type": "userMessage", "id": "i", "clientId": client, "content": []}})).unwrap().web;
    assert!(e(json!("web-K1")) && !e(json!("other")) && !e(Value::Null));
}

/// Codex that waits with a question of two parts. Whoever joins is asked, between noise.
fn asking(after_answer: fn(&Value) -> Vec<Value>) -> (Codex, Seen) {
    let ask = |thread: &str, item: &str| json!({"id": 0, "method": ASKS, "params": {"threadId": thread, "turnId": "t2", "itemId": item,
        "questions": [
            {"id": "color", "header": "色", "question": "どの色?", "isOther": true, "isSecret": false,
                "options": [{"label": "赤", "description": "暖かい"}, {"label": "青", "description": "涼しい"}]},
            {"id": "size", "header": "大きさ", "question": "どの大きさ?", "isOther": false, "isSecret": false,
                "options": [{"label": "大", "description": ""}]},
        ]}});
    serve(move |m| match m["method"].as_str() {
        Some("thread/read") => reply(m, json!({"thread": {"id": "a", "cwd": "/x", "canAcceptDirectInput": true,
            "status": {"type": "active", "activeFlags": ["waitingOnUserInput"]}}})),
        Some("thread/turns/list") => reply(m, json!({"data": [{"id": "t2"}]})),
        Some("thread/resume") => {
            let mut out = reply(m, json!({}));
            out.push(json!({"id": 7, "method": "item/commandExecution/requestApproval", "params": {"threadId": "a"}}));
            out.push(ask("other", "q0"));
            out.push(ask("a", "q1"));
            out
        }
        None => after_answer(m),
        _ => reply(m, json!({})),
    })
}

fn settled(_: &Value) -> Vec<Value> {
    let done = |id: i64| json!({"method": SETTLED, "params": {"threadId": "a", "requestId": id}});
    vec![done(7), done(0)]
}

fn said(id: &str, choice: &str, note: &str) -> Answer {
    Answer { id: id.to_string(), choice: choice.to_string(), note: note.to_string() }
}

fn answers(seen: &Seen) -> Vec<Value> {
    seen.lock().unwrap().iter().filter(|m| m.get("method").is_none()).cloned().collect()
}

#[test]
fn a_question_is_read_without_answering_it() {
    let (mut c, seen) = asking(settled);
    let q = serde_json::to_value(c.question("a").unwrap()).unwrap();
    assert_eq!(q, json!({"id": "q1", "turn": "t2", "waits": true, "parts": [
        {"id": "color", "title": "色", "text": "どの色?", "free": true, "secret": false,
            "choices": [{"label": "赤", "about": "暖かい"}, {"label": "青", "about": "涼しい"}]},
        {"id": "size", "title": "大きさ", "text": "どの大きさ?", "free": false, "secret": false, "choices": [{"label": "大", "about": ""}]},
    ]}));
    assert_eq!(methods(&seen)[2..], ["thread/read", "thread/resume", "thread/unsubscribe"]);
    // A permission is no question: nothing is joined for it.
    let (mut c, seen) = open(json!({"type": "active", "activeFlags": ["waitingOnApproval"]}));
    assert!(c.question("a").unwrap().is_none() && methods(&seen).len() == 3);
    let (mut c, _) = open(json!({"type": "active", "activeFlags": ["waitingOnApproval"]}));
    assert!(c.answer(&at("t2", true), "q1", &[], "K", &|| panic!()).is_err());
}

#[test]
fn an_answer_goes_to_its_question_only() {
    let good = || vec![said("size", "大", ""), said("color", "青", "")];
    let (mut c, seen) = asking(settled);
    assert_eq!(c.answer(&at("t2", true), "q1", &good(), "K", &|| Ok(())).unwrap().outcome, "submitted");
    assert_eq!(answers(&seen), [json!({"id": 0, "result": {"answers": {"color": {"answers": ["青"]}, "size": {"answers": ["大"]}}}})]);
    assert_eq!(methods(&seen).last().unwrap(), "thread/unsubscribe");

    let (mut c, seen) = asking(settled);
    c.answer(&at("t2", true), "q1", &[said("color", "", " 緑\n"), said("size", "大", "")], "K", &|| Ok(())).unwrap();
    assert_eq!(answers(&seen)[0]["result"]["answers"]["color"], json!({"answers": ["None of the above", "user_note: 緑"]}));

    for (what, turn, item, a) in [
        ("another question", "t2", "q9", good()),
        ("another turn", "t1", "q1", good()),
        ("one part left out", "t2", "q1", vec![said("color", "青", "")]),
        ("the same part twice", "t2", "q1", vec![said("color", "青", ""), said("color", "赤", "")]),
        ("not offered", "t2", "q1", vec![said("color", "黒", ""), said("size", "大", "")]),
        ("nothing said", "t2", "q1", vec![said("color", "", " "), said("size", "大", "")]),
        ("no room for a note", "t2", "q1", vec![said("color", "青", ""), said("size", "", "中")]),
        ("both", "t2", "q1", vec![said("color", "青", "緑"), said("size", "大", "")]),
        ("control characters", "t2", "q1", vec![said("color", "", "a\u{1b}[201~"), said("size", "大", "")]),
    ] {
        let (mut c, seen) = asking(settled);
        assert!(matches!(c.answer(&at(turn, true), item, &a, "K", &|| panic!("{what}")), Err(Problem::Refused(_))), "{what}");
        assert!(answers(&seen).is_empty(), "{what}");
    }
    let (mut c, seen) = asking(settled);
    let no = || Err(Problem::Refused("no".to_string()));
    assert!(c.answer(&at("t2", true), "q1", &good(), "K", &no).is_err() && answers(&seen).is_empty());
    // Without the news that this very question is settled, nobody knows.
    let other = |_: &Value| vec![json!({"method": SETTLED, "params": {"threadId": "a", "requestId": 7}}), json!("hang up")];
    for silence in [|_: &Value| vec![json!("hang up")], other] {
        let (mut c, _) = asking(silence);
        assert_eq!(c.answer(&at("t2", true), "q1", &good(), "K", &|| Ok(())).unwrap().outcome, "unknown");
    }
}

#[test]
fn secrets_are_not_asked_for_elsewhere() {
    let q = question(&json!({"itemId": "q", "turnId": "t", "questions": [{"id": "p", "question": "パスワードは?", "isSecret": true, "options": null}]}));
    assert!(q.parts[0].secret && q.parts[0].free);
    assert!(fitting(&q, &[said("p", "", "x")]).is_err());
}

/// Codex whose last turn "t2" holds these entries, newest first, on pages of two.
fn with_items(status: Value, items: Vec<Value>) -> (Codex, Seen) {
    serve(move |m| match m["method"].as_str() {
        Some("thread/read") => reply(m, json!({"thread": {"id": "a", "cwd": "/x", "status": status, "canAcceptDirectInput": true}})),
        Some("thread/turns/list") => reply(m, json!({"data": [{"id": "t2"}]})),
        Some("thread/items/list") => {
            let from: usize = m["params"]["cursor"].as_str().map_or(0, |c| c.parse().unwrap());
            let more = (from + 2 < items.len()).then(|| (from + 2).to_string());
            reply(m, json!({"data": items[from..(from + 2).min(items.len())], "nextCursor": more}))
        }
        _ => reply(m, json!({})),
    })
}

fn asks_later(turn: &str, id: &str) -> Value {
    json!({"turnId": turn, "item": {"type": "agentMessage", "id": id, "text": "どの色?\n- 赤\n- 青\n\n名前は?", "delivery": "async",
        "questions": [{"title": "どの色?\n明るめで", "options": ["赤", "青"]}, {"title": "名前は?", "options": null}]}})
}

fn answered(text: &str) -> Value {
    json!({"turnId": "t2", "item": {"type": "userMessage", "id": "u9", "content": [{"type": "text", "text": text}]}})
}

const ANSWER: &str = "<send_user_message_question_reply>\n[{\"answer\":\"青\",\"question\":\"どの色? 明るめで\",\"questionItemId\":\"[\\\"request_user_input_async\\\",\\\"q1\\\",0]\"}]\n</send_user_message_question_reply>";

#[test]
fn questions_that_the_work_does_not_wait_for() {
    let work = || json!({"turnId": "t2", "item": {"type": "commandExecution", "id": "c", "command": "ls"}});
    let active = || json!({"type": "active", "activeFlags": []});
    let idle = || json!({"type": "idle"});
    let open = |c: &mut Codex| c.question("a").unwrap().map(|q| (q.id, q.turn, q.waits, q.parts.iter().map(|p| p.id.clone()).collect::<String>()));
    let both = Some(("q1".to_string(), "t2".to_string(), false, "01".to_string()));

    // Found behind later work, without joining.
    let (mut c, seen) = with_items(active(), vec![work(), work(), work(), asks_later("t2", "q1")]);
    assert_eq!(open(&mut c), both);
    assert!(!methods(&seen).iter().any(|m| m == "thread/resume"));
    let q = serde_json::to_value(c.question("a").unwrap()).unwrap();
    assert_eq!(q["parts"], json!([
        {"id": "0", "title": "", "text": "どの色?\n明るめで", "choices": [{"label": "赤", "about": ""}, {"label": "青", "about": ""}], "free": true, "secret": false},
        {"id": "1", "title": "", "text": "名前は?", "choices": [], "free": true, "secret": false}]));
    // The human has moved on.
    let (mut c, _) = with_items(idle(), vec![work(), asks_later("t1", "q1")]);
    assert_eq!(open(&mut c), None);
    // Part 0 is answered, here or elsewhere; then all of it, in the words of an older app.
    let (mut c, _) = with_items(idle(), vec![answered(ANSWER), asks_later("t2", "q1")]);
    assert_eq!(open(&mut c).unwrap().3, "1");
    assert!(c.answer(&at("t2", false), "q1", &[said("0", "赤", "")], "K", &|| panic!()).is_err());
    let whole = ANSWER.replace("[\\\"request_user_input_async\\\",\\\"q1\\\",0]", "q1");
    let (mut c, _) = with_items(idle(), vec![answered(&whole), asks_later("t2", "q1")]);
    assert_eq!(open(&mut c), None);
    // The first of several comes first.
    let (mut c, _) = with_items(idle(), vec![asks_later("t2", "q2"), asks_later("t2", "q1")]);
    assert_eq!(open(&mut c), both);

    // Answering is sending a message that names the question.
    for (status, busy, method) in [(active(), true, "turn/steer"), (idle(), false, "turn/start")] {
        let (mut c, seen) = with_items(status, vec![work(), asks_later("t2", "q1")]);
        assert_eq!(c.answer(&at("t2", busy), "q1", &[said("0", "青", "")], "K", &|| Ok(())).unwrap().outcome, "submitted");
        let last = seen.lock().unwrap().last().unwrap().clone();
        assert_eq!((&last["method"], &last["params"]["input"][0]["text"]), (&json!(method), &json!(ANSWER)));
        assert_eq!(last["params"]["clientUserMessageId"], "web-K");
    }
    let asks = json!({"type": "active", "activeFlags": ["waitingOnApproval"]});
    for (what, status, item, a) in [
        ("another question", idle(), "q9", vec![said("0", "青", "")]),
        ("nothing", idle(), "q1", vec![]),
        ("no such part", idle(), "q1", vec![said("0", "青", ""), said("7", "", "x")]),
        ("not offered", idle(), "q1", vec![said("0", "黒", "")]),
        ("both", idle(), "q1", vec![said("0", "青", "x")]),
        ("empty", idle(), "q1", vec![said("1", "", " ")]),
        ("control characters", idle(), "q1", vec![said("1", "", "a\u{1b}[201~")]),
        ("permission open", asks, "q1", vec![said("0", "青", "")]),
        ("began to work", active(), "q1", vec![said("0", "青", "")]),
    ] {
        let (mut c, seen) = with_items(status, vec![asks_later("t2", "q1")]);
        assert!(matches!(c.answer(&at("t2", false), item, &a, "K", &|| panic!("{what}")), Err(Problem::Refused(_))), "{what}");
        assert!(!methods(&seen).iter().any(|m| m.starts_with("turn/")), "{what}");
    }
}

#[test]
fn answers_read_like_answers() {
    let e = entry(&answered(ANSWER)).unwrap();
    assert_eq!((e.text.as_str(), e.asks), ("> どの色? 明るめで\n青", true));
    assert!(entry(&asks_later("t", "q")).unwrap().asks);
    for plain in ["hi", "x <send_user_message_question_reply>{}</send_user_message_question_reply>",
        "<send_user_message_question_reply>[{}]</send_user_message_question_reply>", "<send_user_message_question_reply>"] {
        let e = entry(&answered(plain)).unwrap();
        assert!(e.text == plain && !e.asks, "{plain}");
    }
}

/// A conversation that another server of Codex may have open. Two messages wait, one of them ours.
fn elsewhere(status: Value, known: bool, deleted: bool) -> (Codex, Seen) {
    serve(move |m| match m["method"].as_str() {
        Some("thread/read") => reply(m, json!({"thread": {"id": "c1", "status": status, "canAcceptDirectInput": m["params"]["threadId"] != "sub"}})),
        Some("thread/turns/list") => reply(m, json!({"data": [{"id": "t2"}]})),
        Some("thread/queue/list") if !known => vec![json!({"id": m["id"], "error": {"code": -32600, "message": "unknown variant `thread/queue/list`"}})],
        Some("thread/queue/list") => reply(m, json!({"data": [
            {"id": "q1", "clientUserMessageId": "web-A1", "input": [{"type": "text", "text": "次はこれ"}, {"type": "image", "url": "x"}]},
            {"id": "q2", "clientUserMessageId": "other", "input": [{"type": "text", "text": "端末から"}]},
        ]})),
        Some("thread/queue/delete") => reply(m, json!({"deleted": deleted})),
        _ => reply(m, json!({"data": []})),
    })
}

#[test]
fn what_waits_is_shown_and_tells_whether_more_may_wait() {
    let gone = || json!({"type": "notLoaded"});
    let page = |status: Value, known: bool, id: &str| serde_json::to_value(elsewhere(status, known, true).0.history(id, None, None, "/h").unwrap()).unwrap();
    let p = page(gone(), true, "c1");
    assert_eq!(p["waiting"], json!([{"id": "q1", "text": "次はこれ\n（画像）", "web": true}, {"id": "q2", "text": "端末から", "web": false}]));
    assert_eq!((&p["conversation"]["can_queue"], &p["conversation"]["can_reply"]), (&json!(true), &json!(false)));
    assert!(page(json!({"type": "idle"}), true, "c1")["conversation"]["can_queue"].is_null(), "open here: answered directly");
    assert!(page(gone(), true, "sub")["conversation"]["can_queue"].is_null(), "takes no words of a human");
    let old = page(gone(), false, "c1");
    assert!(old["conversation"]["can_queue"].is_null() && old["waiting"].is_null(), "an old Codex can still be read: {old}");
}

#[test]
fn a_message_waits_only_where_it_cannot_be_sent() {
    let gone = || json!({"type": "notLoaded"});
    let (mut c, seen) = elsewhere(gone(), true, true);
    let sent = c.queue(&at("t2", false), "返信\n2行目", "M1", &|| Ok(())).unwrap();
    assert_eq!(sent.outcome, "submitted");
    assert_eq!(seen.lock().unwrap().last().unwrap()["params"], json!({"threadId": "a", "clientUserMessageId": "web-M1",
        "input": [{"type": "text", "text": "返信\n2行目", "text_elements": []}]}));
    for (what, status, known, turn, text, go) in [
        ("open here", json!({"type": "idle"}), true, "t2", "x", true),
        ("another turn", gone(), true, "t1", "x", true),
        ("an old Codex", gone(), false, "t2", "x", true),
        ("nothing to say", gone(), true, "t2", " ", true),
        ("too late", gone(), true, "t2", "x", false),
    ] {
        let (mut c, seen) = elsewhere(status, known, true);
        let r = c.queue(&at(turn, false), text, "M1", &|| if go { Ok(()) } else { Err(closed()) });
        assert!(matches!(r, Err(Problem::Refused(_))), "{what}: {r:?}");
        assert!(!methods(&seen).contains(&"thread/queue/add".to_string()), "{what}");
    }
}

#[test]
fn only_our_own_message_is_taken_back() {
    let gone = || json!({"type": "notLoaded"});
    let (mut c, seen) = elsewhere(gone(), true, true);
    assert_eq!(c.unqueue("c1", "q1", &|| Ok(())).unwrap().outcome, "submitted");
    assert_eq!(seen.lock().unwrap().last().unwrap()["params"], json!({"threadId": "c1", "queuedSubmissionId": "q1"}));
    for item in ["q2", "q3", "../q1"] {
        let (mut c, seen) = elsewhere(gone(), true, true);
        assert!(matches!(c.unqueue("c1", item, &|| Ok(())), Err(Problem::Refused(_))), "{item}");
        assert!(!methods(&seen).contains(&"thread/queue/delete".to_string()), "{item}");
    }
    let (mut c, _) = elsewhere(gone(), true, false);
    assert!(matches!(c.unqueue("c1", "q1", &|| Ok(())), Err(Problem::Refused(_))), "it began in between");
}

#[test]
fn another_model_can_be_asked_for_where_a_turn_begins() {
    let with_models = |status: Value| serve(move |m| match m["method"].as_str() {
        Some("thread/read") => reply(m, json!({"thread": {"id": "a", "status": status, "model": "big", "reasoningEffort": "high", "path": "/r.jsonl"}})),
        Some("thread/turns/list") => reply(m, json!({"data": [{"id": "t2"}]})),
        Some("model/list") => reply(m, json!({"data": [
            {"id": "x", "model": "big", "displayName": "Big", "hidden": false, "defaultReasoningEffort": "medium",
                "supportedReasoningEfforts": [{"reasoningEffort": "medium", "description": ""}, {"reasoningEffort": "high", "description": ""}]},
            {"id": "y", "model": "secret", "displayName": "Hidden", "hidden": true, "defaultReasoningEffort": "low", "supportedReasoningEfforts": []},
        ]})),
        Some("thread/items/list" | "thread/queue/list") => reply(m, json!({"data": []})),
        _ => reply(m, json!({})),
    });
    let (mut c, _) = with_models(json!({"type": "idle"}));
    let efforts = vec!["medium".to_string(), "high".to_string()];
    assert_eq!(c.models().unwrap(), [Model { id: "big".into(), name: "Big".into(), efforts, effort: "medium".into() }]);
    let page = c.history("a", None, None, "").unwrap();
    assert_eq!(page.record.as_deref(), Some("/r.jsonl"));
    let said = serde_json::to_value(&page).unwrap();
    assert_eq!((&said["conversation"]["model"], &said["conversation"]["effort"], &said["record"]), (&json!("big"), &json!("high"), &Value::Null));

    for (model, effort, busy, fine) in [
        ("big", "high", false, true), ("big", "", false, true),
        ("big", "low", false, false), ("secret", "", false, false), ("other", "", false, false), ("", "high", false, false), ("big", "high", true, false),
    ] {
        let (mut c, seen) = with_models(if busy { json!({"type": "active", "activeFlags": []}) } else { json!({"type": "idle"}) });
        let asked = std::cell::Cell::new(false);
        let r = c.reply(&at("t2", busy), "x", &Pick { model, effort }, "K", &|| {
            asked.set(true);
            Ok(())
        });
        assert_eq!((r.is_ok(), asked.get()), (fine, fine), "{model} {effort} {busy}");
        let last = seen.lock().unwrap().last().unwrap().clone();
        assert_eq!(last["method"].as_str().unwrap().starts_with("turn/st"), fine);
        if fine {
            assert_eq!((last["params"]["model"].as_str(), last["params"]["effort"].as_str()), (Some(model), Some(effort).filter(|e| !e.is_empty())));
        }
    }
}
