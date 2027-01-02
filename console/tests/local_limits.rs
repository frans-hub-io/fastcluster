//! What local accounts promise when several things happen at the same time, and when others try to get in the way.

mod common;

use std::time::{Duration, Instant};

use axum::Router;
use axum::body::Body;
use axum::http::{Method, Request, header};
use common::{App, Env, FIRST_PASSWORD, HOST, Idp, STATIC_ADMIN, logs, unique};
use fastcluster_console::audit::Audit;
use fastcluster_console::config::Config;
use fastcluster_console::db::Db;
use fastcluster_console::local;
use fastcluster_console::model::Sensitive;
use franshub_store_pg::PgPlatformStore;
use http_body_util::BodyExt;
use serde_json::{Value, json};
use tower::ServiceExt;

const OWN: &str = "correct horse battery";
const OTHER: &str = "another horse battery";
const HOME: &str = "198.51.100.7";

struct Answer {
    status: u16,
    headers: Vec<String>,
    body: Value,
    cookies: Vec<String>,
}

impl Answer {
    fn code(&self) -> &str {
        self.body["code"].as_str().unwrap_or_default()
    }

    fn cookie(&self, name: &str) -> Option<String> {
        let found = self.cookies.iter().find(|c| c.contains(name));
        found.cloned()
    }
}

/// One request with everything owned, so that it can run beside others.
async fn send(
    router: Router,
    method: Method,
    path: String,
    headers: Vec<(&'static str, String)>,
    body: Option<Value>,
) -> Answer {
    let mut rb = Request::builder()
        .method(method)
        .uri(path)
        .header(header::HOST, HOST)
        .header("x-franshub-request", "1");
    for (k, v) in headers {
        rb = rb.header(k, v);
    }
    let req = match body {
        Some(b) => rb
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(b.to_string())),
        None => rb.body(Body::empty()),
    };
    let r = router.oneshot(req.unwrap()).await.unwrap();
    let set = r.headers().get_all(header::SET_COOKIE).iter();
    let cookies = set
        .filter_map(|v| v.to_str().ok()?.split(';').next())
        .filter(|c| !c.ends_with('='))
        .map(String::from)
        .collect();
    let status = r.status().as_u16();
    let mut names: Vec<_> = r.headers().keys().map(|k| k.to_string()).collect();
    names.sort();
    let bytes = r.into_body().collect().await.unwrap().to_bytes();
    Answer {
        status,
        headers: names,
        body: serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        cookies,
    }
}

fn address(n: u32) -> String {
    format!("203.0.{}.{}", 113 + n / 250, 1 + n % 250)
}

/// A sign-in of a browser with this address and, when it has one, this cookie.
fn sign_in(
    app: &App,
    from: &str,
    cookie: Option<&str>,
    name: &str,
    password: &str,
) -> impl Future<Output = Answer> + Send + 'static {
    let mut headers = vec![("x-forwarded-for", from.to_string())];
    headers.extend(cookie.map(|c| ("cookie", c.to_string())));
    let body = json!({"name": name, "password": password});
    let path = "/api/v1/sign-in".to_string();
    send(app.router.clone(), Method::POST, path, headers, Some(body))
}

fn cookie(c: &str) -> Vec<(&'static str, String)> {
    vec![("cookie", c.to_string())]
}

fn behind_a_proxy(c: &mut Config) {
    c.server.trusted_proxies = vec!["0.0.0.0/32".parse().unwrap()];
}

/// A console behind a trusted proxy, and the session of its first administrator.
async fn console(env: &Env) -> (App, String) {
    let (database, idp) = (env.database().await, Idp::start().await);
    let app = env.local_with(&database, &idp, false, behind_a_proxy).await;
    let admin = first_sign_in(&app, "admin", FIRST_PASSWORD).await;
    (app, admin)
}

async fn first_sign_in(app: &App, name: &str, password: &str) -> String {
    let r = app.local_sign_in(name, password, Some(OWN)).await;
    assert_eq!(r.status, 204, "{}", r.text);
    r.session()
}

async fn add(app: &App, name: &str, groups: &[&str]) -> String {
    let body = json!({"name": name, "groups": groups});
    let r = app.post("/api/v1/people", STATIC_ADMIN, body).await;
    assert_eq!(r.status, 201, "{}", r.text);
    r.body["password"].as_str().unwrap().into()
}

async fn member(app: &App, name: &str, groups: &[&str]) -> String {
    first_sign_in(app, name, &add(app, name, groups).await).await
}

async fn me(app: &App, cookie: &str) -> common::Resp {
    app.with_cookie(Method::GET, "/api/v1/me", cookie).await
}

async fn people(app: &App) -> Vec<Value> {
    let r = app.get("/api/v1/people", STATIC_ADMIN).await;
    r.body["items"].as_array().unwrap().clone()
}

/// A time up to `most_ms` that differs from round to round.
fn pause(seed: u64, most_ms: u64) -> Duration {
    let x = seed
        .wrapping_mul(6364136223846793005)
        .wrapping_add(1442695040888963407);
    Duration::from_micros((x >> 33) % (most_ms * 1000))
}

/// The clock goes on by this much for every lock.
async fn later(app: &App, minutes: i32) {
    sqlx::query("update platform_local_ladders set since = since - make_interval(mins => $1), until = until - make_interval(mins => $1)")
        .bind(minutes)
        .execute(app.state.db.pool())
        .await
        .unwrap();
}

/// `n` wrong passwords at the same time, each from another address, through all of these replicas.
async fn guess(apps: &[&App], n: u32, cookie: Option<&str>, name: &str) {
    let all: Vec<_> = (0..n)
        .map(|i| {
            let app = apps[i as usize % apps.len()];
            tokio::spawn(sign_in(app, &address(i), cookie, name, "not the password"))
        })
        .collect();
    for t in all {
        let r = t.await.unwrap();
        assert_eq!((r.status, r.code()), (403, "wrong_password"));
    }
}

async fn blocked(app: &App, name: &str) -> Value {
    let all = people(app).await;
    let p = all.iter().find(|p| p["name"] == name).unwrap();
    p["local"]["blocked"].clone()
}

#[tokio::test]
async fn failed_sign_ins_block_in_steps_on_all_replicas() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let second = env
        .local_with(&app.database, &app.idp, false, behind_a_proxy)
        .await;
    let ann = member(&app, "ann", &["dev"]).await;
    let right = async |app: &App| sign_in(app, HOME, None, "ann", OWN).await;
    for (step, minutes) in [(1, 5), (2, 30), (3, 60 * 24 * 365)] {
        let before = app.audit_events("auth.login_failed").await.len();
        guess(&[&app, &second], 14, None, "ann").await;
        let failed = app
            .audit_events("auth.login_failed")
            .await
            .split_off(before);
        let wrong = failed
            .iter()
            .filter(|e| e["detail"]["reason"] == "wrong name or password");
        assert_eq!((failed.len(), wrong.count()), (14, 5), "step {step}");
        let now = blocked(&second, "ann").await;
        assert_eq!(now[0]["step"], step);
        assert_eq!(now[0]["knownBrowser"], false);
        assert!(
            now[0]["clientAddress"]
                .as_str()
                .unwrap()
                .starts_with("203.0.")
        );
        for app in [&app, &second] {
            let r = right(app).await;
            assert_eq!((r.status, r.code()), (403, "wrong_password"));
            assert!(r.cookies.is_empty());
        }
        assert_eq!(blocked(&app, "ann").await, now, "it gets no longer");
        later(&app, minutes - 1).await;
        assert_eq!(right(&second).await.status, 403);
        later(&app, 1).await;
        assert_eq!(blocked(&app, "ann").await == json!([]), step < 3);
    }
    assert_eq!(right(&app).await.status, 403, "until somebody unlocks it");
    assert_eq!(me(&app, &ann).await.status, 200, "open sessions go on");
    let locks = app.audit_events("account.lock").await;
    let steps: Vec<_> = locks.iter().map(|e| e["detail"]["step"].clone()).collect();
    assert_eq!(steps, [1, 2, 3]);
    let from = locks[0]["detail"]["clientAddress"].as_str().unwrap();
    assert!(from.starts_with("203.0."), "{from}");

    let path = "/api/v1/people/ann/unlock";
    let r = app.with_cookie(Method::POST, path, &admin).await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(blocked(&app, "ann").await, json!([]));
    let events = app.audit_events("account.unlock").await;
    assert_eq!(events[0]["principal"], "admin");
    assert!(events[0]["detail"]["clientAddress"].is_string());
    // The right password clears the counter: four more failures and nothing is blocked.
    for _ in 0..2 {
        guess(&[&second], 4, None, "ann").await;
        assert_eq!(right(&app).await.status, 204);
    }
}

#[tokio::test]
async fn a_known_browser_and_strangers_do_not_block_each_other() {
    let env = env_or_skip!();
    let (app, _) = console(&env).await;
    for name in ["ann", "ben"] {
        member(&app, name, &["dev"]).await;
    }
    let browser = async |name: &str| {
        let r = sign_in(&app, HOME, None, name, OWN).await;
        assert_eq!(r.status, 204);
        r.cookie("__Host-fastcluster_known=").unwrap()
    };
    let (desk, phone) = (browser("ann").await, browser("ann").await);
    assert_eq!(me(&app, &desk).await.status, 401, "it is no session");
    let enter = async |cookie: Option<&str>, name: &str| {
        let r = sign_in(&app, HOME, cookie, name, OWN).await;
        r.status
    };
    for minutes in [5, 30, 0] {
        guess(&[&app], 5, None, "ann").await;
        later(&app, minutes).await;
    }
    assert_eq!(enter(None, "ann").await, 403);
    assert_eq!(enter(Some(&desk), "ann").await, 204);
    assert_eq!(enter(None, "ann").await, 403, "the lock of others stays");
    assert_eq!(enter(None, "ben").await, 204);

    guess(&[&app], 8, Some(&phone), "ann").await;
    assert_eq!(enter(Some(&phone), "ann").await, 403);
    assert_eq!(enter(Some(&desk), "ann").await, 204, "each has its own");
    let now = blocked(&app, "ann").await;
    let steps: Vec<_> = now
        .as_array()
        .unwrap()
        .iter()
        .map(|b| (b["knownBrowser"].clone(), b["step"].clone()))
        .collect();
    assert_eq!(steps, [(json!(true), json!(1)), (json!(false), json!(3))]);

    // For another account the browser is like any other.
    guess(&[&app], 5, Some(&desk), "ben").await;
    assert_eq!(enter(None, "ben").await, 403);

    let r = app
        .post("/api/v1/people/ann/unlock", STATIC_ADMIN, json!({}))
        .await;
    assert_eq!(r.status, 204, "{}", r.text);
    for cookie in [None, Some(phone.as_str())] {
        assert_eq!(enter(cookie, "ann").await, 204, "one unlock for all");
    }

    // A reset ends the special place of the browsers, and every lock.
    guess(&[&app], 5, None, "ann").await;
    let path = "/api/v1/people/ann/password";
    let r = app.post(path, STATIC_ADMIN, json!({})).await;
    first_sign_in(&app, "ann", r.body["password"].as_str().unwrap()).await;
    guess(&[&app], 5, Some(&desk), "ann").await;
    assert_eq!(enter(None, "ann").await, 403);
}

#[tokio::test]
async fn the_own_password_changes_while_the_sign_in_is_blocked() {
    let env = env_or_skip!();
    let (app, _) = console(&env).await;
    let ann = member(&app, "ann", &["dev"]).await;
    guess(&[&app], 8, None, "ann").await;
    let change = async |old: &str| {
        let body = json!({"password": old, "newPassword": OTHER});
        let path = "/api/v1/password";
        app.browser(Method::POST, path, &ann, body).await
    };
    for _ in 0..4 {
        assert_eq!(change("not the password").await.code(), "wrong_password");
    }
    assert_eq!(change(OWN).await.status, 204);
    let r = sign_in(&app, HOME, None, "ann", OTHER).await;
    assert_eq!(r.status, 403, "others stay blocked");
}

#[tokio::test]
async fn sessions_have_a_counter_of_their_own_for_the_password() {
    let env = env_or_skip!();
    let (app, _) = console(&env).await;
    let ann = member(&app, "ann", &["dev"]).await;
    let change = async |old: &str| {
        let body = json!({"password": old, "newPassword": OTHER});
        let path = "/api/v1/password";
        let r = app.browser(Method::POST, path, &ann, body).await;
        r.status
    };
    for _ in 0..5 {
        assert_eq!(change("not the password").await, 403);
    }
    assert_eq!(change(OWN).await, 403);
    let r = sign_in(&app, HOME, None, "ann", OWN).await;
    assert_eq!(r.status, 204);
    assert_eq!(me(&app, &ann).await.status, 200);
}

#[tokio::test]
async fn a_lead_unblocks_the_people_of_the_own_team_only() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let lead = member(&app, "lead", &["pay-lead"]).await;
    let other = member(&app, "other", &["ship-lead"]).await;
    for (name, groups) in [
        ("paul", &["pay"][..]),
        ("petra", &["pay-view"]),
        ("shona", &["ship"]),
        ("both", &["pay", "ship"]),
        ("dora", &["pay", "dev"]),
        ("eli", &["every-lead"]),
        ("nora", &[]),
    ] {
        add(&app, name, groups).await;
        guess(&[&app], 5, None, name).await;
    }
    for name in ["lead", "admin"] {
        guess(&[&app], 5, None, name).await;
    }
    let list = async |cookie: &str, team: &str| {
        let path = format!("/api/v1/teams/{team}/blocked-sign-ins");
        let r = app.with_cookie(Method::GET, &path, cookie).await;
        let items = r.body["items"].as_array().cloned().unwrap_or_default();
        let names: Vec<_> = items
            .iter()
            .map(|p| p["name"].as_str().unwrap().to_string())
            .collect();
        (r.status, names.join(" "))
    };
    assert_eq!(list(&lead, &app.pay).await, (200, "paul petra".into()));
    assert_eq!(list(&lead, &app.ship).await.0, 404);
    assert_eq!(list(&other, &app.ship).await, (200, "shona".into()));
    let (status, all) = list(&admin, &app.pay).await;
    assert_eq!(
        (status, all.as_str()),
        (200, "both dora eli lead paul petra")
    );

    let unlock = async |cookie: &str, name: &str| {
        let path = format!("/api/v1/people/{name}/unlock");
        app.with_cookie(Method::POST, &path, cookie).await.status
    };
    for name in ["shona", "both", "dora", "eli", "nora", "admin", "nobody"] {
        assert_eq!(unlock(&lead, name).await, 404, "{name}");
    }
    assert_eq!(unlock(&lead, "lead").await, 403, "oneself");
    assert_eq!(unlock(&other, "paul").await, 404, "another team");
    let paul = member(&app, "paula", &["pay"]).await;
    assert_eq!(unlock(&paul, "petra").await, 403, "no lead");
    assert_eq!(list(&paul, &app.pay).await.0, 403);
    assert_ne!(blocked(&app, "paul").await, json!([]));
    assert_eq!(unlock(&lead, "paul").await, 204);
    assert_eq!(blocked(&app, "paul").await, json!([]));
    assert_ne!(blocked(&app, "admin").await, json!([]));

    // A lead does nothing else.
    for (method, path, body) in [
        (Method::POST, "petra/password", json!({})),
        (Method::POST, "petra/disable", json!({})),
        (Method::POST, "petra/enable", json!({})),
        (Method::PUT, "petra/groups", json!({"groups": []})),
        (Method::DELETE, "petra/account", json!({})),
    ] {
        let path = format!("/api/v1/people/{path}");
        let r = app.browser(method, &path, &lead, body).await;
        assert_eq!(r.status, 403, "{path}");
    }
    app.post("/api/v1/people/petra/disable", STATIC_ADMIN, json!({}))
        .await;
    assert_eq!(unlock(&lead, "petra").await, 204);
    let all = people(&app).await;
    let petra = all.iter().find(|p| p["name"] == "petra").unwrap();
    assert_eq!(petra["local"]["disabled"], true);

    // A manager without the rights of the account does not unblock it, one with every permission does.
    let olga = member(&app, "olga", &["operators"]).await;
    assert_eq!(unlock(&olga, "admin").await, 403);
    for name in ["shona", "both", "dora", "eli", "nora", "lead", "admin"] {
        assert_eq!(unlock(&admin, name).await, 204, "{name}");
    }
}

#[tokio::test]
async fn an_operator_unblocks_with_a_command() {
    let env = env_or_skip!();
    let (app, _) = console(&env).await;
    let db = Db::connect(&Sensitive::new(app.database.clone()))
        .await
        .unwrap();
    let audit = Audit::new(PgPlatformStore::new(db.pool().clone()).into());
    for minutes in [5, 30, 0] {
        guess(&[&app], 5, None, "admin").await;
        later(&app, minutes).await;
    }
    assert_eq!(sign_in(&app, HOME, None, "admin", OWN).await.status, 403);
    local::unlock_by_operator(&db, &audit, "admin")
        .await
        .unwrap();
    assert_eq!(sign_in(&app, HOME, None, "admin", OWN).await.status, 204);
    let e = local::unlock_by_operator(&db, &audit, "nobody").await;
    assert!(e.unwrap_err().to_string().contains("no local account"));

    guess(&[&app], 5, None, "admin").await;
    let password = local::reset_by_operator(&db, &audit, "admin")
        .await
        .unwrap();
    first_sign_in(&app, "admin", &password).await;
}

#[tokio::test]
async fn a_request_of_somebody_who_was_disabled_meanwhile_changes_nothing() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    for (i, (method, path, body)) in [
        (Method::POST, "admin/password", None),
        (Method::POST, "admin/disable", None),
        (Method::DELETE, "admin/account", None),
        (
            Method::PUT,
            "admin/groups",
            Some(json!({"groups": ["dev"]})),
        ),
        (Method::POST, "", Some(json!({"name": "eve", "groups": []}))),
    ]
    .into_iter()
    .enumerate()
    {
        let name = format!("ben{i}");
        let ben = member(&app, &name, &["ops"]).await;
        // Every change of an account waits for this lock, in the order of arrival.
        let lock = app.state.db.names_lock().await.unwrap();
        let disable = format!("/api/v1/people/{name}/disable");
        let router = app.router.clone();
        let disable = tokio::spawn(send(router, Method::POST, disable, cookie(&admin), None));
        tokio::time::sleep(Duration::from_millis(300)).await;
        let path = format!("/api/v1/people/{path}");
        let path = path.trim_end_matches('/').to_string();
        let late = send(app.router.clone(), method, path.clone(), cookie(&ben), body);
        let late = tokio::spawn(late);
        tokio::time::sleep(Duration::from_millis(600)).await;
        lock.commit().await.unwrap();
        assert_eq!(disable.await.unwrap().status, 200);
        assert_eq!(late.await.unwrap().status, 401, "{path}");
    }
    assert_eq!(me(&app, &admin).await.status, 200);
    assert!(people(&app).await.iter().all(|p| p["name"] != "eve"));
}

#[tokio::test]
async fn somebody_who_lost_rights_meanwhile_changes_nothing() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let ben = member(&app, "ben", &["ops"]).await;
    add(&app, "ann", &["dev"]).await;
    let lock = app.state.db.names_lock().await.unwrap();
    let less = send(
        app.router.clone(),
        Method::PUT,
        "/api/v1/people/ben/groups".into(),
        cookie(&admin),
        Some(json!({"groups": ["dev"]})),
    );
    let less = tokio::spawn(less);
    tokio::time::sleep(Duration::from_millis(300)).await;
    let path = "/api/v1/people/ann/disable".to_string();
    let late = send(app.router.clone(), Method::POST, path, cookie(&ben), None);
    let late = tokio::spawn(late);
    tokio::time::sleep(Duration::from_millis(600)).await;
    lock.commit().await.unwrap();
    assert_eq!(less.await.unwrap().status, 204);
    assert!(matches!(late.await.unwrap().status, 401 | 403));
    assert_eq!(me(&app, &ben).await.status, 200, "the session goes on");
}

#[tokio::test]
async fn a_manager_gives_and_takes_only_what_they_have() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let olga = member(&app, "olga", &["operators"]).await;
    member(&app, "pia", &["pay-connect"]).await;
    let post = async |path: &str, body: Value| {
        let path = format!("/api/v1/people{path}");
        app.browser(Method::POST, &path, &olga, body).await
    };
    for group in ["ops", "audit", "pay-connect", "pay", "every-lead"] {
        let r = post("", json!({"name": "eve", "groups": [group]})).await;
        assert_eq!((r.status, r.code()), (403, "forbidden"), "{group}");
    }
    for (method, path) in [
        (Method::POST, "admin/disable"),
        (Method::DELETE, "admin/account"),
        (Method::POST, "admin/password"),
        (Method::POST, "pia/disable"),
        (Method::DELETE, "pia/account"),
        (Method::POST, "pia/password"),
    ] {
        let to = format!("/api/v1/people/{path}");
        let r = app.with_cookie(method, &to, &olga).await;
        assert_eq!((r.status, r.code()), (403, "forbidden"), "{path}");
    }
    assert_eq!(me(&app, &admin).await.status, 200);

    // What she has herself she gives, also together with a team of hers.
    let r = post("", json!({"name": "eve", "groups": ["operators"]})).await;
    assert_eq!(r.status, 201, "{}", r.text);
    let r = post("/eve/disable", Value::Null).await;
    assert_eq!(r.status, 200, "{}", r.text);
    let both = member(&app, "otto", &["operators", "pay-connect"]).await;
    let body = json!({"name": "paul", "groups": ["pay-connect"]});
    let r = app.browser(Method::POST, "/api/v1/people", &both, body);
    assert_eq!(r.await.status, 201);
    // Somebody with every permission manages the members of every team.
    for name in ["pia", "paul"] {
        let path = format!("/api/v1/people/{name}/disable");
        let r = app.with_cookie(Method::POST, &path, &admin).await;
        assert_eq!(r.status, 200, "{}", r.text);
    }
}

#[tokio::test]
async fn an_account_has_only_groups_that_a_binding_names() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    add(&app, "ann", &["dev"]).await;
    let body = json!({"groups": ["dev", "next-year"]});
    let path = "/api/v1/people/ann/groups";
    let r = app.browser(Method::PUT, path, &admin, body).await;
    assert_eq!((r.status, r.code()), (400, "bad_request"), "{}", r.text);
    let body = json!({"name": "eve", "groups": ["next-year"]});
    let path = "/api/v1/people";
    let r = app.browser(Method::POST, path, &admin, body).await;
    assert_eq!(r.status, 400, "{}", r.text);
}

#[tokio::test]
async fn a_name_in_other_letters_is_the_same_name() {
    let env = env_or_skip!();
    let idp = Idp::start().await;
    let app = env.local(&env.database().await, &idp, true).await;
    first_sign_in(&app, "admin", FIRST_PASSWORD).await;
    let to = async |sub: &str, name: &str| {
        let r = idp.callback(&app, sub, name, &["dev"]).await;
        r.headers["location"].to_str().unwrap().to_string()
    };
    let refused = to("sub-Admin", "Admin").await;
    assert!(refused.ends_with("loginError=name_taken"), "{refused}");
    let bearer = idp.jwt("ADMIN", &["dev"]);
    assert_eq!(app.get("/api/v1/me", &bearer).await.status, 403);

    // Two such names of an earlier time go on, each on its own.
    idp.sign_in(&app, "pete", &["dev"]).await;
    app.sql("update console_people set name = 'Admin' where name = 'pete'")
        .await;
    let again = to("sub-pete", "Admin").await;
    assert!(!again.contains("loginError"), "{again}");
    assert_eq!(app.local_sign_in("admin", OWN, None).await.status, 204);
}

#[tokio::test]
async fn attempts_for_an_account_are_recorded_whatever_else_fails() {
    let env = env_or_skip!();
    let (app, _) = console(&env).await;
    let mut n = 0;
    for round in 0..6 {
        let noise: Vec<_> = (0..25)
            .map(|i| {
                n += 1;
                let name = format!("nobody{round}x{i}");
                tokio::spawn(sign_in(&app, &address(n), None, &name, "x"))
            })
            .collect();
        for t in noise {
            t.await.unwrap();
        }
    }
    for i in 0..5 {
        let guess = format!("a guess number {i}");
        let r = sign_in(&app, &address(200 + i), None, "admin", &guess).await;
        assert_eq!((r.status, r.code()), (403, "wrong_password"));
    }
    let failed = app.audit_events("auth.login_failed").await;
    let of_admin = failed.iter().filter(|e| e["principal"] == "admin").count();
    assert_eq!(of_admin, 5);
}

#[tokio::test]
async fn a_one_time_password_ends_after_a_week() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let until = async |name: &str| {
        let all = people(&app).await;
        let p = all.iter().find(|p| p["name"] == name).unwrap();
        p["local"]["passwordUntil"].clone()
    };
    let over = "update platform_local_accounts set one_time_until = now() - interval '1 second' where must_change";
    let created = add(&app, "ann", &["dev"]).await;
    assert!(until("ann").await.is_string());
    app.sql(over).await;
    let r = app.local_sign_in("ann", &created, Some(OWN)).await;
    assert_eq!((r.status, r.code()), (403, "wrong_password"));

    let path = "/api/v1/people/ann/password";
    let r = app.with_cookie(Method::POST, path, &admin).await;
    let end: chrono::DateTime<chrono::Utc> =
        serde_json::from_value(r.body["validUntil"].clone()).unwrap();
    let hours = (end - chrono::Utc::now()).num_hours();
    assert!((167..=168).contains(&hours), "{hours}");
    first_sign_in(&app, "ann", r.body["password"].as_str().unwrap()).await;
    assert_eq!(until("ann").await, Value::Null);
    app.sql(over).await;
    assert_eq!(app.local_sign_in("ann", OWN, None).await.status, 204);

    let idp = Idp::start().await;
    let other = env.local(&env.database().await, &idp, false).await;
    let all = people(&other).await;
    assert_eq!(all[0]["local"]["mustChangePassword"], true);
    assert_eq!(all[0]["local"]["passwordUntil"], Value::Null, "the first");
}

#[tokio::test]
async fn a_proxy_without_a_name_is_in_the_log() {
    let env = env_or_skip!();
    let (database, idp) = (env.database().await, Idp::start().await);
    let app = env.local(&database, &idp, false).await;
    let path = "/api/v1/sign-in-help";
    let headers = [("x-forwarded-for", HOME)];
    let r = app.request(Method::GET, path, &headers, None).await;
    assert_eq!(r.status, 200);
    assert!(logs().contains("server.trustedProxies does not name its address"));
}

#[tokio::test]
async fn every_refused_sign_in_has_the_same_answer_and_work() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    for name in ["ann", "gone", "shut"] {
        member(&app, name, &["dev"]).await;
    }
    let path = "/api/v1/people/gone/disable";
    let r = app.with_cookie(Method::POST, path, &admin).await;
    assert_eq!(r.status, 200);
    let ended = add(&app, "late", &["dev"]).await;
    app.sql("update platform_local_accounts set one_time_until = now() where must_change")
        .await;
    for minutes in [5, 30, 0] {
        guess(&[&app], 5, None, "shut").await;
        later(&app, minutes).await;
    }
    let cases = [
        ("ann", "not the password"),
        ("nobody", OWN),
        ("gone", OWN),
        ("late", ended.as_str()),
        ("shut", OWN),
        ("shut", "not the password"),
        ("no name", OWN),
    ];
    let mut times = vec![Vec::new(); cases.len()];
    let mut answers = Vec::new();
    for round in 0..4 {
        for (i, (name, password)) in cases.into_iter().enumerate() {
            let from = address(round * 10 + i as u32);
            let start = Instant::now();
            let r = sign_in(&app, &from, None, name, password).await;
            times[i].push(start.elapsed());
            assert!(r.cookies.is_empty());
            answers.push((r.status, r.headers, r.body));
        }
    }
    assert_eq!(answers[0].0, 403);
    assert!(answers.iter().all(|a| *a == answers[0]), "{answers:?}");
    for t in &mut times {
        t.sort();
    }
    let middle = times.iter().map(|t| t[2]);
    let (least, most) = (middle.clone().min().unwrap(), middle.max().unwrap());
    assert!(most < least * 2, "{times:?}");
}

#[tokio::test]
async fn a_sign_in_does_not_outlive_the_end_of_the_access() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let mut n = 0;
    let mut next = || {
        n += 1;
        address(n)
    };
    for round in 0..5u64 {
        for (kind, method, path) in [
            ("disable", Method::POST, "disable"),
            ("reset", Method::POST, "password"),
            ("delete", Method::DELETE, "account"),
            ("change", Method::POST, ""),
        ] {
            let name = format!("p{round}{kind}");
            let own = member(&app, &name, &["dev"]).await;
            let mut sign_ins = Vec::new();
            for i in 0..4u64 {
                let request = sign_in(&app, &next(), None, &name, OWN);
                let wait = pause(round * 31 + i * 7 + kind.len() as u64, 70);
                sign_ins.push(tokio::spawn(async move {
                    tokio::time::sleep(wait).await;
                    request.await
                }));
            }
            let (path, by, body) = match kind {
                "change" => (
                    "/api/v1/password".to_string(),
                    cookie(&own),
                    Some(json!({"password": OWN, "newPassword": OTHER})),
                ),
                _ => (
                    format!("/api/v1/people/{name}/{path}"),
                    cookie(&admin),
                    None,
                ),
            };
            tokio::time::sleep(pause(round * 17 + kind.len() as u64, 90)).await;
            let end = send(app.router.clone(), method, path, by, body).await;
            assert!(matches!(end.status, 200 | 204), "{kind}: {}", end.status);
            let mut sessions = vec![own];
            for t in sign_ins {
                let r = t.await.unwrap();
                assert!(matches!(r.status, 204 | 403), "{kind}: {}", r.status);
                sessions.extend(r.cookie("fastcluster_session="));
            }
            for s in &sessions {
                let headers = vec![("cookie", s.clone()), ("x-forwarded-for", next())];
                let path = "/api/v1/me".to_string();
                let r = send(app.router.clone(), Method::GET, path, headers, None).await;
                assert_eq!(r.status, 401, "{kind} in round {round}");
            }
            if let Some(new) = end.cookie("fastcluster_session=") {
                assert_eq!(me(&app, &new).await.status, 200, "the change itself");
            }
        }
    }
}

#[tokio::test]
async fn one_administrator_stays_whatever_comes_at_once() {
    let env = env_or_skip!();
    let (app, _) = console(&env).await;
    let administrators = async || -> Vec<String> {
        let manages = |p: &&Value| {
            let groups = p["local"]["groups"].as_array();
            let named = |g: &Value| g == "ops" || g == "fastcluster-local-administrators";
            p["local"]["disabled"] == false && groups.is_some_and(|g| g.iter().any(named))
        };
        let all = people(&app).await;
        let names = all.iter().filter(manages);
        names
            .map(|p| p["name"].as_str().unwrap().to_string())
            .collect()
    };
    for round in 0..4u64 {
        for i in 0..4 {
            add(&app, &format!("a{round}x{i}"), &["ops"]).await;
        }
        let mut tasks = Vec::new();
        for (i, name) in administrators().await.into_iter().enumerate() {
            let (method, what, body) = match (i as u64 + round) % 3 {
                0 => (Method::POST, "disable", None),
                1 => (Method::DELETE, "account", None),
                _ => (Method::PUT, "groups", Some(json!({"groups": ["dev"]}))),
            };
            let token = vec![("authorization", format!("Bearer {STATIC_ADMIN}"))];
            let path = format!("/api/v1/people/{name}/{what}");
            let request = send(app.router.clone(), method, path, token, body);
            let wait = pause(round * 13 + i as u64, 20);
            tasks.push(tokio::spawn(async move {
                tokio::time::sleep(wait).await;
                request.await
            }));
        }
        let mut last = 0;
        for t in tasks {
            last += usize::from(t.await.unwrap().code() == "last_administrator");
        }
        assert_eq!((last, administrators().await.len()), (1, 1));
    }
}

#[tokio::test]
async fn the_routes_of_accounts_refuse_other_sites() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    add(&app, "ann", &["dev"]).await;
    for (method, path, body) in [
        (
            Method::POST,
            "/api/v1/people",
            Some(json!({"name": "eve", "groups": ["ops"]})),
        ),
        (Method::POST, "/api/v1/people/ann/password", None),
        (
            Method::PUT,
            "/api/v1/people/ann/groups",
            Some(json!({"groups": ["ops"]})),
        ),
        (Method::POST, "/api/v1/people/ann/disable", None),
        (Method::POST, "/api/v1/people/ann/enable", None),
        (Method::DELETE, "/api/v1/people/ann/account", None),
        (
            Method::POST,
            "/api/v1/password",
            Some(json!({"password": OWN, "newPassword": OTHER})),
        ),
    ] {
        let plain = [("cookie", admin.as_str())];
        let r = app.request(method.clone(), path, &plain, body.clone());
        assert_eq!(r.await.status, 403, "{path} without the header");
        let other = [
            ("cookie", admin.as_str()),
            ("x-franshub-request", "1"),
            ("origin", "https://other.example.com"),
        ];
        let r = app.request(method, path, &other, body).await;
        assert_eq!(r.status, 403, "{path} from another site");
    }
    let all = people(&app).await;
    let ann = all.iter().find(|p| p["name"] == "ann").unwrap();
    assert_eq!(ann["local"]["disabled"], false);
    assert_eq!(ann["local"]["groups"], json!(["dev"]));
}

#[tokio::test]
async fn a_confirmed_program_gets_no_token_after_the_access_has_ended() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    for end in ["password", "disable"] {
        let name = format!("ann-{end}");
        let ann = member(&app, &name, &["dev"]).await;
        let start = Some(json!({}));
        let r = app
            .request(Method::POST, "/api/v1/logins", &[], start)
            .await;
        assert_eq!(r.status, 201, "{}", r.text);
        let secret = json!({"secret": r.body["secret"]});
        let decision = json!({"code": r.body["userCode"], "confirm": true});
        let path = "/api/v1/logins/decide";
        let r = app.browser(Method::POST, path, &ann, decision).await;
        assert_eq!(r.status, 204, "{}", r.text);
        let path = format!("/api/v1/people/{name}/{end}");
        let r = app.with_cookie(Method::POST, &path, &admin).await;
        assert_eq!(r.status, 200, "{}", r.text);
        let path = "/api/v1/logins/token";
        let r = app.request(Method::POST, path, &[], Some(secret)).await;
        assert_eq!(r.status, 401, "{}", r.text);
    }
}

#[tokio::test]
async fn an_installation_from_before_local_accounts_goes_on() {
    let env = env_or_skip!();
    let database = env.database().await;
    let idp = Idp::start().await;
    let old = env.replica(&database, &idp).await;
    let nina = idp.sign_in(&old, "nina", &["ops"]).await;
    let body = json!({"name": "agent", "permissions": ["clusters:read"]});
    let r = old
        .browser(Method::POST, "/api/v1/tokens", &nina, body)
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    let personal = r.body["token"].as_str().unwrap().to_string();
    let cluster = unique("c");
    let r = old.create(&idp.jwt("nina", &["ops"]), &cluster).await;
    assert_eq!(r.status, 201, "{}", r.text);
    for sql in [
        "drop table platform_local_devices",
        "drop table platform_local_accounts",
        "delete from platform_schema_migrations where version = 13",
        "drop table console_first_administrator",
    ] {
        old.sql(sql).await;
    }

    let new = env.local(&database, &idp, true).await;
    let r = me(&new, &nina).await;
    assert_eq!((r.status, &r.body["owner"]), (200, &json!("nina")));
    assert_eq!(r.body["localAccount"], false);
    assert_eq!(new.get("/api/v1/me", &personal).await.status, 200);
    let path = format!("/api/v1/clusters/{cluster}");
    assert_eq!(new.with_cookie(Method::GET, &path, &nina).await.status, 200);
    let admin = first_sign_in(&new, "admin", FIRST_PASSWORD).await;
    let body = json!({"name": "nina", "groups": ["ops"]});
    let r = new
        .browser(Method::POST, "/api/v1/people", &admin, body)
        .await;
    assert_eq!(r.code(), "name_taken", "{}", r.text);
}
