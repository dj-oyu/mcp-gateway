//! Which model worked on a turn of Codex (docs/spec/07-conversation.md §5.6). The app-server only tells
//! the model of the conversation as it is now, so this comes from the record that it names.

use crate::talk::{Entry, Page};
use serde_json::Value;
use std::collections::HashMap;
use std::fs::File;
use std::io::{BufRead, BufReader, Seek, SeekFrom};

#[derive(Default)]
struct Record {
    path: String,
    /// Everything before this was read.
    end: u64,
    turns: HashMap<String, (String, String)>,
}

/// By conversation. A record can have hundreds of megabytes, so only what is new in it is read again.
#[derive(Default)]
pub struct Models(HashMap<String, Record>);

impl Models {
    /// Notes on the entries who wrote them. Without a record they stay as they are.
    pub fn note(&mut self, id: &str, page: &mut Page<Entry>) {
        if let Some(path) = page.record.take() {
            let r = self.0.entry(id.to_string()).or_default();
            if r.path != path {
                *r = Record { path, ..Record::default() };
            }
        }
        let Some(r) = self.0.get_mut(id) else { return };
        let _ = r.follow();
        for e in page.items.iter_mut().filter(|e| e.kind == "assistant") {
            if let Some((model, effort)) = r.turns.get(&e.turn) {
                (e.model, e.effort) = (model.clone(), effort.clone());
            }
        }
    }
}

impl Record {
    fn follow(&mut self) -> std::io::Result<()> {
        let mut file = File::open(&self.path)?;
        let size = file.metadata()?.len();
        if size < self.end {
            (self.end, self.turns) = (0, HashMap::new()); // it was written anew
        }
        file.seek(SeekFrom::Start(self.end))?;
        let mut r = BufReader::with_capacity(1 << 20, file);
        let mut line = Vec::new();
        loop {
            line.clear();
            let n = r.read_until(b'\n', &mut line)?;
            if line.last() != Some(&b'\n') {
                return Ok(()); // the end, or a line that is still written
            }
            self.end += n as u64;
            // Only few lines are of this kind, and it stands at their beginning.
            let kind = br#""type":"turn_context""#;
            if !line[..line.len().min(160)].windows(kind.len()).any(|w| w == kind) {
                continue;
            }
            let Ok(v) = serde_json::from_slice::<Value>(&line) else { continue };
            let text = |k: &str| v["payload"][k].as_str().unwrap_or_default().to_string();
            if !text("turn_id").is_empty() {
                self.turns.insert(text("turn_id"), (text("model"), text("effort")));
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::attention::random_hex;
    use std::io::Write;

    fn page(record: Option<&str>, turns: &[&str]) -> Page<Entry> {
        let entry = |t: &&str| Entry { kind: "assistant", turn: t.to_string(), ..Entry::default() };
        Page { items: turns.iter().map(entry).collect(), next: None, conversation: None, waiting: Vec::new(), record: record.map(String::from) }
    }

    fn context(turn: &str, model: &str, effort: &str) -> String {
        format!("{{\"timestamp\":\"2026-12-21T00:00:00.000Z\",\"ordinal\":1,\"type\":\"turn_context\",\"payload\":{{\"turn_id\":\"{turn}\",\"model\":\"{model}\",\"effort\":\"{effort}\"}}}}\n")
    }

    fn seen(p: &Page<Entry>) -> Vec<String> {
        p.items.iter().map(|e| format!("{} {}", e.model, e.effort)).collect()
    }

    #[test]
    fn each_turn_has_its_own_model_and_new_ones_are_followed() {
        let file = std::env::temp_dir().join(format!("mcp-rollout-{}", random_hex(8)));
        let path = file.to_str().unwrap();
        // Words about a context are not one.
        let quote = format!("{{\"type\":\"response_item\",\"payload\":{{\"text\":\"{}\",\"x\":{}", "a".repeat(200), context("a", "wrong", "wrong"));
        let half = context("c", "new", "low");
        std::fs::write(&file, context("a", "big", "high") + &quote + &context("b", "small", "") + &half[..60]).unwrap();
        let mut m = Models::default();
        let mut p = page(Some(path), &["a", "b", "c", "gone"]);
        p.items.push(Entry { kind: "user", turn: "a".to_string(), ..Entry::default() });
        m.note("x", &mut p);
        assert_eq!(seen(&p), ["big high", "small ", " ", " ", " "]);
        assert!(p.record.is_none(), "the path stays on this machine");
        std::fs::OpenOptions::new().append(true).open(&file).unwrap().write_all(half[60..].as_bytes()).unwrap();
        let mut older = page(None, &["c", "a"]); // older pages do not name the record
        m.note("x", &mut older);
        assert_eq!(seen(&older), ["new low", "big high"]);
        std::fs::write(&file, context("a", "other", "low")).unwrap();
        let mut p = page(None, &["a", "b"]);
        m.note("x", &mut p);
        assert_eq!(seen(&p), ["other low", " "]);
        let _ = std::fs::remove_file(&file);
        let mut p = page(Some("/no/such/file"), &["a"]);
        m.note("y", &mut p);
        assert_eq!(seen(&p), [" "]);
    }
}
