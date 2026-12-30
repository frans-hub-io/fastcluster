mod common;

use std::time::Duration;

use axum::http::{Method, header};
use base64::Engine as _;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use common::*;
use fastcluster_console::crd::VirtualCluster;
use fastcluster_console::lease;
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
    let (ann, lead) = (unique("ann"), app.idp.jwt(&unique("lea"), &["pay", "pay-lead"]));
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
    a.robot(&bearer, &a.pay, "ci").await;
    let robot = a.robot_token(&bearer, &a.pay, "ci", CONNECT).await;
    let name = cluster(&a, &bearer).await;
    for t in [&bearer, &token, &second] {
        assert_eq!(b.credential(t, &name).await.status, 200);
    }
    assert_eq!(b.get("/api/v1/clusters", &robot).await.status, 200);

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
        let r = app.get("/api/v1/clusters", &robot).await;
        assert_eq!(r.status, 200, "a robot belongs to its team: {}", r.text);
    }
    let robots = format!("/api/v1/robots/{}/ci", a.pay);
    let lead = a.idp.jwt(&unique("lea"), &["pay-lead"]);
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
