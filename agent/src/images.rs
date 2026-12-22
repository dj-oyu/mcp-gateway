//! Pictures that were sent from another device (docs/spec/07-conversation.md §6). Codex is only given
//! their path, and reads them itself, maybe much later. So they stay here for a while.

use crate::attention::{random_hex, write_private};
use crate::codex::from_base64;
use crate::hook::door_file;
use crate::talk::Problem;
use std::path::{Path, PathBuf};
use std::time::Duration;

/// As many of this size as fit into one answer of the server (http1.rs).
const MAX: usize = 700 << 10;
const MANY: usize = 4;
const KEEP: Duration = Duration::from_secs(30 * 24 * 60 * 60);

pub fn folder() -> PathBuf {
    door_file().with_file_name("images")
}

/// Writes them down under names of its own, and returns their paths. All of them or none.
pub fn save(dir: &Path, images: &[String]) -> Result<Vec<String>, Problem> {
    let refuse = |why: &str| Problem::Refused(format!("{why}。何も送っていません"));
    if images.len() > MANY {
        return Err(refuse("画像が多すぎます"));
    }
    let mut bodies = Vec::new();
    for i in images {
        if i.len() > MAX.div_ceil(3) * 4 {
            return Err(refuse("画像が大きすぎます"));
        }
        // The page draws every picture anew, always as JPEG.
        bodies.push(from_base64(i).filter(|b| b.starts_with(&[0xFF, 0xD8, 0xFF])).ok_or_else(|| refuse("画像の形式が正しくありません"))?);
    }
    if bodies.is_empty() {
        return Ok(Vec::new());
    }
    let mut made = std::fs::DirBuilder::new();
    made.recursive(true);
    #[cfg(unix)]
    std::os::unix::fs::DirBuilderExt::mode(&mut made, 0o700);
    made.create(dir).map_err(|e| refuse(&format!("{} を作れません（{e}）", dir.display())))?;
    let mut paths = Vec::new();
    for b in bodies {
        let file = dir.join(format!("{}.jpg", random_hex(16)));
        let written = write_private(&file, &b).map_err(|e| e.to_string());
        match written.and_then(|()| file.to_str().map(String::from).ok_or_else(|| "読めない文字が場所の名前にあります".to_string())) {
            Ok(p) => paths.push(p),
            Err(e) => {
                let _ = std::fs::remove_file(&file);
                remove(&paths);
                return Err(refuse(&format!("画像を保存できません（{e}）")));
            }
        }
    }
    Ok(paths)
}

/// For pictures that no message carried after all.
pub fn remove(paths: &[String]) {
    for p in paths {
        let _ = std::fs::remove_file(p);
    }
}

/// Removes what is old. Only files that look like those written here.
pub fn sweep(dir: &Path) {
    let ours = |p: &Path| {
        let name = p.file_stem().and_then(|s| s.to_str()).unwrap_or_default();
        name.len() == 32 && name.bytes().all(|b| b.is_ascii_hexdigit()) && p.extension().is_some_and(|x| x == "jpg" || x == "tmp")
    };
    for e in std::fs::read_dir(dir).into_iter().flatten().flatten() {
        let old = e.metadata().is_ok_and(|m| m.is_file() && m.modified().is_ok_and(|t| t.elapsed().is_ok_and(|a| a > KEEP)));
        if old && ours(&e.path()) {
            let _ = std::fs::remove_file(e.path());
        }
    }
}

#[cfg(test)]
#[path = "images_tests.rs"]
mod tests;
