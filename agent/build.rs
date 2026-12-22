//! Names the program after its source, so that mcp-talk can say which machines run another one:
//! `<when it was built>-<hash of the source>`. The hash is the same on every platform.

use std::path::{Path, PathBuf};
use std::time::{SystemTime, UNIX_EPOCH};

fn files(dir: &Path, out: &mut Vec<PathBuf>) {
    for e in std::fs::read_dir(dir).expect("source folder").flatten() {
        let p = e.path();
        if p.is_dir() {
            files(&p, out);
        } else if !p.to_string_lossy().ends_with("_tests.rs") {
            out.push(p);
        }
    }
}

fn main() {
    let mut all: Vec<PathBuf> = ["build.rs", "Cargo.toml", "Cargo.lock"].iter().map(PathBuf::from).collect();
    for dir in ["src", "clients"] {
        println!("cargo:rerun-if-changed={dir}");
        files(Path::new(dir), &mut all);
    }
    let mut named: Vec<(String, PathBuf)> = all.into_iter().map(|p| (p.to_string_lossy().replace('\\', "/"), p)).collect();
    named.sort();
    let mut hash = 0xcbf2_9ce4_8422_2325_u64; // FNV-1a
    for (name, path) in named {
        println!("cargo:rerun-if-changed={name}");
        let body = std::fs::read(path).expect("source file");
        // Git may have changed the ends of the lines.
        for b in name.bytes().chain([0]).chain(body.into_iter().filter(|b| *b != b'\r')).chain([0]) {
            hash = (hash ^ u64::from(b)).wrapping_mul(0x0100_0000_01b3);
        }
    }
    let now = SystemTime::now().duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs());
    println!("cargo:rustc-env=AGENT_BUILD={now}-{hash:016x}");
}
