//! Claude Code that runs in tmux on this machine (docs/spec/07-conversation.md §3.1). A message is
//! pasted into its input and sent with a key that means nothing where a permission is asked.
//! Enter is never pressed: it would grant one that appears at that moment.

use crate::codex::{plain, sendable};
use crate::talk::{Problem, Sent};
use serde_json::Value;
use std::io::Write;
use std::path::Path;
use std::process::{Command, Stdio};
use std::thread::sleep;
use std::time::{Duration, Instant};

/// "Send now" of Claude Code. It exists since this version.
const SEND: [&str; 2] = ["C-x", "C-s"];
const SINCE: [u32; 3] = [2, 1, 275];
const STEP: Duration = Duration::from_millis(50);
const SHOWN: Duration = Duration::from_secs(3);
const TAKEN: Duration = Duration::from_secs(8);

/// The screen of one program.
#[derive(Clone, Debug, PartialEq)]
pub struct Pane {
    socket: String,
    id: String,
    tty: String,
}

fn refused(why: &str) -> Problem {
    Problem::Refused(why.to_string())
}

/// Where the program of an open conversation can be seen, if that is tmux and it is in front there.
pub fn pane(session: &Value, proc: &Path) -> Option<Pane> {
    if session["kind"] != "interactive" || session["entrypoint"] != "cli" || !recent(session["version"].as_str()?) {
        return None;
    }
    let dir = proc.join(session["pid"].as_u64()?.to_string());
    let stat = std::fs::read_to_string(dir.join("stat")).ok()?;
    // After the name, which can hold anything: state ppid pgrp session tty tpgid … start time.
    let rest: Vec<&str> = stat.rsplit_once(')')?.1.split_whitespace().collect();
    let (group, front, start) = (rest.get(2)?, rest.get(5)?, rest.get(19)?);
    if rest[0].eq_ignore_ascii_case("T") || group != front || session["procStart"].as_str().is_some_and(|s| s != *start) {
        return None;
    }
    let tty: u32 = rest.get(4)?.parse().ok()?;
    let (major, minor) = (tty >> 8 & 0xfff, tty & 0xff | tty >> 12 & 0xfff00);
    if !(136..144).contains(&major) {
        return None;
    }
    let env = std::fs::read(dir.join("environ")).ok()?;
    let var = |name: &str| env.split(|b| *b == 0).find_map(|v| std::str::from_utf8(v).ok()?.strip_prefix(name)?.strip_prefix('='));
    let socket = var("TMUX")?.split(',').next().filter(|s| s.starts_with('/'))?;
    let id = var("TMUX_PANE").filter(|p| p.strip_prefix('%').is_some_and(|n| !n.is_empty() && n.bytes().all(|b| b.is_ascii_digit())))?;
    Some(Pane { socket: socket.to_string(), id: id.to_string(), tty: format!("/dev/pts/{}", (major - 136) * 256 + minor) })
}

fn recent(version: &str) -> bool {
    let mut parts = version.split(|c: char| !c.is_ascii_digit()).map(|p| p.parse::<u32>().unwrap_or(0));
    [(); 3].map(|_| parts.next().unwrap_or(0)) >= SINCE
}

/// The keys must mean what they mean by default.
pub fn keys_are_known(bindings: &Path) -> bool {
    match std::fs::read_to_string(bindings) {
        Ok(s) => {
            let s = s.to_lowercase().replace("control", "ctrl");
            !s.contains("ctrl+x") && !s.contains("ctrl+s")
        }
        Err(e) => e.kind() == std::io::ErrorKind::NotFound,
    }
}

/// Text that Claude Code would obey instead of handing it to the AI.
fn is_command(text: &str) -> bool {
    let t = text.trim();
    t.starts_with(['/', '!']) || ["exit", "quit", ":q", ":q!", ":wq", ":wq!"].iter().any(|w| t.eq_ignore_ascii_case(w))
}

/// What can be asked of Claude Code itself.
#[derive(Debug, PartialEq)]
pub enum Order<'a> {
    /// Another, empty conversation takes the place of this one.
    Clear,
    /// The one with this ID does.
    Resume(&'a str),
    Quit,
    /// The conversation goes on.
    Other,
}

/// Only commands that end by themselves: many others open a menu, which nobody could close from
/// elsewhere. Names of one's own, such as skills, cannot be told from those.
pub fn command(text: &str) -> Option<Order<'_>> {
    let text = text.trim();
    if text.contains('\n') {
        return None;
    }
    let (name, about) = text.split_once(char::is_whitespace).map_or((text, ""), |(n, a)| (n, a.trim()));
    match (name, about.is_empty()) {
        ("/clear" | "/new", true) => Some(Order::Clear),
        ("/quit" | "/exit", true) => Some(Order::Quit),
        ("/resume", false) if plain(about).is_ok() => Some(Order::Resume(about)),
        ("/compact", _) | ("/rename", false) | ("/plan" | "/init", true) => Some(Order::Other),
        _ => None,
    }
}

pub trait Tmux {
    fn call(&self, args: &[&str], input: &str) -> std::io::Result<String>;
}

impl Tmux for Pane {
    fn call(&self, args: &[&str], input: &str) -> std::io::Result<String> {
        let mut child = Command::new("tmux").args(["-S", &self.socket]).args(args)
            .stdin(Stdio::piped()).stdout(Stdio::piped()).stderr(Stdio::null()).spawn()?;
        child.stdin.take().expect("piped").write_all(input.as_bytes())?;
        let out = child.wait_with_output()?;
        if out.status.success() { Ok(String::from_utf8_lossy(&out.stdout).into_owned()) } else { Err(std::io::Error::other("tmux failed")) }
    }
}

/// What stands in the input. `None`: there is none to see, or it is not a plain one.
fn typed(screen: &str, cursor: usize) -> Option<String> {
    let lines: Vec<String> = screen.lines().map(undimmed).collect();
    let edge = |l: &&String| l.starts_with("──");
    let top = lines.get(..=cursor)?.iter().rposition(|l| edge(&l))?;
    let end = cursor + lines.get(cursor..)?.iter().position(|l| edge(&l))?;
    let mut inside = lines.get(top + 1..end)?.iter();
    let first = inside.next()?.strip_prefix('❯')?.trim();
    Some(inside.fold(first.to_string(), |all, l| all + "\n" + l.trim()).trim().to_string())
}

/// Without colors, and without what is written faintly: that is a suggestion, not text.
fn undimmed(line: &str) -> String {
    let (mut out, mut dim, mut chars) = (String::new(), false, line.chars());
    while let Some(c) = chars.next() {
        if c != '\x1b' {
            if !dim {
                out.push(c);
            }
            continue;
        }
        match chars.next() {
            Some('[') => {
                let codes: String = chars.by_ref().take_while(|c| !c.is_ascii_alphabetic()).collect();
                let mut codes = codes.split(';');
                while let Some(code) = codes.next() {
                    match code {
                        "2" => dim = true,
                        "" | "0" | "22" => dim = false,
                        // A color, whose numbers mean something else.
                        "38" | "48" | "58" => {
                            let parts = if codes.next() == Some("5") { 1 } else { 3 };
                            codes.by_ref().take(parts).for_each(drop);
                        }
                        _ => {}
                    }
                }
            }
            Some(']') => while chars.next().is_some_and(|c| c != '\x07' && c != '\\') {},
            _ => {}
        }
    }
    out
}

/// Long texts are shown as a note about them. Spaces and signs may look different on a screen.
fn shows(input: &str, text: &str) -> bool {
    if let Some(note) = input.strip_prefix("[Pasted text #").and_then(|n| n.strip_suffix(']')) {
        let lines = text.matches('\n').count();
        let (number, more) = note.split_once(" +").unwrap_or((note, "0 lines"));
        return number.bytes().all(|b| b.is_ascii_digit()) && more.split(' ').next() == Some(lines.to_string().as_str());
    }
    let letters = |s: &str| s.chars().filter(|c| c.is_alphanumeric()).collect::<String>();
    !input.is_empty() && letters(input) == letters(text)
}

/// A command must be there to the letter.
fn is_exactly(input: &str, text: &str) -> bool {
    let bare = |s: &str| s.split_whitespace().collect::<String>();
    bare(input) == bare(text)
}

/// Sends one message, at most once. `rests` tells whether the conversation still is at rest in this
/// pane, and `taken` whether it arrived: the record went on, or a command did what it does.
pub fn say(pane: &Pane, tmux: &dyn Tmux, text: &str, rests: &dyn Fn() -> bool, taken: &dyn Fn() -> bool, go: &dyn Fn() -> Result<(), Problem>) -> Result<Sent, Problem> {
    sendable(text)?;
    let text = text.trim();
    let order = command(text).is_some();
    if is_command(text) && !order {
        return Err(refused("この命令は、ここからは送れません。使えるのは /clear、/compact、/resume 会話の ID、/rename 名前、/plan、/init、/quit です。文章なら、「/」や「!」の前に言葉を足してください"));
    }
    let look = || -> Result<Option<String>, Problem> {
        let seen = tmux.call(&["display-message", "-p", "-t", &pane.id, "#{pane_tty} #{pane_in_mode} #{cursor_y}", ";", "capture-pane", "-p", "-e", "-t", &pane.id], "")
            .map_err(|_| refused("その機器の tmux の画面を読めません"))?;
        let (head, screen) = seen.split_once('\n').unwrap_or_default();
        let head: Vec<&str> = head.split(' ').collect();
        Ok(match head[..] {
            [tty, "0", y] if tty == pane.tty => y.parse().ok().and_then(|y| typed(screen, y)),
            _ => None,
        })
    };
    match look()? {
        None => return Err(refused("その機器の画面に、Claude Code の入力欄が出ていません。画面を元に戻してから送ってください")),
        Some(t) if !t.is_empty() => return Err(refused("その機器の入力欄に、書きかけの文章があります")),
        Some(_) => {}
    }
    let wait = |most: Duration, done: &dyn Fn() -> Result<bool, Problem>| -> Result<bool, Problem> {
        let start = Instant::now();
        loop {
            if done()? { return Ok(true) }
            if start.elapsed() > most { return Ok(false) }
            sleep(STEP);
        }
    };
    if !rests() {
        return Err(refused("会話の状態が変わりました。続きを読んでから送り直してください"));
    }
    go()?;
    let left = || refused("文章が入力欄に正しく入ったことを確かめられず、送りませんでした。入力欄に残っているかもしれません。その機器の画面で確かめてください");
    let name = "mcp-node-agent";
    tmux.call(&["load-buffer", "-b", name, "-", ";", "paste-buffer", "-p", "-r", "-d", "-b", name, "-t", &pane.id], text).map_err(|_| left())?;
    let there = || Ok(look()?.is_some_and(|t| if order { is_exactly(&t, text) } else { shows(&t, text) }));
    if !wait(SHOWN, &there).map_err(|_| left())? || !rests() {
        return Err(left());
    }
    let unknown = || Sent::unknown("送信のキーは押しましたが、会話が始まったことを確かめられません。その機器の画面で確かめてください".to_string());
    // From here on nothing says that it was not sent.
    if tmux.call(&["send-keys", "-t", &pane.id, SEND[0], SEND[1]], "").is_err() {
        return Ok(unknown());
    }
    let taken = wait(TAKEN, &|| Ok(taken() && !there().unwrap_or(false))).unwrap_or(false);
    Ok(if taken { Sent::done() } else { unknown() })
}

#[cfg(test)]
#[path = "terminal_tests.rs"]
mod tests;
