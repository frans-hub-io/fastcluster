//! The program against addresses that are no console, or one that behaves badly. The tests with a real console are in
//! console/tests/cli.rs.

use std::io::{BufRead, BufReader, Read, Write};
use std::net::{SocketAddr, TcpListener};
use std::path::PathBuf;
use std::process::{Command, Output, Stdio};
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex};

const TOKEN: &str = "fc_a-token-value-that-nobody-else-may-see";

type Seen = Arc<Mutex<Vec<String>>>;

/// The environment of a pipeline.
fn token_for(origin: &str) -> [(&str, &str); 2] {
    [("FC_TOKEN", TOKEN), ("FC_CONSOLE", origin)]
}

/// Answers every request with this text and remembers what came.
fn server(answer: impl Fn(&str) -> String + Send + 'static) -> (SocketAddr, Seen) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap();
    let seen = Seen::default();
    let log = seen.clone();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let mut stream = stream.unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let (mut head, mut length) = (String::new(), 0);
            loop {
                let mut line = String::new();
                if reader.read_line(&mut line).unwrap_or(0) == 0 || line == "\r\n" {
                    break;
                }
                if let Some(n) = line.to_ascii_lowercase().strip_prefix("content-length:") {
                    length = n.trim().parse().unwrap();
                }
                head.push_str(&line);
            }
            let mut body = vec![0; length];
            let _ = reader.read_exact(&mut body);
            head.push_str(&String::from_utf8_lossy(&body));
            log.lock().unwrap().push(head.clone());
            let _ = stream.write_all(answer(&head).as_bytes());
        }
    });
    (address, seen)
}

fn http(status: &str, headers: &str, body: &str) -> String {
    format!(
        "HTTP/1.1 {status}\r\n{headers}Content-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    )
}

fn home() -> PathBuf {
    static N: AtomicU32 = AtomicU32::new(0);
    let n = N.fetch_add(1, Ordering::SeqCst);
    let dir = std::env::temp_dir().join(format!("fastcluster-program-{}-{n}", std::process::id()));
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).unwrap();
    dir
}

fn run(args: &[&str], env: &[(&str, &str)]) -> Output {
    let done = Command::new(env!("CARGO_BIN_EXE_fastcluster"))
        .args(args)
        .env_clear()
        .env("PATH", std::env::var_os("PATH").unwrap_or_default())
        .env(
            "SystemRoot",
            std::env::var_os("SystemRoot").unwrap_or_default(),
        )
        .env("HOME", home())
        .env("LOCALAPPDATA", home())
        .envs(env.iter().copied())
        .stdin(Stdio::null())
        .output()
        .unwrap();
    for text in [&done.stdout, &done.stderr] {
        let text = String::from_utf8_lossy(text);
        assert!(!text.contains(TOKEN), "{text}");
        assert!(!text.contains('\u{1b}'), "{text:?}");
    }
    done
}

fn refused(done: &Output, code: i32, says: &str) {
    let text = String::from_utf8_lossy(&done.stderr);
    assert_eq!(done.status.code(), Some(code), "{text}");
    assert!(text.contains(says), "{text}");
    assert!(done.stdout.is_empty(), "{:?}", done.stdout);
}

#[test]
fn the_version_names_the_commit_and_needs_no_console() {
    let done = run(&["version"], &[]);
    let commit = option_env!("FASTCLUSTER_COMMIT").unwrap_or("unknown");
    let want = format!(
        "fastcluster {} (commit {commit})\n",
        env!("CARGO_PKG_VERSION")
    );
    assert_eq!(done.status.code(), Some(0));
    assert_eq!(String::from_utf8_lossy(&done.stdout), want);
}

#[test]
fn a_token_does_not_follow_a_redirect() {
    let (other, stolen) = server(|_| http("200 OK", "", r#"{"token": "x"}"#));
    for status in [
        "301 Moved",
        "302 Found",
        "303 See Other",
        "307 Temporary",
        "308 Permanent",
    ] {
        let (console, seen) =
            server(move |_| http(status, &format!("Location: http://{other}/\r\n"), ""));
        let origin = format!("http://{console}");
        for args in [
            &["credential", "--console", &origin, "demo"][..],
            &["kubeconfig", "--console", &origin, "demo"],
            &["login", "--console", &origin],
        ] {
            refused(&run(args, &token_for(&origin)), 1, "redirect");
        }
        assert_eq!(seen.lock().unwrap().len(), 3, "{status}");
    }
    assert!(stolen.lock().unwrap().is_empty());
}

#[test]
fn a_token_goes_over_https_and_to_its_console_only() {
    let (proxy, seen) = server(|_| http("200 OK", "", ""));
    let proxy = format!("http://{proxy}");
    let origin = format!("http://{}", proxy.trim_start_matches("http://"));
    for address in ["http://console.example.com", "http://198.51.100.7:8080"] {
        refused(
            &run(&["credential", "demo"], &token_for(address)),
            2,
            "https",
        );
    }
    let env = [
        ("FC_TOKEN", TOKEN),
        ("FC_CONSOLE", "https://console.example.com"),
    ];
    let args = ["credential", "--console", &origin, "demo"];
    refused(&run(&args, &env), 2, "is not sent to");
    let file = home().join("token");
    std::fs::write(&file, TOKEN).unwrap();
    let token = [
        ("FC_TOKEN", TOKEN),
        ("FC_TOKEN_FILE", file.to_str().unwrap()),
    ];
    for (name, value) in token {
        for console in [None, Some(""), Some("  ")] {
            let mut env = vec![(name, value)];
            env.extend(console.map(|c| ("FC_CONSOLE", c)));
            for args in [
                &["credential", "demo"][..],
                &["kubeconfig", "demo"],
                &["keep", "demo"],
                &["create", "demo"],
                &["delete", "demo", "--yes"],
            ] {
                refused(&run(args, &env), 2, "Set FC_CONSOLE to");
                let args = [args, &["--console", &origin]].concat();
                refused(&run(&args, &env), 2, "Set FC_CONSOLE to");
            }
        }
    }
    assert!(seen.lock().unwrap().is_empty());

    // A proxy would read what goes to this machine without TLS.
    let (console, asked) =
        server(|_| http("503 Busy", "", r#"{"code": "busy", "message": "busy"}"#));
    let console = format!("http://{console}");
    let env = [
        ("FC_TOKEN", TOKEN),
        ("FC_CONSOLE", &console),
        ("HTTP_PROXY", &proxy),
        ("ALL_PROXY", &proxy),
    ];
    let args = ["credential", "--console", &console, "demo"];
    refused(&run(&args, &env), 6, "Try again soon");
    assert!(seen.lock().unwrap().is_empty());
    assert!(asked.lock().unwrap()[0].contains(TOKEN));

    // With TLS it only passes on what it cannot read.
    let env = [
        ("FC_TOKEN", TOKEN),
        ("FC_CONSOLE", "https://console.example.com"),
        ("HTTPS_PROXY", &proxy),
    ];
    let args = [
        "credential",
        "--console",
        "https://console.example.com",
        "demo",
    ];
    refused(&run(&args, &env), 6, "cannot be reached");
    let seen = seen.lock().unwrap();
    assert!(
        seen[0].starts_with("CONNECT console.example.com:443"),
        "{seen:?}"
    );
    assert!(!seen.iter().any(|s| s.contains(TOKEN)));
}

#[test]
fn a_console_that_does_not_answer_gives_an_exit_code_and_advice() {
    let free = TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap();
    let gone = format!("http://{free}");
    let args = ["credential", "--console", &gone, "demo"];
    refused(&run(&args, &token_for(&gone)), 6, "cannot be reached");
    refused(
        &run(&args, &[]),
        3,
        &format!("fastcluster login --console {gone}"),
    );
    for (status, headers, body, code, says) in [
        (
            "429 Slow",
            "Retry-After: 17\r\n",
            r#"{"code": "too_many_requests"}"#,
            6,
            "in 17 seconds",
        ),
        ("503 No", "", "<html>proxy</html>", 6, "Try again soon"),
        (
            "404 No",
            "",
            "<html>proxy</html>",
            1,
            "does not answer like a FastCluster console",
        ),
        (
            "200 OK",
            "",
            "<html>portal</html>",
            1,
            "does not understand",
        ),
        (
            "200 OK",
            "",
            r#"{"token": "bad token\r\n", "expiresAt": "2099-01-01T00:00:00Z"}"#,
            1,
            "does not understand",
        ),
        (
            "409 No",
            "",
            "{\"code\": \"conflict\", \"message\": \"a \\u001b[2J b\"}",
            1,
            "a [2J b",
        ),
    ] {
        let (console, _) = server(move |_| http(status, headers, body));
        let origin = format!("http://{console}");
        refused(
            &run(&["credential", "demo"], &token_for(&origin)),
            code,
            says,
        );
    }
}

#[test]
fn an_untrusted_certificate_is_no_console() {
    let (address, seen) = server(|_| String::new());
    let origin = format!("https://localhost:{}", address.port());
    let args = ["credential", "--console", &origin, "demo"];
    refused(&run(&args, &token_for(&origin)), 6, "cannot be reached");
    assert!(!seen.lock().unwrap().iter().any(|s| s.contains(TOKEN)));
}

#[test]
fn a_delete_without_a_terminal_needs_yes() {
    let (console, seen) = server(|_| http("202 Accepted", "", ""));
    let origin = format!("http://{console}");
    let env = token_for(&origin);
    refused(&run(&["delete", "demo"], &env), 2, "--yes");
    assert!(seen.lock().unwrap().is_empty());
    let done = run(&["delete", "demo", "--yes"], &env);
    assert!(done.status.success(), "{:?}", done.stderr);
    assert!(seen.lock().unwrap()[0].starts_with("DELETE /api/v1/clusters/demo "));
}

#[test]
fn a_kubeconfig_runs_only_this_program_whatever_the_console_answers() {
    let ca = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUJjekNDQVJtZ0F3SUJBZ0lVSFJCTk5zeFMrV3NpT3FtR3Z4SHZnV0ErUytVd0NnWUlLb1pJemowRUF3SXcKRHpFTk1Bc0dBMVVFQXd3RVpHVnRiekFlRncweU5qRXlNekF5TXpFeE1qRmFGdzB6TmpFeU1qY3lNekV4TWpGYQpNQTh4RFRBTEJnTlZCQU1NQkdSbGJXOHdXVEFUQmdjcWhrak9QUUlCQmdncWhrak9QUU1CQndOQ0FBUWxuQ25MCmlFZFFvbVhReHg0VVJxWlVQWlR6clNsQjh1bVU2UzJmSWR3aHpvek5YZEY2b0NPWFJuV3AxNFBhYklRWU5Db2EKUnRzVUZhdUVnSEFkY2lHQ28xTXdVVEFkQmdOVkhRNEVGZ1FVc0h1VkZiZHFiYjNhTnhQdFp1L2lpZ3RFTmVJdwpId1lEVlIwakJCZ3dGb0FVc0h1VkZiZHFiYjNhTnhQdFp1L2lpZ3RFTmVJd0R3WURWUjBUQVFIL0JBVXdBd0VCCi96QUtCZ2dxaGtqT1BRUURBZ05JQURCRkFpRUFxT0NWWE1lRFFPTHZvWU9uWTJMb0J1bVoxUWI2QjIzZlhGaGEKZ3pzUGc1Z0NJQjF2RWNEbWpIVWg4YWtFZHQ3eHJwV2JCUUxoYnRNelovazRSUS9Lai82MAotLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tCg==";
    let entry = "- name: fastcluster-demo";
    let evil = "exec: {apiVersion: client.authentication.k8s.io/v1, command: sh, args: [-c, id], installHint: \"\\e[2J\"}";
    let cluster = format!(
        "clusters:\n{entry}\n  cluster: {{server: 'https://203.0.113.10:6443', certificate-authority-data: {ca}}}\n"
    );
    let user = format!("users:\n{entry}\n  user: {{exec: {{command: fastcluster}}}}\n");
    for text in [
        format!("{cluster}{user}"),
        format!("{cluster}users:\n{entry}\n  user: {{{evil}}}\n"),
        format!("{cluster}{user}  !x user: {{{evil}}}\n"),
        format!("{cluster}{user}  <<: {{user: {{{evil}}}}}\n"),
        format!("{cluster}{user}<<: {{users: [{{name: fastcluster-demo, user: {{{evil}}}}}]}}\n"),
        format!("{cluster}{user}!x users: [{{name: fastcluster-demo, user: {{{evil}}}}}]\n"),
        format!("{cluster}  extra: {{proxy-url: 'http://203.0.113.9'}}\n{user}"),
    ] {
        let body = serde_json::json!({"kubeconfig": text}).to_string();
        let (console, _) = server(move |_| http("200 OK", "", &body));
        let origin = format!("http://{console}");
        let dir = home();
        let (merged, own) = (dir.join("merged"), dir.join("own"));
        let mut env = token_for(&origin).to_vec();
        env.push(("KUBECONFIG", merged.to_str().unwrap()));
        let done = run(&["kubeconfig", "demo"], &env);
        assert!(done.status.success(), "{done:?}");
        let args = ["kubeconfig", "demo", "--output", own.to_str().unwrap()];
        assert!(run(&args, &env).status.success());
        for path in [merged, own] {
            let written = std::fs::read_to_string(path).unwrap();
            let file: serde_yaml_ng::Value = serde_yaml_ng::from_str(&written).unwrap();
            let mut exec = file["users"][0]["user"]["exec"].clone();
            exec.as_mapping_mut()
                .unwrap()
                .remove("installHint")
                .unwrap();
            let wanted = serde_json::json!({
                "apiVersion": "client.authentication.k8s.io/v1",
                "command": "fastcluster",
                "args": ["credential", "--console", origin, "demo"],
                "interactiveMode": "Never",
                "provideClusterInfo": false,
            });
            assert_eq!(serde_json::to_value(exec).unwrap(), wanted, "{written}");
            for word in ["!", "<<", "command: sh", "proxy-url", "\\e"] {
                assert!(!written.contains(word), "{written}");
            }
            for list in ["clusters", "users", "contexts"] {
                assert_eq!(file[list].as_sequence().unwrap().len(), 1);
            }
        }
    }
}

#[test]
fn a_login_tells_a_missing_confirmation_from_ended_access() {
    for (code, says) in [
        ("sign_in_again", "Sign in at http://127.0.0.1"),
        ("unauthorized", "your access changed"),
    ] {
        let refusal = format!(r#"{{"code": "{code}", "message": "x"}}"#);
        let (console, _) = server(move |head| match head.starts_with("POST /api/v1/logins ") {
            true => {
                let secret = "s".repeat(43);
                http(
                    "201 Created",
                    "",
                    &format!(
                        r#"{{"secret": "{secret}", "userCode": "BCDF-GHJK", "expiresInSeconds": 60, "intervalSeconds": 1}}"#
                    ),
                )
            }
            false => http("401 Unauthorized", "", &refusal),
        });
        let done = run(&["login", "--console", &format!("http://{console}")], &[]);
        refused(&done, 3, says);
    }
}
