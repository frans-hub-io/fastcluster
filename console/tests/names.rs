mod common;

use std::time::Duration;

use axum::http::Method;
use chrono::{DateTime, Utc};
use common::*;
use fastcluster_console::config::Config;
use fastcluster_console::crd::VirtualCluster;
use fastcluster_console::names;
use kube::api::{Api, Patch};
use serde_json::{Value, json};

fn code(r: &Resp) -> &str {
    r.body["code"].as_str().unwrap_or_default()
}

fn clusters(app: &App) -> Api<VirtualCluster> {
    Api::all(app.admin.clone())
}

/// Waits until every replica sees that the cluster is gone.
async fn gone(apps: &[&App], name: &str) {
    for app in apps {
        for _ in 0..200 {
            if app.state.clusters.cached_get(name).is_none() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
        assert!(app.state.clusters.cached_get(name).is_none(), "{name}");
    }
}

/// Deletes a cluster past the console.
async fn kubectl_delete(apps: &[&App], name: &str) {
    let api = clusters(apps[0]);
    api.delete(name, &Default::default()).await.unwrap();
    gone(apps, name).await;
}

/// Changes a cluster past the console.
async fn kubectl_patch(app: &App, name: &str, patch: Patch<Value>) {
    let api = clusters(app);
    let done = api.patch(name, &Default::default(), &patch).await.unwrap();
    app.has_version(name, done.metadata.resource_version.as_deref())
        .await;
}

/// Moves the end of every cluster into the past.
async fn later(app: &App, seconds: i64) {
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    sqlx::query("update console_names set gone_at = gone_at - make_interval(secs => $1::float8)")
        .bind(seconds)
        .execute(&pool)
        .await
        .unwrap();
}

/// The name, its holder and whether its cluster is gone.
async fn known(app: &App, name: &str) -> Option<(Option<String>, bool)> {
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    sqlx::query_as("select holder, gone_at is not null from console_names where name = $1")
        .bind(name)
        .fetch_optional(&pool)
        .await
        .unwrap()
}

/// The refusal says when the name is free and nothing about its holder.
fn kept(r: &Resp, secrets: &[&str]) -> DateTime<Utc> {
    assert_eq!((r.status, code(r)), (409, "name_taken"), "{}", r.text);
    let details = r.body["details"].as_object().unwrap();
    assert_eq!(details.len(), 1, "{}", r.text);
    let free: DateTime<Utc> = details["freeAt"].as_str().unwrap().parse().unwrap();
    assert_eq!(free.timestamp() % 3600, 0, "{free}");
    let message = r.body["message"].as_str().unwrap();
    let day = free.format("%Y-%m-%d %H:%M UTC").to_string();
    assert!(message.contains(&day), "{message}");
    for secret in secrets {
        assert!(!r.text.contains(secret), "{}", r.text);
    }
    free
}

#[tokio::test]
async fn a_name_stays_with_its_last_owner_for_seven_days_on_every_replica() {
    let env = env_or_skip!();
    let one = env.app().await;
    let two = env.replica(&one.database, &one.idp).await;
    let (ann_name, ben_name) = (unique("ann"), unique("ben"));
    let ann = one.idp.jwt(&ann_name, &["dev", "pay"]);
    let ben = one.idp.jwt(&ben_name, &["dev", "pay"]);
    let root = one.idp.jwt(&unique("root"), &["ops"]);
    let name = unique("kept");
    assert_eq!(one.create(&ann, &name).await.status, 201);
    two.cached(&[&name]).await;
    let r = two.create(&ben, &name).await;
    assert_eq!((r.status, code(&r)), (409, "name_taken"), "{}", r.text);
    assert_eq!(r.body["details"], Value::Null, "it exists");

    assert_eq!(one.delete(&ann, &name).await.status, 202);
    gone(&[&one, &two], &name).await;
    // No replica has looked at the names since: the refusal itself starts the seven days.
    let secrets = [ann_name.as_str(), one.pay.as_str(), "User/"];
    let free = kept(&two.create(&ben, &name).await, &secrets);
    let left = free - Utc::now();
    assert!(
        left > chrono::Duration::minutes(7 * 24 * 60 - 1)
            && left <= chrono::Duration::minutes(7 * 24 * 60 + 60),
        "{left}"
    );
    for app in [&one, &two] {
        assert_eq!(kept(&app.create(&ben, &name).await, &secrets), free);
        kept(&app.create_in(&ben, &name, &app.pay).await, &secrets);
        // Another owner is also the team of the person, and somebody for whom an administrator creates it.
        for (token, owner) in [
            (&ann, json!({"kind": "Team"})),
            (&root, json!({"kind": "User", "name": ben_name})),
        ] {
            let body = json!({"name": name, "profile": "small", "team": app.pay, "owner": owner});
            kept(&app.post("/api/v1/clusters", token, body).await, &secrets);
        }
        let r = app
            .mcp(
                &ben,
                "create_cluster",
                json!({"name": name, "profile": "small"}),
            )
            .await;
        let e = &r.body["result"]["structuredContent"];
        assert_eq!(e["code"], "name_taken", "{}", r.text);
        assert!(e["details"]["freeAt"].is_string(), "{}", r.text);
        assert!(!r.text.contains(&ann_name), "{}", r.text);
    }

    let restarted = env.replica(&one.database, &one.idp).await;
    assert_eq!(kept(&restarted.create(&ben, &name).await, &secrets), free);
    assert!(clusters(&one).get_opt(&name).await.unwrap().is_none());

    // The same owner has it again, in a team or without one, and the seven days start again at the next end.
    let r = restarted.create_in(&ann, &name, &one.pay).await;
    assert_eq!(r.status, 201, "{}", r.text);
    assert_eq!(
        known(&one, &name).await,
        Some((Some(format!("User/{ann_name}")), false))
    );
    kubectl_delete(&[&one, &two, &restarted], &name).await;
    kept(&two.create(&ben, &name).await, &secrets);
    later(&one, 7 * 24 * 3600 - 60).await;
    kept(&two.create(&ben, &name).await, &secrets);
    later(&one, 60).await;
    let r = two.create(&ben, &name).await;
    assert_eq!(r.status, 201, "{}", r.text);
    let r = one.create(&ann, &name).await;
    assert_eq!((r.status, code(&r)), (409, "name_taken"), "{}", r.text);
}

#[tokio::test]
async fn the_last_owner_counts_and_a_robot_or_team_of_the_same_name_does_not() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann_name = unique("ann");
    let ann = app.idp.jwt(&ann_name, &["dev", "pay"]);
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    for team in [&app.pay, &app.ship] {
        app.robot(&root, team, &ann_name).await;
    }
    let name = unique("given");
    assert_eq!(app.create_in(&ann, &name, &app.pay).await.status, 201);
    let r = app.give(&ann, &name, json!({"kind": "Team"})).await;
    assert_eq!(r.status, 200, "{}", r.text);
    kubectl_delete(&[&app], &name).await;
    let create = async |team: &str, owner: Value| {
        let body = json!({"name": name, "profile": "small", "team": team, "owner": owner});
        app.post("/api/v1/clusters", &root, body).await
    };
    let person = json!({"kind": "User", "name": ann_name});
    let robot = json!({"kind": "Robot", "name": ann_name});
    kept(&app.create(&ann, &name).await, &[]);
    kept(&create(&app.ship, json!({"kind": "Team"})).await, &[]);
    let r = create(&app.pay, json!({"kind": "Team"})).await;
    assert_eq!(r.status, 201, "{}", r.text);

    let r = app.give(&root, &name, robot.clone()).await;
    assert_eq!(r.status, 200, "{}", r.text);
    kubectl_delete(&[&app], &name).await;
    kept(&create(&app.pay, person).await, &[]);
    kept(&create(&app.ship, robot.clone()).await, &[]);
    let r = create(&app.pay, robot).await;
    assert_eq!(r.status, 201, "{}", r.text);
}

#[tokio::test]
async fn a_name_that_somebody_uses_is_not_free_in_the_moment_of_its_deletion() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let ben = app.idp.jwt(&unique("ben"), &["dev"]);
    let name = unique("ending");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    let hold = |finalizers: Value| {
        let patch = Patch::Merge(json!({"metadata": {"finalizers": finalizers}}));
        let (api, name) = (clusters(&app), name.clone());
        async move { api.patch(&name, &Default::default(), &patch).await.unwrap() }
    };
    hold(json!(["example.com/held"])).await;
    assert_eq!(app.delete(&ann, &name).await.status, 202);
    // Somebody who tries all the time meets the end of the cluster at every possible moment.
    let tries = async {
        loop {
            let r = app.create(&ben, &name).await;
            assert_eq!((r.status, code(&r)), (409, "name_taken"), "{}", r.text);
            if r.body["details"]["freeAt"].is_string() {
                break;
            }
        }
    };
    let end = async {
        tokio::time::sleep(Duration::from_millis(300)).await;
        hold(Value::Null).await;
    };
    tokio::time::timeout(Duration::from_secs(60), async { tokio::join!(tries, end) })
        .await
        .unwrap();
}

#[tokio::test]
async fn clusters_that_come_and_go_past_the_console_keep_their_names_too() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (ann_name, eve_name) = (unique("ann"), unique("eve"));
    let ben = app.idp.jwt(&unique("ben"), &["dev"]);
    let name = unique("outside");
    app.kubectl_create(&name, &ann_name, "some-team").await;
    names::look(&app.state).await.unwrap();
    let ann_has = |gone| Some((Some(format!("User/{ann_name}")), gone));
    assert_eq!(known(&app, &name).await, ann_has(false));

    // A new owner past the console.
    let patch = Patch::Merge(json!({"spec": {"owner": {"kind": "User", "name": eve_name}}}));
    kubectl_patch(&app, &name, patch).await;
    names::look(&app.state).await.unwrap();
    let eve_has = |gone| Some((Some(format!("User/{eve_name}")), gone));
    assert_eq!(known(&app, &name).await, eve_has(false));

    kubectl_delete(&[&app], &name).await;
    names::look(&app.state).await.unwrap();
    assert_eq!(known(&app, &name).await, eve_has(true));
    let free = kept(&app.create(&ben, &name).await, &[&eve_name, &ann_name]);
    later(&app, 3600).await;
    names::look(&app.state).await.unwrap();
    let earlier = kept(&app.create(&ben, &name).await, &[]);
    assert_eq!(
        free - earlier,
        chrono::Duration::hours(1),
        "a look repeats nothing"
    );

    // Memories that are over go, and a look waits for nobody.
    later(&app, 7 * 24 * 3600).await;
    let lock = app.state.db.creation_lock().await.unwrap();
    let look = tokio::time::timeout(Duration::from_secs(5), names::look(&app.state));
    look.await.expect("the look waits for the lock").unwrap();
    assert_eq!(known(&app, &name).await, eve_has(true));
    lock.rollback().await.unwrap();
    names::look(&app.state).await.unwrap();
    assert_eq!(known(&app, &name).await, None);
}

#[tokio::test]
async fn a_cluster_that_nobody_has_looked_at_keeps_its_name_when_its_owner_deletes_it() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann_name = unique("ann");
    let ann = app.idp.jwt(&ann_name, &["dev", "pay"]);
    let ben = app.idp.jwt(&unique("ben"), &["dev"]);
    let name = unique("unseen");
    app.kubectl_create(&name, &ann_name, &app.pay).await;
    assert_eq!(app.delete(&ann, &name).await.status, 202);
    gone(&[&app], &name).await;
    kept(&app.create(&ben, &name).await, &[&ann_name]);
}

#[tokio::test]
async fn the_next_account_with_a_user_name_does_not_get_the_names_of_the_last_one() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann_name = unique("ann");
    app.idp.sign_in(&app, &ann_name, &["dev"]).await;
    let ann = app.idp.jwt(&ann_name, &["dev"]);
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    let name = unique("left");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    kubectl_delete(&[&app], &name).await;
    names::look(&app.state).await.unwrap();
    let path = format!("/api/v1/people/{ann_name}/account");
    let r = app.call(Method::DELETE, &path, &root, None).await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(known(&app, &name).await, Some((None, true)));
    let owner = json!({"kind": "User", "name": ann_name});
    let body = json!({"name": name, "profile": "small", "owner": owner});
    kept(
        &app.post("/api/v1/clusters", &root, body).await,
        &[&ann_name],
    );
}

#[tokio::test]
async fn a_cluster_gets_the_network_of_its_profile_and_nobody_chooses_another() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let egress = json!({"internet": false, "allow": [
        {"cidr": "198.51.100.0/24", "ports": [{"protocol": "TCP", "port": 5432}, {"protocol": "UDP", "port": 8000, "endPort": 8099}]},
        {"cidr": "2001:db8::/32", "ports": []},
    ]});
    let profiles = app.get("/api/v1/profiles", &ann).await;
    let small = &profiles.body["items"][0];
    assert_eq!(small["egress"], egress, "{}", profiles.text);
    assert_eq!(small["routing"], json!({"gateway": "Shared"}));
    let r = app.mcp(&ann, "list_profiles", json!({})).await;
    let items = &r.body["result"]["structuredContent"]["items"];
    assert_eq!(items[0]["egress"], egress, "{}", r.text);

    let resource = kube::api::ApiResource::erase::<VirtualCluster>(&());
    let api: Api<kube::api::DynamicObject> = Api::all_with(app.admin.clone(), &resource);
    let open = json!({"internet": true, "allow": []});
    for (profile, egress, gateway) in [("small", &egress, "Shared"), ("bare", &open, "None")] {
        let name = unique("net");
        let body = json!({"name": name, "profile": profile});
        let r = app.post("/api/v1/clusters", &ann, body.clone()).await;
        assert_eq!(r.status, 201, "{}", r.text);
        let spec = api.get(&name).await.unwrap().data["spec"].clone();
        assert_eq!(spec["egress"], *egress, "{spec}");
        assert_eq!(spec["routing"], json!({"gateway": gateway}), "{spec}");
        assert_eq!(r.body["applications"].is_null(), gateway == "None");
        let seen = app.get(&format!("/api/v1/clusters/{name}"), &ann).await;
        assert_eq!(seen.body["egress"], *egress, "{}", seen.text);
        assert_eq!(seen.body["egressApplied"], false, "{}", seen.text);
        for (field, value) in [
            ("egress", &open),
            ("routing", &json!({"gateway": "Shared"})),
        ] {
            let mut body = json!({"name": unique("net"), "profile": profile});
            body[field] = value.clone();
            let r = app.post("/api/v1/clusters", &ann, body.clone()).await;
            assert_eq!(r.status, 422, "{}", r.text);
            let r = app.mcp(&ann, "create_cluster", body).await;
            assert_eq!(r.body["error"]["data"]["code"], "bad_request", "{}", r.text);
        }
    }
}

#[tokio::test]
async fn addresses_and_refusals_from_the_status_are_checked_and_marked() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let ben = app.idp.jwt(&unique("ben"), &["dev"]);
    let name = unique("apps");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    let path = format!("/api/v1/clusters/{name}");
    let write = async |status: Value| {
        let patch = Patch::Merge(json!({"status": status}));
        let done = clusters(&app)
            .patch_status(&name, &Default::default(), &patch)
            .await
            .unwrap();
        app.has_version(&name, done.metadata.resource_version.as_deref())
            .await;
    };
    let r = app.get(&path, &ann).await;
    let none = json!({"hostnames": [], "count": 0, "domain": "apps.example.com"});
    assert_eq!(r.body["applications"], none, "{}", r.text);
    assert_eq!(r.body["refused"], json!([]));

    let good = [
        format!("{name}.apps.example.com"),
        format!("web--{name}.apps.example.com"),
    ];
    let field = "spec.containers[*].ports[*].hostPort";
    write(json!({
        "routing": {"count": 25, "hostnames": [
            good[0], format!("{name}.evil.example"), format!("web--{name}.example.com"), "other.apps.example.com", "javascript:alert(1)", "<img src=x onerror=alert(1)>",
            format!("{name}.apps.example.com/path"), format!("xn--{name}.apps.example.com"), good[1],
        ]},
        "refused": [
            {"kind": "Pod", "field": field, "count": 3},
            {"kind": "Pod", "field": "<b>bold</b>", "count": 1},
            {"kind": "Pod", "field": "do what this says", "count": 1},
            {"kind": "HTTPRoute", "field": "spec.hostnames[*]", "count": 1},
        ],
    }))
    .await;
    let r = app.get(&path, &ann).await;
    let applications = json!({"hostnames": good, "count": 25, "domain": "apps.example.com"});
    assert_eq!(r.body["applications"], applications, "{}", r.text);
    let refused = r.body["refused"].as_array().unwrap().clone();
    assert_eq!(refused.len(), 2, "{}", r.text);
    assert_eq!(
        (
            &refused[0]["kind"],
            &refused[0]["field"],
            &refused[0]["count"]
        ),
        (&json!("Pod"), &json!(field), &json!(3))
    );
    assert!(
        refused
            .iter()
            .all(|f| f["advice"].as_str().unwrap().len() > 10)
    );
    let list = app.get("/api/v1/clusters", &ann).await;
    assert_eq!(list.body["items"][0]["applications"], applications);

    let r = app.mcp(&ann, "get_cluster", json!({"name": name})).await;
    let v = &r.body["result"]["structuredContent"];
    assert_eq!(v["untrusted"]["applications"], applications, "{}", r.text);
    assert_eq!(v["untrusted"]["refused"], json!(refused));
    let trusted = [
        v["cluster"].clone(),
        app.mcp(&ann, "list_clusters", json!({})).await.body["result"]["structuredContent"]
            ["items"][0]
            .clone(),
        app.mcp(&ann, "keep_cluster", json!({"name": name})).await.body["result"]
            ["structuredContent"]
            .clone(),
    ];
    for cluster in trusted {
        assert_eq!(cluster["name"], name, "{cluster}");
        assert!(cluster.get("applications").is_none(), "{cluster}");
        assert!(cluster.get("refused").is_none(), "{cluster}");
    }
    let r = app.get(&path, &ben).await;
    assert_eq!(r.status, 404);
    assert!(!r.text.contains("apps.example.com"), "{}", r.text);

    // A console that does not know the domain can check no host name, so it shows none.
    let unaware = |c: &mut Config| c.applications.domain = None;
    let blind = env.replica_with(&app.database, &app.idp, unaware).await;
    blind.cached(&[&name]).await;
    let r = blind.get(&path, &ann).await;
    let none = json!({"hostnames": [], "count": 25, "domain": null});
    assert_eq!(r.body["applications"], none, "{}", r.text);

    // Without a Gateway in the spec an old status shows no address.
    let patch = Patch::Merge(json!({"spec": {"routing": {"gateway": "None"}}}));
    kubectl_patch(&app, &name, patch).await;
    let r = app.get(&path, &ann).await;
    assert_eq!(r.body["applications"], Value::Null, "{}", r.text);
}

/// The refusal at the bound, which is not about the name.
fn full(r: &Resp, of: &str) {
    assert_eq!((r.status, code(r)), (409, "limit_exceeded"), "{}", r.text);
    let details = json!({"limit": "reservedNames", "max": "2", "used": "2", "of": of});
    assert_eq!(r.body["details"], details, "{}", r.text);
}

#[tokio::test]
async fn an_owner_with_many_reserved_names_gets_no_further_one_until_one_is_free() {
    let env = env_or_skip!();
    let few = |c: &mut Config| c.limits.reserved_names_per_owner = 2;
    let app = env.app_with(few, Default::default()).await;
    let ann_name = unique("ann");
    let ann = app.idp.jwt(&ann_name, &["dev", "pay"]);
    let ben = app.idp.jwt(&unique("ben"), &["dev", "pay"]);
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    let names = [unique("one"), unique("two")];
    for name in &names {
        assert_eq!(app.create(&ann, name).await.status, 201);
    }
    // Clusters that exist do not count, and at the bound a deletion still works.
    let third = unique("three");
    assert_eq!(app.create(&ann, &third).await.status, 201);
    for name in &names {
        assert_eq!(app.delete(&ann, name).await.status, 202);
        gone(&[&app], name).await;
    }
    let of = format!("owner:{ann_name}");
    let fourth = unique("four");
    full(&app.create(&ann, &fourth).await, &of);
    assert!(clusters(&app).get_opt(&fourth).await.unwrap().is_none());
    assert_eq!(app.delete(&ann, &third).await.status, 202);
    gone(&[&app], &third).await;

    // No reservation has ended early, and another owner is not affected.
    for name in names.iter().chain([&third]) {
        kept(&app.create(&ben, name).await, &[&ann_name]);
    }
    assert_eq!(app.create(&ben, &fourth).await.status, 201);
    let team = json!({"kind": "User", "name": ann_name});
    let r = app.give(&root, &fourth, team).await;
    assert_eq!((r.status, code(&r)), (409, "limit_exceeded"), "{}", r.text);
    // A name of the owner adds none.
    let r = app.create(&ann, &names[0]).await;
    assert_eq!(r.status, 201, "{}", r.text);
    // The team of the person has its own count.
    let body = json!({"name": unique("team"), "profile": "small", "team": app.pay, "owner": {"kind": "Team"}});
    let r = app.post("/api/v1/clusters", &ann, body).await;
    assert_eq!(r.status, 201, "{}", r.text);

    full(&app.create(&ann, &unique("five")).await, &of);
    let r = app
        .call(
            Method::DELETE,
            &format!("/api/v1/names/{third}"),
            &root,
            None,
        )
        .await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(app.create(&ann, &unique("five")).await.status, 201);
}

#[tokio::test]
async fn an_administrator_frees_a_name_and_nobody_else_does() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann_name = unique("ann");
    let ann = app.idp.jwt(&ann_name, &["dev", "pay", "pay-lead"]);
    let ben = app.idp.jwt(&unique("ben"), &["dev"]);
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    let name = unique("wanted");
    let path = format!("/api/v1/names/{name}");
    let free = async |token: &str| app.call(Method::DELETE, &path, token, None).await;
    let r = free(&root).await;
    assert_eq!((r.status, code(&r)), (404, "not_found"), "{}", r.text);
    assert_eq!(app.create(&ann, &name).await.status, 201);
    let r = free(&root).await;
    assert_eq!((r.status, code(&r)), (409, "conflict"), "{}", r.text);
    kubectl_delete(&[&app], &name).await;
    names::look(&app.state).await.unwrap();

    let list = async |token: &str| app.get("/api/v1/names", token).await;
    let r = list(&root).await;
    let items = r.body["items"].as_array().unwrap();
    let mine = items.iter().find(|i| i["name"] == *name).unwrap();
    let until = kept(&app.create(&ben, &name).await, &[&ann_name]);
    assert_eq!(
        *mine,
        json!({"name": name, "owner": ann_name, "ownerKind": "User", "team": null, "freeAt": until})
    );
    for token in [&ann, &ben] {
        for r in [list(token).await, free(token).await] {
            assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
        }
    }
    kept(&app.create(&ben, &name).await, &[&ann_name]);

    let r = free(&root).await;
    assert_eq!(r.status, 204, "{}", r.text);
    let events = app.audit_events("cluster.name.free").await;
    let event = events.iter().find(|e| e.to_string().contains(&name));
    let event = event.unwrap().to_string();
    assert!(event.contains(&format!("User/{ann_name}")), "{event}");
    assert_eq!(free(&root).await.status, 404);
    assert_eq!(app.create(&ben, &name).await.status, 201);
}

#[tokio::test]
async fn a_name_stays_reserved_when_its_release_cannot_be_recorded() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann_name = unique("ann");
    let ann = app.idp.jwt(&ann_name, &["dev"]);
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    let name = unique("audited");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    kubectl_delete(&[&app], &name).await;
    names::look(&app.state).await.unwrap();
    app.break_audit().await;
    let path = format!("/api/v1/names/{name}");
    let r = app.call(Method::DELETE, &path, &root, None).await;
    assert_eq!((r.status, code(&r)), (503, "unavailable"), "{}", r.text);
    let holder = Some(format!("User/{ann_name}"));
    assert_eq!(known(&app, &name).await, Some((holder, true)));
}

#[tokio::test]
async fn an_owner_at_the_limit_learns_nothing_about_the_names_of_others() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let ben = app.idp.jwt(&unique("ben"), &["dev"]);
    let (ended, used) = (unique("ended"), unique("used"));
    for name in [&ended, &used] {
        assert_eq!(app.create(&ann, name).await.status, 201);
    }
    kubectl_delete(&[&app], &ended).await;
    let own: Vec<String> = (0..3).map(|_| unique("own")).collect();
    for name in &own {
        assert_eq!(app.create(&ben, name).await.status, 201);
    }
    let mut answers = Vec::new();
    for name in [&ended, &used, &unique("never")] {
        let r = app.create(&ben, name).await;
        assert_eq!((r.status, code(&r)), (409, "limit_exceeded"), "{}", r.text);
        answers.push(r.text);
    }
    assert!(answers.iter().all(|a| *a == answers[0]), "{answers:?}");
    // A repeated request for a cluster of the caller still finds it.
    let r = app.create(&ben, &own[0]).await;
    assert_eq!((r.status, code(&r)), (409, "already_yours"), "{}", r.text);
}

#[tokio::test]
async fn a_deletion_that_took_long_changes_nothing_about_a_name_that_is_gone() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann_name = unique("ann");
    app.idp.sign_in(&app, &ann_name, &["dev"]).await;
    let ann = app.idp.jwt(&ann_name, &["dev", "pay"]);
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    let name = unique("slow");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    let read = clusters(&app).get(&name).await.unwrap();
    kubectl_delete(&[&app], &name).await;
    names::look(&app.state).await.unwrap();
    let mut db = app.state.db.pool().acquire().await.unwrap();
    names::record_before_deletion(&mut db, &read).await.unwrap();
    let holder = Some(format!("User/{ann_name}"));
    assert_eq!(known(&app, &name).await, Some((holder, true)));

    // The cluster had another owner after the request read it.
    let given = unique("given");
    assert_eq!(app.create_in(&ann, &given, &app.pay).await.status, 201);
    let before = clusters(&app).get(&given).await.unwrap();
    let r = app.give(&ann, &given, json!({"kind": "Team"})).await;
    assert_eq!(r.status, 200, "{}", r.text);
    kubectl_delete(&[&app], &given).await;
    names::look(&app.state).await.unwrap();
    names::record_before_deletion(&mut db, &before)
        .await
        .unwrap();
    let team = Some(format!("Team/{}", app.pay));
    assert_eq!(known(&app, &given).await, Some((team, true)));

    let path = format!("/api/v1/people/{ann_name}/account");
    let r = app.call(Method::DELETE, &path, &root, None).await;
    assert_eq!(r.status, 204, "{}", r.text);
    app.sql("update console_names set gone_at = null").await;
    names::record_before_deletion(&mut db, &read).await.unwrap();
    assert_eq!(known(&app, &name).await, Some((None, false)));
}

#[tokio::test]
async fn the_record_of_a_creation_says_what_the_cluster_may_reach() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let name = unique("recorded");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    let events = app.audit_events("cluster.create").await;
    let event = events.iter().find(|e| e.to_string().contains(&name));
    let text = event.unwrap().to_string();
    for part in [
        r#""internet":false"#,
        r#""cidr":"198.51.100.0/24""#,
        r#""endPort":8099"#,
        r#""gateway":"Shared""#,
    ] {
        assert!(text.contains(part), "{part}: {text}");
    }
}

#[tokio::test]
async fn a_cluster_says_why_its_network_is_not_in_force() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let name = unique("net");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    let api: Api<VirtualCluster> = Api::all(app.admin.clone());
    let text = "198.51.100.0/24 lies inside a range of the host";
    for (status, reason, message, applied) in [
        ("False", "EntryNotApplied", text, false),
        ("Unknown", "Waiting", "", false),
        ("True", "Applied", "", true),
    ] {
        let condition = json!({"type": "EgressApplied", "status": status, "reason": reason, "message": message,
            "lastTransitionTime": "2026-01-01T00:00:00Z"});
        let patch = json!({"status": {"conditions": [condition]}});
        api.patch_status(&name, &Default::default(), &kube::api::Patch::Merge(patch))
            .await
            .unwrap();
        let mut seen = app.get(&format!("/api/v1/clusters/{name}"), &ann).await;
        for _ in 0..100 {
            if seen.body["conditions"][0]["reason"] == reason {
                break;
            }
            tokio::time::sleep(std::time::Duration::from_millis(50)).await;
            seen = app.get(&format!("/api/v1/clusters/{name}"), &ann).await;
        }
        assert_eq!(seen.body["conditions"][0]["reason"], reason);
        assert_eq!(seen.body["conditions"][0]["message"], message);
        assert_eq!(seen.body["egressApplied"], applied, "{}", seen.text);
        let r = app.mcp(&ann, "get_cluster", json!({"name": name})).await;
        let told = &r.body["result"]["structuredContent"];
        assert_eq!(told["cluster"]["egressApplied"], applied, "{}", r.text);
        let conditions = &told["untrusted"]["conditions"];
        assert_eq!(conditions[0]["message"], message, "{}", r.text);
    }
}
