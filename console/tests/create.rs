mod common;

use std::sync::atomic::Ordering;
use std::time::Duration;

use common::*;
use serde_json::{Value, json};

fn code(r: &Resp) -> &str {
    r.body["code"].as_str().unwrap_or_default()
}

#[tokio::test]
async fn a_required_team_is_required_from_everybody() {
    let env = env_or_skip!();
    let app = env
        .app_with(|c| c.limits.require_team = true, Faults::default())
        .await;
    let ann = app.idp.jwt(&unique("ann"), &["dev", "pay"]);
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    let (agent, _) = app
        .api_token(&ann, &["clusters:read", "clusters:create"])
        .await;
    for t in [&ann, &root, &agent] {
        let r = app.create(t, &unique("x")).await;
        assert_eq!((r.status, code(&r)), (400, "team_required"), "{}", r.text);
        let r = app.create_in(t, &unique("t"), &app.pay).await;
        assert_eq!(r.status, 201, "{}", r.text);
    }
    let args = json!({"name": unique("x"), "profile": "small"});
    let r = app.mcp(&ann, "create_cluster", args).await;
    let error = &r.body["result"]["structuredContent"];
    assert_eq!(error["code"], "team_required", "{}", r.text);
    let profiles = app.get("/api/v1/profiles", &ann).await;
    assert_eq!(profiles.body["requireTeam"], true);
}

#[tokio::test]
async fn a_hopeless_create_does_not_wait_for_the_lock() {
    let env = env_or_skip!();
    let app = env
        .app_with(|c| c.limits.require_team = true, Faults::default())
        .await;
    let ann = app.idp.jwt(&unique("ann"), &["dev", "pay"]);
    let vera = app.idp.jwt(&unique("vera"), &["view"]);
    let lock = app.state.db.creation_lock().await.unwrap();
    let body =
        |name: &str, profile: &str| json!({"name": name, "profile": profile, "team": app.pay});
    let requests = [
        (&vera, body("fine", "small"), 403),
        (&ann, body("two--dashes", "small"), 400),
        (&ann, body("-edge", "small"), 400),
        (&ann, body("fine", "none"), 400),
        (&ann, json!({"name": "fine", "profile": "small"}), 400),
    ];
    for (token, body, status) in requests {
        let answer = app.post("/api/v1/clusters", token, body.clone());
        let r = tokio::time::timeout(Duration::from_secs(5), answer)
            .await
            .unwrap_or_else(|_| panic!("{body} waits for the lock"));
        assert_eq!(r.status, status, "{body}: {}", r.text);
    }
    lock.rollback().await.unwrap();
}

#[tokio::test]
async fn a_create_without_an_answer_is_the_callers_own() {
    let env = env_or_skip!();
    let faults = Faults::default();
    let app = env.app_with(|_| {}, faults.clone()).await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let ben = app.idp.jwt(&unique("ben"), &["dev"]);
    let name = unique("lost");
    faults.lose_create.store(true, Ordering::SeqCst);
    let r = app.create(&ann, &name).await;
    assert_eq!(
        (r.status, &r.body["own"]),
        (201, &json!(true)),
        "{}",
        r.text
    );
    assert_eq!(app.audit_events("cluster.create").await.len(), 1);
    faults.lose_create.store(false, Ordering::SeqCst);

    let r = app.create(&ann, &name).await;
    assert_eq!((r.status, code(&r)), (409, "already_yours"), "{}", r.text);
    assert_eq!(
        r.body["details"],
        json!({"cluster": name, "deleting": false})
    );
    let r = app.create(&ben, &name).await;
    assert_eq!((r.status, code(&r)), (409, "name_taken"), "{}", r.text);
    assert_eq!(r.body["details"], Value::Null);
    let robot = unique("robot");
    let ann_name = app.get("/api/v1/me", &ann).await.body["name"].clone();
    let owner = ("Robot", ann_name.as_str().unwrap());
    app.kubectl_create_for(&robot, owner, "some-team").await;
    let r = app.create(&ann, &robot).await;
    assert_eq!((r.status, code(&r)), (409, "name_taken"), "{}", r.text);
}

#[tokio::test]
async fn a_watch_that_hangs_shows_in_the_answers() {
    let env = env_or_skip!();
    let faults = Faults::default();
    faults.hang_watch.store(true, Ordering::SeqCst);
    let mut app = env.app_with(|_| {}, faults.clone()).await;
    app.state.clusters = app
        .state
        .clusters
        .clone()
        .with_stale_after(Duration::from_secs(4));
    app.router = fastcluster_console::app::router(app.state.clone());
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let list = "/api/v1/clusters?limit=500";
    assert_eq!(
        app.get(list, &ann).await.body["staleSince"],
        Value::Null,
        "it was read a moment ago"
    );
    let name = unique("unseen");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    tokio::time::sleep(Duration::from_secs(4)).await;
    app.state.clusters.check().await;
    for path in [list, "/api/v1/usage"] {
        let r = app.get(path, &ann).await;
        assert!(r.body["staleSince"].is_string(), "{path}: {}", r.text);
    }
    let r = app.mcp(&ann, "list_clusters", json!({})).await;
    let v = &r.body["result"]["structuredContent"];
    assert!(v["staleSince"].is_string(), "{}", r.text);

    faults.hang_watch.store(false, Ordering::SeqCst);
    app.cached(&[&name]).await;
    let mut current = false;
    for _ in 0..10 {
        app.state.clusters.check().await;
        let r = app.get(list, &ann).await;
        current = r.body["staleSince"].is_null();
        if current {
            assert_eq!(r.body["items"][0]["name"], name);
            break;
        }
    }
    assert!(current, "the answer is still called stale");
}

#[tokio::test]
async fn an_agent_sees_a_refusal_and_a_client_its_own_mistakes() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let names: Vec<String> = (0..4).map(|_| unique("full")).collect();
    for name in &names[..3] {
        assert_eq!(app.create(&ann, name).await.status, 201);
    }
    for (name, profile, want) in [
        (names[0].as_str(), "small", "already_yours"),
        (&names[3], "small", "limit_exceeded"),
        ("two--dashes", "small", "bad_request"),
        (&names[3], "none", "unknown_profile"),
    ] {
        let body = json!({"name": name, "profile": profile});
        let rest = app.post("/api/v1/clusters", &ann, body.clone()).await;
        let r = app.mcp(&ann, "create_cluster", body).await;
        assert_eq!(r.body["error"], Value::Null, "{}", r.text);
        let result = &r.body["result"];
        assert_eq!(result["isError"], true, "{}", r.text);
        let told = &result["structuredContent"];
        assert_eq!(told["code"], want, "{}", r.text);
        for field in ["code", "message", "details"] {
            assert_eq!(told[field], rest.body[field], "{}", r.text);
        }
        // Many clients show a model only the text.
        let text = result["content"][0]["text"].as_str().unwrap();
        assert_eq!(serde_json::from_str::<Value>(text).unwrap(), *told);
    }
    let denied = app.audit_events("cluster.create.denied").await.len();
    for (tool, args) in [
        ("create_cluster", json!({"name": names[3]})),
        ("create_cluster", json!({"name": 5, "profile": "small"})),
        ("get_cluster", json!({"name": names[0], "more": true})),
        ("no_such_tool", json!({})),
    ] {
        let r = app.mcp(&ann, tool, args).await;
        assert_eq!(r.body["error"]["code"], -32602, "{}", r.text);
        assert_eq!(r.body["error"]["data"]["code"], "bad_request");
        assert_eq!(r.body["result"], Value::Null, "{}", r.text);
    }
    let recorded = app.audit_events("cluster.create.denied").await.len();
    assert_eq!(recorded, denied + 2, "the malformed creates too");
}
