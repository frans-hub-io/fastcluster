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

/// A cluster as the console 0.1.0 shows it.
fn cluster(change: serde_json::Value) -> serde_json::Value {
    let mut c = serde_json::json!({
        "name": "demo", "owner": "ci", "ownerKind": "Robot", "team": "pay", "own": true, "profile": "small",
        "kubernetesVersion": "1.37", "budget": {"cpu": "1", "memory": "1Gi", "storage": "1Gi", "ephemeralStorage": "20Gi", "pods": 10},
        "used": null, "podSecurity": "baseline", "phase": "Ready", "deleting": false, "endpoint": "https://demo.api.example.com",
        "createdAt": "2026-01-01T00:00:00Z", "expiresAt": "2099-01-01T00:00:00Z", "expiryReason": "MaxAge", "expiring": false,
        "maxAge": "7d", "idleTimeout": null, "lastActivity": null, "volumes": "Delete", "egress": null, "egressApplied": true,
        "applications": {"hostnames": ["web--demo.apps.example.com"], "count": 1, "domain": "apps.example.com"},
        "refused": [], "actions": {"keep": true, "delete": true, "kubeconfig": true, "owner": []},
        "conditions": [
            {"type": "Ready", "status": "True", "reason": "Available", "message": "", "lastTransitionTime": "2026-01-01T00:01:00Z"},
            {"type": "ControlPlaneCurrent", "status": "True", "reason": "Current", "message": "", "lastTransitionTime": null}],
    });
    for (k, v) in change.as_object().unwrap() {
        c[k] = v.clone();
    }
    c
}

/// Answers each kind of request from its own list and repeats the last entry.
fn console(answers: Vec<(&'static str, Vec<(&'static str, serde_json::Value)>)>) -> (String, Seen) {
    let asked = Mutex::new(vec![0; answers.len()]);
    let (address, seen) = server(move |head| {
        let Some(i) = answers
            .iter()
            .position(|(start, _)| head.starts_with(start))
        else {
            return http("500 No", "", "");
        };
        let mut asked = asked.lock().unwrap();
        let (status, body) = &answers[i].1[asked[i].min(answers[i].1.len() - 1)];
        asked[i] += 1;
        http(status, "", &body.to_string())
    });
    (format!("http://{address}"), seen)
}

const POST: &str = "POST /api/v1/clusters ";
const GET: &str = "GET /api/v1/clusters/demo ";
const DELETE: &str = "DELETE /api/v1/clusters/demo ";
const CREATE: [&str; 4] = ["create", "demo", "--profile", "small"];

fn blocked() -> serde_json::Value {
    let why = "namespace vc-demo exists and does not belong to this virtual cluster";
    cluster(serde_json::json!({"phase": "Blocked", "conditions": [
        {"type": "Ready", "status": "False", "reason": "NamespaceForeign", "message": why}]}))
}

fn already_yours(deleting: bool) -> serde_json::Value {
    let details = serde_json::json!({"cluster": "demo", "deleting": deleting});
    serde_json::json!({"code": "already_yours", "message": "m", "details": details})
}

fn error(code: &str) -> serde_json::Value {
    serde_json::json!({"code": code, "message": "the reason"})
}

fn count(seen: &Seen, start: &str) -> usize {
    let seen = seen.lock().unwrap();
    seen.iter().filter(|s| s.starts_with(start)).count()
}

fn told(done: &Output) -> String {
    String::from_utf8(done.stderr.clone()).unwrap()
}

#[test]
fn a_blocked_cluster_ends_the_wait_and_a_moment_of_it_does_not() {
    let new = cluster(serde_json::json!({"phase": null, "conditions": []}));
    let wait = [&CREATE[..], &["--wait"]].concat();
    let (origin, _) = console(vec![
        (POST, vec![("201 Created", new.clone())]),
        (GET, vec![("200 OK", blocked())]),
    ]);
    let start = std::time::Instant::now();
    let done = run(&wait, &token_for(&origin));
    refused(
        &done,
        7,
        "cannot start: Blocked namespace vc-demo exists and does not belong",
    );
    assert!(told(&done).contains("fastcluster delete demo"));
    let took = start.elapsed().as_secs();
    assert!((10..40).contains(&took), "{took}");

    let recovers = vec![
        ("200 OK", blocked()),
        ("200 OK", blocked()),
        ("200 OK", cluster(serde_json::json!({}))),
    ];
    let (origin, _) = console(vec![(POST, vec![("201 Created", new)]), (GET, recovers)]);
    let done = run(&wait, &token_for(&origin));
    assert_eq!(done.status.code(), Some(0), "{}", told(&done));
    assert!(told(&done).contains("demo is ready"), "{}", told(&done));
}

#[test]
fn a_create_waits_for_the_end_of_the_old_cluster() {
    let old = cluster(serde_json::json!({"deleting": true}));
    let new = cluster(serde_json::json!({"phase": null, "createdAt": "2026-02-01T00:00:00Z"}));
    let ready = cluster(serde_json::json!({"createdAt": "2026-02-01T00:00:00Z"}));
    let (origin, _) = console(vec![(POST, vec![("409 Conflict", already_yours(true))])]);
    let env = token_for(&origin);
    refused(&run(&CREATE, &env), 6, "still being deleted");
    let short = [&CREATE[..], &["--timeout", "1"]].concat();
    refused(&run(&short, &env), 2, "--reuse|--wait");

    let answers = vec![
        (
            POST,
            vec![("409 Conflict", already_yours(true)), ("201 Created", new)],
        ),
        (
            GET,
            vec![
                ("200 OK", old.clone()),
                ("404 Not Found", error("not_found")),
                // Another replica of the console still shows the old one.
                ("200 OK", old),
                ("200 OK", ready),
            ],
        ),
    ];
    let (origin, seen) = console(answers);
    let done = run(
        &[&CREATE[..], &["--reuse", "--wait"]].concat(),
        &token_for(&origin),
    );
    assert_eq!(done.status.code(), Some(0), "{}", told(&done));
    assert_eq!((count(&seen, POST), count(&seen, GET)), (2, 4));

    for flag in ["--wait", "--reuse"] {
        let (origin, _) = console(vec![
            (POST, vec![("409 Conflict", already_yours(true))]),
            (
                GET,
                vec![("200 OK", cluster(serde_json::json!({"deleting": true})))],
            ),
        ]);
        let args = [&CREATE[..], &[flag, "--timeout", "1"]].concat();
        refused(&run(&args, &token_for(&origin)), 6, "still being deleted");
    }
}

/// `--reuse` alone waits for the old cluster but not for the new one, so a script knows from its end whether it has one.
#[test]
fn a_reuse_waits_for_the_old_cluster_and_the_kubeconfig_for_the_new_one() {
    let old = cluster(serde_json::json!({"deleting": true}));
    let new = cluster(serde_json::json!({"phase": null, "createdAt": "2026-02-01T00:00:00Z"}));
    let (origin, seen) = console(vec![
        (
            POST,
            vec![("409 Conflict", already_yours(true)), ("201 Created", new)],
        ),
        (GET, vec![("404 Not Found", error("not_found"))]),
    ]);
    let args = [&CREATE[..], &["--reuse"]].concat();
    let done = run(&args, &token_for(&origin));
    assert_eq!(done.status.code(), Some(0), "{}", told(&done));
    assert!(told(&done).contains("fastcluster kubeconfig demo --wait"));
    assert_eq!((count(&seen, POST), count(&seen, GET)), (2, 1));

    // A replica of the console that still shows the old one does not end the wait.
    let (origin, seen) = console(vec![(
        GET,
        vec![("200 OK", old), ("200 OK", cluster(serde_json::json!({})))],
    )]);
    let done = run(&["kubeconfig", "demo", "--wait"], &token_for(&origin));
    assert!(!told(&done).contains("being deleted"), "{}", told(&done));
    assert_eq!(count(&seen, "GET /api/v1/clusters/demo/kubeconfig "), 1);
}

#[test]
fn a_reuse_takes_no_cluster_that_ends_soon_or_cannot_work() {
    // The clock of the console counts, not the one of this machine.
    let try_it = |found: serde_json::Value| {
        let (address, _) = server(move |head| {
            let (status, body) = match head.starts_with(POST) {
                true => ("409 Conflict", already_yours(false)),
                false => ("200 OK", found.clone()),
            };
            let date = "Date: Sat, 10 Jan 2026 12:00:00 GMT\r\n";
            http(status, date, &body.to_string())
        });
        let args = [&CREATE[..], &["--reuse"]].concat();
        run(&args, &token_for(&format!("http://{address}")))
    };
    let ends = |at: &str, reason: &str| {
        let at = format!("2026-01-10T{at}:00Z");
        cluster(serde_json::json!({"expiresAt": at, "expiryReason": reason, "expiring": true}))
    };
    let done = try_it(ends("12:50", "MaxAge"));
    refused(&done, 7, "because of its age");
    let told_of = told(&done);
    assert!(
        told_of.contains("First run: fastcluster delete demo --wait"),
        "{told_of}"
    );
    refused(
        &try_it(ends("12:03", "Idle")),
        7,
        "First run: fastcluster keep demo, or fastcluster delete demo --wait",
    );
    // The notice of an end for age begins days before, and using a cluster moves an end for idleness.
    for enough in [ends("13:10", "MaxAge"), ends("12:10", "Idle")] {
        let done = try_it(enough);
        assert_eq!(done.status.code(), Some(0), "{}", told(&done));
        assert!(told(&done).contains("It is deleted at"), "{}", told(&done));
    }
    refused(
        &try_it(blocked()),
        7,
        "cannot start: Blocked namespace vc-demo",
    );
    let paused = cluster(serde_json::json!({"conditions": [
        {"type": "SyncPaused", "status": "True", "reason": "X", "message": "too many deletions"}]}));
    let done = try_it(paused);
    refused(&done, 7, "is paused: too many deletions");
    assert!(
        !told(&done).contains("fastcluster delete"),
        "{}",
        told(&done)
    );
}

#[test]
fn a_delete_waits_until_the_cluster_is_gone() {
    let old = cluster(serde_json::json!({}));
    let going = cluster(serde_json::json!({"deleting": true}));
    let new = cluster(serde_json::json!({"createdAt": "2026-02-01T00:00:00Z"}));
    let accepted = || (DELETE, vec![("202 Accepted", serde_json::Value::Null)]);
    let args = ["delete", "demo", "--yes", "--wait", "--timeout", "20"];
    for last in [("404 Not Found", error("not_found")), ("200 OK", new)] {
        let looks = vec![("200 OK", old.clone()), ("200 OK", going.clone()), last];
        let (origin, seen) = console(vec![accepted(), (GET, looks)]);
        let done = run(&args, &token_for(&origin));
        assert_eq!(done.status.code(), Some(0), "{}", told(&done));
        assert!(told(&done).contains("demo is gone"), "{}", told(&done));
        assert_eq!((count(&seen, DELETE), count(&seen, GET)), (1, 3));
    }
    let (origin, _) = console(vec![accepted(), (GET, vec![("200 OK", going)])]);
    let args = ["delete", "demo", "--yes", "--wait", "--timeout", "1"];
    refused(&run(&args, &token_for(&origin)), 6, "still being deleted");
    // A token that may not look still deletes.
    let forbidden = vec![("403 Forbidden", error("forbidden"))];
    let (origin, seen) = console(vec![accepted(), (GET, forbidden)]);
    refused(&run(&args, &token_for(&origin)), 4, "cannot see when");
    assert_eq!(count(&seen, DELETE), 1);
    let gone = || vec![("404 Not Found", error("not_found"))];
    let (origin, _) = console(vec![(DELETE, gone()), (GET, gone())]);
    refused(&run(&args, &token_for(&origin)), 5, "the reason");
}

#[test]
fn a_script_reads_clusters_in_a_fixed_shape() {
    let list = "GET /api/v1/clusters?";
    let page = |name: &str, next: serde_json::Value| {
        let c = cluster(serde_json::json!({"name": name}));
        serde_json::json!({"items": [c], "next": next, "staleSince": null})
    };
    let answers = vec![
        (
            GET,
            vec![("200 OK", cluster(serde_json::json!({"new": "field"})))],
        ),
        (
            list,
            vec![
                ("200 OK", page("demo", serde_json::json!("demo"))),
                ("200 OK", page("more", serde_json::Value::Null)),
            ],
        ),
    ];
    let (origin, seen) = console(answers);
    let env = token_for(&origin);
    let done = run(&["get", "demo", "--output", "json"], &env);
    let shape = r#"{
  "name": "demo",
  "phase": "Ready",
  "deleting": false,
  "owner": "ci",
  "ownerKind": "Robot",
  "own": true,
  "team": "pay",
  "profile": "small",
  "endpoint": "https://demo.api.example.com",
  "applications": {
    "domain": "apps.example.com",
    "hostnames": [
      "web--demo.apps.example.com"
    ],
    "count": 1
  },
  "createdAt": "2026-01-01T00:00:00Z",
  "expiresAt": "2099-01-01T00:00:00Z",
  "expiryReason": "MaxAge",
  "conditions": [
    {
      "type": "Ready",
      "status": "True",
      "reason": "Available",
      "message": "",
      "lastTransitionTime": "2026-01-01T00:01:00Z"
    }
  ]
}
"#;
    assert_eq!(String::from_utf8(done.stdout.clone()).unwrap(), shape);
    assert_eq!((done.status.code(), told(&done).as_str()), (Some(0), ""));

    let done = run(&["list", "--output", "json"], &env);
    let all: serde_json::Value = serde_json::from_slice(&done.stdout).unwrap();
    let one: serde_json::Value = serde_json::from_str(shape).unwrap();
    assert_eq!(all["items"][0], one);
    assert_eq!(all["items"][1]["name"], "more");
    assert_eq!(all["staleSince"], serde_json::Value::Null);
    assert!(seen.lock().unwrap()[2].contains("&after=demo "));

    let shown = run(&["get", "demo"], &env);
    let shown = String::from_utf8(shown.stdout).unwrap();
    assert!(
        shown.contains("https://web--demo.apps.example.com"),
        "{shown}"
    );

    let none = serde_json::json!({"items": [], "next": null, "staleSince": "2026-01-01T00:00:00Z"});
    let (origin, _) = console(vec![(list, vec![("200 OK", none)])]);
    let done = run(&["list"], &token_for(&origin));
    assert_eq!((done.status.code(), done.stdout.len()), (Some(0), 0));
    assert!(told(&done).contains("no clusters") && told(&done).contains("2026-01-01T00:00:00Z"));

    // Neither a console that always has one more page nor one that repeats a page holds the program.
    let pages = AtomicU32::new(0);
    let (address, seen) = server(move |_| {
        let name = format!("c{:09}", pages.fetch_add(1, Ordering::SeqCst));
        let c = cluster(serde_json::json!({"name": name}));
        let page = serde_json::json!({"items": [c], "next": name, "staleSince": null});
        http("200 OK", "", &page.to_string())
    });
    let origin = format!("http://{address}");
    refused(&run(&["list"], &token_for(&origin)), 1, "more than 10000");
    assert_eq!(seen.lock().unwrap().len(), 200);
    let (origin, _) = console(vec![(
        list,
        vec![("200 OK", page("demo", serde_json::json!("demo")))],
    )]);
    refused(
        &run(&["list"], &token_for(&origin)),
        1,
        "does not understand",
    );
}
