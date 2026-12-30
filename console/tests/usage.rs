mod common;

use axum::http::Method;
use common::*;
use serde_json::{Value, json};

fn code(r: &Resp) -> &str {
    r.body["code"].as_str().unwrap_or_default()
}

fn names(v: &Value) -> Vec<&str> {
    v.as_array()
        .unwrap()
        .iter()
        .map(|x| x["name"].as_str().unwrap())
        .collect()
}

#[tokio::test]
async fn a_member_a_lead_and_an_administrator_see_exactly_their_part() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (ann, ben) = (unique("ann"), unique("ben"));
    let (lea, sam) = (unique("lea"), unique("sam"));
    let ann_t = app.idp.jwt(&ann, &["dev", "pay"]);
    let ben_t = app.idp.jwt(&ben, &["pay"]);
    let lea_t = app.idp.jwt(&lea, &["dev", "pay-lead"]);
    let sam_t = app.idp.jwt(&sam, &["ship"]);
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    let (a, b, own, c) = (unique("a"), unique("b"), unique("o"), unique("c"));
    for (token, name, team) in [
        (&ann_t, &a, &app.pay),
        (&ben_t, &b, &app.pay),
        (&sam_t, &c, &app.ship),
    ] {
        let r = app.create_in(token, name, team).await;
        assert_eq!(r.status, 201, "{}", r.text);
        assert_eq!(r.body["team"], **team);
    }
    assert_eq!(app.create(&ann_t, &own).await.status, 201);
    app.cached(&[&a, &b, &c, &own]).await;
    app.status(
        &a,
        json!({"cpu": "250m", "memory": "512Mi", "storage": "0", "pods": "2"}),
    )
    .await;

    let mine = app.get("/api/v1/usage", &ann_t).await;
    assert_eq!(mine.body["scope"], format!("owner:{ann}"), "{}", mine.text);
    assert_eq!(mine.body["quota"]["granted"]["clusters"], 2);
    assert_eq!(mine.body["quota"]["used"]["cpu"], "250m");
    assert_eq!(mine.body["quota"]["limit"]["cpu"], "4");
    assert_eq!(mine.body["quota"]["remaining"]["cpu"], "2");
    assert_eq!(mine.body["quota"]["share"], 66.7);
    assert_eq!(mine.body["quota"]["shareOf"], "clusters");
    let row = mine.body["clusters"]
        .as_array()
        .unwrap()
        .iter()
        .find(|c| c["name"] == a)
        .unwrap();
    assert_eq!(
        (&row["share"], &row["shareOf"]),
        (&json!(50.0), &json!("memory"))
    );
    assert_eq!(names(&mine.body["clusters"]).len(), 2);
    assert_eq!(mine.body["members"], Value::Null);

    let pay = format!("/api/v1/usage?scope=team:{}", app.pay);
    let team = app.get(&pay, &ben_t).await;
    assert_eq!(team.status, 200, "{}", team.text);
    assert_eq!(team.body["quota"]["granted"]["clusters"], 2);
    assert_eq!(team.body["clusters"], json!([]));
    assert_eq!(team.body["members"], Value::Null);
    assert!(!team.text.contains(&ann) && !team.text.contains(&a));

    let lead = app.get(&pay, &lea_t).await;
    let mut members = names(&lead.body["members"]);
    members.sort_unstable();
    let mut want = [ann.as_str(), ben.as_str()];
    want.sort_unstable();
    assert_eq!(members, want, "{}", lead.text);
    assert_eq!(lead.body["members"][0]["share"], 25.0);
    assert_eq!(names(&lead.body["clusters"]).len(), 2);
    assert!(!lead.text.contains(&own), "a cluster outside the team");

    let ship = format!("/api/v1/usage?scope=team:{}", app.ship);
    let absent = app
        .get("/api/v1/usage?scope=team:no-such-team", &lea_t)
        .await;
    assert_eq!(absent.status, 404);
    for path in [
        ship.as_str(),
        "/api/v1/usage?scope=all",
        &format!("/api/v1/usage?scope=owner:{ann}"),
    ] {
        for token in [&lea_t, &ben_t] {
            let r = app.get(path, token).await;
            assert_eq!((r.status, &r.body), (404, &absent.body), "{path}");
        }
    }
    let r = app
        .mcp(
            &lea_t,
            "get_usage",
            json!({"scope": format!("team:{}", app.ship)}),
        )
        .await;
    assert_eq!(r.body["error"]["data"]["code"], "not_found", "{}", r.text);
    let r = app.mcp(&ann_t, "get_usage", json!({})).await;
    let v = &r.body["result"]["structuredContent"];
    assert_eq!(v["quota"]["granted"]["clusters"], 2, "{}", r.text);
    assert_eq!(app.get("/api/v1/usage?scope=x", &ann_t).await.status, 400);

    let teams = app.get("/api/v1/teams", &ben_t).await;
    assert_eq!(names(&teams.body["items"]), [app.pay.as_str()]);
    assert_eq!(teams.body["items"][0]["usage"], false);
    assert_eq!(teams.body["items"][0]["create"], true);
    let me = app.get("/api/v1/me", &lea_t).await;
    let scopes = &me.body["permissions"]["scopes"];
    assert_eq!(scopes.as_object().unwrap().len(), 1, "{}", me.text);
    assert!(
        scopes[&app.pay]
            .as_array()
            .unwrap()
            .contains(&json!("usage:read"))
    );

    let all = app.get("/api/v1/usage?scope=all", &root).await;
    assert_eq!(all.status, 200, "{}", all.text);
    let subjects = names(&all.body["subjects"]);
    for who in [&ann, &ben, &sam, &app.pay, &app.ship] {
        assert!(subjects.contains(&who.as_str()), "{who}");
    }
    assert!(!subjects.contains(&lea.as_str()));
    assert_eq!(all.body["host"]["nodes"], 0, "{}", all.text);

    let auditor = app.idp.jwt(&unique("aud"), &["audit"]);
    let seen = app.get("/api/v1/usage?scope=all", &auditor).await;
    let open = |r: &Resp| {
        let rows = r.body["clusters"].as_array().unwrap().clone();
        rows.iter().filter(|c| c["open"] == true).count()
    };
    for name in [&a, &own] {
        for r in [&seen, &all] {
            assert!(
                names(&r.body["clusters"]).contains(&name.as_str()),
                "{name}"
            );
        }
    }
    assert_eq!((open(&seen), open(&lead)), (0, 2), "{}", seen.text);
    assert_eq!(open(&all), names(&all.body["clusters"]).len());
    let path = format!("/api/v1/clusters/{a}");
    assert_eq!(app.get(&path, &auditor).await.status, 404);
    assert_eq!(app.get("/api/v1/audit", &auditor).await.status, 403);
}

#[tokio::test]
async fn an_mcp_client_lists_the_teams_of_the_caller() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ben = app.idp.jwt(&unique("ben"), &["pay"]);
    let r = app.mcp(&ben, "list_teams", json!({})).await;
    let items = &r.body["result"]["structuredContent"]["items"];
    assert_eq!(names(items), [app.pay.as_str()], "{}", r.text);
    assert_eq!(items[0]["create"], true);
}

#[tokio::test]
async fn a_lead_acts_in_the_team_only_and_gets_no_kubeconfig() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev", "pay"]);
    let ben = app.idp.jwt(&unique("ben"), &["pay"]);
    let lead = app.idp.jwt(&unique("lea"), &["dev", "pay-lead"]);
    let sam = app.idp.jwt(&unique("sam"), &["ship"]);
    let (a, own, c) = (unique("a"), unique("o"), unique("c"));
    assert_eq!(app.create_in(&ann, &a, &app.pay).await.status, 201);
    assert_eq!(app.create(&ann, &own).await.status, 201);
    assert_eq!(app.create_in(&sam, &c, &app.ship).await.status, 201);
    app.operator(&a, None, None).await;

    let r = app.kubeconfig(&lead, &a).await;
    assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
    let r = app.mcp(&lead, "get_kubeconfig", json!({"name": a})).await;
    assert_eq!(r.body["error"]["data"]["code"], "forbidden", "{}", r.text);
    assert_eq!(app.kubeconfig(&ann, &a).await.status, 200);

    let view = app.get(&format!("/api/v1/clusters/{a}"), &lead).await;
    assert_eq!(view.status, 200, "{}", view.text);
    assert_eq!(
        view.body["actions"],
        json!({"keep": true, "delete": true, "kubeconfig": false, "owner": ["Team", "Robot"]})
    );
    for name in [&own, &c] {
        for method in [Method::GET, Method::DELETE] {
            let path = format!("/api/v1/clusters/{name}");
            let r = app.call(method, &path, &lead, None).await;
            assert_eq!(r.status, 404, "{}", r.text);
        }
    }
    let path = format!("/api/v1/clusters/{a}");
    assert_eq!(app.get(&path, &ben).await.status, 404, "a plain member");
    app.cached(&[&a, &own, &c]).await;
    let list = app.get("/api/v1/clusters?limit=500", &lead).await;
    assert_eq!(names(&list.body["items"]), [a.as_str()]);

    for (token, team, want) in [
        (&lead, &app.pay, 403),
        (&lead, &app.ship, 404),
        (&sam, &app.pay, 404),
        (&ann, &"no-such-team".to_string(), 404),
    ] {
        let r = app.create_in(token, &unique("x"), team).await;
        assert_eq!(r.status, want, "{team}: {}", r.text);
    }
    assert_eq!(
        app.create(&ben, &unique("x")).await.status,
        403,
        "a developer of a team only creates in the team"
    );

    let r = app.post(&format!("{path}/keep"), &lead, json!({})).await;
    assert_eq!(r.status, 200, "{}", r.text);
    let r = app.call(Method::DELETE, &path, &lead, None).await;
    assert_eq!(r.status, 202, "{}", r.text);
    let deleted = app.audit_events("cluster.delete").await;
    assert_eq!(deleted[0]["detail"]["team"], app.pay);
}

#[tokio::test]
async fn a_team_set_with_kubectl_gives_nobody_rights() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (owner, ghost) = (unique("own"), unique("ghost"));
    let name = unique("k");
    app.kubectl_create(&name, &owner, &ghost).await;
    let path = format!("/api/v1/clusters/{name}");
    let usage = format!("/api/v1/usage?scope=team:{ghost}");
    for groups in [&["every-lead"][..], &["dev", "pay-lead", "ship-lead"]] {
        let token = app.idp.jwt(&unique("eve"), groups);
        assert_eq!(app.get(&path, &token).await.status, 404);
        assert_eq!(app.get(&usage, &token).await.status, 404);
        let r = app.call(Method::DELETE, &path, &token, None).await;
        assert_eq!(r.status, 404, "{}", r.text);
        assert_eq!(app.create_in(&token, &unique("x"), &ghost).await.status, {
            if groups.len() == 1 { 403 } else { 404 }
        });
        let teams = app.get("/api/v1/teams", &token).await;
        assert!(!teams.text.contains(&ghost));
        assert!(!app.get("/api/v1/me", &token).await.text.contains(&ghost));
    }
    let root = app.idp.jwt(&unique("root"), &["ops"]);
    assert_eq!(app.get(&usage, &root).await.status, 200);
    let teams = app.get("/api/v1/teams", &root).await;
    let row = teams.body["items"]
        .as_array()
        .unwrap()
        .iter()
        .find(|t| t["name"] == ghost)
        .unwrap();
    assert_eq!(
        (&row["known"], &row["create"]),
        (&json!(false), &json!(false))
    );
    let r = app.create_in(&root, &unique("x"), &ghost).await;
    assert_eq!(r.status, 404, "{}", r.text);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn parallel_creates_on_two_replicas_stay_within_the_team_limit() {
    let env = env_or_skip!();
    let first = env.app().await;
    let second = env.replica(&first.database, &first.idp).await;
    assert_eq!(first.pay, second.pay);
    let people: Vec<String> = (0..5)
        .map(|_| first.idp.jwt(&unique("p"), &["pay", "ship"]))
        .collect();
    for (team, limit, max) in [(&first.pay, "clusters", 4), (&first.ship, "cpu", 2)] {
        let tasks: Vec<_> = (0..20)
            .map(|i| {
                let app = if i % 2 == 0 { &first } else { &second }.clone();
                let (token, team) = (people[i % people.len()].clone(), team.clone());
                tokio::spawn(async move { app.create_in(&token, &unique("t"), &team).await })
            })
            .collect();
        let (mut created, mut by_team) = (0, 0);
        for t in tasks {
            let r = t.await.unwrap();
            if r.status == 201 {
                created += 1;
                continue;
            }
            assert_eq!((r.status, code(&r)), (409, "limit_exceeded"), "{}", r.text);
            if r.body["details"]["of"] == format!("team:{team}") {
                assert_eq!(r.body["details"]["limit"], limit);
                by_team += 1;
            }
        }
        assert_eq!(created, max, "{limit}");
        assert!(by_team > 0);
    }
}

#[tokio::test]
async fn a_token_never_has_more_than_its_owner_in_a_team() {
    let env = env_or_skip!();
    let app = env.app().await;
    let lea = unique("lea");
    let lead = app.idp.jwt(&lea, &["dev", "pay-lead"]);
    let ann = app.idp.jwt(&unique("ann"), &["pay"]);
    let a = unique("a");
    assert_eq!(app.create_in(&ann, &a, &app.pay).await.status, 201);
    app.cached(&[&a]).await;
    let r = app
        .post(
            "/api/v1/tokens",
            &ann,
            json!({"name": "x", "permissions": ["usage:read"]}),
        )
        .await;
    assert_eq!(r.status, 403, "{}", r.text);
    let pay = format!("/api/v1/usage?scope=team:{}", app.pay);
    let ship = format!("/api/v1/usage?scope=team:{}", app.ship);
    let path = format!("/api/v1/clusters/{a}");
    let (narrow, _) = app.api_token(&lead, &["clusters:read"]).await;
    let r = app.get(&pay, &narrow).await;
    assert_eq!((r.status, &r.body["members"]), (200, &Value::Null));
    assert_eq!(app.get(&path, &narrow).await.status, 404);
    assert_eq!(app.get(&ship, &narrow).await.status, 404);
    assert_eq!(app.delete(&narrow, &a).await.status, 403);

    app.get("/api/v1/me", &app.idp.jwt(&lea, &["dev"])).await;
    assert_eq!(app.get(&pay, &narrow).await.status, 404, "the owner left");
}

#[tokio::test]
async fn a_cluster_without_pods_is_idle_since_the_last_one() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let name = unique("idle");
    assert_eq!(app.create(&ann, &name).await.status, 201);
    app.cached(&[&name]).await;
    let idle =
        || async { app.get("/api/v1/usage", &ann).await.body["clusters"][0]["idleSince"].clone() };
    let later = chrono::Utc::now() + chrono::Duration::days(3);
    app.status(&name, json!({"cpu": "1", "pods": "1"})).await;
    fastcluster_console::usage::record(&app.state, later)
        .await
        .unwrap();
    assert_eq!(idle().await, Value::Null, "it has a Pod");
    app.status(&name, json!({"cpu": "0", "pods": "0"})).await;
    fastcluster_console::usage::record(&app.state, later + chrono::Duration::days(1))
        .await
        .unwrap();
    let since: chrono::DateTime<chrono::Utc> = idle().await.as_str().unwrap().parse().unwrap();
    assert_eq!(since.timestamp(), later.timestamp());
}

#[tokio::test]
async fn a_cluster_of_a_team_or_a_robot_counts_against_the_team_only() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&app.pay, &["dev", "pay"]);
    let lead = app.idp.jwt(&unique("lea"), &["pay-lead"]);
    let (shared, robot, mine) = (unique("s"), unique("r"), unique("m"));
    app.kubectl_create_for(&shared, ("Team", &app.pay), &app.pay)
        .await;
    app.kubectl_create_for(&robot, ("Robot", &app.pay), &app.pay)
        .await;
    assert_eq!(app.create_in(&ann, &mine, &app.pay).await.status, 201);
    app.cached(&[&mine]).await;

    let own = app.get("/api/v1/usage", &ann).await;
    assert_eq!(own.body["quota"]["granted"]["clusters"], 1, "{}", own.text);
    assert_eq!(names(&own.body["clusters"]), [mine.as_str()]);
    let namesake = app.idp.jwt(&app.pay, &["dev"]);
    for name in [&shared, &robot] {
        for path in ["", "/kubeconfig"] {
            let url = format!("/api/v1/clusters/{name}{path}");
            let r = if path.is_empty() {
                app.get(&url, &namesake).await
            } else {
                app.post(&url, &namesake, json!({"kind": "temporary"}))
                    .await
            };
            assert_eq!(r.status, 404, "a person named like the owner: {}", r.text);
        }
    }
    let team = app
        .get(&format!("/api/v1/usage?scope=team:{}", app.pay), &lead)
        .await;
    assert_eq!(
        team.body["quota"]["granted"]["clusters"], 3,
        "{}",
        team.text
    );
    assert_eq!(names(&team.body["members"]), [app.pay.as_str()]);
    assert_eq!(team.body["members"][0]["granted"]["clusters"], 1);

    assert_eq!(
        app.create_in(&ann, &unique("m"), &app.pay).await.status,
        201
    );
    let r = app.create_in(&ann, &unique("m"), &app.pay).await;
    assert_eq!((r.status, code(&r)), (409, "limit_exceeded"), "{}", r.text);
    assert_eq!(r.body["details"]["of"], format!("team:{}", app.pay));
}
