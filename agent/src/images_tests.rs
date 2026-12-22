use super::*;
use std::fs::{File, FileTimes};
use std::time::SystemTime;

const JPEG: &str = "/9j/4AAQ"; // FF D8 FF E0 00 10

fn fresh(name: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(format!("images-{name}-{}", std::process::id()));
    let _ = std::fs::remove_dir_all(&dir);
    dir
}

fn count(dir: &Path) -> usize {
    std::fs::read_dir(dir).map_or(0, Iterator::count)
}

#[test]
fn pictures_are_kept_under_names_of_this_machine() {
    let dir = fresh("save");
    let paths = save(&dir, &[JPEG.to_string(), JPEG.to_string()]).unwrap();
    assert!(paths.len() == 2 && paths[0] != paths[1] && count(&dir) == 2);
    for p in &paths {
        assert!(Path::new(p).is_absolute() && Path::new(p).parent() == Some(&dir), "{p}");
        assert_eq!(std::fs::read(p).unwrap(), [0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10]);
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            assert_eq!(std::fs::metadata(p).unwrap().permissions().mode() & 0o777, 0o600);
            assert_eq!(std::fs::metadata(&dir).unwrap().permissions().mode() & 0o777, 0o700);
        }
    }
    remove(&paths);
    assert_eq!(count(&dir), 0);
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn nothing_is_written_unless_all_of_them_are_fine() {
    let dir = fresh("bad");
    let largest = format!("/9j/{}", "A".repeat(MAX.div_ceil(3) * 4 - 4));
    for (what, images) in [
        ("PNG", vec![JPEG, "iVBORw0KGgo="]),
        ("script", vec!["PHN2Zz4="]),
        ("not base64", vec![JPEG, "/9j/*"]),
        ("empty", vec![""]),
        ("too many", vec![JPEG; MANY + 1]),
        ("too large", vec![&format!("{largest}AAAA")]),
    ] {
        let images: Vec<String> = images.into_iter().map(String::from).collect();
        assert!(matches!(save(&dir, &images), Err(Problem::Refused(_))) && !dir.exists(), "{what}");
    }
    assert!(save(&dir, &[]).unwrap().is_empty() && !dir.exists());
    assert_eq!(save(&dir, &vec![largest.clone(); MANY]).unwrap().len(), MANY);
    assert!(largest.len() * MANY + (32 << 10) * 6 < crate::http1::MAX_BODY_BYTES, "the largest message still arrives");
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn only_old_pictures_are_swept() {
    let dir = fresh("sweep");
    let paths = save(&dir, &[JPEG.to_string(), JPEG.to_string()]).unwrap();
    let age = |p: &Path, days: u64| {
        let t = SystemTime::now() - Duration::from_secs(days * 24 * 60 * 60);
        File::options().write(true).open(p).unwrap().set_times(FileTimes::new().set_modified(t)).unwrap();
    };
    let (other, name) = (dir.join("holiday.jpg"), format!("{}.txt", "a".repeat(32)));
    for p in [&other, &dir.join(&name)] {
        std::fs::write(p, b"x").unwrap();
        age(p, 99);
    }
    age(Path::new(&paths[0]), 31);
    age(Path::new(&paths[1]), 29);
    sweep(&dir);
    assert!(!Path::new(&paths[0]).exists() && Path::new(&paths[1]).exists() && other.exists() && dir.join(&name).exists());
    sweep(&dir.join("missing"));
    let _ = std::fs::remove_dir_all(&dir);
}
