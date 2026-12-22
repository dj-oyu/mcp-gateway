use super::*;
use serde_json::json;
use std::cell::{Cell, RefCell};

const RULE: &str = "\x1b[38;5;244m────────────────────────";

/// An input as Claude Code 2.1.353 draws it in tmux.
fn drawn(inside: &str) -> String {
    format!("● OK\n\n{RULE}\n\x1b[39m❯\u{a0}{inside}\n{RULE}\n\x1b[39m  \x1b[38;5;248m? for shortcuts\x1b[39m\n")
}

struct Fake {
    screen: RefCell<String>,
    head: RefCell<String>,
    /// What the input shows after a paste.
    after: Box<dyn Fn(&str) -> String>,
    calls: RefCell<Vec<String>>,
    sent: Cell<bool>,
}

fn fake() -> Fake {
    Fake { screen: drawn("\x1b[7m \x1b[0m").into(), head: "/dev/pts/3 0 3".to_string().into(), after: Box::new(drawn), calls: RefCell::default(), sent: Cell::new(false) }
}

impl Tmux for Fake {
    fn call(&self, args: &[&str], input: &str) -> std::io::Result<String> {
        self.calls.borrow_mut().push(args.join(" "));
        match args[0] {
            "display-message" => return Ok(format!("{}\n{}", self.head.borrow(), self.screen.borrow())),
            "load-buffer" => { let s = (self.after)(input); *self.screen.borrow_mut() = s; }
            "send-keys" => { *self.screen.borrow_mut() = drawn(""); self.sent.set(true); }
            _ => panic!("{args:?}"),
        }
        Ok(String::new())
    }
}

fn place() -> Pane {
    Pane { socket: "/tmp/tmux-1/default".into(), id: "%4".into(), tty: "/dev/pts/3".into() }
}

fn tell(f: &Fake, text: &str) -> Result<Sent, Problem> {
    say(&place(), f, text, &|| true, &|| f.sent.get(), &|| Ok(()))
}

fn why(r: Result<Sent, Problem>) -> String {
    match r {
        Err(Problem::Refused(w)) => w,
        r => panic!("{r:?}"),
    }
}

fn touched(f: &Fake) -> Vec<String> {
    f.calls.borrow().iter().filter(|c| !c.starts_with("display-message")).cloned().collect()
}

#[test]
fn a_message_is_pasted_checked_and_sent_without_enter() {
    let f = fake();
    assert_eq!(tell(&f, "  続けて\n").unwrap(), Sent::done());
    let calls = touched(&f);
    assert_eq!(calls.len(), 2);
    assert!(calls[0].contains("paste-buffer -p -r -d") && calls[0].ends_with("-t %4"));
    assert_eq!(calls[1], "send-keys -t %4 C-x C-s");
}

#[test]
fn what_claude_would_obey_is_not_sent() {
    for text in ["/model x", " /etc/hosts を見て", "\n!rm -rf x", "!ls", ":q", " EXIT ", "quit", "", "a\x1b[201~b", "a\rb"] {
        let f = fake();
        assert!(tell(&f, text).is_err(), "{text:?}");
        assert!(touched(&f).is_empty(), "{text:?}");
    }
    for text in ["1/2 です", "exit を直して", "見て !important", "！注意"] {
        assert!(tell(&fake(), text).is_ok(), "{text:?}");
    }
}

#[test]
fn nothing_is_pasted_where_it_does_not_belong() {
    let screens = [
        (drawn("書きかけ\x1b[7m \x1b[0m"), "書きかけ"),
        (drawn("\x1b[7mm\x1b[0my draft"), "書きかけ"), // the cursor went back to its beginning
        (format!("{RULE}\n! ls\n\n{RULE}\n"), "入力欄が出ていません"),
        ("$ \n\n\n\n".to_string(), "入力欄が出ていません"), // a shell
        (format!("{RULE}\nDo you want to proceed?\n❯ 1. Yes\n  2. No\n"), "入力欄が出ていません"),
    ];
    for (screen, reason) in screens {
        let f = fake();
        *f.screen.borrow_mut() = screen.clone();
        *f.head.borrow_mut() = "/dev/pts/3 0 1".into();
        if screen.starts_with('●') { *f.head.borrow_mut() = "/dev/pts/3 0 3".into(); }
        assert!(why(tell(&f, "x")).contains(reason), "{screen}");
        assert!(touched(&f).is_empty());
    }
    for head in ["/dev/pts/9 0 3", "/dev/pts/3 1 3", ""] { // another terminal, or scrolled back
        let f = fake();
        *f.head.borrow_mut() = head.into();
        why(tell(&f, "x"));
        assert!(touched(&f).is_empty());
    }
}

#[test]
fn a_suggestion_is_not_a_draft() {
    let f = fake();
    *f.screen.borrow_mut() = drawn("\x1b[2mrun the tests again\x1b[0m\x1b[39m");
    assert!(tell(&f, "x").is_ok());
    assert_eq!(undimmed("\x1b[38;5;2ma\x1b[2mb\x1b[22mc\x1b[38;2;2;2;2md\x1b[2;7me\x1b[mf"), "acdf");
}

#[test]
fn it_is_not_sent_unless_all_of_it_and_nothing_else_is_there() {
    let odd: [fn(&str) -> String; 4] = [|_| drawn(""), |t| drawn(&format!("前の{t}")), |_| "Do you want to proceed?\n❯ 1. Yes\n\n\n".into(), |_| drawn("[Pasted text #1 +7 lines]")];
    for after in odd {
        let f = Fake { after: Box::new(after), ..fake() };
        assert!(why(tell(&f, "こんにちは")).contains("入力欄に残っている"));
        assert_eq!(touched(&f).len(), 1); // no key
    }
}

#[test]
fn it_is_not_sent_when_the_work_began_meanwhile() {
    let f = fake();
    let asked = Cell::new(0);
    let rests = || { asked.set(asked.get() + 1); asked.get() < 2 };
    why(say(&place(), &f, "x", &rests, &|| true, &|| Ok(())));
    assert_eq!(touched(&f).len(), 1);
    let f = fake();
    why(say(&place(), &f, "x", &|| false, &|| true, &|| panic!("too late")));
    why(say(&place(), &f, "x", &|| true, &|| true, &|| Err(refused("止めた"))));
    assert!(touched(&f).is_empty());
}

#[test]
fn without_a_sign_of_it_nobody_knows() {
    let f = fake();
    assert_eq!(say(&place(), &f, "x", &|| true, &|| false, &|| Ok(())).unwrap().outcome, "unknown");
}

#[test]
fn long_texts_are_known_by_their_note() {
    assert!(shows("[Pasted text #12 +3 lines]", "a\nb\nc\nd"));
    assert!(shows("[Pasted text #1]", "長い"));
    assert!(!shows("[Pasted text #1 +2 lines]", "a\nb\nc\nd"));
    assert!(!shows("[Pasted text #1] x", "長い"));
    assert!(shows("a b\nc", "a  b c") && shows("👨 é", "👨\u{200d}👩 é") && !shows("", "👨"));
    let screen = format!("{RULE}\n❯\u{a0}a1\n  b1\x1b[7m \x1b[0m\n{RULE}\n");
    assert_eq!(typed(&screen, 2).unwrap(), "a1\nb1");
}

#[test]
fn the_pane_is_found_only_while_claude_is_in_front() {
    let proc = std::env::temp_dir().join(format!("mcp-proc-{}", crate::attention::random_hex(8)));
    std::fs::create_dir_all(proc.join("77")).unwrap();
    let stat = |group: u32, front: u32, tty: u32| {
        let more = "0 ".repeat(13);
        std::fs::write(proc.join("77/stat"), format!("77 (cl) (x) S 5 {group} 5 {tty} {front} {more}4242 0\n")).unwrap();
    };
    let env = |s: &str| std::fs::write(proc.join("77/environ"), s.replace(' ', "\0")).unwrap();
    let session = json!({"pid": 77, "kind": "interactive", "entrypoint": "cli", "version": "2.1.353", "procStart": "4242"});
    let with = |k: &str, v: Value| { let mut s = session.clone(); s[k] = v; s };
    stat(9, 9, 34819);
    env("A=1 TMUX=/tmp/tmux-1/default,12,0 TMUX_PANE=%4");
    assert_eq!(pane(&session, &proc), Some(place()));
    for (k, v) in [("version", json!("2.1.274")), ("version", json!("1.9.999")), ("procStart", json!("1")), ("pid", json!(78)), ("kind", json!("bg")), ("entrypoint", json!("sdk-cli"))] {
        assert_eq!(pane(&with(k, v.clone()), &proc), None, "{k} {v}");
    }
    assert!(pane(&with("version", json!("2.2.0")), &proc).is_some());
    stat(9, 10, 34819); // put aside with Ctrl+Z, or an editor is open
    assert_eq!(pane(&session, &proc), None);
    stat(9, 9, 34819);
    let stopped = std::fs::read_to_string(proc.join("77/stat")).unwrap().replace(") S ", ") T ");
    std::fs::write(proc.join("77/stat"), stopped).unwrap();
    assert_eq!(pane(&session, &proc), None);
    stat(9, 9, 1025); // not in a terminal of tmux
    assert_eq!(pane(&session, &proc), None);
    stat(9, 9, 34819);
    for e in ["A=1", "TMUX=/tmp/s,1,0", "TMUX=rel,1,0 TMUX_PANE=%4", "TMUX=/tmp/s,1,0 TMUX_PANE=%4;x", "XTMUX=/tmp/s,1,0 TMUX_PANE=%4"] {
        env(e);
        assert_eq!(pane(&session, &proc), None, "{e}");
    }
    std::fs::remove_dir_all(&proc).unwrap();
}

#[test]
fn changed_keys_are_not_trusted() {
    let file = std::env::temp_dir().join(format!("mcp-keys-{}.json", crate::attention::random_hex(8)));
    assert!(keys_are_known(&file));
    for (s, fine) in [(r#"{"ctrl+e": "x"}"#, true), (r#"{"Ctrl+X ctrl+s": null}"#, false), (r#"{"control+s": "confirm:yes"}"#, false), (r#"{"ctrl+x": "chat:cancel"}"#, false)] {
        std::fs::write(&file, s).unwrap();
        assert_eq!(keys_are_known(&file), fine, "{s}");
    }
    std::fs::remove_file(&file).unwrap();
}

#[test]
fn some_commands_can_be_given() {
    for (text, order) in [("/clear", Order::Clear), (" /new ", Order::Clear), ("/quit", Order::Quit), ("/exit", Order::Quit), ("/resume 0199-a", Order::Resume("0199-a")),
        ("/compact", Order::Other), ("/compact 試験の結果は残す", Order::Other), ("/rename 名前", Order::Other), ("/plan", Order::Other), ("/init", Order::Other)] {
        assert_eq!(command(text), Some(order), "{text}");
        let f = fake();
        assert_eq!(tell(&f, text).unwrap().outcome, "submitted", "{text}");
        assert_eq!(touched(&f).len(), 2);
    }
    for text in ["/resume", "/resume a b", "/resume ../x", "/rename", "/model opus", "/usage", "/clear all", "/clear\nx", "/compact\nx", "/clearx", "/CLEAR", "/permissions", "!ls", "exit", "clear"] {
        assert_eq!(command(text), None, "{text}");
    }
}

#[test]
fn a_command_must_be_there_to_the_letter() {
    for other in ["clear", "/clear x", "x /clear", "/new"] {
        let f = Fake { after: Box::new(move |_| drawn(other)), ..fake() };
        why(tell(&f, "/clear"));
        assert_eq!(touched(&f).len(), 1, "{other}");
    }
}
