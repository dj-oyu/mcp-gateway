use super::*;

const EXE: &str = "/opt/mcp-node-agent";

fn app(name: &str) -> &'static App {
    APPS.iter().find(|a| a.client == name).unwrap()
}

fn install(client: &str, before: &str) -> String {
    edit(before, app(client), Some(EXE)).unwrap().unwrap_or_else(|| before.to_string())
}

fn value(s: &str) -> serde_json::Value {
    serde_json::from_str(s).unwrap()
}

#[test]
fn new_files_hold_every_event() {
    let v = value(&install("claude-code", ""));
    assert_eq!(v["hooks"].as_object().unwrap().len(), 11);
    assert_eq!(
        v["hooks"]["Stop"],
        serde_json::json!([{"hooks": [{"type": "command", "command": EXE, "args": ["hook", "--client", "claude-code"], "timeout": 5}]}])
    );
    let v = value(&install("codex", "{}"));
    assert_eq!(v["hooks"].as_object().unwrap().len(), 9);
    assert_eq!(v["hooks"]["PreModelRequest"][0]["hooks"][0]["command"], format!("{EXE} hook --client codex"));
    let v = value(&install("antigravity", " \n"));
    assert_eq!(v["attention"]["PreInvocation"][0]["command"], format!("{EXE} hook --client antigravity"));
    assert_eq!(v["attention"].as_object().unwrap().len(), 2);
}

#[test]
fn every_registered_event_has_a_rule() {
    for a in APPS {
        let raw = std::fs::read_to_string(format!("{}/clients/{}.json", env!("CARGO_MANIFEST_DIR"), a.client)).unwrap();
        for e in a.events {
            assert!(raw.contains(&format!("\"{e}\"")), "{} {e}", a.client);
        }
    }
}

#[test]
fn foreign_settings_stay_in_order_and_come_back() {
    let before = r#"{
    "zeta": 1.50,
    "model": "opus",
    "hooks": {
        "PreCompact": [{"hooks": [{"type": "command", "command": "mine.sh"}]}],
        "Stop": [{"matcher": "x", "hooks": [{"type": "command", "command": "bell.sh"}]}]
    },
    "alpha": [true, null, "あ\n"]
}"#;
    let after = install("claude-code", before);
    let at = |s: &str| after.find(s).unwrap_or_else(|| panic!("{s} is gone from {after}"));
    assert!(at("zeta") < at("model") && at("model") < at("PreCompact") && at("PreCompact") < at("bell.sh") && at("bell.sh") < at("alpha"));
    assert!(after.contains("\n    \"zeta\"") && after.contains("あ"), "{after}");
    assert_eq!(value(&after)["hooks"]["Stop"].as_array().unwrap().len(), 2);
    let removed = edit(&after, app("claude-code"), None).unwrap().unwrap();
    assert_eq!(value(&removed), value(before));
    assert_eq!(edit(before, app("claude-code"), None).unwrap(), None);
}

#[test]
fn a_second_run_changes_nothing_and_a_moved_program_is_replaced_in_place() {
    for a in APPS {
        let once = install(a.client, "");
        assert_eq!(edit(&once, a, Some(EXE)).unwrap(), None, "{}", a.client);
        let moved = edit(&once, a, Some("C:\\new\\mcp-node-agent.exe")).unwrap().unwrap();
        assert!(!moved.contains(EXE) && moved.len() > once.len(), "{moved}");
        assert_eq!(moved.matches("mcp-node-agent").count(), a.events.len());
    }
    let mut v = value(&install("codex", ""));
    let stop = v["hooks"]["Stop"][0].clone();
    v["hooks"]["Stop"].as_array_mut().unwrap().push(stop); // registered twice by hand
    v["hooks"]["Stop"].as_array_mut().unwrap().push(serde_json::json!({"hooks": [{"command": "later.sh"}]}));
    let out = value(&install("codex", &v.to_string()));
    assert_eq!(out["hooks"]["Stop"].as_array().unwrap().len(), 2);
    assert_eq!(out["hooks"]["Stop"][1]["hooks"][0]["command"], "later.sh");
}

#[test]
fn an_event_that_is_no_longer_used_is_dropped() {
    let old = format!(r#"{{"hooks": {{"OldEvent": [{{"hooks": [{{"type": "command", "command": "{EXE} hook --client codex"}}]}}]}}}}"#);
    assert!(!install("codex", &old).contains("OldEvent"));
}

#[test]
fn broken_files_are_refused() {
    for raw in ["{", "[]", "// note\n{}", r#"{"hooks": []}"#, r#"{"hooks": {"Stop": {}}}"#] {
        assert!(edit(raw, app("codex"), Some(EXE)).is_err(), "{raw}");
    }
    assert!(edit("\u{feff}{}", app("codex"), Some(EXE)).unwrap().is_some());
}

#[test]
fn paths_with_blanks_are_quoted_for_the_shell() {
    let out = edit("", app("codex"), Some("/a b/mcp-node-agent")).unwrap().unwrap();
    assert_eq!(value(&out)["hooks"]["Stop"][0]["hooks"][0]["command"], "\"/a b/mcp-node-agent\" hook --client codex");
    assert_eq!(edit(&out, app("codex"), Some("/a b/mcp-node-agent")).unwrap(), None);
}

#[test]
fn files_are_backed_up_once_and_only_for_apps_that_exist() {
    let home = std::env::temp_dir().join(format!("apps-test-{}", std::process::id()));
    std::fs::create_dir_all(home.join(".claude")).unwrap();
    let file = home.join(".claude/settings.json");
    std::fs::write(&file, "{\"a\": 1}").unwrap();
    let places = Places { home: home.clone(), claude: None, codex: None };
    let claude = apply(app("claude-code"), &places, Some(EXE));
    assert!(matches!(claude, Outcome::Written(_)), "{claude:?}");
    let backup = home.join(".claude/settings.json.before-attention");
    assert_eq!(std::fs::read_to_string(&backup).unwrap(), "{\"a\": 1}");
    assert!(matches!(apply(app("claude-code"), &places, Some(EXE)), Outcome::Same(_)));
    apply(app("claude-code"), &places, Some("/elsewhere/mcp-node-agent"));
    assert_eq!(std::fs::read_to_string(&backup).unwrap(), "{\"a\": 1}");
    assert!(matches!(apply(app("codex"), &places, Some(EXE)), Outcome::NoApp));
    assert!(!home.join(".codex").exists());
    let elsewhere = Places { codex: Some(home.join("cx")), ..places };
    std::fs::create_dir_all(home.join("cx")).unwrap();
    assert!(matches!(apply(app("codex"), &elsewhere, Some(EXE)), Outcome::Written(_)));
    assert!(matches!(apply(app("codex"), &elsewhere, None), Outcome::Removed(_)));
    assert!(!home.join("cx/hooks.json").exists(), "an empty file that only held our hooks is deleted");
    std::fs::write(&file, "{oops").unwrap();
    assert!(matches!(apply(app("claude-code"), &places_of(&home), Some(EXE)), Outcome::Failed(_)));
    assert_eq!(std::fs::read_to_string(&file).unwrap(), "{oops");
    std::fs::remove_dir_all(&home).unwrap();
}

fn places_of(home: &std::path::Path) -> Places {
    Places { home: home.to_path_buf(), claude: None, codex: None }
}

/// Codex asks for approval again when anything about a hook changes, so this must stay as it is.
#[test]
fn codex_hooks_never_change_by_themselves() {
    let v = value(&install("codex", ""));
    let mut got: Vec<String> = v["hooks"].as_object().unwrap().iter()
        .map(|(e, g)| format!("{e} {}", g[0]["hooks"][0])).collect();
    got.sort();
    let hook = |e: &str, t: u8| format!(r#"{e} {{"command":"{EXE} hook --client codex","timeout":{t},"type":"command"}}"#);
    assert_eq!(got, [
        hook("Interrupt", 1), hook("PermissionRequest", 5), hook("PostToolUse", 5), hook("PreModelRequest", 5), hook("PreToolUse", 5),
        hook("SessionEnd", 1), hook("Stop", 5), hook("SubagentStop", 5), hook("UserPromptSubmit", 5),
    ]);
}

#[test]
fn only_questions_run_the_hook_before_a_tool() {
    let v = value(&install("codex", ""));
    assert_eq!(v["hooks"]["PreToolUse"][0]["matcher"], "^(message_user)?request_user_input(_async)?$");
    assert!(v["hooks"]["PostToolUse"][0].get("matcher").is_none());
}

#[test]
fn a_changed_matcher_reaches_files_written_before() {
    let now = install("codex", "");
    let old = now.replace("^(message_user)?request_user_input(_async)?$", "^request_user_input$");
    assert_ne!(old, now);
    assert_eq!(install("codex", &old), now);
    // Beside a hook of the user, whose matcher is theirs, ours moves out.
    let ours = value(&now)["hooks"]["PreToolUse"][0].clone();
    let theirs = serde_json::json!({"type": "command", "command": "mine"});
    let mut doc = value(&now);
    doc["hooks"]["PreToolUse"] = serde_json::json!([{"matcher": "Bash", "hooks": [theirs, ours["hooks"][0]]}]);
    let got = value(&install("codex", &doc.to_string()));
    assert_eq!(got["hooks"]["PreToolUse"], serde_json::json!([{"matcher": "Bash", "hooks": [theirs]}, ours]));
}
