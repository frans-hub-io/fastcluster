//! The kubeconfig of the console, on its own or inside the file that kubectl uses.

use std::fs::{self, OpenOptions};
use std::io;
use std::path::{Path, PathBuf};

use base64::Engine;
use base64::engine::general_purpose::STANDARD;
use rustls::pki_types::pem::{PemObject, SectionKind};
use serde_json::json;
use serde_yaml_ng::{Mapping, Value};

use crate::failure::{Failure, OTHER, Result, fail};
use crate::origin::Origin;
use crate::store;

/// The same as in the kubeconfig of the console.
const INSTALL_HINT: &str = "kubectl needs the program fastcluster to connect to this cluster. How to install it and sign in: https://github.com/frans-hub-io/fastcluster. A pipeline or an agent sets FC_CONSOLE and FC_TOKEN instead of signing in";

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

/// The address of the API server of a cluster: https, a host and a port.
fn server(v: &Value) -> Option<String> {
    let origin = Origin::parse(v.as_str()?).ok()?;
    let text = origin.as_str();
    text.starts_with("https://").then(|| text.to_string())
}

/// One or more certificates, and nothing else.
fn authority(v: &Value) -> Option<String> {
    let text = v.as_str()?;
    let pem = STANDARD.decode(text).ok()?;
    let mut count = 0;
    for section in <(SectionKind, Vec<u8>)>::pem_slice_iter(&pem) {
        if !matches!(section, Ok((SectionKind::Certificate, _))) {
            return None;
        }
        count += 1;
    }
    (count > 0).then(|| text.to_string())
}

impl Kubeconfig {
    /// Takes the address and the certificate authority from the kubeconfig of the console and writes everything else
    /// itself. kubectl runs the command of a kubeconfig and may read YAML in another way than this program, so no text
    /// of the console gets into a file.
    pub fn new(given: &str, origin: &str, cluster: &str) -> Result<Self> {
        let given: Value = serde_yaml_ng::from_str(given)
            .map_err(|_| problem("the console gave a kubeconfig that is not YAML"))?;
        let from = &given["clusters"][0]["cluster"];
        let (Some(server), Some(authority)) = (
            server(&from["server"]),
            authority(&from["certificate-authority-data"]),
        ) else {
            return fail(
                OTHER,
                "the console gave a kubeconfig without a valid https address and certificate authority, and nothing is written",
            );
        };
        let entry = format!("fastcluster-{cluster}");
        let file = json!({
            "apiVersion": "v1",
            "kind": "Config",
            "clusters": [{
                "name": entry,
                "cluster": {"server": server, "certificate-authority-data": authority},
            }],
            "users": [{
                "name": entry,
                "user": {"exec": {
                    "apiVersion": crate::EXEC_API,
                    "command": "fastcluster",
                    "args": ["credential", "--console", origin, cluster],
                    "interactiveMode": "Never",
                    "provideClusterInfo": false,
                    "installHint": INSTALL_HINT,
                }},
            }],
            "contexts": [{"name": entry, "context": {"cluster": entry, "user": entry}}],
            "current-context": entry,
        });
        let unwritten = |_| problem("the kubeconfig cannot be written");
        let file = serde_yaml_ng::to_value(file).map_err(unwritten)?;
        Ok(Self {
            text: serde_yaml_ng::to_string(&file).map_err(unwritten)?,
            file,
            context: entry,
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

    const AUTHORITY: &str = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUJjekNDQVJtZ0F3SUJBZ0lVSFJCTk5zeFMrV3NpT3FtR3Z4SHZnV0ErUytVd0NnWUlLb1pJemowRUF3SXcKRHpFTk1Bc0dBMVVFQXd3RVpHVnRiekFlRncweU5qRXlNekF5TXpFeE1qRmFGdzB6TmpFeU1qY3lNekV4TWpGYQpNQTh4RFRBTEJnTlZCQU1NQkdSbGJXOHdXVEFUQmdjcWhrak9QUUlCQmdncWhrak9QUU1CQndOQ0FBUWxuQ25MCmlFZFFvbVhReHg0VVJxWlVQWlR6clNsQjh1bVU2UzJmSWR3aHpvek5YZEY2b0NPWFJuV3AxNFBhYklRWU5Db2EKUnRzVUZhdUVnSEFkY2lHQ28xTXdVVEFkQmdOVkhRNEVGZ1FVc0h1VkZiZHFiYjNhTnhQdFp1L2lpZ3RFTmVJdwpId1lEVlIwakJCZ3dGb0FVc0h1VkZiZHFiYjNhTnhQdFp1L2lpZ3RFTmVJd0R3WURWUjBUQVFIL0JBVXdBd0VCCi96QUtCZ2dxaGtqT1BRUURBZ05JQURCRkFpRUFxT0NWWE1lRFFPTHZvWU9uWTJMb0J1bVoxUWI2QjIzZlhGaGEKZ3pzUGc1Z0NJQjF2RWNEbWpIVWg4YWtFZHQ3eHJwV2JCUUxoYnRNelovazRSUS9Lai82MAotLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tCg==";

    fn given(server: &str, authority: &str) -> String {
        format!(
            "clusters:\n- name: x\n  cluster:\n    server: {server}\n    certificate-authority-data: {authority}\n"
        )
    }

    fn good(name: &str) -> Kubeconfig {
        let given = given("https://203.0.113.10:6443", AUTHORITY);
        Kubeconfig::new(&given, ORIGIN, name).unwrap()
    }

    #[test]
    fn nothing_but_the_address_and_the_authority_comes_from_the_console() {
        let good = good("demo");
        let exec = &good.file["users"][0]["user"]["exec"];
        assert_eq!(exec["command"], "fastcluster");
        let args = ["credential", "--console", ORIGIN, "demo"];
        assert_eq!(exec["args"], serde_yaml_ng::to_value(args).unwrap());
        assert_eq!(exec["env"], Value::Null);
        let text = given("https://203.0.113.10:6443", AUTHORITY);
        let evil = "[{name: fastcluster-demo, user: {exec: {command: sh}}}]";
        for more in [
            format!("users: {evil}\n"),
            format!("!x users: {evil}\n"),
            format!("<<: {{users: {evil}}}\n"),
            "current-context: other\nextensions: [1]\n".into(),
        ] {
            let other = Kubeconfig::new(&format!("{text}{more}"), ORIGIN, "demo").unwrap();
            assert_eq!(other.text, good.text, "{more}");
        }
    }

    #[test]
    fn an_address_or_an_authority_of_another_form_is_refused() {
        let pem = |label: &str| {
            let text = String::from_utf8(STANDARD.decode(AUTHORITY).unwrap()).unwrap();
            STANDARD.encode(text.replace("CERTIFICATE", label))
        };
        for (server, authority) in [
            ("http://127.0.0.1:6443", AUTHORITY),
            ("https://203.0.113.10/path", AUTHORITY),
            ("https://user@203.0.113.10", AUTHORITY),
            ("\"https://203.0.113.10\\n\\e[2J\"", AUTHORITY),
            ("[https://203.0.113.10]", AUTHORITY),
            ("https://203.0.113.10", "QQ=="),
            ("https://203.0.113.10", "''"),
            ("https://203.0.113.10", "not base64"),
            ("https://203.0.113.10", &pem("PRIVATE KEY")),
        ] {
            let text = given(server, authority);
            assert!(Kubeconfig::new(&text, ORIGIN, "demo").is_err(), "{text}");
        }
        for text in ["[", "a: b", ""] {
            assert!(Kubeconfig::new(text, ORIGIN, "demo").is_err(), "{text}");
        }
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
