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
    let error = &r.body["error"]["data"];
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
