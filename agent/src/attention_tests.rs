use super::*;
use crate::http1::{read_request, write_response};
use std::net::TcpListener;
use std::sync::Arc;

fn rep(kind: &str) -> Report {
    Report { client: "codex".into(), session: "s".into(), label: "site".into(), kind: kind.into(), ..Default::default() }
}
fn wait(agent: &str, tool: &str) -> Report {
    Report { agent: agent.into(), wait: tool.into(), text: format!("{tool}?"), needs: "decide".into(), ..rep("blocked") }
}
fn resume(agent: &str, tool: &str) -> Report {
    Report { agent: agent.into(), wait: tool.into(), resume: true, ..rep("running") }
}

/// Applies the reports one second apart and returns what would be sent.
fn play(reports: Vec<Report>) -> String {
    let mut t = Tracker::default();
    let out: Vec<String> = reports
        .into_iter()
        .enumerate()
        .map(|(i, r)| t.apply(&r, 1000 + i as u64).map_or("-".into(), |e| format!("{}{}", e.kind, e.text)))
        .collect();
    out.join(" ")
}

#[test]
fn only_changes_are_sent() {
    let (p, d) = (rep("running"), rep("done"));
    assert_eq!(play(vec![p.clone(), resume("", "Bash"), resume("", "*"), p.clone(), d.clone(), d.clone(), p]), "running - - - done - running");
}

#[test]
fn answering_ends_the_wait() {
    assert_eq!(play(vec![wait("", "Bash"), resume("", "Bash")]), "blockedBash? running");
    assert_eq!(play(vec![wait("", "Bash"), rep("running")]), "blockedBash? running");
    // Denied: no tool result follows, but the next step of the same agent does.
    assert_eq!(play(vec![wait("", "Bash"), resume("", "*")]), "blockedBash? running");
    assert_eq!(play(vec![wait("", "Bash"), rep("done")]), "blockedBash? done");
    assert_eq!(play(vec![wait("", "Bash"), rep("closed"), rep("closed")]), "blockedBash? closed -");
    assert_eq!(play(vec![wait("", "Bash"), Report { text: "e".into(), ..rep("failed") }]), "blockedBash? failede");
}

#[test]
fn other_work_does_not_end_the_wait() {
    // Another tool of the same step, a subagent, and a report delivered to the main thread.
    assert_eq!(play(vec![wait("", "Bash"), resume("", "Read"), resume("a1", "Bash"), resume("a1", "*")]), "blockedBash? - - -");
    assert_eq!(play(vec![wait("a1", "Bash"), rep("running"), rep("done"), resume("", "Bash"), resume("a1", "Bash")]),
        "blockedBash? - - - running");
}

#[test]
fn several_waits_are_answered_one_by_one() {
    assert_eq!(play(vec![wait("", "Bash"), wait("", "Bash"), resume("", "Bash"), resume("", "Bash")]), "blockedBash? - - running");
    // The question on screen follows the one that is still open.
    assert_eq!(play(vec![wait("", "Bash"), wait("a1", "Edit"), resume("", "Bash"), resume("a1", "Edit")]), "blockedBash? - blockedEdit? running");
}

#[test]
fn fallback_only_fills_a_gap() {
    let notice = Report { fallback: true, ..wait("", "") };
    assert_eq!(play(vec![wait("", "Bash"), notice.clone(), resume("", "Bash")]), "blockedBash? - running");
    assert_eq!(play(vec![notice, resume("", "Bash")]), "blocked? running");
}

#[test]
fn late_reports_do_not_reopen_finished_work() {
    assert_eq!(play(vec![rep("done"), resume("a1", "Bash"), resume("", "*")]), "done - -");
    assert_eq!(play(vec![rep("closed"), resume("", "Bash")]), "closed -"); // a tool ending after the interrupt
    assert_eq!(play(vec![rep("done"), resume("", "Bash")]), "done running"); // a Stop hook sent it back to work
}

#[test]
fn long_work_reports_that_it_is_alive() {
    let mut t = Tracker::default();
    t.apply(&rep("running"), 1000);
    assert!(t.apply(&resume("", "Bash"), 1000 + KEEPALIVE_SECS - 1).is_none());
    assert_eq!(t.apply(&resume("a1", "Bash"), 1000 + KEEPALIVE_SECS).unwrap().kind, "info");
    assert!(t.apply(&resume("", "Bash"), 1001 + KEEPALIVE_SECS).is_none());
}

#[test]
fn sessions_are_separate_bounded_and_keep_their_first_label() {
    let mut t = Tracker::default();
    t.apply(&wait("", "Bash"), 1);
    let other = Report { client: "claude-code".into(), ..resume("", "Bash") };
    assert_eq!(t.apply(&other, 2).unwrap().kind, "running"); // same session ID, other app
    let moved = t.apply(&Report { label: "elsewhere".into(), ..rep("done") }, 3).unwrap();
    assert_eq!((moved.kind.as_str(), moved.label.as_str(), moved.at), ("done", "site", 3));
    // A clock that steps back must not make the next event look old.
    assert_eq!(t.apply(&rep("running"), 1).unwrap().at, 3);
    for i in 0..MAX_SOURCES + 10 {
        t.apply(&Report { session: format!("n{i}"), ..rep("running") }, 10 + i as u64);
    }
    assert_eq!(t.len(), MAX_SOURCES);
    let recent = Report { session: format!("n{}", MAX_SOURCES + 8), ..rep("running") };
    assert!(t.apply(&recent, 9999).is_none_or(|e| e.kind == "info"), "a recent session was forgotten");
}

fn queued(id: usize, source: &str, kind: &str) -> Pending {
    Pending { id: id.to_string(), source: source.into(), kind: kind.into(), body: vec![] }
}

#[test]
fn a_full_queue_drops_what_matters_least() {
    let q = Outbox::default();
    q.push(queued(0, "a", "blocked"));
    q.push(queued(1, "b", "running"));
    q.push(queued(2, "c", "info"));
    q.push(queued(3, "b", "done"));
    for i in 4..MAX_QUEUE {
        q.push(queued(i, &format!("s{i}"), "blocked"));
    }
    let first = |n: usize| q.ids().into_iter().take(n).collect::<Vec<_>>().join(",");
    q.push(queued(900, "x", "blocked"));
    assert_eq!(first(3), "0,1,3"); // progress first
    q.push(queued(901, "y", "blocked"));
    assert_eq!(first(3), "0,3,4"); // then what a newer event replaced
    q.push(queued(902, "z", "blocked"));
    assert_eq!(first(2), "3,4"); // then the oldest
    assert_eq!(q.ids().len(), MAX_QUEUE);
}

fn service(gateway: &str) -> Arc<HookService> {
    HookService::new("pc", gateway, "internal", "local-token".into())
}

fn post(s: &HookService, headers: &[(&str, &str)], body: &[u8]) -> u16 {
    let headers = headers.iter().map(|(k, v)| (k.to_string(), v.to_string())).collect();
    s.handle(&HttpRequest { method: "POST".into(), path: "/hook".into(), headers, body: body.to_vec() }).status
}

#[test]
fn the_local_door_is_guarded() {
    let s = service("http://127.0.0.1:1");
    let body = serde_json::to_vec(&rep("blocked")).unwrap();
    let auth = ("authorization", "Bearer local-token");
    for (headers, want) in [
        (vec![("host", "127.0.0.1:9801")], 401),
        (vec![("host", "127.0.0.1:9801"), ("authorization", "Bearer local-tokeX")], 401),
        (vec![("host", "127.0.0.1:9801"), ("authorization", "Bearer ")], 401),
        (vec![("host", "127.0.0.1:9801"), auth, ("origin", "http://127.0.0.1:9801")], 403),
        (vec![("host", "evil.example:9801"), auth], 403),
        (vec![("host", "127.0.0.1.evil.example"), auth], 403),
        (vec![auth], 403),
    ] {
        assert_eq!(post(&s, &headers, &body), want, "{headers:?}");
    }
    let ok = [("host", "127.0.0.1:9801"), auth];
    for bad in [&b"{"[..], br#"{"client":"../x","session":"s","kind":"done"}"#, br#"{"client":"codex","session":"s","kind":"other"}"#,
        br#"{"client":"codex","session":"","kind":"done"}"#] {
        assert_eq!(post(&s, &ok, bad), 400);
    }
    assert!(s.outbox.ids().is_empty());
    assert_eq!(post(&s, &ok, &body), 202);
    assert_eq!(s.outbox.ids().len(), 1);
}

#[test]
fn events_survive_an_outage_in_order_and_keep_their_id() {
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let s = service(&format!("http://{}", l.local_addr().unwrap()));
    let ok = [("host", "localhost:9801"), ("authorization", "Bearer local-token")];
    for r in [wait("", "Bash"), resume("", "Bash"), rep("done")] {
        assert_eq!(post(&s, &ok, &serde_json::to_vec(&r).unwrap()), 202);
    }
    let sender = Arc::clone(&s);
    std::thread::spawn(move || sender.deliver(Duration::from_millis(5)));
    // The first event meets a broken gateway twice, the second is refused for good.
    let mut seen = Vec::new();
    for status in [500, 429, 202, 400, 202] {
        let (mut c, _) = l.accept().unwrap();
        let req = read_request(&c).unwrap();
        let auth = req.headers.iter().any(|(k, v)| k == "authorization" && v == "Bearer internal");
        assert!(auth && req.path == "/internal/attention/events");
        seen.push(serde_json::from_slice::<serde_json::Value>(&req.body).unwrap());
        write_response(&mut c, &HttpResponse::json(status, b"{}".to_vec())).unwrap();
    }
    let kinds: Vec<_> = seen.iter().map(|v| v["kind"].as_str().unwrap()).collect();
    assert_eq!(kinds, ["blocked", "blocked", "blocked", "running", "done"]);
    assert!(seen[0] == seen[1] && seen[1] == seen[2] && seen[2]["id"] != seen[3]["id"]);
    let id = seen[0]["id"].as_str().unwrap();
    assert!(id.len() == 32 && id.bytes().all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b)), "{id}");
    assert_eq!(seen[0]["source"], serde_json::json!({"node": "pc", "client": "codex", "session": "s", "label": "site"}));
    assert_eq!((&seen[0]["text"], &seen[0]["needs"]), (&"Bash?".into(), &"decide".into()));
    assert!(seen[3].get("text").is_none() && seen[0]["occurred_at"].as_u64().unwrap() > 1_700_000_000);
}

#[test]
fn settings() {
    let parse = |node: &str, addr: &str| HookConfig::parse(node, addr, "", "/x/hook.json");
    assert!(parse("", "").unwrap().is_none()); // off unless the PC has a name
    assert_eq!(parse("pc", "").unwrap().unwrap().addr.to_string(), "127.0.0.1:9801");
    assert!(parse("pc", "[::1]:9901").unwrap().is_some());
    for (node, addr) in [("pc", "0.0.0.0:9801"), ("pc", "192.168.1.5:9801"), ("pc", "nonsense"), ("My PC", ""), ("mcp", ""), ("device", "")] {
        assert!(parse(node, addr).is_err(), "{node} {addr}");
    }
}

#[test]
fn tokens_are_long_and_never_repeat() {
    let (a, b) = (random_hex(32), random_hex(32));
    assert!(a.len() == 64 && a != b && a[..16] != a[16..32]);
}

#[test]
fn a_notice_names_the_conversation_but_not_its_text() {
    let p = notice("pc", "c-1", "Web からの返信", "送りました");
    let v: serde_json::Value = serde_json::from_slice(&p.body).unwrap();
    assert_eq!(v["source"], json!({"node": "pc", "client": "talk", "session": "c-1", "label": "Web からの返信"}));
    assert_eq!((&v["kind"], &v["text"], v["id"] == json!(p.id)), (&json!("done"), &json!("送りました"), true));
}

#[test]
fn a_question_stays_open_while_the_work_goes_on() {
    let ask = || Report { lasting: true, text: "Q".into(), ..wait("", "ask") };
    // Neither its own result nor later steps answer it. The next prompt does.
    assert_eq!(play(vec![ask(), resume("", "ask"), resume("", "Bash"), resume("", "*"), rep("running")]), "blockedQ - - - running");
    // The end of the work is news, once, and the question is still open.
    let done = || Report { text: "D".into(), ..rep("done") };
    assert_eq!(play(vec![ask(), done(), done(), rep("running"), done()]), "blockedQ blockedD。Q - running doneD");
    assert_eq!(play(vec![ask(), rep("closed")]), "blockedQ closed");
    // A permission asked meanwhile is answered on its own.
    assert_eq!(play(vec![ask(), wait("", "Bash"), resume("", "Bash"), rep("running")]), "blockedQ - - running");
    assert_eq!(play(vec![wait("", "Bash"), ask(), resume("", "Bash")]), "blockedBash? - blockedQ");
}
