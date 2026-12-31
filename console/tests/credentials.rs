mod common;

use std::collections::BTreeSet;
use std::time::Duration;

use axum::http::{Method, header};
use base64::Engine as _;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use common::*;
use fastcluster_console::crd::VirtualCluster;
use fastcluster_console::{identity, lease};
use k8s_openapi::api::coordination::v1::Lease;
use kube::api::{Api, Patch};
use serde_json::{Value, json};

const CONNECT: &[&str] = &["clusters:read", "clusters:connect"];

fn code(r: &Resp) -> &str {
    r.body["code"].as_str().unwrap_or_default()
}

/// Header and claims.
fn decoded(r: &Resp) -> (Value, Value) {
    assert_eq!(r.status, 200, "{}", r.text);
    let token = r.body["token"].as_str().unwrap();
    let mut parts = token
        .split('.')
        .map(|p| serde_json::from_slice(&URL_SAFE_NO_PAD.decode(p).unwrap_or_default()).ok());
    (
        parts.next().unwrap().unwrap(),
        parts.next().unwrap().unwrap(),
    )
}

async fn cluster(app: &App, token: &str) -> String {
    let name = unique("c");
    let r = app.create(token, &name).await;
    assert_eq!(r.status, 201, "{}", r.text);
    name
}

async fn activity(app: &App, name: &str) -> (Option<String>, Option<String>) {
    let api: Api<VirtualCluster> = Api::all(app.admin.clone());
    let meta = api.get(name).await.unwrap().metadata;
    let at = meta.annotations.unwrap_or_default();
    let at = at.get("fastcluster.franshub.io/last-activity").cloned();
    (at, meta.resource_version)
}

async fn me(app: &App, cookie: &str) -> Resp {
    app.with_cookie(Method::GET, "/api/v1/me", cookie).await
}

#[tokio::test]
async fn a_credential_is_for_one_principal_and_one_cluster_and_ten_minutes() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = unique("ann");
    let ann_t = app.idp.jwt(&ann, &["dev", "pay"]);
    let name = cluster(&app, &ann_t).await;
    let (uid, _) = app.operator(&name).await;
    let r = app.credential(&ann_t, &name).await;
    assert_eq!(r.headers[header::CACHE_CONTROL], "no-store");
    let (head, claims) = decoded(&r);
    assert_eq!(
        (&head["alg"], &head["typ"]),
        (&json!("ES256"), &json!("JWT"))
    );
    let now = chrono::Utc::now().timestamp();
    let time = |k: &str| claims[k].as_i64().expect("an integer");
    assert!((now - 5..=now).contains(&time("nbf")), "{claims}");
    assert_eq!(time("exp") - time("nbf"), 600);
    let end = chrono::DateTime::parse_from_rfc3339(r.body["expiresAt"].as_str().unwrap());
    assert_eq!(end.unwrap().timestamp(), time("exp"));
    let mut rest = claims.clone();
    for k in ["iat", "nbf", "exp", "jti"] {
        assert!(rest.as_object_mut().unwrap().remove(k).is_some(), "{k}");
    }
    assert_eq!(
        rest,
        json!({"iss": format!("{ORIGIN}/credentials"), "aud": format!("fastcluster:{uid}"),
            "sub": format!("user:{ann}"), "groups": ["admins"]})
    );

    let lead = app.idp.jwt(&unique("lea"), &["pay", "pay-lead"]);
    app.robot(&lead, &app.pay, "ci").await;
    let robot = app
        .robot_token(
            &lead,
            &app.pay,
            "ci",
            &["clusters:create", "clusters:connect"],
        )
        .await;
    let own = cluster(&app, &robot).await;
    let (_, claims) = decoded(&app.credential(&robot, &own).await);
    assert_eq!(claims["sub"], format!("robot:{}/ci", app.pay));

    // Neither a person nor a robot, a name that a virtual cluster refuses, and a cluster that goes away.
    let r = app.credential(STATIC_ADMIN, &name).await;
    assert_eq!(r.status, 403, "{}", r.text);
    let odd = app.idp.jwt("odd name!", &["pay"]);
    let shared = unique("shared");
    app.kubectl_create_for(&shared, ("Team", &app.pay), &app.pay)
        .await;
    let r = app.credential(&odd, &shared).await;
    assert_eq!(code(&r), "owner_name_not_supported", "{}", r.text);
    let api: Api<VirtualCluster> = Api::all(app.admin.clone());
    let finalizers = async |list: Value| {
        let patch = json!({"metadata": {"finalizers": list}});
        api.patch(&name, &Default::default(), &Patch::Merge(patch))
            .await
            .unwrap();
    };
    finalizers(json!(["example.com/wait"])).await;
    assert_eq!(app.delete(&ann_t, &name).await.status, 202);
    let r = app.credential(&ann_t, &name).await;
    assert_eq!((r.status, code(&r)), (409, "conflict"), "{}", r.text);
    let r = app.kubeconfig(&ann_t, &name).await;
    assert_eq!(code(&r), "kubeconfig_not_ready", "{}", r.text);
    finalizers(json!([])).await;
}

#[tokio::test]
async fn the_kubeconfig_has_the_address_and_the_authority_and_no_secret() {
    let env = env_or_skip!();
    let app = env.app().await;
    let gina = app.idp.jwt(&unique("gina"), &["dev"]);
    let name = cluster(&app, &gina).await;
    let not_ready = async |why: &str| {
        let r = app.kubeconfig(&gina, &name).await;
        assert_eq!((r.status, code(&r)), (409, "kubeconfig_not_ready"), "{why}");
        assert!(!r.text.contains("PRIVATE"), "{why}");
    };
    not_ready("no status").await;
    let (_, ca) = app.operator(&name).await;
    let r = app.kubeconfig(&gina, &name).await;
    assert_eq!(r.status, 200, "{}", r.text);
    let text = r.body["kubeconfig"].as_str().unwrap();
    let file: Value = serde_yaml_ng::from_str(text).unwrap();
    let entry = format!("fastcluster-{name}");
    assert_eq!(file["current-context"], entry);
    assert_eq!(
        file["clusters"],
        json!([{"name": entry, "cluster": {
            "server": "https://203.0.113.10:30443", "certificate-authority-data": ca}}])
    );
    let user = file["users"][0]["user"].as_object().unwrap();
    assert_eq!(user.keys().collect::<Vec<_>>(), ["exec"], "{text}");
    let exec = &user["exec"];
    assert_eq!(exec["command"], "fastcluster");
    assert_eq!(
        exec["args"],
        json!(["credential", "--console", ORIGIN, name])
    );
    assert_eq!(exec["interactiveMode"], "Never");
    let mcp = app
        .mcp(&gina, "get_kubeconfig", json!({"name": name}))
        .await;
    assert_eq!(
        mcp.body["result"]["structuredContent"], r.body,
        "{}",
        mcp.text
    );
    let kubeconfig: kube::config::Kubeconfig = serde_yaml_ng::from_str(text).unwrap();
    assert_eq!(kubeconfig.current_context, Some(entry));

    let pem = STANDARD.decode(&ca).unwrap();
    let key = rcgen::KeyPair::generate().unwrap().serialize_pem();
    let both = [pem, key.into_bytes()].concat();
    let address = "https://203.0.113.10:30443";
    for (endpoint, ca, why) in [
        (address, STANDARD.encode(both), "a key in the authority"),
        (address, STANDARD.encode("nothing"), "no certificate"),
        ("http://203.0.113.10:30443", ca, "an address without TLS"),
    ] {
        app.endpoint(&name, endpoint, &ca).await;
        not_ready(why).await;
    }
}

#[tokio::test]
async fn issuing_is_recorded_and_counts_as_activity_without_filling_the_log() {
    let env = env_or_skip!();
    let app = env.app().await;
    let hugo = app.idp.jwt(&unique("hugo"), &["dev"]);
    let session = app.idp.jwt(&unique("eve"), &["dev"]);
    let (token, _) = app.api_token(&hugo, CONNECT).await;
    let name = cluster(&app, &hugo).await;
    assert_eq!(activity(&app, &name).await.0, None);
    let first = app.credential(&token, &name).await;
    assert_eq!(first.status, 200, "{}", first.text);
    let (at, version) = activity(&app, &name).await;
    assert!(at.is_some(), "without clusters:update");
    for _ in 0..50 {
        let r = app.credential(&token, &name).await;
        assert_eq!(r.body, first.body, "{}", r.text);
    }
    let events = app.audit_events("credential.issue").await;
    assert_eq!(events.len(), 1);
    let (_, claims) = decoded(&first);
    assert_eq!(events[0]["detail"]["jti"], claims["jti"]);
    assert!(events[0]["detail"]["tokenId"].is_string(), "{}", events[0]);
    let r = app.credential(&hugo, &name).await;
    assert_ne!(r.body["token"], first.body["token"], "another credential");
    assert_eq!(app.audit_events("credential.issue").await.len(), 2);
    assert_eq!(
        activity(&app, &name).await.1,
        version,
        "one write in five minutes"
    );
    let api: Api<VirtualCluster> = Api::all(app.admin.clone());
    let old = (chrono::Utc::now() - chrono::Duration::minutes(6))
        .to_rfc3339_opts(chrono::SecondsFormat::Secs, true);
    let patch =
        json!({"metadata": {"annotations": {"fastcluster.franshub.io/last-activity": &old}}});
    api.patch(&name, &Default::default(), &Patch::Merge(patch))
        .await
        .unwrap();
    app.credential(&token, &name).await;
    assert_ne!(
        activity(&app, &name).await.0,
        Some(old),
        "also with a credential that is given out again"
    );

    let mut limited = 0;
    for _ in 0..40 {
        new_key(&app.key);
        let r = app.credential(&token, &name).await;
        match r.status {
            200 => {}
            429 => {
                assert!(r.headers.contains_key(header::RETRY_AFTER));
                limited += 1;
            }
            _ => panic!("{}", r.text),
        }
    }
    assert!((8..=13).contains(&limited), "{limited}");
    for _ in 0..60 {
        assert_eq!(app.credential(&session, &name).await.status, 404);
    }
    let denied = app.audit_events("credential.issue.denied").await;
    assert!((30..=33).contains(&denied.len()), "{}", denied.len());

    let other = cluster(&app, &hugo).await;
    app.break_audit().await;
    let r = app.credential(&token, &other).await;
    assert_eq!((r.status, code(&r)), (503, "unavailable"), "{}", r.text);
}

#[tokio::test]
async fn the_key_is_read_again_and_a_missing_one_issues_nothing() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ivy = app.idp.jwt(&unique("ivy"), &["dev"]);
    let name = cluster(&app, &ivy).await;
    let kid = async || decoded(&app.credential(&ivy, &name).await).0["kid"].clone();
    let first = kid().await;
    new_key(&app.key);
    assert_ne!(kid().await, first, "a kept credential of the old key");
    std::fs::remove_file(&app.key).unwrap();
    let r = app.credential(&ivy, &name).await;
    assert_eq!((r.status, code(&r)), (503, "unavailable"), "{}", r.text);
    assert!(!r.text.contains("pem"), "{}", r.text);
}

#[tokio::test]
async fn a_real_api_server_with_the_configuration_of_the_engine_accepts_it() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (ann, lead) = (
        unique("ann"),
        app.idp.jwt(&unique("lea"), &["pay", "pay-lead"]),
    );
    let ann_t = app.idp.jwt(&ann, &["pay"]);
    app.robot(&lead, &app.pay, "ci").await;
    let robot = app.robot_token(&lead, &app.pay, "ci", CONNECT).await;
    let name = unique("real");
    app.kubectl_create_for(&name, ("Team", &app.pay), &app.pay)
        .await;
    let (uid, _) = app.operator(&name).await;
    let person = app.credential(&ann_t, &name).await;
    let own = unique("real");
    app.kubectl_create_for(&own, ("Robot", "ci"), &app.pay)
        .await;
    let (own_uid, _) = app.operator(&own).await;
    let other = app.credential(&robot, &own).await;
    let issued = json!({
        "console": ORIGIN,
        "key": std::fs::read_to_string(&app.key).unwrap(),
        "credentials": [
            {"uid": uid, "user": format!("fastcluster:user:{ann}"), "token": person.body["token"]},
            {"uid": own_uid, "user": format!("fastcluster:robot:{}/ci", app.pay), "token": other.body["token"]},
        ],
    });
    let file = std::env::temp_dir().join(unique("issued"));
    std::fs::write(&file, issued.to_string()).unwrap();
    let done = tokio::process::Command::new("go")
        .args(["test", "-count=1", "-v", "-run", "^TestConsoleCredentials$"])
        .arg("./internal/syncer")
        .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/.."))
        .env("FASTCLUSTER_TEST_CREDENTIALS", &file)
        .output()
        .await
        .unwrap();
    std::fs::remove_file(&file).unwrap();
    let text = String::from_utf8_lossy(&done.stdout);
    let errors = String::from_utf8_lossy(&done.stderr);
    assert!(
        text.contains("--- PASS: TestConsoleCredentials"),
        "{text}{errors}"
    );
}

#[tokio::test]
async fn a_person_is_confirmed_again_within_the_hour_with_the_groups_of_now() {
    let env = env_or_skip!();
    let app = env.app().await;
    let kai = unique("kai");
    let cookie = app.idp.sign_in(&app, &kai, &["dev", "view"]).await;
    let bearer = app.idp.jwt(&kai, &["dev", "view"]);
    let (token, _) = app.api_token(&bearer, CONNECT).await;
    let name = cluster(&app, &bearer).await;
    assert_eq!(app.credential(&token, &name).await.status, 200);
    app.age(&kai, 15).await;
    assert_eq!(me(&app, &cookie).await.status, 200);
    assert_eq!(app.idp.refreshes(), 0, "a fresh confirmation");

    app.idp.change(|d| d.delay = Duration::from_millis(300));
    app.age(&kai, 61).await;
    let calls = (0..12).map(|i| {
        let (app, cookie, token, name) = (&app, &cookie, &token, &name);
        async move {
            match i % 2 {
                0 => me(app, cookie).await.status,
                _ => app.credential(token, name).await.status,
            }
        }
    });
    let answers = futures::future::join_all(calls).await;
    assert_eq!(answers, [200; 12]);
    assert_eq!(app.idp.refreshes(), 1, "one request, each token works once");
    app.age(&kai, 61).await;
    assert_eq!(me(&app, &cookie).await.status, 200, "with the next token");
    assert_eq!(app.idp.refreshes(), 2);
    app.idp.change(|d| d.delay = Duration::ZERO);

    // Somebody leaves the team: an administrator does nothing.
    app.idp.groups(&kai, &["view"]);
    app.age(&kai, 61).await;
    let r = app.credential(&token, &name).await;
    assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
    let r = me(&app, &cookie).await;
    assert!(!r.text.contains("clusters:create"), "{}", r.text);
    app.idp.groups(&kai, &["dev", "view"]);
    app.age(&kai, 61).await;
    assert!(me(&app, &cookie).await.text.contains("clusters:create"));
    let r = app.credential(&token, &name).await;
    assert_eq!(r.status, 403, "a token never regains rights: {}", r.text);

    app.idp.groups(&kai, &[]);
    app.age(&kai, 61).await;
    assert_eq!(me(&app, &cookie).await.status, 403, "no binding at all");
    assert_eq!(app.get("/api/v1/clusters", &token).await.status, 401);
}

#[tokio::test]
async fn who_left_the_company_loses_sessions_and_tokens_without_an_administrator() {
    let env = env_or_skip!();
    let app = env.app().await;
    let lead = app.idp.jwt(&unique("lea"), &["pay", "pay-lead"]);
    app.robot(&lead, &app.pay, "ci").await;
    let robot = app.robot_token(&lead, &app.pay, "ci", CONNECT).await;
    for mix_up in [false, true] {
        let lou = unique("lou");
        let cookie = app.idp.sign_in(&app, &lou, &["dev"]).await;
        let bearer = app.idp.jwt(&lou, &["dev"]);
        let (token, _) = app.api_token(&bearer, &["clusters:read"]).await;
        app.idp.change(|d| match mix_up {
            true => d.mix_up = Some("sub-somebody-else".into()),
            false => drop(d.people.remove(&format!("sub-{lou}"))),
        });
        app.age(&lou, 61).await;
        for _ in 0..2 {
            let r = me(&app, &cookie).await;
            assert_eq!((r.status, code(&r)), (401, "sign_in_again"), "{}", r.text);
            let r = app.get("/api/v1/clusters", &token).await;
            assert_eq!((r.status, code(&r)), (401, "sign_in_again"), "{}", r.text);
            let r = app.get("/api/v1/clusters", &bearer).await;
            assert_eq!(r.status, 401, "issued before the refusal: {}", r.text);
        }
        let events = app.audit_events("auth.unconfirmed").await;
        assert_eq!(events.iter().filter(|e| e["principal"] == lou).count(), 1);
    }
    assert_eq!(app.idp.refreshes(), 2);
    let denied = app.audit_events("auth.denied").await;
    assert_eq!(denied.len(), 4, "only the bearer tokens: {denied:?}");
    let r = app.get("/api/v1/clusters", &robot).await;
    assert_eq!(r.status, 200, "a robot has no provider: {}", r.text);
}

const LEAD: &[&str] = &["pay", "pay-lead"];

/// A person who has made one token for the robot `ci`, with a session.
async fn maker(app: &App) -> (String, String, String) {
    let name = unique("lea");
    let cookie = app.idp.sign_in(app, &name, LEAD).await;
    let bearer = app.idp.jwt(&name, LEAD);
    let token = app.robot_token(&bearer, &app.pay, "ci", CONNECT).await;
    (name, cookie, token)
}

async fn refuse(app: &App, name: &str, cookie: &str) {
    app.idp
        .change(|d| drop(d.people.remove(&format!("sub-{name}"))));
    app.age(name, 61).await;
    assert_eq!(code(&me(app, cookie).await), "sign_in_again");
}

async fn event_about(app: &App, action: &str, name: &str) -> Vec<Value> {
    let mut events = app.audit_events(action).await;
    events.retain(|e| e["principal"] == name || e["detail"]["owner"] == name);
    events
}

/// The robot tokens of a person whom the provider refuses go on for 72 hours, and end then unless the person came back.
#[tokio::test]
async fn robot_tokens_end_three_days_after_a_refusal_of_their_maker() {
    let env = env_or_skip!();
    let app = env.app().await;
    let other = env.replica(&app.database, &app.idp).await;
    let kim = app.idp.jwt(&unique("kim"), LEAD);
    app.robot(&kim, &app.pay, "ci").await;
    let foreign = app.robot_token(&kim, &app.pay, "ci", CONNECT).await;
    let status = async |app: &App, token: &str| app.get("/api/v1/clusters", token).await.status;

    let (gone, gone_cookie, ends) = maker(&app).await;
    refuse(&app, &gone, &gone_cookie).await;
    let (back, cookie, kept) = maker(&app).await;
    refuse(&app, &back, &cookie).await;
    let (bearer, cookie, by_bearer) = maker(&app).await;
    refuse(&app, &bearer, &cookie).await;
    let (late, cookie, in_time) = maker(&app).await;
    refuse(&app, &late, &cookie).await;
    let (away, cookie, waits) = maker(&app).await;
    app.idp
        .change(|d| d.mix_up = Some("sub-somebody-else".into()));
    app.age(&away, 61).await;
    assert_eq!(code(&me(&app, &cookie).await), "sign_in_again");
    app.idp.change(|d| d.mix_up = None);
    for token in [&ends, &kept, &by_bearer, &waits, &foreign] {
        assert_eq!(
            status(&app, token).await,
            200,
            "a refusal ends no robot token at once"
        );
    }
    let events = event_about(&app, "auth.unconfirmed", &gone).await;
    let detail = &events[0]["detail"];
    let names = json!({"team": app.pay, "name": "ci"});
    assert_eq!(detail["robotTokens"][0]["robot"], names, "{detail}");
    let until = detail["robotTokensUntil"].as_str().unwrap();
    let until = chrono::DateTime::parse_from_rfc3339(until).unwrap();
    let hours = (until.to_utc() - chrono::Utc::now()).num_minutes() as f64 / 60.0;
    assert!((71.9..=72.0).contains(&hours), "{hours}");

    // 71 hours later nothing has ended. A second refusal gives no further time.
    app.sql("update console_people set robots_until = robots_until - interval '71 hours', refresh_token = coalesce(refresh_token, 'spent'), tried_at = null where robots_until is not null")
        .await;
    assert_eq!(code(&me(&app, &gone_cookie).await), "sign_in_again");
    let events = event_about(&app, "auth.unconfirmed", &gone).await;
    assert_eq!(events.len(), 2);
    let second = events
        .iter()
        .filter_map(|e| e["detail"]["robotTokensUntil"].as_str());
    let second = second.map(|t| chrono::DateTime::parse_from_rfc3339(t).unwrap());
    assert!(
        second.min().unwrap() < until - chrono::Duration::hours(70),
        "the time was extended"
    );

    // A refusal for another reason names the time that runs already.
    app.idp.change(|d| d.fails = Some((400, "invalid_scope")));
    app.sql("update console_people set refresh_token = coalesce(refresh_token, 'spent'), tried_at = null where robots_until is not null")
        .await;
    assert_eq!(code(&me(&app, &gone_cookie).await), "sign_in_again");
    app.idp.change(|d| d.fails = None);
    let events = event_about(&app, "auth.unconfirmed", &gone).await;
    assert_eq!(events.len(), 3);
    let another = events
        .iter()
        .find(|e| e["detail"]["reason"] == "invalid_scope");
    let detail = &another.unwrap()["detail"];
    assert!(detail["robotTokensUntil"].is_string(), "{detail}");
    assert_eq!(detail["robotTokens"].as_array().unwrap().len(), 1);

    // Two came back, one with the browser and one with a new token of the provider. Then the time of all but one is over.
    app.idp.sign_in(&app, &back, LEAD).await;
    app.sql("update console_access_ended set at = at - interval '1 hour'")
        .await;
    assert_eq!(status(&app, &app.idp.jwt(&bearer, LEAD)).await, 200);
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    for name in [&back, &bearer] {
        let ends: bool = sqlx::query_scalar(
            "select robots_until is not null from console_people where name = $1",
        )
        .bind(name)
        .fetch_one(&pool)
        .await
        .unwrap();
        assert!(!ends, "a confirmation clears the time");
    }
    let id = format!(
        "update console_people set robots_until = now() - interval '1 minute' where robots_until is not null and name <> '{away}'"
    );
    app.sql(id.leak()).await;
    // One more comes back at the same moment: the row is locked by the sign-in when the time is over.
    let mut signing_in = pool.begin().await.unwrap();
    sqlx::query("update console_people set confirmed_at = now() where name = $1")
        .bind(&late)
        .execute(&mut *signing_in)
        .await
        .unwrap();
    let sign_in = async {
        tokio::time::sleep(Duration::from_millis(300)).await;
        signing_in.commit().await.unwrap();
    };
    let end = async |on: &App| identity::end_robot_tokens(&on.state).await.unwrap();
    tokio::join!(end(&app), end(&other), end(&app), end(&other), sign_in);
    end(&other).await;
    for replica in [&app, &other] {
        assert_eq!(status(replica, &ends).await, 401);
        for token in [&kept, &by_bearer, &in_time, &waits, &foreign] {
            assert_eq!(status(replica, token).await, 200);
        }
    }
    let events = event_about(&app, "access.expired", &gone).await;
    assert_eq!(events.len(), 1, "{events:?}");
    let ended = events[0]["detail"]["robotTokens"].as_array().unwrap();
    assert_eq!(ended.len(), 1, "{events:?}");
    assert_eq!(ended[0]["robot"], names);

    // The maintenance does this by itself, first at the start of a replica.
    app.sql("update console_people set robots_until = now() where robots_until is not null")
        .await;
    let next = env.replica(&app.database, &app.idp).await;
    for _ in 0..100 {
        if status(&next, &waits).await == 401 {
            return;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    panic!("nothing ended the tokens");
}

/// Only a clear answer about the person starts the time. An outage or an error in the settings says nothing about them.
#[tokio::test]
async fn a_failure_of_the_provider_gives_robot_tokens_no_end() {
    let env = env_or_skip!();
    let app = env.app().await;
    let kim = app.idp.jwt(&unique("kim"), LEAD);
    app.robot(&kim, &app.pay, "ci").await;
    let (lea, mut cookie, robot) = maker(&app).await;
    for (status, error) in [
        (500, "server_error"),
        (503, "invalid_grant"),
        (401, "invalid_client"),
        (429, "slow_down"),
        (400, "temporarily_unavailable"),
        (400, "server_error"),
        (400, "invalid_scope"),
        (400, "invalid_request"),
    ] {
        app.idp.change(|d| d.fails = Some((status, error)));
        app.age(&lea, 61).await;
        assert_ne!(me(&app, &cookie).await.status, 200, "{error}");
        assert_eq!(app.get("/api/v1/clusters", &robot).await.status, 200);
        app.idp.change(|d| d.fails = None);
        cookie = app.idp.sign_in(&app, &lea, LEAD).await;
    }
    let events = event_about(&app, "auth.unconfirmed", &lea).await;
    assert!(!events.is_empty());
    for event in events {
        let detail = &event["detail"];
        assert_eq!(detail["robotTokensUntil"], Value::Null, "{event}");
        assert_eq!(detail["robotTokens"][0]["robot"]["name"], "ci", "{event}");
    }
}

#[tokio::test]
async fn without_refresh_tokens_a_sign_in_lasts_one_hour() {
    let env = env_or_skip!();
    let app = env.app().await;
    app.idp.change(|d| d.plain = true);
    let max = unique("max");
    let cookie = app.idp.sign_in(&app, &max, &["dev"]).await;
    let (token, _) = app
        .api_token(&app.idp.jwt(&max, &["dev"]), &["clusters:read"])
        .await;
    app.age(&max, 59).await;
    assert_eq!(me(&app, &cookie).await.status, 200);
    assert_eq!(app.get("/api/v1/clusters", &token).await.status, 200);
    app.age(&max, 61).await;
    assert_eq!(code(&me(&app, &cookie).await), "sign_in_again");
    assert_eq!(
        code(&app.get("/api/v1/clusters", &token).await),
        "sign_in_again"
    );
    assert_eq!(app.idp.refreshes(), 0);
    let again = app.idp.sign_in(&app, &max, &["dev"]).await;
    assert_eq!(me(&app, &again).await.status, 200);
    let r = app.get("/api/v1/clusters", &token).await;
    assert_eq!(r.status, 200, "the token works again: {}", r.text);
}

#[tokio::test]
async fn an_outage_of_the_provider_is_bridged_for_an_hour_at_most() {
    let env = env_or_skip!();
    let app = env.app().await;
    let mia = unique("mia");
    let cookie = app.idp.sign_in(&app, &mia, &["dev"]).await;
    for (status, error) in [
        (500, "server_error"),
        (401, "invalid_client"),
        (429, "slow_down"),
    ] {
        app.idp.change(|d| d.fails = Some((status, error)));
        app.age(&mia, 40).await;
        assert_eq!(me(&app, &cookie).await.status, 200, "{error}");
        app.age(&mia, 61).await;
        for _ in 0..3 {
            let r = me(&app, &cookie).await;
            assert_eq!((r.status, code(&r)), (503, "unavailable"), "{}", r.text);
        }
    }
    assert_eq!(app.idp.refreshes(), 6, "one attempt in ten seconds");
    app.idp.change(|d| d.fails = None);
    app.age(&mia, 61).await;
    assert_eq!(me(&app, &cookie).await.status, 200, "without a new sign-in");
}

#[tokio::test]
async fn rights_belong_to_the_account_and_not_to_its_name() {
    let env = env_or_skip!();
    let app = env.app().await;
    let noa = unique("noa");
    let cookie = app.idp.sign_in(&app, &noa, &["dev"]).await;
    let bearer = app.idp.jwt(&noa, &["dev"]);
    let (token, _) = app.api_token(&bearer, &["clusters:read"]).await;
    let name = cluster(&app, &bearer).await;

    // Another account comes with the same name.
    let r = app.idp.callback(&app, "sub-new", &noa, &["dev"]).await;
    let to = r.headers[header::LOCATION].to_str().unwrap();
    assert!(to.ends_with("?loginError=name_taken"), "{to}");
    let failed = app.audit_events("auth.login_failed").await;
    assert_eq!(failed[0]["principal"], noa);
    let new = app
        .idp
        .jwt_with(&noa, json!({"sub": "sub-new", "groups": ["dev"]}));
    let path = format!("/api/v1/clusters/{name}");
    assert_eq!(app.get(&path, &new).await.status, 403);

    // The first account gets another name from the provider and stays who it is.
    let r = app
        .idp
        .callback(&app, &format!("sub-{noa}"), "renamed", &["dev"])
        .await;
    let to = r.headers[header::LOCATION].to_str().unwrap();
    assert!(!to.contains("loginError"), "{to}");
    let renamed = json!({"preferred_username": "renamed", "groups": ["dev"]});
    let renamed = app.idp.jwt_with(&noa, renamed);
    let r = app.get("/api/v1/me", &renamed).await;
    assert_eq!(r.body["owner"], noa, "{}", r.text);

    let account = format!("/api/v1/people/{noa}/account");
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let release = async |t: &str| app.call(Method::DELETE, &account, t, None).await;
    assert_eq!(release(&bearer).await.status, 403);
    let r = release(&admin).await;
    assert_eq!((r.status, code(&r)), (409, "clusters_owned"), "{}", r.text);
    assert_eq!(app.delete(&bearer, &name).await.status, 202);
    let r = release(&admin).await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(app.audit_events("access.release").await.len(), 1);
    assert_eq!(release(&admin).await.status, 404);
    app.sql("update console_access_ended set at = at - interval '2 minutes'")
        .await;
    let r = app.get("/api/v1/me", &new).await;
    assert_eq!(r.body["owner"], noa, "{}", r.text);
    assert_eq!(me(&app, &cookie).await.status, 401);
    assert_eq!(app.get("/api/v1/clusters", &token).await.status, 401);
}

#[tokio::test]
async fn a_bearer_token_counts_for_an_hour_after_its_issue() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ola = unique("ola");
    let now = chrono::Utc::now().timestamp();
    let bearer = |iat: Value, groups: Value| {
        let claims = json!({"iat": iat, "exp": now + 86400, "groups": groups});
        app.idp.jwt_with(&ola, claims)
    };
    let status = async |t: &str| app.get("/api/v1/me", t).await.status;
    assert_eq!(
        status(&bearer(json!(now - 3500), json!(["dev"]))).await,
        200
    );
    assert_eq!(
        status(&bearer(json!(now - 3700), json!(["dev"]))).await,
        401
    );
    assert_eq!(status(&bearer(Value::Null, json!(["dev"]))).await, 401);
    let nobody = app
        .idp
        .jwt_with(&ola, json!({"sub": null, "groups": ["dev"]}));
    assert_eq!(status(&nobody).await, 401);

    let older = bearer(json!(now - 600), json!(["dev", "view"]));
    let newer = bearer(json!(now - 300), json!(["view"]));
    assert_eq!(app.create(&older, &unique("b")).await.status, 201);
    assert_eq!(status(&newer).await, 200);
    let r = app.create(&older, &unique("b")).await;
    assert_eq!(r.status, 403, "newer groups are known: {}", r.text);
}

#[tokio::test]
async fn ending_access_ends_every_kind_of_credential_on_every_replica() {
    let env = env_or_skip!();
    let a = env.app().await;
    let b = env.replica(&a.database, &a.idp).await;
    let pam = unique("pam");
    let cookie = a.idp.sign_in(&a, &pam, &["dev", "pay", "pay-lead"]).await;
    let bearer = a.idp.jwt(&pam, &["dev", "pay", "pay-lead"]);
    let (token, id) = a.api_token(&bearer, CONNECT).await;
    let (second, _) = a.api_token(&bearer, CONNECT).await;
    let lead = a.idp.jwt(&unique("lea"), &["pay", "pay-lead"]);
    a.robot(&bearer, &a.pay, "ci").await;
    let robot = a.robot_token(&lead, &a.pay, "ci", CONNECT).await;
    let created = a.robot_token(&bearer, &a.pay, "ci", CONNECT).await;
    let name = cluster(&a, &bearer).await;
    for t in [&bearer, &token, &second] {
        assert_eq!(b.credential(t, &name).await.status, 200);
    }
    for t in [&robot, &created] {
        assert_eq!(b.get("/api/v1/clusters", t).await.status, 200);
    }

    // Replica b knows the token already and must not trust that.
    let path = format!("/api/v1/tokens/{id}");
    let r = a.call(Method::DELETE, &path, &bearer, None).await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(b.credential(&token, &name).await.status, 401);

    let admin = a.idp.jwt(&unique("root"), &["ops"]);
    let path = format!("/api/v1/people/{pam}/access");
    let r = a.call(Method::DELETE, &path, &admin, None).await;
    assert_eq!(r.status, 200, "{}", r.text);
    for app in [&b, &a] {
        assert_eq!(app.credential(&second, &name).await.status, 401);
        assert_eq!(app.credential(&bearer, &name).await.status, 401);
        assert_eq!(me(app, &cookie).await.status, 401);
        assert_eq!(app.get("/api/v1/clusters", &created).await.status, 401);
        let r = app.get("/api/v1/clusters", &robot).await;
        assert_eq!(r.status, 200, "a robot belongs to its team: {}", r.text);
    }
    let robots = format!("/api/v1/robots/{}/ci", a.pay);
    assert_eq!(
        a.call(Method::DELETE, &robots, &lead, None).await.status,
        204
    );
    assert_eq!(b.get("/api/v1/clusters", &robot).await.status, 401);
}

#[tokio::test]
async fn refresh_tokens_are_forgotten_when_nothing_needs_them() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (kept, gone) = (unique("rae"), unique("sol"));
    app.idp.sign_in(&app, &kept, &["dev"]).await;
    let cookie = app.idp.sign_in(&app, &gone, &["dev"]).await;
    let r = app.with_cookie(Method::POST, "/auth/logout", &cookie).await;
    assert_eq!(r.status, 200, "{}", r.text);
    for name in [&kept, &gone] {
        app.age(name, 90).await;
    }
    app.state.db.purge_people().await.unwrap();
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    let names: Vec<String> =
        sqlx::query_scalar("select name from console_people where refresh_token is not null")
            .fetch_all(&pool)
            .await
            .unwrap();
    assert_eq!(names, [kept]);
}

#[tokio::test]
async fn two_replicas_renew_one_lease_and_a_gap_starts_a_new_time() {
    let env = env_or_skip!();
    let app = env.app().await;
    let name = unique("lease");
    let admin: Api<Lease> = Api::namespaced(app.admin.clone(), "default");
    let console: Api<Lease> = Api::default_namespaced(app.state.clusters.client());
    let start = chrono::Utc::now();
    let at = |seconds: i64| start + chrono::Duration::seconds(seconds);
    let missing = lease::renew(&console, &name, start).await;
    assert!(missing.is_err(), "the console creates none");
    let empty = serde_json::from_value(json!({"metadata": {"name": name}})).unwrap();
    admin.create(&Default::default(), &empty).await.unwrap();
    let spec = async || {
        let spec = admin.get(&name).await.unwrap().spec.unwrap();
        let micros = |t: Option<k8s_openapi::apimachinery::pkg::apis::meta::v1::MicroTime>| {
            t.unwrap().0.as_microsecond() - start.timestamp_micros()
        };
        (
            micros(spec.acquire_time) / 1_000_000,
            micros(spec.renew_time) / 1_000_000,
        )
    };
    for seconds in [0, 15, 30, 45] {
        lease::renew(&console, &name, at(seconds)).await.unwrap();
        assert_eq!(spec().await, (0, seconds), "either replica");
    }
    let (one, two) = tokio::join!(
        lease::renew(&console, &name, at(60)),
        lease::renew(&console, &name, at(60))
    );
    one.unwrap();
    two.unwrap();
    assert_eq!(spec().await, (0, 60));
    lease::renew(&console, &name, at(300)).await.unwrap();
    assert_eq!(spec().await, (300, 300), "after a gap");
}

async fn end_access(app: &App, admin: &str, name: &str) -> Resp {
    let path = format!("/api/v1/people/{name}/access");
    let r = app.call(Method::DELETE, &path, admin, None).await;
    assert_eq!(r.status, 200, "{}", r.text);
    r
}

async fn pause() {
    tokio::time::sleep(Duration::from_millis(500)).await;
}

/// The requests wait for the audit log after they were let in. Then the access ends, the tokens are revoked or the
/// provider refuses the person, and the requests go on.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_request_from_before_the_end_creates_no_token() {
    let env = env_or_skip!();
    let app = env.app().await;
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    for cause in ["end", "revoke", "revoke robot", "refusal"] {
        let pam = unique("pam");
        let groups = ["dev", "pay", "pay-lead"];
        let cookie = app.idp.sign_in(&app, &pam, &groups).await;
        let bearer = app.idp.jwt(&pam, &groups);
        assert_eq!(app.get("/api/v1/me", &admin).await.status, 200);
        let robot = unique("r");
        app.robot(&bearer, &app.pay, &robot).await;

        let mut held = pool.begin().await.unwrap();
        sqlx::query("lock table platform_audit in access exclusive mode")
            .execute(&mut *held)
            .await
            .unwrap();
        let mut creates = Vec::new();
        for path in [
            "tokens".to_string(),
            format!("robots/{}/{robot}/tokens", app.pay),
        ] {
            let path = format!("/api/v1/{path}");
            for headers in [
                vec![
                    ("cookie", cookie.clone()),
                    ("x-franshub-request", "1".into()),
                ],
                vec![("authorization", format!("Bearer {bearer}"))],
            ] {
                let (app, path) = (app.clone(), path.clone());
                creates.push(tokio::spawn(async move {
                    let headers: Vec<(&str, &str)> =
                        headers.iter().map(|(k, v)| (*k, v.as_str())).collect();
                    let body = json!({"name": "late", "permissions": ["clusters:read"]});
                    app.request(Method::POST, &path, &headers, Some(body)).await
                }));
            }
        }
        pause().await;
        let (a, t, p, c) = (app.clone(), admin.clone(), pam.clone(), cookie.clone());
        let owner = match cause {
            "revoke" => pam.clone(),
            _ => format!("robot:{}/{robot}", app.pay),
        };
        let end = tokio::spawn(async move {
            match cause {
                "end" => drop(end_access(&a, &t, &p).await),
                "revoke" | "revoke robot" => {
                    let path = format!("/api/v1/tokens?owner={owner}");
                    let r = a.call(Method::DELETE, &path, &t, None).await;
                    assert_eq!(r.status, 200, "{}", r.text);
                }
                _ => {
                    a.idp.change(|d| drop(d.people.remove(&format!("sub-{p}"))));
                    a.age(&p, 61).await;
                    assert_eq!(me(&a, &c).await.status, 401);
                }
            }
        });
        pause().await;
        held.commit().await.unwrap();
        end.await.unwrap();
        for (i, c) in creates.into_iter().enumerate() {
            let r = c.await.unwrap();
            // The person is not concerned when the tokens of the robot are revoked.
            let person = i < 2 && cause == "revoke robot";
            assert_eq!(
                r.status,
                if person { 201 } else { 401 },
                "{cause}: {}",
                r.text
            );
        }
        let left: i64 =
            sqlx::query_scalar("select count(*) from platform_api_tokens where revoked_at is null")
                .fetch_one(&pool)
                .await
                .unwrap();
        let personal = if cause == "revoke robot" { 2 } else { 0 };
        assert_eq!(left, personal, "{cause}");
        app.sql("update platform_api_tokens set revoked_at = now()")
            .await;
    }
    // The record of a token comes before the token. A refusal after it names the same id.
    let ids = async |action: &str| -> BTreeSet<String> {
        let events = app.audit_events(action).await;
        let ids: BTreeSet<_> = events
            .iter()
            .map(|e| e["detail"]["id"].as_str().unwrap().to_string())
            .collect();
        assert_eq!(ids.len(), events.len());
        ids
    };
    let (created, denied) = (ids("token.create").await, ids("token.create.denied").await);
    assert_eq!((created.len(), denied.len()), (16, 14));
    assert!(denied.is_subset(&created));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn ending_access_while_tokens_are_created_leaves_none_that_works() {
    let env = env_or_skip!();
    let app = env.app().await;
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    for round in 0..6u64 {
        let pam = unique("pam");
        let groups = ["dev", "pay", "pay-lead"];
        let cookie = app.idp.sign_in(&app, &pam, &groups).await;
        let bearer = app.idp.jwt(&pam, &groups);
        let robot = unique("r");
        app.robot(&bearer, &app.pay, &robot).await;
        let creates: Vec<_> = (0..24u64)
            .map(|i| {
                let (app, bearer, cookie) = (app.clone(), bearer.clone(), cookie.clone());
                let path = match i % 3 {
                    0 => format!("/api/v1/robots/{}/{robot}/tokens", app.pay),
                    _ => "/api/v1/tokens".to_string(),
                };
                tokio::spawn(async move {
                    tokio::time::sleep(Duration::from_millis(i * 2)).await;
                    let body = json!({"name": "loop", "permissions": ["clusters:read"]});
                    if round % 2 == 0 {
                        return (i % 3 == 0, app.post(&path, &bearer, body).await);
                    }
                    let headers = [("cookie", cookie.as_str()), ("x-franshub-request", "1")];
                    let r = app.request(Method::POST, &path, &headers, Some(body)).await;
                    (i % 3 == 0, r)
                })
            })
            .collect();
        tokio::time::sleep(Duration::from_millis(8 + round * 6)).await;
        if round < 4 {
            end_access(&app, &admin, &pam).await;
        } else {
            // The end and the release of the name meet too, and neither waits for the other forever.
            let access = format!("/api/v1/people/{pam}/access");
            let account = format!("/api/v1/people/{pam}/account");
            let (end, release) = tokio::join!(
                app.call(Method::DELETE, &access, &admin, None),
                app.call(Method::DELETE, &account, &admin, None),
            );
            assert!([200, 404].contains(&end.status), "{}", end.text);
            assert_eq!(release.status, 204, "{}", release.text);
        }
        let mut made = Vec::new();
        for c in creates {
            let (robot, r) = c.await.unwrap();
            assert!([201, 401, 429].contains(&r.status), "{}", r.text);
            if r.status == 201 && !robot {
                made.push(r.body["token"].as_str().unwrap().to_string());
            }
        }
        for signed_in_again in [false, true] {
            if signed_in_again {
                app.idp.sign_in(&app, &pam, &groups).await;
            }
            for t in &made {
                // 429 is for failed authentication only; a token that works always passes.
                let r = app.get("/api/v1/clusters", t).await;
                assert!([401, 429].contains(&r.status), "{}", r.text);
            }
        }
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_bearer_token_does_not_bring_an_ended_confirmation_back() {
    let env = env_or_skip!();
    let app = env.app().await;
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let sky = unique("sky");
    let bearer = app.idp.jwt(&sky, &["dev"]);
    assert_eq!(app.get("/api/v1/me", &bearer).await.status, 200);
    assert_eq!(app.get("/api/v1/me", &admin).await.status, 200);
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    let mut held = pool.begin().await.unwrap();
    sqlx::query("select 1 from console_people where name = $1 for update")
        .bind(&sky)
        .execute(&mut *held)
        .await
        .unwrap();
    // The end is first in the queue for the row, and the bearer token still sees the state before it.
    let (a, t, name) = (app.clone(), admin.clone(), sky.clone());
    let end = tokio::spawn(async move { end_access(&a, &t, &name).await });
    pause().await;
    let (a, t) = (app.clone(), app.idp.jwt(&sky, &["dev", "view"]));
    let late = tokio::spawn(async move { a.get("/api/v1/me", &t).await });
    pause().await;
    held.commit().await.unwrap();
    end.await.unwrap();
    assert_eq!(late.await.unwrap().status, 401);
    let confirmed: bool =
        sqlx::query_scalar("select confirmed_at is not null from console_people where name = $1")
            .bind(&sky)
            .fetch_one(&pool)
            .await
            .unwrap();
    assert!(!confirmed);
}

#[tokio::test]
async fn an_end_of_access_reaches_bearer_tokens_of_a_provider_with_a_fast_clock() {
    let env = env_or_skip!();
    let app = env.app().await;
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let sky = unique("sky");
    let now = chrono::Utc::now().timestamp();
    let claims = json!({"iat": now + 30, "exp": now + 630, "groups": ["dev"]});
    let bearer = app.idp.jwt_with(&sky, claims);
    assert_eq!(app.get("/api/v1/me", &bearer).await.status, 200);
    end_access(&app, &admin, &sky).await;
    assert_eq!(app.get("/api/v1/me", &bearer).await.status, 401);
    // A token from after the end counts once the clocks cannot be the reason any more.
    app.sql("update console_access_ended set at = at - interval '2 minutes'")
        .await;
    let next = app.idp.jwt(&sky, &["dev"]);
    assert_eq!(app.get("/api/v1/me", &next).await.status, 200);
}

#[tokio::test]
async fn a_refused_bearer_token_does_not_take_a_released_name_back() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ray = unique("ray");
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let old = app.idp.jwt(&ray, &["dev"]);
    assert_eq!(app.get("/api/v1/me", &old).await.status, 200);
    end_access(&app, &admin, &ray).await;
    let path = format!("/api/v1/people/{ray}/account");
    let r = app.call(Method::DELETE, &path, &admin, None).await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(app.get("/api/v1/me", &old).await.status, 401);
    let r = app.idp.callback(&app, "sub-next", &ray, &["dev"]).await;
    let to = r.headers[header::LOCATION].to_str().unwrap();
    assert!(!to.contains("loginError"), "{to}");
}

#[tokio::test]
async fn a_released_name_is_free_for_the_next_account_only() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ray = unique("ray");
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let old = app.idp.jwt(&ray, &["dev"]);
    assert_eq!(app.get("/api/v1/me", &old).await.status, 200);
    let path = format!("/api/v1/people/{ray}/account");
    let r = app.call(Method::DELETE, &path, &admin, None).await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(app.get("/api/v1/me", &old).await.status, 401);
    let next = json!({"sub": "sub-next", "groups": ["dev"]});
    let soon = app.idp.jwt_with(&ray, next.clone());
    assert_eq!(app.get("/api/v1/me", &soon).await.status, 401);
    // A sign-in in the browser needs no wait, a bearer token one minute.
    let r = app.idp.callback(&app, "sub-next", &ray, &["dev"]).await;
    let to = r.headers[header::LOCATION].to_str().unwrap();
    assert!(!to.contains("loginError"), "{to}");
    app.sql("update console_access_ended set at = at - interval '2 minutes'")
        .await;
    let later = app.idp.jwt_with(&ray, next);
    let r = app.get("/api/v1/me", &later).await;
    assert_eq!(
        (r.status, &r.body["owner"]),
        (200, &json!(ray)),
        "{}",
        r.text
    );
}

/// A logout has the row of the session and then needs what hangs on it, while the name is released.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_logout_and_a_release_of_the_name_do_not_block_each_other() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ray = unique("ray");
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let cookie = app.idp.sign_in(&app, &ray, &["dev"]).await;
    assert_eq!(app.get("/api/v1/me", &admin).await.status, 200);
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    let mut logout = pool.begin().await.unwrap();
    sqlx::query("select 1 from platform_sessions where name = $1 for update")
        .bind(&ray)
        .execute(&mut *logout)
        .await
        .unwrap();
    let path = format!("/api/v1/people/{ray}/account");
    let a = app.clone();
    let release = tokio::spawn(async move { a.call(Method::DELETE, &path, &admin, None).await });
    pause().await;
    let done = sqlx::query("delete from platform_sessions where name = $1")
        .bind(&ray)
        .execute(&mut *logout)
        .await
        .unwrap();
    assert_eq!(done.rows_affected(), 1);
    logout.commit().await.unwrap();
    let r = release.await.unwrap();
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(me(&app, &cookie).await.status, 401);
}

/// Both requests wait for the lock, and the release is first.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_released_name_owns_no_cluster() {
    let env = env_or_skip!();
    let app = env.app().await;
    let name = unique("old");
    let old = app.idp.jwt(&name, &["dev"]);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    for t in [&old, &admin] {
        assert_eq!(app.get("/api/v1/me", t).await.status, 200);
    }
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    let mut held = pool.begin().await.unwrap();
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(fastcluster_console::db::CREATE_LOCK)
        .execute(&mut *held)
        .await
        .unwrap();
    let path = format!("/api/v1/people/{name}/account");
    let a = app.clone();
    let release = tokio::spawn(async move { a.call(Method::DELETE, &path, &admin, None).await });
    pause().await;
    let (a, late) = (app.clone(), unique("c"));
    let wanted = late.clone();
    let create = tokio::spawn(async move { a.create(&old, &wanted).await });
    pause().await;
    held.commit().await.unwrap();
    assert_eq!(release.await.unwrap().status, 204);
    let r = create.await.unwrap();
    assert_eq!(r.status, 401, "{}", r.text);
    let api: Api<VirtualCluster> = Api::all(app.admin.clone());
    assert!(api.get_opt(&late).await.unwrap().is_none());
}

#[tokio::test]
async fn an_account_gets_its_name_only_from_a_credential_that_says_it() {
    let env = env_or_skip!();
    let app = env.app().await;
    let eve = unique("eve");
    let bare = json!({"preferred_username": null, "groups": ["dev"]});
    let bare = app.idp.jwt_with(&eve, bare);
    let r = app.get("/api/v1/me", &bare).await;
    assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
    let cookie = app.idp.sign_in(&app, &eve, &["dev"]).await;
    assert_eq!(me(&app, &cookie).await.body["owner"], eve);
    let r = app.get("/api/v1/me", &bare).await;
    assert_eq!(r.body["owner"], eve, "the account is known now: {}", r.text);
}

#[tokio::test]
async fn the_audit_log_says_which_account_took_a_name() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (kim, lee) = (unique("kim"), unique("lee"));
    for _ in 0..2 {
        app.idp.sign_in(&app, &kim, &["dev"]).await;
        let bearer = app.idp.jwt(&lee, &["dev"]);
        assert_eq!(app.get("/api/v1/me", &bearer).await.status, 200);
    }
    let taken = app.audit_events("auth.account").await;
    let seen: Vec<_> = taken
        .iter()
        .map(|e| (&e["principal"], &e["detail"]["sub"], &e["detail"]["auth"]))
        .collect();
    let (kim_sub, lee_sub) = (json!(format!("sub-{kim}")), json!(format!("sub-{lee}")));
    let (kim, lee) = (json!(kim), json!(lee));
    let (browser, bearer) = (json!("browser"), json!("bearer"));
    assert_eq!(
        seen,
        [(&kim, &kim_sub, &browser), (&lee, &lee_sub, &bearer)]
    );
    let logins = app.audit_events("auth.login").await;
    assert_eq!(logins.len(), 2);
    assert!(logins.iter().all(|e| e["detail"]["sub"] == kim_sub));
}

#[tokio::test]
async fn an_account_is_recorded_even_when_its_first_sign_in_does_not_finish() {
    let env = env_or_skip!();
    let app = env.app().await;
    let kim = unique("kim");
    let sub = format!("sub-{kim}");
    app.sql("alter table platform_sessions add constraint full_disk check (false) not valid")
        .await;
    let r = app.idp.callback(&app, &sub, &kim, &["dev"]).await;
    let to = r.headers[header::LOCATION].to_str().unwrap();
    assert!(to.ends_with("?loginError=unavailable"), "{to}");
    assert!(app.audit_events("auth.login").await.is_empty());
    app.sql("alter table platform_sessions drop constraint full_disk")
        .await;
    app.idp.sign_in(&app, &kim, &["dev"]).await;
    let taken = app.audit_events("auth.account").await;
    assert_eq!(taken.len(), 1, "{taken:?}");
    assert_eq!(
        (&taken[0]["principal"], &taken[0]["detail"]["sub"]),
        (&json!(kim), &json!(sub))
    );
    assert_eq!(app.audit_events("auth.login").await.len(), 1);
}

/// Lists are long and keep what has ended for months. What works is always there: to see, to count and to revoke.
#[tokio::test]
async fn every_active_token_counts_however_many_have_ended() {
    let env = env_or_skip!();
    let app = env.app().await;
    let pam = unique("pam");
    let bearer = app.idp.jwt(&pam, &["dev", "pay", "pay-lead"]);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    app.robot(&bearer, &app.pay, "ci").await;
    let can = &["clusters:read"];
    let of_robot = app.robot_token(&bearer, &app.pay, "ci", can).await;
    let (own, _) = app.api_token(&bearer, can).await;
    // Newer ones of the same owners, all revoked.
    for statement in [
        "insert into platform_api_tokens (id, name, sha256, role, scopes, global, created_by, created_at, expires_at, revoked_at, revoked) \
         select n.id, n.id::text, md5(n.id::text) || md5(n.id::text), t.role, t.scopes, t.global, t.created_by, now() + interval '1 hour', t.expires_at, now(), true \
         from platform_api_tokens t, lateral (select t.id as of, ('ffffffff' || substr(gen_random_uuid()::text, 9))::uuid as id from generate_series(1, 10100)) n",
        "insert into console_token_grants (token_id, name, owner, groups, permissions, robot_id, person_id) \
         select t.id, 'ended', g.owner, g.groups, g.permissions, g.robot_id, g.person_id \
         from (select id, row_number() over (order by id) % 2 as half from platform_api_tokens where revoked) t \
         join (select g.*, row_number() over (order by token_id) % 2 as half from console_token_grants g) g using (half)",
    ] {
        app.sql(statement).await;
    }
    let active = |list: &Value| {
        let list = list.as_array().unwrap();
        list.iter().filter(|t| t["status"] == "active").count()
    };
    for who in [&bearer, &admin] {
        let r = app.get("/api/v1/tokens", who).await;
        assert_eq!(active(&r.body["items"]), 1);
        assert!(r.body["items"].as_array().unwrap().len() >= 10_000);
        let r = app.get("/api/v1/robots", who).await;
        assert_eq!(active(&r.body["items"][0]["tokens"]), 1);
    }
    let people = app.get("/api/v1/people", &admin).await;
    let row = people.body["items"].as_array().unwrap();
    let row = row.iter().find(|p| p["name"] == pam).unwrap();
    assert_eq!(
        (&row["tokens"], &row["robotTokens"]),
        (&json!(1), &json!(1))
    );

    let revoke = async |owner: &str| {
        let path = format!("/api/v1/tokens?owner={owner}");
        let r = app.call(Method::DELETE, &path, &admin, None).await;
        r.body["revoked"].clone()
    };
    assert_eq!(revoke(&pam).await, 1);
    assert_eq!(app.get("/api/v1/clusters", &own).await.status, 401);
    assert_eq!(app.get("/api/v1/clusters", &of_robot).await.status, 200);
    assert_eq!(revoke(&format!("robot:{}/ci", app.pay)).await, 1);
    assert_eq!(app.get("/api/v1/clusters", &of_robot).await.status, 401);

    let robots = format!("/api/v1/robots/{}/ci/tokens", app.pay);
    let mut made = Vec::new();
    for path in ["/api/v1/tokens", robots.as_str()] {
        let body = json!({"name": "one of many", "permissions": can});
        for _ in 0..50 {
            let r = app.post(path, &bearer, body.clone()).await;
            assert_eq!(r.status, 201, "{}", r.text);
            made.push(r.body["token"].as_str().unwrap().to_string());
        }
        let r = app.post(path, &bearer, body).await;
        assert_eq!((r.status, code(&r)), (409, "token_limit"), "{}", r.text);
    }
    let r = end_access(&app, &admin, &pam).await;
    assert_eq!(r.body["tokens"], 50, "{}", r.text);
    assert_eq!(r.body["robotTokens"].as_array().unwrap().len(), 50);
    app.idp.sign_in(&app, &pam, &["dev"]).await;
    for t in [&made[0], &made[49], &made[50], &made[99]] {
        assert_eq!(app.get("/api/v1/clusters", t).await.status, 401);
    }
}

/// The creation has checked everything and waits to write. An end that comes now waits for it and revokes its token.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn an_end_waits_for_a_token_that_is_being_written() {
    let env = env_or_skip!();
    let app = env.app().await;
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let pam = unique("pam");
    let bearer = app.idp.jwt(&pam, &["dev", "pay", "pay-lead"]);
    app.robot(&bearer, &app.pay, "ci").await;
    assert_eq!(app.get("/api/v1/me", &admin).await.status, 200);
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    let robot = format!("robot:{}/ci", app.pay);
    for (create, owner) in [
        (format!("/api/v1/robots/{}/ci/tokens", app.pay), &robot),
        ("/api/v1/tokens".to_string(), &pam),
    ] {
        let mut held = pool.begin().await.unwrap();
        sqlx::query("lock table console_token_grants in share mode")
            .execute(&mut *held)
            .await
            .unwrap();
        let (a, t) = (app.clone(), bearer.clone());
        let create = tokio::spawn(async move {
            let body = json!({"name": "late", "permissions": ["clusters:read"]});
            a.post(&create, &t, body).await
        });
        pause().await;
        let (a, t) = (app.clone(), admin.clone());
        let path = format!("/api/v1/tokens?owner={owner}");
        let end = tokio::spawn(async move { a.call(Method::DELETE, &path, &t, None).await });
        pause().await;
        held.commit().await.unwrap();
        let r = create.await.unwrap();
        assert_eq!(r.status, 201, "{}", r.text);
        let end = end.await.unwrap();
        assert_eq!(end.body["revoked"], 1, "{owner}: {}", end.text);
        let token = r.body["token"].as_str().unwrap();
        assert_eq!(app.get("/api/v1/me", token).await.status, 401, "{owner}");
    }
}
