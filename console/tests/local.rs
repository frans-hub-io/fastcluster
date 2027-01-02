mod common;

use axum::http::Method;
use common::{App, Env, FIRST_PASSWORD, Idp, ORIGIN, STATIC_ADMIN, logs};
use fastcluster_console::db::Db;
use fastcluster_console::model::Sensitive;
use fastcluster_console::{audit::Audit, local};
use franshub_store_pg::PgPlatformStore;
use serde_json::{Value, json};

const OWN: &str = "correct horse battery";
const OTHER: &str = "another horse battery";

/// A console without an identity provider, and the session of its first administrator.
async fn console(env: &Env) -> (App, String) {
    let app = env
        .local(&env.database().await, &Idp::start().await, false)
        .await;
    let admin = first_sign_in(&app, "admin", FIRST_PASSWORD).await;
    (app, admin)
}

async fn first_sign_in(app: &App, name: &str, password: &str) -> String {
    let r = app.local_sign_in(name, password, Some(OWN)).await;
    assert_eq!(r.status, 204, "{}", r.text);
    r.session()
}

/// Adds a person and returns the one-time password.
async fn add(app: &App, admin: &str, name: &str, groups: &[&str]) -> String {
    let body = json!({"name": name, "groups": groups});
    let r = app
        .browser(Method::POST, "/api/v1/people", admin, body)
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    r.body["password"].as_str().unwrap().into()
}

async fn person(app: &App, admin: &str, name: &str) -> Value {
    let r = app.with_cookie(Method::GET, "/api/v1/people", admin).await;
    let items = r.body["items"].as_array().unwrap();
    let found = items.iter().find(|p| p["name"] == name);
    found.cloned().unwrap_or(Value::Null)
}

async fn me(app: &App, cookie: &str) -> common::Resp {
    app.with_cookie(Method::GET, "/api/v1/me", cookie).await
}

async fn act(app: &App, admin: &str, method: Method, path: &str) -> common::Resp {
    let path = format!("/api/v1/people/{path}");
    app.with_cookie(method, &path, admin).await
}

/// A personal token from a browser session.
async fn token(app: &App, cookie: &str) -> String {
    let body = json!({"name": "agent", "permissions": ["clusters:read"]});
    let r = app
        .browser(Method::POST, "/api/v1/tokens", cookie, body)
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    r.body["token"].as_str().unwrap().into()
}

#[tokio::test]
async fn the_first_administrator_changes_the_password_and_signs_in() {
    let env = env_or_skip!();
    let database = env.database().await;
    let idp = Idp::start().await;
    let app = env.local(&database, &idp, false).await;

    let help = app
        .request(Method::GET, "/api/v1/sign-in-help", &[], None)
        .await;
    assert_eq!(
        (&help.body["local"], &help.body["oidc"]),
        (&json!(true), &json!(false))
    );
    let r = app.local_sign_in("admin", FIRST_PASSWORD, None).await;
    assert_eq!((r.status, r.code()), (403, "password_change_required"));
    assert!(!r.headers.contains_key("set-cookie"));
    for (weak, why) in [
        ("short", "12 to 256"),
        ("password1234", "common"),
        (FIRST_PASSWORD, "old one"),
    ] {
        let r = app.local_sign_in("admin", FIRST_PASSWORD, Some(weak)).await;
        assert_eq!((r.status, r.code()), (400, "weak_password"), "{}", r.text);
        assert!(r.text.contains(why), "{}", r.text);
    }

    let r = app.local_sign_in("admin", FIRST_PASSWORD, Some(OWN)).await;
    assert_eq!(r.status, 204, "{}", r.text);
    let set = r.headers["set-cookie"].to_str().unwrap();
    for flag in [
        "__Host-fastcluster_session=",
        "Path=/",
        "HttpOnly",
        "Secure",
        "SameSite=Lax",
    ] {
        assert!(set.contains(flag), "{set}");
    }
    assert_eq!(r.headers["cache-control"], "no-store");
    let admin = r.session();
    let r = me(&app, &admin).await;
    assert_eq!(r.body["owner"], "admin");
    assert_eq!(r.body["localAccount"], true);
    assert_eq!(r.body["globalRoles"], json!(["admin"]));

    let r = app.local_sign_in("admin", FIRST_PASSWORD, None).await;
    assert_eq!((r.status, r.code()), (403, "wrong_password"));
    let r = app.local_sign_in("admin", OWN, Some(OTHER)).await;
    assert_eq!((r.status, r.code()), (400, "bad_request"));
    let again = app.local_sign_in("admin", OWN, None).await;
    assert_eq!(again.status, 204);
    assert_ne!(again.session(), admin, "every sign-in has a new session");

    // A restart makes no second account and brings no old password back.
    let next = env.local(&database, &idp, false).await;
    let r = next.local_sign_in("admin", FIRST_PASSWORD, None).await;
    assert_eq!(r.code(), "wrong_password");
    assert_eq!(me(&next, &admin).await.status, 200);
    assert_eq!(app.audit_events("account.create").await.len(), 1);

    let r = app.with_cookie(Method::POST, "/auth/logout", &admin).await;
    assert_eq!(r.body, json!({"loggedOut": true}));
    assert_eq!(me(&app, &admin).await.status, 401);
    for path in ["/auth/login", "/auth/callback"] {
        assert_eq!(app.request(Method::GET, path, &[], None).await.status, 404);
    }
}

#[tokio::test]
async fn every_wrong_attempt_has_the_same_answer() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let password = add(&app, &admin, "ann", &["dev"]).await;
    add(&app, &admin, "off", &["dev"]).await;
    let off = first_sign_in(&app, "off", &reset(&app, &admin, "off").await).await;
    assert_eq!(
        act(&app, &admin, Method::POST, "off/disable").await.status,
        200
    );
    assert_eq!(me(&app, &off).await.status, 401);

    let mut answers = Vec::new();
    for (name, password) in [
        ("ann", "wrong"),
        ("nobody", OWN),
        ("off", OWN),
        ("", ""),
        ("no\0body", OWN),
        ("ann", &"x".repeat(5000)),
    ] {
        let r = app.local_sign_in(name, password, None).await;
        answers.push((r.status, r.text));
    }
    assert_eq!(answers[0].0, 403);
    assert!(answers.iter().all(|a| *a == answers[0]), "{answers:?}");

    // The names that no account has, and no password, are in the audit log or the other logs.
    let failed = app.audit_events("auth.login_failed").await;
    let names: Vec<_> = failed.iter().map(|e| e["principal"].as_str()).collect();
    for name in ["ann", "off", "unknown"] {
        assert!(names.contains(&Some(name)), "{names:?}");
    }
    let r = first_sign_in(&app, "ann", &password).await;
    assert_eq!(me(&app, &r).await.status, 200);
    let text = app.audit_text().await + &logs();
    for secret in [OWN, FIRST_PASSWORD, &password, "$argon2id$", "nobody"] {
        assert!(!text.contains(secret), "{secret}");
    }
}

async fn reset(app: &App, admin: &str, name: &str) -> String {
    let r = act(app, admin, Method::POST, &format!("{name}/password")).await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert_eq!(r.headers["cache-control"], "no-store");
    r.body["password"].as_str().unwrap().into()
}

#[tokio::test]
async fn a_sign_in_comes_from_the_page_of_the_console() {
    let env = env_or_skip!();
    let (app, _) = console(&env).await;
    let body = || Some(json!({"name": "admin", "password": OWN}));
    let path = "/api/v1/sign-in";
    for (headers, want) in [
        (vec![], 403),
        (
            vec![
                ("x-franshub-request", "1"),
                ("origin", "https://evil.example.com"),
            ],
            403,
        ),
        (vec![("x-franshub-request", "1"), ("origin", ORIGIN)], 204),
    ] {
        let r = app.request(Method::POST, path, &headers, body()).await;
        assert_eq!(r.status, want, "{headers:?} {}", r.text);
    }
    assert!(app.audit_events("auth.login_failed").await.is_empty());
}

#[tokio::test]
async fn failures_count_for_the_address_and_successes_do_not() {
    let env = env_or_skip!();
    let (app, _) = console(&env).await;
    for _ in 0..35 {
        assert_eq!(app.local_sign_in("admin", OWN, None).await.status, 204);
    }
    // Names of their own, so that no delay for one account comes in between.
    let mut limited = 0;
    for i in 0..40 {
        let r = app.local_sign_in(&format!("x{i}"), OWN, None).await;
        limited += usize::from(r.status == 429);
    }
    assert!((5..=10).contains(&limited), "{limited}");
    let r = app.local_sign_in("admin", OWN, None).await;
    assert_eq!(r.status, 429);
    assert!(r.headers.contains_key("retry-after"));
}

#[tokio::test]
async fn a_changed_password_ends_the_other_sessions() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let ann = first_sign_in(&app, "ann", &add(&app, &admin, "ann", &["dev"]).await).await;
    let phone = app.local_sign_in("ann", OWN, None).await.session();
    let personal = token(&app, &ann).await;
    let change = async |cookie: &str, old: &str, new: &str| {
        let body = json!({"password": old, "newPassword": new});
        app.browser(Method::POST, "/api/v1/password", cookie, body)
            .await
    };
    assert_eq!(change(&ann, "wrong", OTHER).await.code(), "wrong_password");
    assert_eq!(change(&ann, OWN, "short").await.code(), "weak_password");
    assert_eq!(me(&app, &phone).await.status, 200);

    let r = change(&ann, OWN, OTHER).await;
    assert_eq!(r.status, 204, "{}", r.text);
    let next = r.session();
    assert_eq!(me(&app, &next).await.status, 200);
    for old in [&ann, &phone] {
        assert_eq!(me(&app, old).await.status, 401);
    }
    assert_eq!(app.get("/api/v1/me", &personal).await.status, 200);
    let r = app.local_sign_in("ann", OWN, None).await;
    assert_eq!(r.code(), "wrong_password");

    // Neither a token nor somebody from the identity provider has a password here.
    let body = json!({"password": OTHER, "newPassword": OWN});
    for token in [personal.as_str(), STATIC_ADMIN] {
        let r = app.post("/api/v1/password", token, body.clone()).await;
        assert_eq!(r.code(), "sign_in_required", "{}", r.text);
    }

    let one_time = reset(&app, &admin, "ann").await;
    assert_eq!(me(&app, &next).await.status, 401, "a reset ends sessions");
    assert_eq!(app.local_sign_in("ann", OTHER, None).await.status, 403);
    assert_eq!(
        person(&app, &admin, "ann").await["local"]["mustChangePassword"],
        true
    );
    first_sign_in(&app, "ann", &one_time).await;
    assert_eq!(app.audit_events("account.change_password").await.len(), 1);
}

#[tokio::test]
async fn local_people_work_like_everybody_and_lose_it_all() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let groups = ["dev", "pay", "pay-lead"];
    let ann = first_sign_in(&app, "ann", &add(&app, &admin, "ann", &groups).await).await;
    let cluster = common::unique("local");
    let body = json!({"name": cluster, "profile": "small"});
    let r = app
        .browser(Method::POST, "/api/v1/clusters", &ann, body)
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    assert_eq!(app.owner(&cluster).await, ("User".into(), "ann".into()));

    // No identity provider confirms anybody, and nothing asks for it after an hour.
    let personal = token(&app, &ann).await;
    app.age_all().await;
    assert_eq!(me(&app, &ann).await.status, 200);
    assert_eq!(app.get("/api/v1/me", &personal).await.status, 200);

    // A robot of the team.
    let body = json!({"team": app.pay, "name": "ci"});
    let r = app
        .browser(Method::POST, "/api/v1/robots", &ann, body)
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    let path = format!("/api/v1/robots/{}/ci/tokens", app.pay);
    let body = json!({"name": "pipeline", "permissions": ["clusters:read"]});
    let r = app.browser(Method::POST, &path, &ann, body).await;
    assert_eq!(r.status, 201, "{}", r.text);
    let robot = r.body["token"].as_str().unwrap().to_string();

    // The program `fastcluster`.
    let r = app
        .request(Method::POST, "/api/v1/logins", &[], Some(json!({})))
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    let (secret, code) = (r.body["secret"].clone(), r.body["userCode"].clone());
    let body = json!({"code": code, "confirm": true});
    let r = app
        .browser(Method::POST, "/api/v1/logins/decide", &ann, body)
        .await;
    assert_eq!(r.status, 204, "{}", r.text);
    let body = Some(json!({"secret": secret}));
    let r = app
        .request(Method::POST, "/api/v1/logins/token", &[], body)
        .await;
    assert_eq!(r.status, 200, "{}", r.text);
    let program = r.body["token"].as_str().unwrap().to_string();
    assert_eq!(app.get("/api/v1/me", &program).await.body["owner"], "ann");

    let r = act(&app, &admin, Method::DELETE, "ann/account").await;
    assert_eq!(r.code(), "clusters_owned", "{}", r.text);
    assert_eq!(me(&app, &ann).await.status, 200);

    let r = act(&app, &admin, Method::POST, "ann/disable").await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert_eq!(r.body["tokens"], 2);
    assert_eq!(r.body["robotTokens"].as_array().unwrap().len(), 1);
    assert_eq!(me(&app, &ann).await.status, 401);
    for token in [&personal, &program, &robot] {
        assert_eq!(app.get("/api/v1/me", token).await.status, 401);
    }
    assert_eq!(person(&app, &admin, "ann").await["local"]["disabled"], true);

    let r = act(&app, &admin, Method::POST, "ann/enable").await;
    assert_eq!(r.status, 204, "{}", r.text);
    let ann = app.local_sign_in("ann", OWN, None).await.session();
    assert_eq!(app.get("/api/v1/me", &personal).await.status, 401);
    let path = format!("/api/v1/clusters/{cluster}");
    let r = app.with_cookie(Method::DELETE, &path, &ann).await;
    assert!((200..300).contains(&r.status), "{}", r.text);
    app.gone(&cluster).await;

    let r = act(&app, &admin, Method::DELETE, "ann/account").await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(me(&app, &ann).await.status, 401);
    assert_eq!(
        app.local_sign_in("ann", OWN, None).await.code(),
        "wrong_password"
    );
    assert_eq!(person(&app, &admin, "ann").await, Value::Null);
    let again = add(&app, &admin, "ann", &["dev"]).await;
    first_sign_in(&app, "ann", &again).await;
    for action in [
        "account.create",
        "account.disable",
        "account.enable",
        "account.delete",
        "access.release.denied",
    ] {
        assert!(!app.audit_events(action).await.is_empty(), "{action}");
    }
}

#[tokio::test]
async fn groups_change_at_once() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let ann = first_sign_in(
        &app,
        "ann",
        &add(&app, &admin, "ann", &["dev", "view"]).await,
    )
    .await;
    let personal = token(&app, &ann).await;
    let set = async |groups: Value| {
        let body = json!({"groups": groups});
        app.browser(Method::PUT, "/api/v1/people/ann/groups", &admin, body)
            .await
    };
    assert_eq!(set(json!(["view", "view"])).await.status, 204);
    let r = me(&app, &ann).await;
    assert_eq!(r.body["groups"], json!(["view"]));
    assert_eq!(r.body["roles"], json!(["viewer"]));
    for bad in [json!([""]), json!([" x"]), json!(vec!["x"; 51])] {
        assert_eq!(set(bad).await.status, 400);
    }
    assert_eq!(set(json!(["nothing"])).await.status, 204);
    assert_eq!(me(&app, &ann).await.status, 403);
    assert_eq!(person(&app, &admin, "ann").await["local"]["access"], false);
    let r = app.local_sign_in("ann", OWN, None).await;
    assert_eq!((r.status, r.code()), (403, "forbidden"));
    // A token does not get a group back that the person had lost.
    assert_eq!(set(json!(["dev"])).await.status, 204);
    assert_eq!(app.get("/api/v1/me", &personal).await.status, 401);
    assert_eq!(me(&app, &ann).await.status, 200);
}

#[tokio::test]
async fn the_last_administrator_stays_without_an_identity_provider() {
    let env = env_or_skip!();
    let database = env.database().await;
    let idp = Idp::start().await;
    let app = env.local(&database, &idp, false).await;
    let admin = first_sign_in(&app, "admin", FIRST_PASSWORD).await;
    add(&app, &admin, "ann", &["dev"]).await;
    let nothing = json!({"groups": ["dev"]});
    let groups = "/api/v1/people/admin/groups";
    for r in [
        act(&app, &admin, Method::POST, "admin/disable").await,
        act(&app, &admin, Method::DELETE, "admin/account").await,
        app.browser(Method::PUT, groups, &admin, nothing.clone())
            .await,
    ] {
        assert_eq!((r.status, r.code()), (409, "last_administrator"));
    }
    assert_eq!(me(&app, &admin).await.status, 200);

    // Two administrators who disable each other at the same time.
    add(&app, &admin, "ben", &["ops"]).await;
    let (a, b) = tokio::join!(
        app.call(
            Method::POST,
            "/api/v1/people/ben/disable",
            STATIC_ADMIN,
            None
        ),
        app.call(
            Method::POST,
            "/api/v1/people/admin/disable",
            STATIC_ADMIN,
            None
        ),
    );
    let mut codes = [a.status, b.status];
    codes.sort();
    assert_eq!(codes, [200, 409], "{} {}", a.text, b.text);

    let both = env.local(&database, &idp, true).await;
    for name in ["admin", "ben"] {
        let path = format!("/api/v1/people/{name}/disable");
        let r = both.call(Method::POST, &path, STATIC_ADMIN, None).await;
        assert_eq!(r.status, 200, "{}", r.text);
    }
}

#[tokio::test]
async fn a_name_belongs_to_one_account_of_either_kind() {
    let env = env_or_skip!();
    let idp = Idp::start().await;
    let app = env.local(&env.database().await, &idp, true).await;
    let admin = first_sign_in(&app, "admin", FIRST_PASSWORD).await;
    let sso = idp.sign_in(&app, "nina", &["dev"]).await;
    assert_eq!(me(&app, &sso).await.body["localAccount"], false);
    for name in ["nina", "NINA", "Admin"] {
        let body = json!({"name": name, "groups": ["dev"]});
        let r = app
            .browser(Method::POST, "/api/v1/people", &admin, body)
            .await;
        assert_eq!((r.status, r.code()), (409, "name_taken"), "{name}");
    }
    add(&app, &admin, "nils", &["dev"]).await;
    let r = idp.callback(&app, "sub-nils", "nils", &["ops"]).await;
    let to = r.headers["location"].to_str().unwrap();
    assert!(to.ends_with("loginError=name_taken"), "{to}");
    let bearer = idp.jwt("nils", &["ops"]);
    assert_eq!(app.get("/api/v1/me", &bearer).await.status, 403);

    // Nothing about local accounts reaches somebody from the identity provider.
    for r in [
        act(&app, &admin, Method::POST, "nina/password").await,
        act(&app, &admin, Method::POST, "nina/disable").await,
        act(&app, &admin, Method::POST, "nina/enable").await,
    ] {
        assert_eq!(r.status, 404, "{}", r.text);
    }
    let body = json!({"password": OWN, "newPassword": OTHER});
    let r = app
        .browser(Method::POST, "/api/v1/password", &sso, body)
        .await;
    assert_eq!(r.code(), "sign_in_required");
    assert_eq!(app.local_sign_in("nina", OWN, None).await.status, 403);

    // The group of the first administrator counts only for local accounts.
    let groups = ["dev", local::ADMINISTRATORS];
    let eve = idp.sign_in(&app, "eve", &groups).await;
    let r = me(&app, &eve).await;
    assert_eq!(r.body["groups"], json!(["dev"]));
    assert_eq!(r.body["globalRoles"], json!(["developer"]));
    let r = app.get("/api/v1/me", &idp.jwt("eve", &groups)).await;
    assert_eq!(r.body["globalRoles"], json!(["developer"]));

    // A release gives the name away, in both directions.
    let r = act(&app, &admin, Method::DELETE, "nina/account").await;
    assert_eq!(r.status, 204, "{}", r.text);
    first_sign_in(&app, "nina", &add(&app, &admin, "nina", &["dev"]).await).await;
    let r = act(&app, &admin, Method::DELETE, "nils/account").await;
    assert_eq!(r.status, 204, "{}", r.text);
    idp.sign_in(&app, "nils", &["dev"]).await;
}

#[tokio::test]
async fn one_of_several_accounts_gets_a_name_at_the_same_time() {
    let env = env_or_skip!();
    let idp = Idp::start().await;
    let app = env.local(&env.database().await, &idp, true).await;
    for i in 0..5 {
        let name = format!("ann{i}");
        let body = json!({"name": name, "groups": ["dev"]});
        let bearer = idp.jwt(&name, &["dev"]);
        let (a, b) = tokio::join!(
            app.post("/api/v1/people", STATIC_ADMIN, body),
            app.get("/api/v1/me", &bearer)
        );
        let local = a.status == 201;
        assert_eq!(b.status, if local { 403 } else { 200 }, "{}", b.text);
        assert!(local || a.code() == "name_taken", "{}", a.text);
    }
}

#[tokio::test]
async fn only_administrators_manage_accounts_and_give_what_they_have() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let ann = first_sign_in(&app, "ann", &add(&app, &admin, "ann", &["dev"]).await).await;
    let body = json!({"name": "eve", "groups": ["ops"]});
    let r = app
        .browser(Method::POST, "/api/v1/people", &ann, body)
        .await;
    assert_eq!(r.status, 403);
    for (method, path) in [
        (Method::POST, "admin/password"),
        (Method::POST, "admin/disable"),
        (Method::POST, "admin/enable"),
        (Method::DELETE, "admin/account"),
    ] {
        assert_eq!(act(&app, &ann, method, path).await.status, 403, "{path}");
    }
    for bad in ["", "a b", ".x", "robot:a/b", &"x".repeat(254)] {
        let body = json!({"name": bad, "groups": []});
        let r = app
            .browser(Method::POST, "/api/v1/people", &admin, body)
            .await;
        assert_eq!(r.status, 400, "{bad}");
    }
    app.break_audit().await;
    let body = json!({"name": "eve", "groups": ["dev"]});
    let r = app
        .browser(Method::POST, "/api/v1/people", &admin, body)
        .await;
    assert_eq!(r.status, 503, "no account without a record");
    assert_eq!(person(&app, &admin, "eve").await, Value::Null);
}

#[tokio::test]
async fn without_local_accounts_nothing_of_them_is_there() {
    let env = env_or_skip!();
    let idp = Idp::start().await;
    let database = env.database().await;
    let app = env.local(&database, &idp, true).await;
    let admin = first_sign_in(&app, "admin", FIRST_PASSWORD).await;
    let personal = token(&app, &admin).await;

    let app = env.replica(&database, &idp).await;
    assert_eq!(app.local_sign_in("admin", OWN, None).await.status, 404);
    assert_eq!(me(&app, &admin).await.status, 401, "switched off");
    assert_eq!(app.get("/api/v1/me", &personal).await.status, 401);
    let body = json!({"name": "ann", "groups": []});
    let r = app.post("/api/v1/people", STATIC_ADMIN, body).await;
    assert_eq!(r.status, 404);
    let r = idp.callback(&app, "sub-admin", "admin", &["ops"]).await;
    let to = r.headers["location"].to_str().unwrap();
    assert!(to.ends_with("loginError=name_taken"), "{to}");
}

#[tokio::test]
async fn an_operator_resets_a_password() {
    let env = env_or_skip!();
    let (app, admin) = console(&env).await;
    let db = Db::connect(&Sensitive::new(app.database.clone()))
        .await
        .unwrap();
    let audit = Audit::new(PgPlatformStore::new(db.pool().clone()).into());
    let e = local::reset_by_operator(&db, &audit, "nobody").await;
    assert!(e.unwrap_err().to_string().contains("no local account"));
    let password = local::reset_by_operator(&db, &audit, "admin")
        .await
        .unwrap();
    assert_eq!(me(&app, &admin).await.status, 401);
    first_sign_in(&app, "admin", &password).await;
    assert!(!app.audit_text().await.contains(&password));
}
