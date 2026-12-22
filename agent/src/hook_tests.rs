use super::*;
use serde_json::json;

fn ask(client: &str, input: Value) -> Option<Report> {
    translate(&load_table(client, "").unwrap(), client, &input, "/home/me")
}

/// One line per report: what matters to the daemon.
fn brief(r: Option<Report>) -> String {
    match r {
        None => "-".to_string(),
        Some(r) => format!(
            "{}{}{} {} agent={} wait={} {}|{}",
            r.kind,
            if r.resume { " resume" } else { "" },
            if r.fallback { " fallback" } else { "" },
            r.session,
            r.agent,
            r.wait,
            r.needs,
            r.text
        ),
    }
}

fn claude(event: &str, extra: Value) -> Option<Report> {
    let mut v = json!({"session_id": "s1", "cwd": "D:\\code\\site", "hook_event_name": event});
    v.as_object_mut().unwrap().extend(extra.as_object().unwrap().clone());
    ask("claude-code", v)
}

#[test]
fn claude_code_events() {
    for (event, extra, want) in [
        ("UserPromptSubmit", json!({"prompt": "SECRET"}), "running s1 agent= wait= |"),
        ("PermissionRequest", json!({"tool_name": "Bash", "tool_input": {"command": "SECRET"}}),
            "blocked s1 agent= wait=Bash decide|Bash の実行許可を求めています"),
        ("PermissionRequest", json!({"tool_name": "AskUserQuestion", "agent_id": "a1"}),
            "blocked s1 agent=a1 wait=AskUserQuestion decide|質問に答えてください"),
        ("PermissionRequest", json!({"tool_name": "ExitPlanMode"}),
            "blocked s1 agent= wait=ExitPlanMode review|計画の確認を求めています"),
        ("Notification", json!({"notification_type": "permission_prompt", "message": "SECRET"}),
            "blocked fallback s1 agent= wait= decide|許可を求めています"),
        ("Notification", json!({"notification_type": "elicitation_dialog", "message": "SECRET"}),
            "blocked s1 agent= wait=elicitation info|MCP サーバーが入力を求めています"),
        ("Notification", json!({"notification_type": "elicitation_response"}), "running resume s1 agent= wait=elicitation |"),
        ("Notification", json!({"notification_type": "idle_prompt"}), "-"),
        ("PostToolUse", json!({"tool_name": "Bash", "tool_response": "SECRET"}), "running resume s1 agent= wait=Bash |"),
        ("PostToolUseFailure", json!({"tool_name": "Bash"}), "running resume s1 agent= wait=Bash |"),
        ("PostToolBatch", json!({}), "running resume s1 agent= wait=* |"),
        ("SubagentStop", json!({"agent_id": "a1"}), "running resume s1 agent=a1 wait=* |"),
        ("Stop", json!({"last_assistant_message": "SECRET"}), "done s1 agent= wait= review|応答が終わりました"),
        ("StopFailure", json!({"error": "rate_limit", "error_details": "SECRET"}),
            "failed s1 agent= wait= review|エラーで止まりました（rate_limit）"),
        ("Interrupt", json!({}), "closed s1 agent= wait= |"),
        ("SessionEnd", json!({"reason": "other"}), "closed s1 agent= wait= |"),
        ("SessionStart", json!({}), "-"),
        ("PreToolUse", json!({"tool_name": "Bash"}), "-"),
    ] {
        assert_eq!(brief(claude(event, extra)), want, "{event}");
    }
}

#[test]
fn codex_and_antigravity_events() {
    let codex = |event: &str, agent: &str| {
        brief(ask("codex", json!({"session_id": "c1", "cwd": "/w/x", "hook_event_name": event, "tool_name": "shell", "agent_id": agent})))
    };
    assert_eq!(codex("UserPromptSubmit", ""), "running c1 agent= wait= |");
    assert_eq!(codex("UserPromptSubmit", "sub"), "-"); // a subagent's prompt is not the human's
    assert_eq!(codex("PermissionRequest", "sub"), "blocked c1 agent=sub wait=shell decide|shell の実行許可を求めています");
    let tool = |name: &str| brief(ask("codex", json!({"session_id": "c1", "cwd": "/w/x", "hook_event_name": "PreToolUse",
        "tool_name": name, "tool_input": {"questions": "SECRET"}})));
    assert_eq!(tool("request_user_input"), "blocked c1 agent= wait=request_user_input decide|質問に答えてください");
    assert_eq!(tool("request_user_input_async"), "blocked c1 agent= wait=request_user_input_async decide|質問に答えてください");
    assert_eq!(tool("message_userrequest_user_input_async"), "blocked c1 agent= wait=message_userrequest_user_input_async decide|質問に答えてください");
    assert_eq!(tool("Bash"), "-");
    assert_eq!(codex("PostToolUse", ""), "running resume c1 agent= wait=shell |");
    assert_eq!(codex("PreModelRequest", ""), "running resume c1 agent= wait=* |");
    assert_eq!(codex("Stop", ""), "done c1 agent= wait= review|応答が終わりました");
    assert_eq!(codex("Interrupt", ""), "closed c1 agent= wait= |");
    assert_eq!(codex("SessionEnd", ""), "closed c1 agent= wait= |");

    let ag = |event: &str, conversation: &str, error: &str| {
        brief(ask("antigravity", json!({"conversationId": conversation, "rootConversationId": "r1", "workspacePaths": ["/w/app"],
            "hookEventName": event, "error": error, "lastUserInput": "SECRET"})))
    };
    assert_eq!(ag("PreInvocation", "r1", ""), "running r1 agent= wait= |");
    assert_eq!(ag("Stop", "r1", ""), "done r1 agent= wait= review|応答が終わりました");
    assert_eq!(ag("Stop", "r1", "SECRET"), "failed r1 agent= wait= review|エラーで止まりました");
    assert_eq!(ag("Stop", "child", ""), "-");
}

#[test]
fn reports_never_carry_content() {
    let all = ["UserPromptSubmit", "PermissionRequest", "PostToolUse", "Stop", "StopFailure", "Notification", "SessionEnd"];
    for event in all {
        let r = claude(event, json!({"prompt": "SECRET", "tool_input": {"command": "SECRET"}, "tool_response": "SECRET", "message": "SECRET",
            "last_assistant_message": "SECRET", "error_details": "SECRET", "transcript_path": "SECRET", "notification_type": "permission_prompt"}));
        assert!(!serde_json::to_string(&r.unwrap()).unwrap().contains("SECRET"), "{event}");
    }
}

#[test]
fn label_is_the_folder_name_only() {
    for (cwd, want) in [
        ("D:\\code\\site", "site"),
        ("/w/app/", "app"),
        ("/home/me", "ホーム"), // the folder would be the user's name
        ("/home/me/", "ホーム"),
        ("/", ""),
        ("", ""),
    ] {
        let r = ask("codex", json!({"session_id": "c", "cwd": cwd, "hook_event_name": "Stop"})).unwrap();
        assert_eq!(r.label, want, "{cwd}");
    }
}

#[test]
fn unusable_input_is_ignored() {
    assert!(claude("Stop", json!({"session_id": ""})).is_none());
    assert!(ask("codex", json!([1, 2])).is_none());
    assert!(ask("codex", json!({"session_id": {"a": 1}, "hook_event_name": "Stop"})).is_none());
    let long = claude("PermissionRequest", json!({"tool_name": "a\nb".repeat(100)})).unwrap();
    assert!(long.text.chars().count() < 120 && !long.text.contains('\n'), "{}", long.text);
}

#[test]
fn tables_can_be_replaced_per_client() {
    let dir = std::env::temp_dir().join(format!("mcp-node-agent-tables-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let d = dir.to_str().unwrap();
    let table = r#"{"session": ["/id"], "folder": [], "event": "/type", "rules": [{"event": ["ask"], "kind": "blocked", "text": "x"}]}"#;
    std::fs::write(dir.join("newapp.json"), table).unwrap();
    std::fs::write(dir.join("codex.json"), r#"{"rules": "broken"#).unwrap();
    let r = translate(&load_table("newapp", d).unwrap(), "newapp", &json!({"id": "1", "type": "ask"}), "");
    assert_eq!(brief(r), "blocked 1 agent= wait= |x");
    // A broken file must not silence the app, and the daemon reports it.
    assert!(load_table("codex", d).is_some());
    let problems = table_problems(d);
    assert!(problems.len() == 1 && problems[0].contains("codex.json"), "{problems:?}");
    std::fs::create_dir_all(dir.join("sub")).unwrap();
    assert!(load_table("../newapp", dir.join("sub").to_str().unwrap()).is_none());
    assert!( load_table("unknown", d).is_none());
    std::fs::remove_dir_all(&dir).unwrap();
}

#[test]
fn input_may_start_with_a_byte_order_mark() {
    assert_eq!(parse_input(b"\xef\xbb\xbf{\"a\":1}\r\n").unwrap(), json!({"a": 1}));
    assert_eq!(parse_input(b"{}").unwrap(), json!({}));
    assert!(parse_input(b"").is_err());
}
