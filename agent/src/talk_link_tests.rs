use super::*;
use crate::http1::{read_request, write_response};
use std::cell::Cell;
use std::net::TcpListener;
use std::sync::mpsc::{Receiver, channel};

/// Answers one request after the other and reports what it got.
fn server(answers: Vec<(u16, Value)>) -> (Link, Receiver<(String, String, Value)>) {
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let server = format!("http://{}", l.local_addr().unwrap());
    let (tx, rx) = channel();
    thread::spawn(move || {
        for (status, body) in answers {
            let (mut s, _) = l.accept().unwrap();
            let r = read_request(&s).unwrap();
            let auth = r.headers.iter().find(|(k, _)| k.eq_ignore_ascii_case("authorization")).map(|(_, v)| v.clone()).unwrap_or_default();
            tx.send((r.path.clone(), auth, serde_json::from_slice(&r.body).unwrap_or_default())).unwrap();
            let body = if status == 204 { Vec::new() } else { body.to_string().into_bytes() };
            let answer = HttpResponse { status, content_type: "application/json".to_string(), extra_headers: Vec::new(), body };
            write_response(&mut s, &answer).unwrap();
        }
    });
    (Link { server, node: "n".to_string(), key: "K".to_string() }, rx)
}

#[test]
fn asks_answers_and_stops_when_switched_off() {
    let ask = json!({"id": "A1", "op": "history", "client": "codex", "conversation": "c", "cursor": ""});
    let (link, seen) = server(vec![(200, ask.clone()), (200, json!({}))]);
    let done = turn(&link, || true, |a, _| Ok(Reply::Json(json!([a.op, a.client, a.conversation]))));
    assert_eq!(done, Turn::Answered);
    assert_eq!(seen.recv().unwrap(), ("/node/poll".to_string(), "Bearer K".to_string(), json!({"build": BUILD})));
    let (at, source) = BUILD.split_once('-').unwrap(); // as internal/talk/version.go reads it
    assert!(at.len() == 10 && at.bytes().all(|b| b.is_ascii_digit()) && source.len() == 16, "{BUILD}");
    let (path, auth, body) = seen.recv().unwrap();
    assert_eq!((path.as_str(), auth.as_str()), ("/node/answer/A1", "Bearer K"));
    assert_eq!(body, json!({"ok": ["history", "codex", "c"]}));

    // Switched off while the call was waiting: nothing is done and nothing is sent.
    let (link, seen) = server(vec![(200, ask)]);
    let touched = Cell::new(false);
    let quiet = turn(&link, || false, |_, _| {
        touched.set(true);
        Ok(Reply::Json(Value::Null))
    });
    assert_eq!((quiet, touched.get()), (Turn::Quiet, false));
    assert_eq!(seen.iter().count(), 1);
}

#[test]
fn other_answers_of_the_server() {
    let odd = json!({"id": "../../x", "op": "history"});
    for (status, body, want) in [
        (204, Value::Null, "Quiet"),
        (401, json!({}), "Removed"),
        (500, json!({}), "Failed"),
        (200, json!("?"), "Failed"),
        (200, json!({}), "Failed"),
        (200, odd, "Failed"),
    ] {
        let (link, _seen) = server(vec![(status, body)]);
        let got = format!("{:?}", turn(&link, || true, |_, _| panic!("nothing to do")));
        assert!(got.starts_with(want), "{status}: {got}");
    }
}

#[test]
fn only_listed_requests_are_answered() {
    for (client, op) in [("claude-code", "send"), ("codex", "command/exec"), ("codex", "file"), ("claude-code", "image"), ("codex", ""), ("claude-code", "history"), ("", "conversations")] {
        let ask = Ask { op: op.to_string(), client: client.to_string(), ..Ask::default() };
        assert!(matches!(Apps::default().answer(&ask, &|| true), Err(Problem::Refused(_))), "{client} {op}");
    }
    // Where pictures cannot go, the words do not go without them.
    for (client, op) in [("antigravity", "send"), ("codex", "stop"), ("codex", "answer"), ("codex", "history"), ("claude", "send")] {
        let ask = Ask { op: op.to_string(), client: client.to_string(), images: vec!["/9j/".to_string()], ..Ask::default() };
        assert!(matches!(Apps::default().answer(&ask, &|| true), Err(Problem::Refused(why)) if why.contains("画像を送れません")), "{client} {op}");
    }
    assert_eq!(envelope(Problem::Offline("x".to_string())), json!({"problem": {"kind": "offline", "why": "x"}}));
}

#[test]
fn the_key_only_travels_inside_the_tailnet() {
    for good in ["http://100.74.1.2:8791/", "http://127.0.0.1:1", "http://gw.example.ts.net:8791"] {
        assert_eq!(checked_server(good).unwrap(), good.trim_end_matches('/'));
    }
    for bad in ["http://192.168.1.2:8791", "http://100.128.0.1:1", "http://100.63.0.1:1", "http://example.com", "http://ts.net.evil.com", "https://100.74.1.2", "x"] {
        assert!(checked_server(bad).is_err(), "{bad}");
    }
}

#[test]
fn a_picture_travels_as_it_is() {
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let link = Link { server: format!("http://{}", l.local_addr().unwrap()), node: "n".to_string(), key: "K".to_string() };
    let server = thread::spawn(move || {
        let mut got = Vec::new();
        for body in [json!({"id": "A1", "op": "image", "client": "codex", "conversation": "c", "turn": "t", "item": "i", "n": 2}), json!({})] {
            let (mut s, _) = l.accept().unwrap();
            let r = read_request(&s).unwrap();
            let kind = r.headers.iter().find(|(k, _)| k.eq_ignore_ascii_case("content-type")).unwrap().1.clone();
            got.push((kind, r.body));
            let answer = HttpResponse { status: 200, content_type: "application/json".to_string(), extra_headers: Vec::new(), body: body.to_string().into_bytes() };
            write_response(&mut s, &answer).unwrap();
        }
        got
    });
    let done = turn(&link, || true, |a, _| {
        assert_eq!((a.turn.as_str(), a.item.as_str(), a.n), ("t", "i", 2));
        Ok(Reply::Image(Image { kind: "image/png", body: vec![0, 255, 10] }))
    });
    assert_eq!(done, Turn::Answered);
    assert_eq!(server.join().unwrap()[1], ("image/png".to_string(), vec![0, 255, 10]));
}

#[test]
fn each_message_is_marked_once_and_before_it_is_sent() {
    let dir = std::env::temp_dir().join(format!("talk-sent-{}", std::process::id()));
    let file = dir.join("talk-sent.txt");
    let _ = std::fs::remove_dir_all(&dir);
    assert!(mark(&file, "A1").is_ok());
    assert!(matches!(mark(&file, "A1"), Err(Problem::Refused(_))));
    assert!(mark(&file, "A").is_ok(), "part of another ID");
    // It stays short, and never forgets the newest.
    let many: String = (0..LEDGER).map(|i| format!("B{i}\n")).collect();
    std::fs::write(&file, many).unwrap();
    let last = format!("B{}", LEDGER - 1);
    assert!(mark(&file, &last).is_err() && mark(&file, "C0").is_ok());
    assert!(mark(&file, &last).is_err() && mark(&file, "C0").is_err());
    assert_eq!(std::fs::read_to_string(&file).unwrap().lines().count(), LEDGER / 2 + 1);
    // Switched off or too old at the last moment: not sent, and not marked either.
    assert!(last_word(false, Duration::ZERO, &file, "D1").is_err());
    assert!(last_word(true, HOLD + Duration::from_millis(1), &file, "D1").is_err());
    assert!(last_word(true, HOLD, &file, "D1").is_ok() && last_word(true, HOLD, &file, "D1").is_err());
    // What cannot be written down is not sent.
    std::fs::remove_file(&file).unwrap();
    std::fs::create_dir(&file).unwrap();
    assert!(mark(&file, "C1").is_err());
    let _ = std::fs::remove_dir_all(&dir);
}
