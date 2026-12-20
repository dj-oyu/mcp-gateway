//! Conversations in the form shared by all apps (docs/spec/07-conversation.md §5), and
//! `mcp-node-agent talk`, which shows on this machine what could be read from elsewhere.

use crate::codex::Codex;
use crate::hook::home_dir;
use crate::talk_link;
use serde::{Deserialize, Serialize};

#[derive(Debug)]
pub enum Problem {
    /// The app does not run, or went away. Worth trying again.
    Offline(String),
    /// This version of the app does not speak the protocol. Only a new version helps.
    Unsupported(String),
    /// This one request cannot be answered.
    Refused(String),
}

#[derive(Serialize)]
pub struct Page<T> {
    pub items: Vec<T>,
    /// Asks for what is older.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub next: Option<String>,
    /// How the conversation is now. Only with the newest entries.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub conversation: Option<Conversation>,
    /// Messages that wait for their turn. Only with the newest entries.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub waiting: Vec<Waiting>,
}

/// A message that the app takes up by itself when the conversation is open there and at rest.
#[derive(Serialize, Debug, PartialEq)]
pub struct Waiting {
    pub id: String,
    pub text: String,
    /// Sent from another device. Only those can be taken back from there.
    pub web: bool,
}

#[derive(Debug, PartialEq)]
pub struct Image {
    pub kind: &'static str,
    pub body: Vec<u8>,
}

#[derive(Serialize)]
pub struct Conversation {
    pub client: &'static str,
    pub id: String,
    pub name: String,
    pub folder: String,
    /// "idle" | "active" | "blocked" (waits for a permission or an answer) | "closed"
    pub state: &'static str,
    pub can_reply: bool,
    /// Not open where it could be answered directly, but a message may wait for its turn.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub can_queue: bool,
    /// Blocked by a question, which can be answered from elsewhere. Permissions cannot.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub question: bool,
    /// Where it can be answered instead, in a page of the app's own.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub url: String,
    pub updated_at: i64,
}

/// What the AI wants to hear.
#[derive(Serialize, Debug, PartialEq)]
pub struct Question {
    pub id: String,
    pub turn: String,
    /// The work stands still until all parts are answered. Else it goes on, and any part will do.
    pub waits: bool,
    pub parts: Vec<Part>,
}

#[derive(Serialize, Debug, PartialEq)]
pub struct Part {
    pub id: String,
    pub title: String,
    pub text: String,
    pub choices: Vec<Choice>,
    /// Words of one's own are welcome too.
    pub free: bool,
    /// Asks for something like a password, which must not travel through here.
    pub secret: bool,
}

#[derive(Serialize, Debug, PartialEq)]
pub struct Choice {
    pub label: String,
    pub about: String,
}

/// For one part: one of its choices, or a note.
#[derive(Deserialize, Default, Debug)]
#[serde(default)]
pub struct Answer {
    pub id: String,
    pub choice: String,
    pub note: String,
}

/// What came of a message. After an error instead, nothing was sent.
#[derive(Serialize, Debug, PartialEq)]
pub struct Sent {
    /// "submitted" | "unknown"
    pub outcome: &'static str,
    pub why: String,
}

/// How far the app goes by itself. Decided at the terminal, and only shown elsewhere.
#[derive(Serialize, Debug, PartialEq)]
pub struct Rules {
    /// Where it may write: "all" | "folder" | "read" (nowhere) | "other"
    pub access: &'static str,
    pub network: bool,
    /// When it asks first: "always" | "request" (to go beyond) | "never" | "other"
    pub ask: &'static str,
    /// Else another AI answers.
    pub asks_human: bool,
}

#[derive(Serialize, Default)]
pub struct Entry {
    pub id: String,
    pub turn: String,
    /// "user" | "assistant" | "command" | "file_change" | "tool" | "notice"
    pub kind: &'static str,
    /// Milliseconds.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub at: Option<i64>,
    pub text: String,
    /// Output, diff or arguments.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub detail: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub status: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub exit: Option<i64>,
    /// How many pictures belong to it. They are asked for by number, never by path.
    #[serde(skip_serializing_if = "is_zero")]
    pub images: usize,
    /// Something in the middle was left out.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub cut: bool,
    /// Holds a question, or the answer to one.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub asks: bool,
    /// Sent from another device, not typed at the terminal.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub web: bool,
}

fn is_zero(n: &usize) -> bool {
    *n == 0
}

/// Keeps both ends, where commands say what they do and how they ended.
pub fn shorten(s: &str, max: usize) -> (String, bool) {
    if s.len() <= max {
        return (s.to_string(), false);
    }
    let head = (0..=max / 2).rev().find(|i| s.is_char_boundary(*i)).unwrap_or(0);
    let tail = (s.len() - max / 2..=s.len()).find(|i| s.is_char_boundary(*i)).unwrap_or(s.len());
    (format!("{}\n…（{} バイト省略）…\n{}", &s[..head], tail - head, &s[tail..]), true)
}

pub fn run(args: &[String]) -> i32 {
    let arg = |i: usize| args.get(i).map(String::as_str);
    let switched = match (arg(0), arg(1), arg(2)) {
        (Some("enable"), Some(server), Some(code)) => Some(talk_link::enable(server, code)),
        (Some("disable"), None, _) => Some(talk_link::disable()),
        (Some("status"), None, _) => Some(Ok(talk_link::status())),
        _ => None,
    };
    match switched {
        Some(Ok(text)) => {
            println!("{text}");
            return 0;
        }
        Some(Err(why)) => {
            eprintln!("{why}");
            return 1;
        }
        None => {}
    }
    let answer = match (arg(0), arg(1)) {
        (Some("list"), cursor) => Codex::connect()
            .and_then(|mut c| c.conversations(cursor, &home_dir()))
            .map(|p| serde_json::to_string_pretty(&p)),
        (Some("show"), Some(id)) => Codex::connect()
            .and_then(|mut c| c.history(id, arg(2), None, &home_dir()))
            .map(|p| serde_json::to_string_pretty(&p)),
        _ => Err(Problem::Refused("usage: mcp-node-agent talk enable <server> <code> | disable | status | list [next] | show <id> [next]".to_string())),
    };
    match answer {
        Ok(Ok(json)) => {
            println!("{json}");
            0
        }
        Ok(Err(e)) => {
            eprintln!("{e}");
            1
        }
        Err(Problem::Offline(why)) => {
            eprintln!("Codex につながりません: {why}");
            1
        }
        Err(Problem::Unsupported(why)) => {
            eprintln!("この版の Codex には対応していません: {why}");
            1
        }
        Err(Problem::Refused(why)) => {
            eprintln!("{why}");
            1
        }
    }
}
