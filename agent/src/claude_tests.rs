use super::*;
use crate::attention::random_hex;
use serde_json::json;

const ID: &str = "0199-demo";

fn row(id: &str, kind: &str, more: Value) -> String {
    let mut v = json!({"parentUuid": null, "type": kind, "uuid": id, "timestamp": "2026-12-20T06:45:00Z", "cwd": "D:\\work\\site"});
    v.as_object_mut().unwrap().extend(more.as_object().unwrap().clone());
    v.to_string().replacen("{\"cwd\"", "{\"parentUuid\":null,\"cwd\"", 1) + "\n"
}

fn asked(id: &str, text: &str) -> String {
    row(id, "user", json!({"origin": {"kind": "human"}, "message": {"role": "user", "content": text}}))
}

fn does(id: &str, blocks: Value) -> String {
    row(id, "assistant", json!({"message": {"role": "assistant", "content": blocks}}))
}

fn result(id: &str, call: &str, text: &str, failed: bool) -> String {
    row(id, "user", json!({"message": {"content": [{"type": "tool_result", "tool_use_id": call, "content": text, "is_error": failed}]}}))
}

struct Home(Claude);

impl Home {
    fn new(record: &str) -> Home {
        let dir = std::env::temp_dir().join(format!("mcp-claude-{}", random_hex(8)));
        std::fs::create_dir_all(dir.join("projects/D--work")).unwrap();
        std::fs::create_dir_all(dir.join("sessions")).unwrap();
        let h = Home(Claude { dir, heads: HashMap::new() });
        h.write(record);
        h
    }
    fn write(&self, record: &str) {
        std::fs::write(self.0.dir.join(format!("projects/D--work/{ID}.jsonl")), record).unwrap();
    }
    fn session(&self, more: Value) {
        let mut v = json!({"sessionId": ID, "pid": std::process::id(), "status": "idle"});
        v.as_object_mut().unwrap().extend(more.as_object().unwrap().clone());
        std::fs::write(self.0.dir.join("sessions/1.json"), v.to_string()).unwrap();
    }
}

impl Drop for Home {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0.dir);
    }
}

#[test]
fn a_record_becomes_entries() {
    let raw = asked("a", "<system-reminder>\nhidden\n</system-reminder>\n直して")
        + "{\"type\":\"api-request\",\"x\":\"hidden\"}\n"
        + &does("b", json!([{"type": "thinking", "thinking": "hidden"}, {"type": "text", "text": "見ます"}]))
        + &does("c", json!([{"type": "tool_use", "id": "t1", "name": "Bash", "input": {"command": "npm test", "description": "x"}}]))
        + &does("d", json!([{"type": "tool_use", "id": "t2", "name": "Edit", "input": {"file_path": "a.css", "old_string": "1", "new_string": "2"}}]))
        + &result("e", "t2", "ok", false)
        + &result("f", "t1", "boom", true)
        + &row("g", "user", json!({"isMeta": true, "message": {"content": "hidden"}}))
        + &row("h", "user", json!({"isCompactSummary": true, "message": {"content": "hidden"}}))
        + &row("i", "system", json!({"subtype": "compact_boundary"}))
        + &row("j", "attachment", json!({"attachment": {"type": "queued_command", "commandMode": "prompt", "origin": {"kind": "human"}, "prompt": "ついでに"}}))
        + &row("k", "attachment", json!({"attachment": {"type": "queued_command", "commandMode": "prompt", "origin": {"kind": "peer"}, "prompt": "hidden"}}))
        + &row("l", "user", json!({"isSidechain": true, "message": {"content": "hidden"}}))
        + &row("m", "user", json!({"message": {"content": "<command-name>/compact</command-name>\n<command-args>短く</command-args>"}}))
        + &row("n", "user", json!({"message": {"content": "<local-command-stdout>hidden</local-command-stdout>"}}))
        + &row("o", "user", json!({"message": {"content": [{"type": "text", "text": "[Request interrupted by user]"}]}}))
        + "not json\n"
        + &row("p", "something-new", json!({"message": {"content": "hidden"}}))
        + &does("q", json!([{"type": "tool_use", "id": "t3", "name": "mcp__home__run", "input": {"a": 1}}]));
    let all = entries(raw.as_bytes(), 0, true);
    let seen: Vec<_> = all.iter().map(|r| (r.entry.id.as_str(), r.entry.kind, r.entry.text.as_str(), r.entry.status.as_str())).collect();
    assert_eq!(seen, [
        ("a-0", "user", "直して", ""),
        ("b-0", "assistant", "見ます", ""),
        ("c-0", "command", "npm test", "failed"),
        ("d-0", "file_change", "a.css", "completed"),
        ("i-0", "notice", "会話が要約された", ""),
        ("j-0", "user", "ついでに", ""),
        ("k-0", "notice", "ほかの AI からのメッセージ", ""),
        ("m-0", "user", "/compact 短く", ""),
        ("o-0", "notice", "中断された", ""),
        ("q-0", "tool", "run", "inProgress"),
    ]);
    assert_eq!(all[2].entry.detail, "boom");
    assert!(!serde_json::to_string(&all.iter().map(|r| &r.entry).collect::<Vec<_>>()).unwrap().contains("hidden"));
    // Whoever speaks again does not wait for it any longer.
    assert_eq!(entries((raw + &asked("r", "次")).as_bytes(), 0, true)[9].entry.status, "failed");
}

#[test]
fn a_question_is_shown_with_its_choices() {
    let ask = json!([{"type": "tool_use", "id": "t", "name": "AskUserQuestion", "input": {"questions": [
        {"question": "どちら？", "options": [{"label": "左", "description": "速い"}, {"label": "右"}]}]}}]);
    let all = entries((does("a", ask) + &result("b", "t", "左", false)).as_bytes(), 0, true);
    assert_eq!((all[0].entry.kind, all[0].entry.text.as_str()), ("assistant", "**どちら？**\n\n- 左: 速い\n- 右"));
    assert_eq!((all[1].entry.text.as_str(), all[1].entry.detail.as_str()), ("質問への答え", "左"));
}

#[test]
fn pages_fit_together_and_keep_results_with_their_calls() {
    let mut raw = String::new();
    for i in 0..400 {
        let id = format!("{i:04}");
        raw += &match i % 5 {
            0 => asked(&id, "x"),
            1 => does(&id, json!([{"type": "tool_use", "id": format!("t{i}"), "name": "Bash", "input": {"command": "a"}}])),
            2 => does(&id, json!([{"type": "tool_use", "id": format!("t{i}"), "name": "Bash", "input": {"command": "b"}}])),
            3 => result(&id, &format!("t{}", i - 1), &"y".repeat(9000), false),
            _ => result(&id, &format!("t{}", i - 3), "z", false),
        };
    }
    let mut h = Home::new(&raw);
    let whole: Vec<String> = entries(raw.as_bytes(), 0, true).into_iter().map(|r| serde_json::to_string(&r.entry).unwrap()).collect();
    let (mut cursor, mut got, mut pages) = (None, Vec::new(), 0);
    loop {
        let p = h.0.history(ID, cursor.as_deref(), None).unwrap();
        assert_eq!(p.conversation.is_some(), cursor.is_none());
        got.splice(0..0, p.items.iter().map(|e| serde_json::to_string(e).unwrap()));
        pages += 1;
        cursor = p.next;
        if cursor.is_none() {
            break;
        }
    }
    assert!(pages > 3 && got == whole);
    // What came after an entry that is known.
    let p = h.0.history(ID, None, Some("0396-0")).unwrap();
    assert_eq!(p.items.iter().map(|e| e.id.as_str()).collect::<Vec<_>>(), ["0396-0", "0397-0"]);
    assert!(h.0.history(ID, Some("7"), None).is_err() && h.0.history(ID, Some("99999999999"), None).is_err());
    for bad in ["../../x", "", "a/b", "other"] {
        assert!(h.0.history(bad, None, None).is_err());
    }
}

#[test]
fn a_line_that_is_still_written_waits() {
    let mut h = Home::new(&(asked("a", "one") + asked("b", "two").trim_end()));
    assert_eq!(h.0.history(ID, None, None).unwrap().items.len(), 1);
    h.write(&(asked("a", "one") + &asked("b", "two")));
    assert_eq!(h.0.history(ID, None, None).unwrap().items.len(), 2);
}

#[test]
fn conversations_say_how_they_are() {
    let mut h = Home::new(&(asked("a", "x") + "{\"type\":\"last-prompt\",\"lastPrompt\":\"最後の文\"}\n"));
    let mut now = || h.0.conversations(None).unwrap().items.remove(0);
    let c = now();
    assert_eq!((c.client, c.id.as_str(), c.name.as_str(), c.folder.as_str(), c.state, c.can_reply, c.url.as_str()), ("claude", ID, "最後の文", "site", "closed", false, ""));
    h.write(&(asked("a", "x") + "{\"type\":\"custom-title\",\"customTitle\":\"名前\"}\n{\"type\":\"ai-title\",\"aiTitle\":\"別の\"}\n"));
    h.session(json!({"status": "busy", "bridgeSessionId": "session_01Ab"}));
    let mut now = || h.0.conversations(None).unwrap().items.remove(0);
    let c = now();
    assert_eq!((c.name.as_str(), c.state, c.url.as_str()), ("名前", "active", "https://claude.ai/code/session_01Ab"));
    h.session(json!({"status": "waiting", "bridgeSessionId": "session_x/../../evil"}));
    let mut now = || h.0.conversations(None).unwrap().items.remove(0);
    let c = now();
    assert_eq!((c.state, c.url.as_str()), ("blocked", ""));
    // Its program is gone.
    h.session(json!({"pid": 0, "messagingSocketPath": "\\\\.\\pipe\\LOCAL\\no-such-one"}));
    assert_eq!(h.0.conversations(None).unwrap().items[0].state, "closed");
}

#[test]
fn without_claude_there_is_nothing() {
    let mut none = Claude { dir: PathBuf::from("/no/such/folder"), heads: HashMap::new() };
    assert!(matches!(none.conversations(None), Err(Problem::Offline(_))));
}

#[test]
fn models_and_sub_agents_are_named() {
    let call = |id: &str, n: &str| json!([{"type": "tool_use", "id": id, "name": "Agent", "input": {"subagent_type": "Explore", "description": n, "prompt": "探して", "model": "haiku"}}]);
    let back = |id: &str, call: &str, told: Value| row(id, "user", json!({"toolUseResult": told, "message": {"content": [{"type": "tool_result", "tool_use_id": call, "content": "a result"}]}}));
    let raw = row("a", "assistant", json!({"effort": "high", "message": {"model": "claude-x", "content": [{"type": "text", "text": "はい"}]}}))
        + &does("b", call("t1", "一つ目"))
        + &back("c", "t1", json!({"status": "completed", "resolvedModel": "claude-small"}))
        + &does("d", call("t2", "二つ目"))
        + &back("e", "t2", json!({"status": "async_launched", "resolvedModel": "claude-small"}))
        + &row("f", "user", json!({"origin": {"kind": "task-notification"}, "message": {"content": "<task-notification>\n<task-id>hidden</task-id>\n<summary>二つ目が終わった</summary>\n<result>hidden</result></task-notification>"}}));
    let all = entries(raw.as_bytes(), 0, true);
    assert_eq!((all[0].entry.model.as_str(), all[0].entry.effort.as_str()), ("claude-x", "high"));
    let agent = |i: usize| (all[i].entry.kind, all[i].entry.text.as_str(), all[i].entry.model.as_str(), all[i].entry.status.as_str(), all[i].entry.detail.as_str());
    assert_eq!(agent(1), ("agent", "Explore: 一つ目", "claude-small", "completed", "探して\n\na result"));
    assert_eq!(agent(2), ("agent", "Explore: 二つ目", "claude-small", "completed", "探して\n\n（裏で動き始めた。終わると、会話に知らせが出る）"));
    assert_eq!((all[3].entry.kind, all[3].entry.text.as_str()), ("notice", "裏で動かしていた作業の知らせ: 二つ目が終わった"));
    let own = row("a", "assistant", json!({"message": {"model": "<synthetic>", "content": [{"type": "text", "text": "x"}]}}));
    assert_eq!(entries(own.as_bytes(), 0, true)[0].entry.model, "");
}

#[test]
fn a_pasted_text_is_shown_without_its_marks() {
    assert_eq!(said("\n\n<pasted_content id=\"5469\">\none\n<b>\n</pasted_content id=\"5469\">\n"), ("user", "one\n<b>".to_string()));
}

#[test]
fn replies_go_only_to_what_the_sender_saw() {
    let mut h = Home::new(&asked("a", "x"));
    let mut say = |more: Value, turn: &str, model: &str| {
        h.session(more);
        let r = h.0.reply(&Seen { conversation: ID, turn, busy: false }, "y", &Pick { model, effort: "" }, &|| panic!("not that far"));
        match r { Err(Problem::Refused(w)) => w, r => panic!("{r:?}") }
    };
    let turn = "a";
    assert!(say(json!({}), "other", "").contains("先に進んで"));
    assert!(say(json!({}), turn, "opus").contains("モデル"));
    let w = say(json!({"status": "busy"}), turn, ""); assert!(w.contains("作業中"), "{w}");
    assert!(say(json!({"status": "waiting"}), turn, "").contains("確認待ち"));
    assert!(say(json!({}), turn, "").contains("tmux"));
}

#[test]
fn a_turn_begins_with_the_words_of_the_user() {
    let call = |id: &str| does(id, json!([{"type": "tool_use", "id": "t1", "name": "Bash", "input": {"command": "x"}}]));
    let news = |id: &str| row(id, "user", json!({"origin": {"kind": "task-notification"}, "message": {"content": "<summary>済んだ</summary>"}}));
    let says = |id: &str| does(id, json!([{"type": "text", "text": "ok"}]));
    let raw = says("z") + &asked("a", "x") + &call("b") + &news("c") + &result("d", "t1", "ok", false) + &says("e") + &news("f") + &says("g") + &asked("h", "y");
    let turns: Vec<String> = entries(raw.as_bytes(), 0, true).into_iter().map(|r| r.entry.turn).collect();
    assert_eq!(turns, ["all", "a", "a", "a", "a", "f", "f", "h"]);
}

#[test]
fn the_turn_is_known_however_long_it_is() {
    let long = "x".repeat(4000);
    let mut raw = asked("start", "x");
    for i in 0..300 {
        raw += &does(&format!("n{i}"), json!([{"type": "text", "text": long}]));
    }
    assert!(raw.len() as u64 > CHUNK);
    let mut h = Home::new(&raw);
    let p = h.0.history(ID, None, None).unwrap();
    assert_eq!(p.items.last().unwrap().turn, "start");
    let since = p.items.last().unwrap().id.clone();
    assert_eq!(h.0.history(ID, None, Some(&since)).unwrap().items[0].turn, "start");
}

#[test]
fn only_a_closed_conversation_of_the_folder_is_resumed() {
    // Found out before the screen is looked for, so that it can be tried anywhere.
    let h = Home::new(&asked("a", "x"));
    let near = h.0.dir.join("projects/D--work/near.jsonl");
    let far = h.0.dir.join("projects/D--other/far.jsonl");
    std::fs::create_dir_all(far.parent().unwrap()).unwrap();
    for f in [&near, &far] {
        std::fs::write(f, asked("b", "y")).unwrap();
    }
    h.session(json!({}));
    assert!(h.0.resumable(ID, "near").is_ok());
    for id in ["far", "none", ID] {
        assert!(h.0.resumable(ID, id).is_err(), "{id}");
    }
}

#[test]
fn a_new_conversation_has_begun_with_its_first_line() {
    let h = Home::new("");
    assert!(!h.0.begun(ID) && !h.0.begun("none"));
    h.write(&row("a", "system", json!({"subtype": "other"})));
    assert!(!h.0.begun(ID));
    h.write(&asked("b", "<command-name>/clear</command-name>\n<command-message>clear</command-message>\n<command-args></command-args>"));
    assert!(h.0.begun(ID));
}
