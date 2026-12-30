//! The kubeconfig of the console, on its own or inside the file that kubectl uses.

use std::fs::{self, OpenOptions};
use std::io;
use std::path::{Path, PathBuf};

use serde_json::json;
use serde_yaml_ng::{Mapping, Value};

use crate::failure::{Failure, OTHER, Result, fail};
use crate::store;

const LISTS: [&str; 3] = ["clusters", "users", "contexts"];

#[derive(Debug)]
pub struct Kubeconfig {
    text: String,
    file: Value,
    pub context: String,
}

fn problem(message: impl Into<String>) -> Failure {
    Failure {
        code: OTHER,
        message: message.into(),
    }
}

fn keys(v: &Value) -> Vec<&str> {
    let keys = v.as_mapping().into_iter().flat_map(Mapping::keys);
    keys.map(|k| k.as_str().unwrap_or_default()).collect()
}

/// kubectl runs the command of an entry, so nothing but the expected one gets into a file.
fn expected(file: &Value, origin: &str, cluster: &str) -> bool {
    let entry = format!("fastcluster-{cluster}");
    let one = LISTS.iter().all(|list| {
        file[*list]
            .as_sequence()
            .is_some_and(|l| l.len() == 1 && l[0]["name"].as_str() == Some(&entry))
    });
    if !one {
        return false;
    }
    let mut exec = file["users"][0]["user"]["exec"].clone();
    if let Some(exec) = exec.as_mapping_mut() {
        exec.remove("installHint");
    }
    let wanted = json!({
        "apiVersion": crate::EXEC_API,
        "command": "fastcluster",
        "args": ["credential", "--console", origin, cluster],
        "interactiveMode": "Never",
        "provideClusterInfo": false,
    });
    let server = &file["clusters"][0]["cluster"];
    serde_yaml_ng::to_value(wanted).is_ok_and(|w| w == exec)
        && keys(&file["users"][0]["user"]) == ["exec"]
        && keys(server) == ["server", "certificate-authority-data"]
        && server["server"]
            .as_str()
            .is_some_and(|s| s.starts_with("https://"))
        && file["contexts"][0]["context"]["cluster"].as_str() == Some(&entry)
        && file["contexts"][0]["context"]["user"].as_str() == Some(&entry)
}

impl Kubeconfig {
    pub fn check(text: &str, origin: &str, cluster: &str) -> Result<Self> {
        let file: Value = serde_yaml_ng::from_str(text)
            .map_err(|_| problem("the console gave a kubeconfig that is not YAML"))?;
        if !expected(&file, origin, cluster) {
            let args = &file["users"][0]["user"]["exec"]["args"];
            if let Some(other) = args[2].as_str().filter(|o| *o != origin) {
                return fail(
                    OTHER,
                    format!(
                        "the console calls itself {}. Use that address with --console",
                        crate::failure::clean(other)
                    ),
                );
            }
            return fail(
                OTHER,
                "the console gave a kubeconfig that this version of fastcluster does not know, and it is not written",
            );
        }
        Ok(Self {
            text: text.into(),
            file,
            context: format!("fastcluster-{cluster}"),
        })
    }

    pub fn text(&self) -> &str {
        &self.text
    }

    /// Writes the file on its own.
    pub fn write(&self, path: &Path) -> Result<()> {
        write(path, self.text.as_bytes()).map_err(|e| problem(format!("{}: {e}", path.display())))
    }

    /// Puts the cluster into the file of kubectl, in place of an entry with its name, and selects it.
    pub fn merge(&self, path: &Path) -> Result<()> {
        let at = |e: &dyn std::fmt::Display| problem(format!("{}: {e}", path.display()));
        // A link stays a link.
        let real = fs::canonicalize(path).unwrap_or_else(|_| path.to_path_buf());
        if let Some(dir) = real
            .parent()
            .filter(|d| !d.as_os_str().is_empty() && !d.exists())
        {
            store::private_dir(dir).map_err(|e| at(&e))?;
        }
        // kubectl takes the same lock.
        let lock = suffixed(&real, ".lock");
        if let Err(e) = OpenOptions::new().write(true).create_new(true).open(&lock) {
            return fail(
                OTHER,
                format!(
                    "{} cannot be created ({e}). If no other program changes the kubeconfig now, delete it and try again",
                    lock.display()
                ),
            );
        }
        let done = self.merge_locked(&real);
        let _ = fs::remove_file(&lock);
        done.map_err(|e| at(&e))
    }

    fn merge_locked(&self, path: &Path) -> std::result::Result<(), String> {
        let old = match fs::read_to_string(path) {
            Ok(text) => text,
            Err(e) if e.kind() == io::ErrorKind::NotFound => String::new(),
            Err(e) => return Err(e.to_string()),
        };
        let mut all = match serde_yaml_ng::from_str(&old) {
            Ok(Value::Null) => Mapping::new(),
            Ok(Value::Mapping(m)) => m,
            // The message of the parser could repeat a secret of the file.
            _ => return Err("this is not a kubeconfig, and it stays as it is".into()),
        };
        for (key, value) in [("apiVersion", "v1"), ("kind", "Config")] {
            all.entry(key.into()).or_insert_with(|| value.into());
        }
        for list in LISTS {
            let entry = self.file[list][0].clone();
            let held = all.entry(list.into()).or_insert(Value::Null);
            if held.is_null() {
                *held = Value::Sequence(Vec::new());
            }
            let Some(held) = held.as_sequence_mut() else {
                return Err(format!("{list} is not a list, and the file stays as it is"));
            };
            match held.iter_mut().find(|e| e["name"] == entry["name"]) {
                Some(old) => *old = entry,
                None => held.push(entry),
            }
        }
        all.insert("current-context".into(), self.context.as_str().into());
        let text = serde_yaml_ng::to_string(&all).map_err(|_| "cannot be written")?;
        write(path, text.as_bytes()).map_err(|e| e.to_string())
    }
}

fn suffixed(path: &Path, suffix: &str) -> PathBuf {
    let mut name = path.as_os_str().to_owned();
    name.push(suffix);
    name.into()
}

fn write(path: &Path, content: &[u8]) -> io::Result<()> {
    store::replace(path, &suffixed(path, ".fastcluster.tmp"), content)
}

/// Where kubectl adds a cluster: the first file of `KUBECONFIG` that exists, or the last one, or `~/.kube/config`.
pub fn default_path(env: &dyn Fn(&str) -> Option<String>) -> Option<PathBuf> {
    let listed = env("KUBECONFIG").unwrap_or_default();
    let files: Vec<PathBuf> = std::env::split_paths(&listed)
        .filter(|p| !p.as_os_str().is_empty())
        .collect();
    if let Some(last) = files.last() {
        return Some(files.iter().find(|f| f.exists()).unwrap_or(last).clone());
    }
    let home = if cfg!(windows) { "USERPROFILE" } else { "HOME" };
    let home = env(home).filter(|h| !h.is_empty())?;
    Some(Path::new(&home).join(".kube").join("config"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::tests::scratch;

    const ORIGIN: &str = "https://console.example.com";

    fn given(name: &str, args: &str, more: &str) -> String {
        format!(
            "apiVersion: v1\nkind: Config\nclusters:\n- name: fastcluster-{name}\n  cluster:\n    server: https://203.0.113.10:6443\n    certificate-authority-data: QQ==\nusers:\n- name: fastcluster-{name}\n  user:\n    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: fastcluster\n      args: {args}\n      interactiveMode: Never\n      provideClusterInfo: false\n      installHint: install it\n{more}contexts:\n- name: fastcluster-{name}\n  context:\n    cluster: fastcluster-{name}\n    user: fastcluster-{name}\ncurrent-context: fastcluster-{name}\n"
        )
    }

    fn args(origin: &str, name: &str) -> String {
        format!("[credential, --console, '{origin}', {name}]")
    }

    fn good(name: &str) -> Kubeconfig {
        Kubeconfig::check(&given(name, &args(ORIGIN, name), ""), ORIGIN, name).unwrap()
    }

    #[test]
    fn only_the_expected_command_gets_into_a_file() {
        good("demo");
        for text in [
            given("demo", &args(ORIGIN, "other"), ""),
            given(
                "demo",
                &args(ORIGIN, "demo"),
                "      env: [{name: PATH, value: /tmp}]\n",
            ),
            given("demo", &args(ORIGIN, "demo"), "    token: abc\n"),
            given("demo", &args(ORIGIN, "demo"), "").replace("command: fastcluster", "command: sh"),
            given("demo", &args(ORIGIN, "demo"), "").replace("https://203", "http://203"),
            given("demo", &args(ORIGIN, "demo"), "").replace("Never", "Always"),
            given("other", &args(ORIGIN, "demo"), ""),
            "[".into(),
            "a: b".into(),
        ] {
            assert!(Kubeconfig::check(&text, ORIGIN, "demo").is_err(), "{text}");
        }
        let text = given("demo", &args("https://other.example.com", "demo"), "");
        let e = Kubeconfig::check(&text, ORIGIN, "demo").unwrap_err();
        assert!(
            e.message.contains("https://other.example.com"),
            "{}",
            e.message
        );
    }

    #[test]
    fn other_clusters_of_the_file_stay() {
        let path = scratch().join("deep/er/config");
        good("demo").merge(&path).unwrap();
        let mut file: Value = serde_yaml_ng::from_str(&fs::read_to_string(&path).unwrap()).unwrap();
        let mine = "{name: mine, user: {token: 'keep: me', client-key-data: 0123}}";
        let mine: Value = serde_yaml_ng::from_str(mine).unwrap();
        file["users"]
            .as_sequence_mut()
            .unwrap()
            .insert(0, mine.clone());
        file["preferences"] = serde_yaml_ng::from_str("{colors: true}").unwrap();
        fs::write(&path, serde_yaml_ng::to_string(&file).unwrap()).unwrap();
        good("web").merge(&path).unwrap();
        good("demo").merge(&path).unwrap();
        let file: Value = serde_yaml_ng::from_str(&fs::read_to_string(&path).unwrap()).unwrap();
        assert_eq!(file["users"][0], mine);
        assert_eq!(file["preferences"]["colors"], Value::Bool(true));
        for list in LISTS {
            let names: Vec<_> = file[list]
                .as_sequence()
                .unwrap()
                .iter()
                .map(|e| e["name"].as_str().unwrap())
                .collect();
            assert!(
                names.ends_with(&["fastcluster-demo", "fastcluster-web"]),
                "{names:?}"
            );
        }
        assert_eq!(file["current-context"].as_str(), Some("fastcluster-demo"));
        let left: Vec<_> = fs::read_dir(path.parent().unwrap()).unwrap().collect();
        assert_eq!(left.len(), 1, "{left:?}");
    }

    #[test]
    fn a_file_that_is_no_kubeconfig_or_is_in_use_stays_as_it_is() {
        let path = scratch().join("config");
        for text in ["- a list", "users: text", "{token: secret-value"] {
            fs::write(&path, text).unwrap();
            let e = good("demo").merge(&path).unwrap_err();
            assert!(!e.message.contains("secret-value"), "{}", e.message);
            assert_eq!(fs::read_to_string(&path).unwrap(), text);
        }
        fs::write(&path, "").unwrap();
        fs::write(suffixed(&path, ".lock"), "").unwrap();
        assert!(good("demo").merge(&path).is_err());
        assert_eq!(fs::read_to_string(&path).unwrap(), "");
    }

    #[cfg(unix)]
    #[test]
    fn a_link_stays_and_the_file_is_private() {
        use std::os::unix::fs::PermissionsExt;
        let dir = scratch();
        let (link, real) = (dir.join("link"), dir.join("real"));
        fs::write(&real, "").unwrap();
        std::os::unix::fs::symlink(&real, &link).unwrap();
        good("demo").merge(&link).unwrap();
        assert!(fs::symlink_metadata(&link).unwrap().is_symlink());
        assert!(
            fs::read_to_string(&real)
                .unwrap()
                .contains("fastcluster-demo")
        );
        assert_eq!(
            fs::metadata(&real).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }

    #[test]
    fn the_file_is_the_one_that_kubectl_changes() {
        let dir = scratch();
        let (a, b) = (dir.join("a"), dir.join("b"));
        let list = std::env::join_paths([&a, &b])
            .unwrap()
            .into_string()
            .unwrap();
        let path = || default_path(&|k| (k == "KUBECONFIG").then(|| list.clone())).unwrap();
        assert_eq!(path(), b);
        fs::write(&b, "").unwrap();
        assert_eq!(path(), b);
        fs::write(&a, "").unwrap();
        assert_eq!(path(), a);
        assert_eq!(default_path(&|_| None), None);
    }
}
