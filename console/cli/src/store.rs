//! The one file with secrets: sign-ins by console, and the credentials for clusters until they end. It has mode 0600 in a
//! directory with mode 0700 and is replaced as a whole, so whoever reads it sees one state or the other.

use std::collections::BTreeMap;
use std::fs::{self, File, OpenOptions, TryLockError};
use std::io::{self, Write};
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant, SystemTime};

use serde::{Deserialize, Serialize};

const NAME: &str = "credentials.json";
/// A write takes milliseconds.
const WAIT_TO_WRITE: Duration = Duration::from_secs(5);
/// How long one copy of the program waits for the request of another. After that it asks the console itself.
const WAIT_FOR_ANSWER: Duration = Duration::from_secs(10);
/// No credential for a cluster lives longer than this, so a later end comes from a clock that was changed.
const LONGEST: i64 = 3600;

/// A value that no message shows.
#[derive(Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(transparent)]
pub struct Secret(String);

impl Secret {
    pub fn new(value: String) -> Self {
        Self(value)
    }

    pub fn expose(&self) -> &str {
        &self.0
    }

    /// Fit for a header. Everything else is not a token.
    pub fn plausible(&self) -> bool {
        (8..=16 * 1024).contains(&self.0.len()) && self.0.bytes().all(|b| b.is_ascii_graphic())
    }
}

impl std::fmt::Debug for Secret {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("[redacted]")
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Login {
    pub token: Secret,
    pub id: String,
    pub name: String,
    pub expires_at: String,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Credential {
    pub token: Secret,
    pub expires_at: String,
    /// When it is no longer given out, by the clock of this machine.
    pub until: i64,
}

#[derive(Debug, Default, Serialize, Deserialize)]
#[serde(default)]
pub struct Content {
    /// Where somebody signed in last.
    pub console: Option<String>,
    pub logins: BTreeMap<String, Login>,
    pub credentials: BTreeMap<String, Credential>,
}

pub fn now() -> i64 {
    let since = SystemTime::now().duration_since(SystemTime::UNIX_EPOCH);
    since.map_or(0, |d| d.as_secs() as i64)
}

impl Content {
    pub fn credential(&self, key: &str) -> Option<&Credential> {
        self.credentials.get(key).filter(|c| fresh(c, now()))
    }
}

fn fresh(c: &Credential, now: i64) -> bool {
    now < c.until && c.until - now <= LONGEST
}

pub struct Store {
    dir: PathBuf,
}

#[cfg(unix)]
mod modes {
    use std::fs::{self, DirBuilder, File, OpenOptions, Permissions};
    use std::io;
    use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt, PermissionsExt};
    use std::path::Path;

    pub fn private_dir(dir: &Path) -> io::Result<()> {
        DirBuilder::new().recursive(true).mode(0o700).create(dir)?;
        // The owner of the directory is the only one who can do this.
        if fs::metadata(dir)?.permissions().mode() & 0o777 != 0o700 {
            fs::set_permissions(dir, Permissions::from_mode(0o700))?;
        }
        Ok(())
    }

    pub fn private(options: &mut OpenOptions) -> &mut OpenOptions {
        options.mode(0o600)
    }

    pub fn is_private(file: &File) -> io::Result<bool> {
        Ok(file.metadata()?.permissions().mode() & 0o077 == 0)
    }
}

/// The profile of a person on Windows is closed to others by its access list.
#[cfg(not(unix))]
mod modes {
    use std::fs::{self, File, OpenOptions};
    use std::io;
    use std::path::Path;

    pub fn private_dir(dir: &Path) -> io::Result<()> {
        fs::create_dir_all(dir)
    }

    pub fn private(options: &mut OpenOptions) -> &mut OpenOptions {
        options
    }

    pub fn is_private(_: &File) -> io::Result<bool> {
        Ok(true)
    }
}

pub use modes::{private, private_dir};

fn lock(path: &Path, wait: Duration) -> io::Result<File> {
    let mut options = OpenOptions::new();
    options.write(true).create(true).truncate(false);
    let file = private(&mut options).open(path)?;
    let end = Instant::now() + wait;
    loop {
        match file.try_lock() {
            Ok(()) => return Ok(file),
            Err(TryLockError::Error(e)) => return Err(e),
            Err(TryLockError::WouldBlock) if Instant::now() >= end => {
                return Err(io::ErrorKind::TimedOut.into());
            }
            Err(TryLockError::WouldBlock) => std::thread::sleep(Duration::from_millis(20)),
        }
    }
}

impl Store {
    pub fn new(dir: PathBuf) -> Self {
        Self { dir }
    }

    /// `None` when the environment names no home directory.
    pub fn of_user(env: &dyn Fn(&str) -> Option<String>) -> Option<Self> {
        let path = |k: &str| env(k).map(PathBuf::from).filter(|p| p.is_absolute());
        let base = if cfg!(windows) {
            path("LOCALAPPDATA")
        } else {
            path("XDG_CACHE_HOME").or_else(|| path("HOME").map(|h| h.join(".cache")))
        };
        base.map(|b| Self::new(b.join("fastcluster")))
    }

    pub fn file(&self) -> PathBuf {
        self.dir.join(NAME)
    }

    /// A file that others can read, or that makes no sense, counts as empty, and the next write replaces it.
    pub fn read(&self) -> Content {
        let path = self.file();
        let ignored = |why: &str| {
            eprintln!("fastcluster: {} is ignored: {why}", path.display());
            Content::default()
        };
        let file = match File::open(&path) {
            Ok(file) => file,
            Err(e) if e.kind() == io::ErrorKind::NotFound => return Content::default(),
            Err(e) => return ignored(&e.to_string()),
        };
        match modes::is_private(&file) {
            Ok(true) => {}
            Ok(false) => return ignored("other users of this machine can read it"),
            Err(e) => return ignored(&e.to_string()),
        }
        // The parser would repeat a part of the file in its message.
        serde_json::from_reader(io::BufReader::new(file))
            .unwrap_or_else(|_| ignored("it is damaged"))
    }

    /// Changes the file while no other copy of the program does.
    pub fn update(&self, change: impl FnOnce(&mut Content)) -> io::Result<()> {
        private_dir(&self.dir)?;
        let _lock = lock(&self.dir.join("write.lock"), WAIT_TO_WRITE)?;
        let mut content = self.read();
        change(&mut content);
        let now = now();
        content.credentials.retain(|_, c| fresh(c, now));
        let text = serde_json::to_vec(&content)?;
        replace(&self.file(), &self.dir.join("credentials.tmp"), &text)
    }

    /// Copies of the program that need a credential at the same time ask one after the other, so that the first answer
    /// serves them all. Without the lock each asks for itself, which is only slower.
    pub fn turn(&self) -> Option<File> {
        private_dir(&self.dir).ok()?;
        lock(&self.dir.join("request.lock"), WAIT_FOR_ANSWER).ok()
    }
}

/// Writes a private file next to the target and moves it there.
pub fn replace(path: &Path, temporary: &Path, content: &[u8]) -> io::Result<()> {
    match fs::remove_file(temporary) {
        Err(e) if e.kind() != io::ErrorKind::NotFound => return Err(e),
        _ => {}
    }
    let mut options = OpenOptions::new();
    let mut file = private(options.write(true).create_new(true)).open(temporary)?;
    let done = file
        .write_all(content)
        .and_then(|()| file.sync_all())
        .and_then(|()| fs::rename(temporary, path));
    if done.is_err() {
        let _ = fs::remove_file(temporary);
    }
    done
}

#[cfg(test)]
pub mod tests {
    use super::*;

    pub fn scratch() -> PathBuf {
        use std::sync::atomic::{AtomicU32, Ordering};
        static N: AtomicU32 = AtomicU32::new(0);
        let n = N.fetch_add(1, Ordering::SeqCst);
        let dir = std::env::temp_dir().join(format!("fastcluster-cli-{}-{n}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn credential(token: &str, seconds: i64) -> Credential {
        Credential {
            token: Secret::new(token.into()),
            expires_at: "2026-01-01T00:00:00Z".into(),
            until: now() + seconds,
        }
    }

    #[test]
    fn a_credential_is_given_out_until_its_end_and_not_after_a_jump_of_the_clock() {
        let store = Store::new(scratch().join("fastcluster"));
        store
            .update(|c| {
                c.credentials.insert("now".into(), credential("a", 60));
                c.credentials.insert("over".into(), credential("b", 0));
                c.credentials
                    .insert("odd".into(), credential("c", LONGEST + 5));
            })
            .unwrap();
        let read = store.read();
        assert!(read.credential("now").is_some());
        assert_eq!(read.credentials.len(), 1, "the others are not even kept");
    }

    #[test]
    fn many_writers_lose_nothing() {
        let dir = scratch().join("fastcluster");
        let writers: Vec<_> = (0..24)
            .map(|i| {
                let store = Store::new(dir.clone());
                std::thread::spawn(move || {
                    let add = |c: &mut Content| {
                        c.credentials.insert(format!("c{i}"), credential("x", 60));
                    };
                    store.update(add).unwrap();
                    assert!(store.read().credential(&format!("c{i}")).is_some());
                })
            })
            .collect();
        for w in writers {
            w.join().unwrap();
        }
        assert_eq!(Store::new(dir).read().credentials.len(), 24);
    }

    #[cfg(unix)]
    #[test]
    fn only_the_user_can_read_the_file_and_an_open_one_is_not_used() {
        use std::os::unix::fs::PermissionsExt;
        let mode = |p: &Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
        let store = Store::new(scratch().join("a/fastcluster"));
        let add = |c: &mut Content| {
            c.credentials.insert("k".into(), credential("x", 60));
        };
        store.update(add).unwrap();
        assert_eq!((mode(&store.dir), mode(&store.file())), (0o700, 0o600));
        for f in fs::read_dir(&store.dir).unwrap() {
            assert_eq!(mode(&f.unwrap().path()), 0o600);
        }
        fs::set_permissions(store.file(), fs::Permissions::from_mode(0o640)).unwrap();
        fs::set_permissions(&store.dir, fs::Permissions::from_mode(0o755)).unwrap();
        assert!(store.read().credentials.is_empty());
        store.update(|_| {}).unwrap();
        assert_eq!((mode(&store.dir), mode(&store.file())), (0o700, 0o600));
        assert!(
            store.read().credentials.is_empty(),
            "what others saw is gone"
        );
    }

    #[test]
    fn a_damaged_file_and_the_rest_of_a_crash_are_replaced() {
        let store = Store::new(scratch());
        let mut options = OpenOptions::new();
        let options = private(options.write(true).create(true));
        for name in [NAME, "credentials.tmp"] {
            let mut f = options.open(store.dir.join(name)).unwrap();
            f.write_all(b"{\"logins\": 7").unwrap();
        }
        assert!(store.read().logins.is_empty());
        store.update(|c| c.console = Some("x".into())).unwrap();
        assert_eq!(store.read().console.as_deref(), Some("x"));
        assert!(!store.dir.join("credentials.tmp").exists());
    }

    #[test]
    fn no_message_shows_a_secret() {
        let c = credential("very-secret", 1);
        assert!(!format!("{c:?}").contains("very-secret"));
    }
}
