//! The program `fastcluster` against a real console, and the sign-in with a code.

mod common;

use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::process::{Output, Stdio};
use std::time::Duration;

use axum::http::Method;
use common::*;
use serde_json::{Value, json};
use tokio::io::{AsyncBufReadExt, AsyncReadExt, BufReader};
use tokio::process::{Child, Command};

const START: &str = "/api/v1/logins";
const REDEEM: &str = "/api/v1/logins/token";
const FIND: &str = "/api/v1/logins/find";
const DECIDE: &str = "/api/v1/logins/decide";

fn code(r: &Resp) -> &str {
    r.body["code"].as_str().unwrap_or_default()
}

/// A console on a port of this machine.
struct Served {
    app: App,
    origin: String,
}

async fn served(env: &Env) -> Served {
    served_with(env, |_| {}).await
}

async fn served_with(
    env: &Env,
    change: impl FnOnce(&mut fastcluster_console::config::Config),
) -> Served {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let origin = format!("http://{}", listener.local_addr().unwrap());
    let edit = |c: &mut fastcluster_console::config::Config| {
        c.server.public_url = origin.parse().unwrap();
        c.server.allowed_hosts = vec![HOST.into()];
        change(c);
    };
    let app = env.app_with(edit, Faults::default()).await;
    let service = app.router.clone();
    let service = service.into_make_service_with_connect_info::<SocketAddr>();
    tokio::spawn(async move { axum::serve(listener, service).await.unwrap() });
    Served { app, origin }
}

/// A person's machine: a home directory and an environment.
struct Machine {
    home: PathBuf,
    env: Vec<(String, String)>,
}

impl Machine {
    fn new(env: &[(&str, &str)]) -> Self {
        let home = std::env::temp_dir().join(unique("home"));
        let _ = std::fs::remove_dir_all(&home);
        std::fs::create_dir_all(&home).unwrap();
        let env = env.iter().map(|(k, v)| (k.to_string(), v.to_string()));
        Self {
            home,
            env: env.collect(),
        }
    }

    fn command(&self, args: &[&str]) -> Command {
        let program = std::env::var("FASTCLUSTER_TEST_PROGRAM").expect("run hack/test.sh");
        let mut c = Command::new(program);
        c.args(args)
            .env_clear()
            .env("PATH", std::env::var_os("PATH").unwrap())
            .env("HOME", &self.home)
            .envs(self.env.iter().cloned())
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .kill_on_drop(true);
        c
    }

    async fn run(&self, args: &[&str]) -> (i32, String, String) {
        let done: Output = self.command(args).output().await.unwrap();
        (
            done.status.code().unwrap(),
            String::from_utf8(done.stdout).unwrap(),
            String::from_utf8(done.stderr).unwrap(),
        )
    }

    /// Runs a command that has to work and gives its standard output.
    async fn ok(&self, args: &[&str]) -> String {
        let (code, out, err) = self.run(args).await;
        assert_eq!(code, 0, "{args:?}: {err}");
        out
    }

    fn cache(&self) -> PathBuf {
        self.home.join(".cache/fastcluster/credentials.json")
    }

    fn stored(&self) -> Value {
        serde_json::from_str(&std::fs::read_to_string(self.cache()).unwrap()).unwrap()
    }

    /// Starts a sign-in and waits for its code.
    async fn login(&self, origin: &str) -> (Child, String) {
        let mut child = self
            .command(&["login", "--console", origin])
            .spawn()
            .unwrap();
        let mut lines = BufReader::new(child.stderr.as_mut().unwrap()).lines();
        let mut shown = String::new();
        while let Some(line) = lines.next_line().await.unwrap() {
            shown.push_str(&line);
            if let Some(code) = line.strip_prefix("    ") {
                assert!(shown.contains(&format!("{origin}/login ")), "{shown}");
                return (child, code.to_string());
            }
        }
        panic!("no code: {shown}");
    }

    async fn signed_in(&self, s: &Served, cookie: &str) {
        let (child, user_code) = self.login(&s.origin).await;
        let r = s.app.at_browser(cookie, DECIDE, &user_code).await;
        assert_eq!(r.status, 204, "{}", r.text);
        let done = child.wait_with_output().await.unwrap();
        assert!(done.status.success(), "{done:?}");
    }
}

/// Every file below a directory.
fn files(dir: &Path) -> Vec<PathBuf> {
    let mut all = Vec::new();
    for entry in std::fs::read_dir(dir).unwrap() {
        let path = entry.unwrap().path();
        match path.is_dir() {
            true => all.extend(files(&path)),
            false => all.push(path),
        }
    }
    all
}

impl App {
    async fn plain(&self, path: &str, body: Value) -> Resp {
        self.request(Method::POST, path, &[], Some(body)).await
    }

    /// Secret and code of a new sign-in.
    async fn start(&self) -> (String, String) {
        let r = self.plain(START, json!({"client": "laptop"})).await;
        assert_eq!(r.status, 201, "{}", r.text);
        assert_eq!(r.headers["cache-control"], "no-store");
        let text = |k: &str| r.body[k].as_str().unwrap().to_string();
        (text("secret"), text("userCode"))
    }

    async fn redeem(&self, secret: &str) -> Resp {
        self.plain(REDEEM, json!({"secret": secret})).await
    }

    /// Looks at a code, or confirms it.
    async fn at_browser(&self, cookie: &str, path: &str, user_code: &str) -> Resp {
        let headers = [("cookie", cookie), ("x-franshub-request", "1")];
        let body = match path {
            FIND => json!({"code": user_code}),
            _ => json!({"code": user_code, "confirm": true}),
        };
        self.request(Method::POST, path, &headers, Some(body)).await
    }
}

#[tokio::test]
async fn a_person_signs_in_with_a_code_connects_and_signs_out() {
    let env = env_or_skip!();
    let s = served(&env).await;
    let app = &s.app;
    let ann = unique("ann");
    let cookie = app.idp.sign_in(app, &ann, &["dev"]).await;
    let bearer = app.idp.jwt(&ann, &["dev"]);
    let name = unique("demo");
    assert_eq!(app.create(&bearer, &name).await.status, 201);
    app.operator(&name).await;

    let m = Machine::new(&[]);
    let (code, _, err) = m.run(&["credential", "--console", &s.origin, &name]).await;
    assert_eq!(code, 3, "{err}");
    assert!(err.contains("fastcluster login"), "{err}");

    let (mut child, user_code) = m.login(&s.origin).await;
    let r = app
        .at_browser(&cookie, FIND, &user_code.to_lowercase())
        .await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert_eq!(r.body["address"], "127.0.0.1");
    assert_eq!(r.body["tokenHours"], 12);
    assert!(r.body["client"].is_string(), "{}", r.text);
    let can = r.body["permissions"].as_array().unwrap();
    assert!(
        can.iter()
            .all(|p| p.as_str().unwrap().starts_with("clusters:")),
        "{can:?}"
    );
    assert!(can.contains(&json!("clusters:connect")));
    let r = app.at_browser(&cookie, DECIDE, &user_code).await;
    assert_eq!(r.status, 204, "{}", r.text);
    let mut rest = String::new();
    let mut err = child.stderr.take().unwrap();
    err.read_to_string(&mut rest).await.unwrap();
    assert!(child.wait().await.unwrap().success(), "{rest}");
    assert!(rest.contains(&format!("as {ann} until")), "{rest}");

    // The token is one of the person, on the page Tokens, for twelve hours.
    let r = app
        .with_cookie(Method::GET, "/api/v1/tokens", &cookie)
        .await;
    let [token] = &r.body["items"].as_array().unwrap()[..] else {
        panic!("{}", r.text);
    };
    assert_eq!(
        (&token["owner"], &token["status"]),
        (&json!(ann), &json!("active"))
    );
    let time = |k: &str| chrono::DateTime::parse_from_rfc3339(token[k].as_str().unwrap()).unwrap();
    assert_eq!((time("expiresAt") - time("createdAt")).num_hours(), 12);
    let value = m.stored()["logins"][&s.origin]["token"]
        .as_str()
        .unwrap()
        .to_string();
    assert!(value.starts_with("fc_"));

    // The kubeconfig calls the program with arguments that it understands, and kubectl gets what it expects.
    m.ok(&["kubeconfig", &name]).await;
    let text = std::fs::read_to_string(m.home.join(".kube/config")).unwrap();
    let file: Value = serde_yaml_ng::from_str(&text).unwrap();
    assert_eq!(file["current-context"], format!("fastcluster-{name}"));
    let exec = &file["users"][0]["user"]["exec"];
    assert_eq!(exec["command"], "fastcluster");
    let args: Vec<&str> = exec["args"]
        .as_array()
        .unwrap()
        .iter()
        .map(|a| a.as_str().unwrap())
        .collect();
    let answer: Value = serde_json::from_str(&m.ok(&args).await).unwrap();
    assert_eq!(answer["apiVersion"], exec["apiVersion"]);
    assert_eq!(answer["kind"], "ExecCredential");
    let credential = answer["status"]["token"].as_str().unwrap().to_string();
    assert_eq!(credential.split('.').count(), 3);
    assert!(answer["status"]["expirationTimestamp"].is_string());
    let same = m.ok(&["kubeconfig", &name, "--output", "-"]).await;
    let api = app.kubeconfig(&bearer, &name).await;
    assert_eq!(api.body["kubeconfig"], same);
    let again: Value = serde_json::from_str(&m.ok(&args).await).unwrap();
    assert_eq!(
        again["status"]["token"], credential,
        "from the file or the console"
    );

    // Only the cache has secrets, and only the person can read it.
    use std::os::unix::fs::PermissionsExt;
    let mode = |p: &Path| std::fs::metadata(p).unwrap().permissions().mode() & 0o777;
    assert_eq!(
        (mode(&m.cache()), mode(m.cache().parent().unwrap())),
        (0o600, 0o700)
    );
    for path in files(&m.home) {
        let text = std::fs::read_to_string(&path).unwrap();
        let secret = text.contains(&value) || text.contains(&credential);
        assert!(!secret || path == m.cache(), "{}", path.display());
    }
    m.ok(&["keep", &name]).await;
    assert!(app.audit_events("cluster.keep.denied").await.is_empty());

    // Another sign-in replaces the first one.
    m.signed_in(&s, &cookie).await;
    assert_eq!(app.get("/api/v1/clusters", &value).await.status, 401);
    let second = m.stored()["logins"][&s.origin]["token"]
        .as_str()
        .unwrap()
        .to_string();
    assert_eq!(app.get("/api/v1/clusters", &second).await.status, 200);
    m.ok(&["logout"]).await;
    assert_eq!(app.get("/api/v1/clusters", &second).await.status, 401);
    let left = std::fs::read_to_string(m.cache()).unwrap();
    assert!(
        !left.contains("fc_") && !left.contains(&credential),
        "{left}"
    );
    assert_eq!(m.run(&args).await.0, 3);

    let confirmed = app.audit_events("login.confirm").await;
    assert_eq!(confirmed.len(), 2);
    assert_eq!(confirmed[0]["principal"], ann);
    assert_eq!(confirmed[0]["detail"]["startedFrom"], "127.0.0.1");
    let told = format!("{}\n{}", app.audit_text().await, logs());
    let plain = user_code.replace('-', "");
    for secret in [&value, &second, &credential, &user_code, &plain] {
        assert!(!told.contains(secret.as_str()));
    }
}

#[tokio::test]
async fn a_code_works_once_for_its_own_sign_in_and_not_after_its_end() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = unique("ann");
    let cookie = app.idp.sign_in(&app, &ann, &["dev"]).await;
    let gone = |r: &Resp| assert_eq!((r.status, code(r)), (404, "not_found"), "{}", r.text);

    // Confirming one sign-in gives nothing to another, and the two values do not stand for each other.
    let (mine, my_code) = app.start().await;
    let (other, other_code) = app.start().await;
    assert_ne!(mine, my_code);
    assert_eq!(app.redeem(&mine).await.status, 202);
    gone(&app.redeem(&my_code).await);
    gone(&app.at_browser(&cookie, FIND, &mine).await);
    assert_eq!(app.at_browser(&cookie, DECIDE, &my_code).await.status, 204);
    assert_eq!(app.redeem(&other).await.status, 202);

    // The code finds nothing any more, and the secret works for one request, also when several come at once.
    gone(&app.at_browser(&cookie, FIND, &my_code).await);
    gone(&app.at_browser(&cookie, DECIDE, &my_code).await);
    let all = futures::future::join_all((0..8).map(|_| app.redeem(&mine))).await;
    assert_eq!(all.iter().filter(|r| r.status == 200).count(), 1);
    assert_eq!(all.iter().filter(|r| r.status == 404).count(), 7);
    let first = all.iter().find(|r| r.status == 200).unwrap();
    assert_eq!(first.headers["cache-control"], "no-store");
    gone(&app.redeem(&mine).await);

    // Refused.
    let headers = [("cookie", cookie.as_str()), ("x-franshub-request", "1")];
    let no = json!({"code": other_code, "confirm": false});
    let r = app.request(Method::POST, DECIDE, &headers, Some(no)).await;
    assert_eq!(r.status, 204, "{}", r.text);
    let r = app.redeem(&other).await;
    assert_eq!((r.status, code(&r)), (403, "login_refused"), "{}", r.text);
    gone(&app.at_browser(&cookie, DECIDE, &other_code).await);
    assert_eq!(app.audit_events("login.refuse").await.len(), 1);

    // Over: before somebody confirms, and between that and the token.
    let (late, late_code) = app.start().await;
    app.sql("update console_logins set expires_at = now()")
        .await;
    gone(&app.at_browser(&cookie, FIND, &late_code).await);
    gone(&app.at_browser(&cookie, DECIDE, &late_code).await);
    gone(&app.redeem(&late).await);
    let (late, late_code) = app.start().await;
    assert_eq!(
        app.at_browser(&cookie, DECIDE, &late_code).await.status,
        204
    );
    app.sql("update console_logins set expires_at = now()")
        .await;
    gone(&app.redeem(&late).await);
    assert_eq!(app.audit_events("token.create").await.len(), 1);

    // The database has neither value.
    let (secret, user_code) = app.start().await;
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    let rows: Vec<String> = sqlx::query_scalar("select row_to_json(l)::text from console_logins l")
        .fetch_all(&pool)
        .await
        .unwrap();
    let rows = rows.join("");
    assert!(!rows.is_empty());
    assert!(!rows.contains(&secret) && !rows.contains(&user_code.replace('-', "")));
}

#[tokio::test]
async fn trying_codes_and_secrets_ends_soon() {
    let env = env_or_skip!();
    let app = env.app().await;
    let cookie = app.idp.sign_in(&app, &unique("eve"), &["dev"]).await;
    let other = app.idp.sign_in(&app, &unique("ann"), &["dev"]).await;
    let (_, user_code) = app.start().await;
    let mut answers = Vec::new();
    for i in 0..25 {
        let path = if i % 2 == 0 { FIND } else { DECIDE };
        answers.push(app.at_browser(&cookie, path, "BCDF-GHJK").await.status);
    }
    assert!(answers[..20].iter().all(|s| *s == 404), "{answers:?}");
    assert!(answers[21..].iter().all(|s| *s == 429), "{answers:?}");
    let r = app.at_browser(&cookie, FIND, &user_code).await;
    assert_eq!(r.status, 429, "also for a right one: {}", r.text);
    let denied = app.audit_events("login.confirm.denied").await.len();
    assert!((20..=21).contains(&denied), "{denied}");
    let r = app.at_browser(&other, FIND, &user_code).await;
    assert_eq!(r.status, 200, "somebody else goes on: {}", r.text);

    let wrong = "A".repeat(43);
    let mut answers = Vec::new();
    for _ in 0..40 {
        answers.push(app.redeem(&wrong).await.status);
    }
    assert_eq!((answers[0], answers[39]), (404, 429), "{answers:?}");
    let mut answers = Vec::new();
    for _ in 0..35 {
        let r = app.plain(START, json!({})).await;
        answers.push(r.status);
    }
    assert_eq!((answers[0], answers[34]), (201, 429), "{answers:?}");
    for bad in [
        json!({"client": "<b>x</b>"}),
        json!({"client": "a".repeat(41)}),
        json!({"x": 1}),
    ] {
        let far = [("x-forwarded-for", "203.0.113.9")];
        let r = app.request(Method::POST, START, &far, Some(bad)).await;
        assert!([400, 429].contains(&r.status), "{}", r.text);
    }
}

#[tokio::test]
async fn only_a_deliberate_action_in_a_browser_session_confirms() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = unique("ann");
    let cookie = app.idp.sign_in(&app, &ann, &["dev"]).await;
    let bearer = app.idp.jwt(&ann, &["dev"]);
    let (token, _) = app
        .api_token(&bearer, &["clusters:read", "tokens:write"])
        .await;
    let (secret, user_code) = app.start().await;
    let body = json!({"code": user_code, "confirm": true});
    for path in [FIND, DECIDE] {
        let body = match path {
            FIND => json!({"code": user_code}),
            _ => body.clone(),
        };
        for holder in [&bearer, &token, STATIC_ADMIN] {
            let r = app.post(path, holder, body.clone()).await;
            assert_eq!(
                (r.status, code(&r)),
                (403, "sign_in_required"),
                "{}",
                r.text
            );
        }
        let r = app.plain(path, body.clone()).await;
        assert_eq!(r.status, 401, "{}", r.text);
        let only_cookie = [("cookie", cookie.as_str())];
        let r = app
            .request(Method::POST, path, &only_cookie, Some(body))
            .await;
        assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
    }
    let r = app.with_cookie(Method::GET, DECIDE, &cookie).await;
    assert_eq!(r.status, 405, "{}", r.text);
    assert_eq!(
        app.redeem(&secret).await.status,
        202,
        "nothing was confirmed"
    );

    // Who may not create tokens gets none this way either, and nobody gets more than they have.
    let audit = app.idp.sign_in(&app, &unique("aud"), &["audit"]).await;
    let r = app.at_browser(&audit, DECIDE, &user_code).await;
    assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
    let vic = app.idp.sign_in(&app, &unique("vic"), &["view"]).await;
    assert_eq!(app.at_browser(&vic, DECIDE, &user_code).await.status, 204);
    let r = app.redeem(&secret).await;
    assert_eq!(
        r.body["info"]["permissions"],
        json!(["clusters:read"]),
        "{}",
        r.text
    );
}

#[tokio::test]
async fn ended_access_ends_a_sign_in_that_waits() {
    let env = env_or_skip!();
    let app = env.app().await;
    let confirmed = async |name: &str| {
        let cookie = app.idp.sign_in(&app, name, &["dev"]).await;
        let (secret, user_code) = app.start().await;
        let r = app.at_browser(&cookie, DECIDE, &user_code).await;
        assert_eq!(r.status, 204, "{}", r.text);
        (secret, cookie)
    };
    let access = |name: &str| format!("/api/v1/people/{name}/access");
    let end = async |path: String| {
        let r = app.call(Method::DELETE, &path, STATIC_ADMIN, None).await;
        assert!(r.status < 300, "{}", r.text);
    };

    let ann = unique("ann");
    let (secret, cookie) = confirmed(&ann).await;
    let (open, open_code) = app.start().await;
    end(access(&ann)).await;
    let r = app.redeem(&secret).await;
    assert_eq!(r.status, 401, "{}", r.text);
    let r = app.at_browser(&cookie, DECIDE, &open_code).await;
    assert_eq!(r.status, 401, "{}", r.text);
    assert_eq!(app.redeem(&open).await.status, 202);

    let (secret, _) = confirmed(&ann).await;
    end(format!("/api/v1/tokens?owner={ann}&kind=User")).await;
    assert_eq!(app.redeem(&secret).await.status, 401);

    let (secret, _) = confirmed(&ann).await;
    end(format!("/api/v1/people/{ann}/account")).await;
    assert_eq!(app.redeem(&secret).await.status, 404);

    // The provider does not know the person any more.
    let lou = unique("lou");
    let (secret, _) = confirmed(&lou).await;
    app.idp
        .change(|d| drop(d.people.remove(&format!("sub-{lou}"))));
    app.age(&lou, 61).await;
    let r = app.redeem(&secret).await;
    assert_eq!((r.status, code(&r)), (401, "sign_in_again"), "{}", r.text);

    let r = app.get("/api/v1/tokens", STATIC_ADMIN).await;
    assert_eq!(r.body["items"], json!([]), "{}", r.text);

    // And the end of access ends the token of a sign-in that is complete.
    let kim = unique("kim");
    let (secret, _) = confirmed(&kim).await;
    let r = app.redeem(&secret).await;
    assert_eq!(r.status, 200, "{}", r.text);
    let token = r.body["token"].as_str().unwrap();
    assert_eq!(app.get("/api/v1/clusters", token).await.status, 200);
    end(access(&kim)).await;
    assert_eq!(app.get("/api/v1/clusters", token).await.status, 401);
}

#[tokio::test]
async fn a_token_revokes_itself_and_no_other() {
    let env = env_or_skip!();
    let app = env.app().await;
    let bearer = app.idp.jwt(&unique("ann"), &["dev"]);
    let (token, id) = app.api_token(&bearer, &["clusters:read"]).await;
    let (_, other) = app.api_token(&bearer, &["clusters:read"]).await;
    let revoke = async |id: &str| {
        let path = format!("/api/v1/tokens/{id}");
        app.call(Method::DELETE, &path, &token, None).await.status
    };
    assert_eq!(revoke(&other).await, 403);
    assert_eq!(revoke(&id).await, 204);
    assert_eq!(revoke(&id).await, 401);
}

#[tokio::test]
async fn many_copies_of_kubectl_need_one_credential() {
    let env = env_or_skip!();
    let s = served(&env).await;
    let ann = unique("ann");
    let cookie = s.app.idp.sign_in(&s.app, &ann, &["dev"]).await;
    let name = unique("demo");
    let bearer = s.app.idp.jwt(&ann, &["dev"]);
    assert_eq!(s.app.create(&bearer, &name).await.status, 201);
    let m = Machine::new(&[]);
    m.signed_in(&s, &cookie).await;
    let args = ["credential", "--console", &s.origin, &name];
    let all = futures::future::join_all((0..24).map(|_| m.ok(&args))).await;
    for out in &all {
        let v: Value = serde_json::from_str(out).unwrap();
        assert_eq!(v["kind"], "ExecCredential", "{out}");
        assert_eq!(out, &all[0]);
    }
    assert_eq!(s.app.audit_events("credential.issue").await.len(), 1);
    assert_eq!(m.stored()["logins"].as_object().unwrap().len(), 1);

    // A kept credential serves nobody else, and a file that others can read serves nobody.
    let (other, _) = s.app.api_token(&bearer, &["clusters:read"]).await;
    let mut second = Machine::new(&[("FC_TOKEN", &other), ("FC_CONSOLE", &s.origin)]);
    std::fs::remove_dir_all(&second.home).unwrap();
    second.home = m.home.clone();
    let (code, out, _) = second.run(&args).await;
    assert_eq!((code, out.as_str()), (4, ""));
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(m.cache(), std::fs::Permissions::from_mode(0o644)).unwrap();
    let (code, out, err) = m.run(&args).await;
    assert_eq!((code, out.as_str()), (3, ""));
    assert!(err.contains("other users"), "{err}");
}

#[tokio::test]
async fn a_pipeline_needs_only_a_token() {
    let env = env_or_skip!();
    let s = served(&env).await;
    let app = &s.app;
    let lead = app.idp.jwt(&unique("lea"), &["pay", "pay-lead"]);
    app.robot(&lead, &app.pay, "ci").await;
    let can = [
        "clusters:read",
        "clusters:create",
        "clusters:update",
        "clusters:delete",
        "clusters:connect",
    ];
    let token = app.robot_token(&lead, &app.pay, "ci", &can).await;
    let m = Machine::new(&[("FC_TOKEN", &token), ("FC_CONSOLE", &s.origin)]);
    let name = unique("ci");
    let (code, _, err) = m.run(&["create", &name]).await;
    assert_eq!(code, 2, "{err}");
    assert!(err.contains("small, huge, bare"), "{err}");
    let args = [
        "create",
        &name,
        "--profile",
        "small",
        "--wait",
        "--timeout",
        "60",
    ];
    let (created, ()) = tokio::join!(m.run(&args), async {
        app.cached(&[&name]).await;
        tokio::time::sleep(Duration::from_millis(500)).await;
        app.status(&name, json!({"cpu": "0"})).await;
    });
    assert_eq!(created.0, 0, "{}", created.2);
    app.operator(&name).await;
    m.ok(&["kubeconfig", &name]).await;
    let out: Value =
        serde_json::from_str(&m.ok(&["credential", "--console", &s.origin, &name]).await).unwrap();
    assert!(out["status"]["token"].is_string());
    for path in files(&m.home) {
        let text = std::fs::read_to_string(&path).unwrap();
        assert!(!text.contains(&token), "{}", path.display());
    }
    // The token can also be a file, and the program works without a place to write.
    let file = m.home.join("token");
    std::fs::write(&file, format!("{token}\n")).unwrap();
    let mut bare = Machine::new(&[
        ("FC_TOKEN_FILE", file.to_str().unwrap()),
        ("FC_CONSOLE", &s.origin),
    ]);
    std::fs::write(bare.home.join("file"), "").unwrap();
    bare.home = bare.home.join("file");
    let (code, out, err) = bare.run(&["credential", &name]).await;
    assert_eq!(code, 0, "{err}");
    assert!(
        out.contains("ExecCredential") && err.contains("not kept"),
        "{err}"
    );
    m.ok(&["delete", &name, "--yes"]).await;
    let (code, _, err) = m.run(&["credential", &name]).await;
    assert_eq!(code, 5, "{err}");
}

#[tokio::test]
async fn refusals_of_the_console_say_what_to_do() {
    let env = env_or_skip!();
    let s = served(&env).await;
    let app = &s.app;
    let ann = unique("ann");
    let bearer = app.idp.jwt(&ann, &["dev"]);
    let name = unique("demo");
    assert_eq!(app.create(&bearer, &name).await.status, 201);
    let (token, _) = app.api_token(&bearer, &["clusters:read"]).await;
    let m = Machine::new(&[("FC_TOKEN", &token), ("FC_CONSOLE", &s.origin)]);
    let says = async |want: i32, args: &[&str], text: &str| {
        let (code, out, err) = m.run(args).await;
        assert_eq!((code, out.as_str()), (want, ""), "{err}");
        assert!(err.contains(text), "{err}");
        assert!(!err.contains(&token), "{err}");
    };
    says(4, &["credential", &name], "clusters:connect").await;
    says(4, &["keep", &name], "clusters:update").await;
    app.age(&ann, 61).await;
    says(3, &["credential", &name], "in a browser").await;
}

#[tokio::test]
async fn the_program_says_on_standard_error_when_a_cluster_ends() {
    let env = env_or_skip!();
    let s = served(&env).await;
    let ann = s.app.idp.jwt(&unique("ann"), &["dev"]);
    let (token, _) = s
        .app
        .api_token(
            &ann,
            &["clusters:read", "clusters:update", "clusters:connect"],
        )
        .await;
    let m = Machine::new(&[("FC_TOKEN", &token), ("FC_CONSOLE", &s.origin)]);
    let api: kube::api::Api<fastcluster_console::crd::VirtualCluster> =
        kube::api::Api::all(s.app.admin.clone());
    let end = "2099-01-02T03:04:05Z";
    let mut names = Vec::new();
    for (reason, expiring) in [("MaxAge", "True"), ("MaxAge", "False"), ("Idle", "True")] {
        let name = unique("ends");
        assert_eq!(s.app.create(&ann, &name).await.status, 201);
        let end = if reason == "Idle" {
            "2020-01-01T00:00:00Z"
        } else {
            end
        };
        let status = json!({"status": {"expiresAt": end, "expiryReason": reason, "conditions": [
            {"type": "Expiring", "status": expiring, "reason": reason, "message": "m", "lastTransitionTime": end}]}});
        let patch = kube::api::Patch::Merge(status);
        api.patch_status(&name, &Default::default(), &patch)
            .await
            .unwrap();
        names.push(name);
    }
    let (code, out, err) = m.run(&["credential", &names[0]]).await;
    assert_eq!(code, 0, "{err}");
    let credential: Value = serde_json::from_str(&out).unwrap();
    assert_eq!(credential["kind"], "ExecCredential");
    assert_eq!(err.lines().count(), 1, "{err}");
    let says = format!("fastcluster: the cluster {} is deleted at {end}", names[0]);
    assert!(err.starts_with(&says), "{err}");
    let (_, again, err) = m.run(&["credential", &names[0]]).await;
    assert_eq!((again, err), (out, String::new()), "from the file");
    // One is far from its end, and the credential for the other has moved it.
    for name in &names[1..] {
        let (code, out, err) = m.run(&["credential", name]).await;
        assert_eq!((code, err.as_str()), (0, ""), "{out}");
    }
    let (code, out, err) = m.run(&["keep", &names[2]]).await;
    assert_eq!((code, out.as_str()), (0, ""), "{err}");
    assert!(err.contains("unless somebody uses or keeps it"), "{err}");
}

#[tokio::test]
async fn a_page_of_another_site_uses_up_nothing() {
    let env = env_or_skip!();
    let app = env.app().await;
    for origin in ["https://other.example.com", ORIGIN, "null"] {
        for path in [START, REDEEM] {
            for _ in 0..40 {
                let headers = [("origin", origin), ("content-type", "text/plain")];
                let r = app.request(Method::POST, path, &headers, None).await;
                assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
            }
        }
    }
    let (secret, _) = app.start().await;
    assert_eq!(app.redeem(&secret).await.status, 202);
}

#[tokio::test]
async fn a_program_elsewhere_or_behind_an_unknown_proxy_is_not_at_the_same_address() {
    let env = env_or_skip!();
    let trusted = |c: &mut fastcluster_console::config::Config| {
        c.server.trusted_proxies = vec!["0.0.0.0/32".parse().unwrap()];
    };
    for proxy_is_known in [true, false] {
        let app = match proxy_is_known {
            true => env.app_with(trusted, Faults::default()).await,
            false => env.app().await,
        };
        let cookie = app.idp.sign_in(&app, &unique("ann"), &["dev"]).await;
        for (program, browser, same) in [
            ("203.0.113.7", "203.0.113.7", json!(true)),
            ("203.0.113.7", "203.0.113.8", json!(false)),
            ("2001:db8:1:2::3", "2001:db8:1:2:9::", json!(true)),
            ("2001:db8:1:2::3", "2001:db8:1:3::3", json!(false)),
            ("203.0.113.7", "2001:db8:1:2::3", json!(false)),
        ] {
            let from = [("x-forwarded-for", program)];
            let r = app
                .request(Method::POST, START, &from, Some(json!({})))
                .await;
            assert_eq!(r.status, 201, "{}", r.text);
            let headers = [
                ("cookie", cookie.as_str()),
                ("x-franshub-request", "1"),
                ("x-forwarded-for", browser),
            ];
            let body = json!({"code": r.body["userCode"]});
            let r = app.request(Method::POST, FIND, &headers, Some(body)).await;
            assert_eq!(r.status, 200, "{}", r.text);
            let want = if proxy_is_known { same } else { Value::Null };
            assert_eq!(r.body["sameAddress"], want, "{program} {browser}");
        }
    }
}

#[tokio::test]
async fn a_confirmation_needs_its_audit_record() {
    let env = env_or_skip!();
    let app = env.app().await;
    let cookie = app.idp.sign_in(&app, &unique("ann"), &["dev"]).await;
    let (secret, user_code) = app.start().await;
    let (other, other_code) = app.start().await;
    app.break_audit().await;
    let r = app.at_browser(&cookie, DECIDE, &user_code).await;
    assert_eq!((r.status, code(&r)), (503, "unavailable"), "{}", r.text);
    assert_eq!(
        app.redeem(&secret).await.status,
        202,
        "nothing was confirmed"
    );
    let headers = [("cookie", cookie.as_str()), ("x-franshub-request", "1")];
    let no = json!({"code": other_code, "confirm": false});
    let r = app.request(Method::POST, DECIDE, &headers, Some(no)).await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(app.redeem(&other).await.status, 403);
    app.sql("alter table hidden_audit rename to platform_audit")
        .await;
    assert_eq!(
        app.at_browser(&cookie, DECIDE, &user_code).await.status,
        204
    );
}

#[tokio::test]
async fn a_full_list_of_waiting_sign_ins_is_in_the_log() {
    let env = env_or_skip!();
    let app = env.app().await;
    app.sql("insert into console_logins (id, secret, code, address, expires_at) select gen_random_uuid(), 's' || i, 'c' || i, '203.0.113.9', now() + interval '1 minute' from generate_series(1, 10000) i").await;
    let r = app.plain(START, json!({})).await;
    assert_eq!((r.status, code(&r)), (503, "busy"), "{}", r.text);
    assert!(logs().contains("too many wait for a code"));
}

#[tokio::test]
async fn kubectl_loads_every_kubeconfig_and_what_was_there_before() {
    let env = env_or_skip!();
    let s = served(&env).await;
    let m = Machine::new(&[]);
    let own = m.home.join("own");
    std::fs::write(
        &own,
        r#"kind: Config
apiVersion: v1
clusters:
- cluster: {server: https://198.51.100.1, insecure-skip-tls-verify: yes}
  name: prod # a comment
users:
- name: "on"
  user:
    token: "yes"
    username: 'null'
    password: "1_000"
- name: old
  user: {auth-provider: {name: oidc, config: {expiry: "2026-01-01", id: "0123"}}}
contexts:
- context: {cluster: prod, user: "on", namespace: "no"}
  name: "1e3"
current-context: "1e3"
preferences: {}
"#,
    )
    .unwrap();
    let mut cases = Vec::new();
    for name in [
        "yes",
        "no",
        "on",
        "off",
        "y",
        "n",
        "null",
        "true",
        "0123",
        "1e3",
        "0x1f",
        "2026-01-01",
    ] {
        let bearer = s.app.idp.jwt(&unique("ann"), &["dev"]);
        let r = s.app.create(&bearer, name).await;
        assert_eq!(r.status, 201, "{}", r.text);
        s.app.operator(name).await;
        let (token, _) = s.app.api_token(&bearer, &["clusters:connect"]).await;
        let mut m = Machine::new(&[("FC_CONSOLE", &s.origin), ("FC_TOKEN", &token)]);
        let file = |kind: &str| m.home.join(kind).to_str().unwrap().to_string();
        let (merged, alone, given) = (file("merged"), file("alone"), file("given"));
        std::fs::copy(&own, &merged).unwrap();
        let api = s.app.kubeconfig(&bearer, name).await;
        std::fs::write(&given, api.body["kubeconfig"].as_str().unwrap()).unwrap();
        m.ok(&["kubeconfig", name, "--output", &alone]).await;
        m.env.push(("KUBECONFIG".into(), merged.clone()));
        m.ok(&["kubeconfig", name]).await;
        for (before, after) in [(own.to_str(), merged), (None, alone), (None, given)] {
            cases.push(json!({"before": before, "after": after, "cluster": name}));
        }
    }
    let list = m.home.join("cases");
    let content = json!({"console": s.origin, "cases": cases});
    std::fs::write(&list, content.to_string()).unwrap();
    let done = Command::new("go")
        .args(["test", "-count=1", "-v", "./test/kubeconfig"])
        .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/.."))
        .env("FASTCLUSTER_TEST_KUBECONFIGS", &list)
        .output()
        .await
        .unwrap();
    let text = String::from_utf8_lossy(&done.stdout);
    let errors = String::from_utf8_lossy(&done.stderr);
    assert!(text.contains("--- PASS: TestKubeconfigs"), "{text}{errors}");
}

/// Does what the operator does with one name, so that a cluster takes a moment to start and to go.
async fn operate(app: App, name: String) {
    type Api = kube::api::Api<fastcluster_console::crd::VirtualCluster>;
    let api: Api = kube::api::Api::all(app.admin.clone());
    let patch = async |v: Value| {
        let patch = kube::api::Patch::Merge(v);
        let _ = api.patch(&name, &Default::default(), &patch).await;
    };
    loop {
        tokio::time::sleep(Duration::from_millis(200)).await;
        let Ok(Some(vc)) = api.get_opt(&name).await else {
            continue;
        };
        if vc.metadata.deletion_timestamp.is_some() {
            tokio::time::sleep(Duration::from_secs(2)).await;
            patch(json!({"metadata": {"finalizers": null}})).await;
        } else if vc.metadata.finalizers.is_none() {
            patch(json!({"metadata": {"finalizers": ["example.com/test"]}})).await;
            app.operator(&name).await;
            let status = json!({"status": {"phase": "Ready"}});
            let patch = kube::api::Patch::Merge(status);
            let _ = api.patch_status(&name, &Default::default(), &patch).await;
        }
    }
}

/// The commands of docs/pipelines-and-agents.md, with kubectl and curl that only write down what they are asked.
#[tokio::test]
async fn the_documented_pipeline_runs_again_and_again() {
    let env = env_or_skip!();
    let s = served(&env).await;
    let app = &s.app;
    let lead = app.idp.jwt(&unique("lea"), &["pay", "pay-lead"]);
    app.robot(&lead, &app.pay, "ci").await;
    let guide = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../docs/pipelines-and-agents.md"
    );
    let guide = std::fs::read_to_string(guide).unwrap();
    let can: Vec<&str> = [
        "clusters:read",
        "clusters:create",
        "clusters:connect",
        "clusters:delete",
    ]
    .into_iter()
    .filter(|p| guide.contains(&format!("`{p}`")))
    .collect();
    let token = app.robot_token(&lead, &app.pay, "ci", &can).await;
    let name = unique("shop-ci");
    let recipe = guide
        .split("```sh\n")
        .find(|b| b.contains("fastcluster create"))
        .unwrap()
        .split("```")
        .next()
        .unwrap()
        .replace("shop-ci", &name)
        .replace("--team payments", &format!("--team {}", app.pay))
        .replace("--profile pipeline", "--profile small");

    let mut m = Machine::new(&[("FC_TOKEN", &token), ("FC_CONSOLE", &s.origin)]);
    let bin = m.home.join("bin");
    std::fs::create_dir(&bin).unwrap();
    let program = std::env::var("FASTCLUSTER_TEST_PROGRAM").unwrap();
    std::os::unix::fs::symlink(program, bin.join("fastcluster")).unwrap();
    for tool in ["kubectl", "curl"] {
        use std::os::unix::fs::PermissionsExt;
        let text = "#!/bin/sh\necho \"${0##*/} $*\" >> \"$HOME/calls\"\n[ \"$1\" != apply ] || [ ! -e \"$HOME/broken\" ] || exit 9\n";
        std::fs::write(bin.join(tool), text).unwrap();
        let mode = std::fs::Permissions::from_mode(0o755);
        std::fs::set_permissions(bin.join(tool), mode).unwrap();
    }
    let path = std::env::var("PATH").unwrap();
    m.env
        .push(("PATH".into(), format!("{}:{path}", bin.display())));
    let run_of = async |recipe: &str, stop: Option<Duration>| {
        let _ = std::fs::remove_file(m.home.join("calls"));
        let mut c = Command::new("sh");
        c.args(["-c", recipe])
            .env_clear()
            .env("HOME", &m.home)
            .envs(m.env.iter().cloned())
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .kill_on_drop(true);
        let child = c.spawn().unwrap();
        let shell = child.id().unwrap().to_string();
        let stopped = async {
            if let Some(after) = stop {
                tokio::time::sleep(after).await;
                let mut kill = Command::new("kill");
                let sent = kill.args(["-TERM", &shell]).status().await.unwrap();
                assert!(sent.success());
            }
        };
        let (done, ()) = tokio::join!(child.wait_with_output(), stopped);
        let done = done.unwrap();
        let err = String::from_utf8(done.stderr).unwrap();
        let left = app
            .get(&format!("/api/v1/clusters/{name}"), &token)
            .await
            .status;
        let calls = std::fs::read_to_string(m.home.join("calls")).unwrap_or_default();
        (done.status.code().unwrap(), left, calls, err)
    };
    let run = async || run_of(&recipe, None).await;
    let operator = tokio::spawn(operate(app.clone(), name.clone()));
    let create = ["create", &name, "--profile", "small", "--wait"];

    for _ in 0..2 {
        let (code, left, calls, err) = run().await;
        assert_eq!((code, left), (0, 404), "{err}");
        assert!(
            calls.contains("kubectl apply") && calls.contains("curl "),
            "{calls}"
        );
    }
    // A run that was killed leaves its cluster, or one that is on its way out.
    m.ok(&create).await;
    let (code, left, _, err) = run().await;
    assert_eq!((code, left), (0, 404), "{err}");
    assert!(err.contains("is used again"), "{err}");
    m.ok(&create).await;
    m.ok(&["delete", &name, "--yes"]).await;
    let (code, left, _, err) = run().await;
    assert_eq!((code, left), (0, 404), "{err}");
    assert!(err.contains("Waiting until it is gone"), "{err}");

    // A cluster that the run did not get stays.
    let other = ["create", &name, "--profile", "bare", "--wait"];
    m.ok(&other).await;
    let (code, left, calls, err) = run().await;
    assert_eq!((code, left, calls.as_str()), (7, 200, ""), "{err}");
    assert!(err.contains("its profile is bare, not small"), "{err}");
    m.ok(&["delete", &name, "--yes", "--wait"]).await;

    // The cleanup runs after a failure too, and the pipeline still ends with the code of the failure.
    std::fs::write(m.home.join("broken"), "").unwrap();
    let (code, left, calls, err) = run().await;
    assert_eq!((code, left), (9, 404), "{err}");
    assert!(!calls.contains("curl "), "{calls}");
    let full = [(); 4].map(|()| unique("full"));
    for other in &full {
        app.kubectl_create_for(other, ("Team", &app.pay), &app.pay)
            .await;
    }
    let (code, left, calls, err) = run().await;
    assert_eq!((code, left, calls.as_str()), (7, 404, ""), "{err}");
    assert!(err.contains("clusters: 4 of 4 used"), "{err}");
    operator.abort();

    // Nobody makes this one ready. The run gives up, or somebody cancels it, and its cluster goes too.
    for other in &full {
        assert_eq!(app.delete(&lead, other).await.status, 202);
    }
    let (shop, name) = (name.clone(), unique("never"));
    let wait = format!("kubeconfig {name} --wait");
    let recipe = recipe.replace(&shop, &name);
    assert!(recipe.contains(&wait), "{recipe}");
    let recipe = recipe.replace(&wait, &format!("{wait} --timeout 6"));
    for (stop, want) in [(None, 6), (Some(Duration::from_secs(3)), 1)] {
        let (code, _, calls, err) = run_of(&recipe, stop).await;
        assert_eq!((code, calls.as_str()), (want, ""), "{err}");
        assert!(err.contains(&format!("{name} is gone")), "{err}");
    }
}

#[tokio::test]
async fn a_script_tells_the_refusals_of_a_create_apart() {
    let env = env_or_skip!();
    let s = served(&env).await;
    let app = &s.app;
    let ann = app.idp.jwt(&unique("ann"), &["dev", "pay"]);
    let can = ["clusters:read", "clusters:create", "clusters:connect"];
    let (token, _) = app.api_token(&ann, &can).await;
    let m = Machine::new(&[("FC_TOKEN", &token), ("FC_CONSOLE", &s.origin)]);
    let name = unique("demo");
    let pay = app.pay.as_str();
    let base = ["create", &name, "--profile", "small", "--team", pay];
    let hint = format!("fastcluster kubeconfig {name} --wait");
    let (code, out, err) = m.run(&base).await;
    assert_eq!((code, out.as_str()), (0, ""), "{err}");
    assert!(err.contains(&hint), "{err}");
    app.cached(&[&name]).await;

    // Until the cluster has an address the short form names the one that works.
    let (code, _, err) = m.run(&["kubeconfig", &name]).await;
    assert_eq!(code, 6, "{err}");
    assert!(err.contains(&hint), "{err}");
    let args = ["kubeconfig", &name, "--wait", "--timeout", "60"];
    let (done, ()) = tokio::join!(m.run(&args), async {
        tokio::time::sleep(Duration::from_millis(500)).await;
        app.operator(&name).await;
        app.status(&name, json!({"cpu": "0"})).await;
    });
    assert_eq!(done.0, 0, "{}", done.2);
    assert!(m.home.join(".kube/config").exists());

    let says = async |want: i32, args: &[&str], text: &str| {
        let (code, out, err) = m.run(args).await;
        assert_eq!((code, out.as_str()), (want, ""), "{args:?}: {err}");
        assert!(err.contains(text), "{args:?}: {err}");
    };
    says(7, &base, "Add --reuse").await;
    let reuse = [&base[..], &["--reuse"]].concat();
    says(0, &reuse, "is used again").await;
    says(0, &reuse, "It is deleted at").await;
    says(0, &[&reuse[..], &["--wait"]].concat(), "is used again").await;
    let other = [
        "create",
        &name,
        "--reuse",
        "--team",
        pay,
        "--profile",
        "bare",
    ];
    says(7, &other, "its profile is small, not bare").await;
    says(7, &reuse[..4], "Add --reuse").await;
    let no_team = ["create", &name, "--profile", "small", "--reuse"];
    says(7, &no_team, "--team is missing").await;
    let huge = unique("huge");
    says(
        7,
        &["create", &huge, "--profile", "huge"],
        "cpu: 1 of 4 used",
    )
    .await;
    let taken = unique("taken");
    app.kubectl_create(&taken, "somebody", pay).await;
    says(
        7,
        &["create", &taken, "--profile", "small", "--reuse"],
        "not available",
    )
    .await;
    says(1, &["create", "a--b", "--profile", "small"], "two dashes").await;

    let out: Value =
        serde_json::from_str(&m.ok(&["get", &name, "--output", "json"]).await).unwrap();
    let r = app.get(&format!("/api/v1/clusters/{name}"), &ann).await;
    for field in [
        "name",
        "phase",
        "owner",
        "ownerKind",
        "team",
        "profile",
        "endpoint",
        "applications",
        "expiryReason",
    ] {
        assert_eq!(out[field], r.body[field], "{field}");
        assert!(!out[field].is_null(), "{field}");
    }
    let list = m.ok(&["list"]).await;
    assert!(list.contains(&name), "{list}");
    assert!(list.lines().all(|l| l.chars().count() <= 80), "{list}");
    let (code, _, _) = m.run(&["get", "no-such-cluster"]).await;
    assert_eq!(code, 5);
}

#[tokio::test]
async fn a_missing_team_names_the_teams_to_choose_from() {
    let env = env_or_skip!();
    let s = served_with(&env, |c| c.limits.require_team = true).await;
    let ann = s.app.idp.jwt(&unique("ann"), &["dev", "pay"]);
    let (token, _) = s
        .app
        .api_token(&ann, &["clusters:read", "clusters:create"])
        .await;
    let m = Machine::new(&[("FC_TOKEN", &token), ("FC_CONSOLE", &s.origin)]);
    let (code, _, err) = m
        .run(&["create", &unique("demo"), "--profile", "small"])
        .await;
    assert_eq!(code, 2, "{err}");
    assert!(
        err.contains("--team: ") && err.contains(&s.app.pay),
        "{err}"
    );
}
