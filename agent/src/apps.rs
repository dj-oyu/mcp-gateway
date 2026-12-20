//! `mcp-node-agent hooks install|remove`: registers the `hook` subcommand in the settings of the
//! AI apps on this machine. Everything else in those files stays, in its order.

use crate::hook::home_dir;
use serde::de::{self, Deserialize, Deserializer, MapAccess, SeqAccess, Visitor};
use serde::ser::{Serialize, SerializeMap, Serializer};
use serde_json::Value;
use std::fs;
use std::io::{self, Write};
use std::path::{Path, PathBuf};

struct App {
    client: &'static str,
    title: &'static str,
    events: &'static [&'static str],
}

const APPS: &[App] = &[
    App {
        client: "claude-code",
        title: "Claude Code",
        events: &[
            "UserPromptSubmit", "PermissionRequest", "Notification", "PostToolUse", "PostToolUseFailure",
            "PostToolBatch", "SubagentStop", "Stop", "StopFailure", "Interrupt", "SessionEnd",
        ],
    },
    App {
        client: "codex",
        title: "Codex",
        events: &[
            "UserPromptSubmit", "PermissionRequest", "PreToolUse", "PostToolUse", "PreModelRequest", "SubagentStop",
            "Stop", "Interrupt", "SessionEnd",
        ],
    },
    App { client: "antigravity", title: "Antigravity", events: &["PreInvocation", "Stop"] },
];

/// JSON that keeps the order of its keys, which `serde_json::Value` does not.
#[derive(Debug, Clone, PartialEq)]
enum Json {
    One(Value), // anything but a list or an object
    List(Vec<Json>),
    Object(Vec<(String, Json)>),
}

impl<'de> Deserialize<'de> for Json {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = Json;
            fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
                f.write_str("JSON")
            }
            fn visit_unit<E: de::Error>(self) -> Result<Json, E> {
                Ok(Json::One(Value::Null))
            }
            fn visit_bool<E: de::Error>(self, v: bool) -> Result<Json, E> {
                Ok(Json::One(v.into()))
            }
            fn visit_i64<E: de::Error>(self, v: i64) -> Result<Json, E> {
                Ok(Json::One(v.into()))
            }
            fn visit_u64<E: de::Error>(self, v: u64) -> Result<Json, E> {
                Ok(Json::One(v.into()))
            }
            fn visit_f64<E: de::Error>(self, v: f64) -> Result<Json, E> {
                Ok(Json::One(v.into()))
            }
            fn visit_str<E: de::Error>(self, v: &str) -> Result<Json, E> {
                Ok(Json::One(v.into()))
            }
            fn visit_seq<A: SeqAccess<'de>>(self, mut a: A) -> Result<Json, A::Error> {
                let mut out = Vec::new();
                while let Some(v) = a.next_element()? {
                    out.push(v);
                }
                Ok(Json::List(out))
            }
            fn visit_map<A: MapAccess<'de>>(self, mut a: A) -> Result<Json, A::Error> {
                let mut out = Vec::new();
                while let Some(kv) = a.next_entry()? {
                    out.push(kv);
                }
                Ok(Json::Object(out))
            }
        }
        d.deserialize_any(V)
    }
}

impl Serialize for Json {
    fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        match self {
            Json::One(v) => v.serialize(s),
            Json::List(v) => v.serialize(s),
            Json::Object(v) => {
                let mut m = s.serialize_map(Some(v.len()))?;
                for (k, v) in v {
                    m.serialize_entry(k, v)?;
                }
                m.end()
            }
        }
    }
}

impl Json {
    fn text(s: impl Into<String>) -> Json {
        Json::One(Value::String(s.into()))
    }

    fn object<const N: usize>(entries: [(&str, Json); N]) -> Json {
        Json::Object(entries.into_iter().map(|(k, v)| (k.to_string(), v)).collect())
    }

    fn get(&self, key: &str) -> Option<&Json> {
        match self {
            Json::Object(o) => o.iter().find(|(k, _)| k == key).map(|(_, v)| v),
            _ => None,
        }
    }

    fn str(&self) -> &str {
        match self {
            Json::One(Value::String(s)) => s,
            _ => "",
        }
    }
}

fn command_line(exe: &str, client: &str) -> String {
    let quote = if exe.contains(char::is_whitespace) { "\"" } else { "" };
    format!("{quote}{exe}{quote} hook --client {client}")
}

fn our_hook(app: &App, event: &str, exe: &str) -> Json {
    let kind = ("type", Json::text("command"));
    // Codex allows its closing events one second. Its approval covers the number, so never change it.
    let seconds = if app.client == "codex" && ["Interrupt", "SessionEnd"].contains(&event) { 1 } else { 5 };
    let timeout = ("timeout", Json::One(seconds.into()));
    if app.client == "claude-code" {
        // Started without a shell, so the path needs no quoting.
        let args = ["hook", "--client", app.client].map(Json::text).to_vec();
        return Json::object([kind, ("command", Json::text(exe)), ("args", Json::List(args)), timeout]);
    }
    Json::object([kind, ("command", Json::text(command_line(exe, app.client))), timeout])
}

/// Codex has no event for a question, only one before every tool. Ours runs for those that ask.
fn matcher(event: &str) -> Option<(&'static str, Json)> {
    (event == "PreToolUse").then(|| ("matcher", Json::text("^(message_user)?request_user_input(_async)?$")))
}

fn is_ours(hook: &Json) -> bool {
    let command = hook.get("command").map_or("", Json::str);
    let by_args = matches!(hook.get("args"), Some(Json::List(a)) if a.first().is_some_and(|f| f.str() == "hook"));
    command.contains("mcp-node-agent") && (by_args || command.contains(" hook --client "))
}

/// Replaces our hook in the groups of one event, or adds or (without `want`) removes it.
fn edit_groups(groups: &mut Vec<Json>, event: &str, mut want: Option<Json>) {
    groups.retain_mut(|group| {
        let ours_only = matches!(group.get("hooks"), Some(Json::List(h)) if !h.is_empty() && h.iter().all(is_ours));
        let right = matcher(event).is_none_or(|(k, v)| group.get(k) == Some(&v));
        let Json::Object(fields) = group else { return true };
        if let Some((key, value)) = matcher(event).filter(|_| ours_only && !right && want.is_some()) {
            fields.retain(|(k, _)| k != key);
            fields.insert(0, (key.to_string(), value));
        }
        let Some((_, Json::List(hooks))) = fields.iter_mut().find(|(k, _)| k == "hooks") else { return true };
        let had = hooks.len();
        hooks.retain_mut(|h| {
            if !is_ours(h) {
                return true;
            }
            // A group shared with hooks of the user keeps its matcher, so ours goes elsewhere.
            match want.take_if(|_| ours_only || right) {
                Some(new) => {
                    *h = new;
                    true
                }
                None => false,
            }
        });
        !hooks.is_empty() || had == 0
    });
    if let Some(hook) = want {
        let fields = matcher(event).into_iter().chain([("hooks", Json::List(vec![hook]))]);
        groups.push(Json::Object(fields.map(|(k, v)| (k.to_string(), v)).collect()));
    }
}

/// The new content of a settings file, or None if nothing changes. Without `exe` it removes our hooks.
fn edit(raw: &str, app: &App, exe: Option<&str>) -> Result<Option<String>, String> {
    let raw = raw.trim_start_matches('\u{feff}');
    let doc: Json = match raw.trim() {
        "" => Json::Object(Vec::new()),
        s => serde_json::from_str(s).map_err(|e| format!("JSON として読めません: {e}"))?,
    };
    let Json::Object(mut top) = doc.clone() else {
        return Err("JSON のオブジェクトではありません".to_string());
    };
    if app.client == "antigravity" {
        let ours = exe.map(|exe| {
            Json::Object(app.events.iter().map(|e| (e.to_string(), Json::List(vec![our_hook(app, e, exe)]))).collect())
        });
        match (top.iter().position(|(k, _)| k == "attention"), ours) {
            (Some(i), Some(new)) => top[i].1 = new,
            (Some(i), None) => drop(top.remove(i)),
            (None, Some(new)) => top.push(("attention".to_string(), new)),
            (None, None) => {}
        }
    } else {
        if !top.iter().any(|(k, _)| k == "hooks") && exe.is_some() {
            top.push(("hooks".to_string(), Json::Object(Vec::new())));
        }
        if let Some(i) = top.iter().position(|(k, _)| k == "hooks") {
            let Json::Object(events) = &mut top[i].1 else {
                return Err("hooks がオブジェクトではありません".to_string());
            };
            if exe.is_some() {
                for e in app.events {
                    if !events.iter().any(|(k, _)| k == e) {
                        events.push((e.to_string(), Json::List(Vec::new())));
                    }
                }
            }
            let mut emptied = Vec::new();
            for (name, groups) in events.iter_mut() {
                let Json::List(groups) = groups else {
                    return Err(format!("hooks.{name} がリストではありません"));
                };
                let had = groups.len();
                edit_groups(groups, name, exe.filter(|_| app.events.contains(&name.as_str())).map(|exe| our_hook(app, name, exe)));
                if groups.is_empty() && had > 0 {
                    emptied.push(name.clone());
                }
            }
            events.retain(|(name, _)| !emptied.contains(name));
            if events.is_empty() && !emptied.is_empty() {
                top.remove(i);
            }
        }
    }
    let new = Json::Object(top);
    if new == doc {
        return Ok(None);
    }
    let indent: String = raw.lines().skip(1).map(|l| l.chars().take_while(|c| *c == ' ' || *c == '\t').collect::<String>())
        .find(|s| !s.is_empty()).unwrap_or_else(|| "  ".to_string());
    let mut out = Vec::new();
    let style = serde_json::ser::PrettyFormatter::with_indent(indent.as_bytes());
    new.serialize(&mut serde_json::Serializer::with_formatter(&mut out, style)).map_err(|e| e.to_string())?;
    out.push(b'\n');
    String::from_utf8(out).map(Some).map_err(|e| e.to_string())
}

struct Places {
    home: PathBuf,
    claude: Option<PathBuf>, // CLAUDE_CONFIG_DIR
    codex: Option<PathBuf>,  // CODEX_HOME
}

#[derive(Debug)]
enum Outcome {
    Written(PathBuf),
    Same(PathBuf),
    Removed(PathBuf),
    NoApp,
    Failed(String),
}

/// The settings file of an app, or None if the app has never run here.
fn settings_file(app: &App, places: &Places) -> Option<PathBuf> {
    let gemini = places.home.join(".gemini");
    let (found, file) = match app.client {
        "claude-code" => {
            let dir = places.claude.clone().unwrap_or_else(|| places.home.join(".claude"));
            (dir.is_dir(), dir.join("settings.json"))
        }
        "codex" => {
            let dir = places.codex.clone().unwrap_or_else(|| places.home.join(".codex"));
            (dir.is_dir(), dir.join("hooks.json"))
        }
        _ => (
            ["antigravity-cli", "antigravity", "antigravity-ide"].iter().any(|d| gemini.join(d).is_dir()),
            gemini.join("config").join("hooks.json"),
        ),
    };
    found.then_some(file)
}

/// Replaces a file in one step. A link to a file elsewhere stays a link.
fn replace(file: &Path, content: &str) -> io::Result<()> {
    let target = fs::canonicalize(file).unwrap_or_else(|_| file.to_path_buf());
    let mut name = target.file_name().unwrap_or_default().to_os_string();
    name.push(format!(".{}.tmp", std::process::id()));
    let tmp = target.with_file_name(name);
    let done = (|| {
        let mut f = fs::File::create(&tmp)?;
        if let Ok(old) = fs::metadata(&target) {
            fs::set_permissions(&tmp, old.permissions())?;
        }
        f.write_all(content.as_bytes())?;
        f.sync_all()?;
        drop(f);
        fs::rename(&tmp, &target)
    })();
    if done.is_err() {
        let _ = fs::remove_file(&tmp);
    }
    done
}

fn apply(app: &App, places: &Places, exe: Option<&str>) -> Outcome {
    let Some(file) = settings_file(app, places) else { return Outcome::NoApp };
    let work = || -> Result<Outcome, String> {
        let at = |e: io::Error| format!("{}: {e}", file.display());
        let before = match fs::read_to_string(&file) {
            Ok(s) => Some(s),
            Err(e) if e.kind() == io::ErrorKind::NotFound => None,
            Err(e) => return Err(at(e)),
        };
        let new = edit(before.as_deref().unwrap_or(""), app, exe).map_err(|e| format!("{}: {e}", file.display()))?;
        let Some(new) = new else { return Ok(Outcome::Same(file.clone())) };
        let mut backup = file.clone().into_os_string();
        backup.push(".before-attention");
        if exe.is_some() && before.is_some() && !Path::new(&backup).exists() {
            fs::copy(&file, &backup).map_err(at)?;
        }
        if new.trim() == "{}" {
            fs::remove_file(&file).map_err(at)?;
        } else {
            fs::create_dir_all(file.parent().unwrap_or(&places.home)).map_err(at)?;
            replace(&file, &new).map_err(at)?;
        }
        Ok(if exe.is_some() { Outcome::Written(file.clone()) } else { Outcome::Removed(file.clone()) })
    };
    work().unwrap_or_else(Outcome::Failed)
}

/// Entry point of the subcommand. Returns the exit code.
pub fn run(args: &[String]) -> i32 {
    let install = match args {
        [a] if a == "install" => true,
        [a] if a == "remove" => false,
        _ => {
            eprintln!("usage: mcp-node-agent hooks install|remove");
            return 2;
        }
    };
    let exe = match std::env::current_exe().map(|p| p.to_string_lossy().into_owned()) {
        Ok(p) => p,
        Err(e) => {
            eprintln!("{e}");
            return 1;
        }
    };
    let dir = |key: &str| std::env::var_os(key).filter(|v| !v.is_empty()).map(PathBuf::from);
    let places = Places { home: PathBuf::from(home_dir()), claude: dir("CLAUDE_CONFIG_DIR"), codex: dir("CODEX_HOME") };
    let mut code = 0;
    for app in APPS {
        let line = match apply(app, &places, install.then_some(exe.as_str())) {
            Outcome::Written(f) if app.client == "codex" => {
                format!("登録しました（Codex で /hooks を開き、承認してください） {}", f.display())
            }
            Outcome::Written(f) => format!("登録しました {}", f.display()),
            Outcome::Same(f) if install => format!("登録済みです {}", f.display()),
            Outcome::Same(_) => "登録されていません".to_string(),
            Outcome::Removed(f) => format!("外しました {}", f.display()),
            Outcome::NoApp => "見つかりません（後から入れたら、もう一度実行してください）".to_string(),
            Outcome::Failed(e) => {
                code = 1;
                format!("変更していません: {e}")
            }
        };
        println!("{}: {line}", app.title);
    }
    code
}

#[cfg(test)]
#[path = "apps_tests.rs"]
mod tests;
