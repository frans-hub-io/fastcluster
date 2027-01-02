mod common;

use axum::http::Method;
use common::*;
use fastcluster_console::crd::VirtualCluster;
use futures::StreamExt;
use kube::api::{Api, WatchEvent, WatchParams};
use serde_json::{Value, json};

const ALL: &[&str] = &[
    "clusters:read",
    "clusters:create",
    "clusters:update",
    "clusters:delete",
    "clusters:connect",
];

fn code(r: &Resp) -> &str {
    r.body["code"].as_str().unwrap_or_default()
}

fn person(name: &str) -> Value {
    json!({"kind": "User", "name": name})
}

fn robot(name: &str) -> Value {
    json!({"kind": "Robot", "name": name})
}

fn team() -> Value {
    json!({"kind": "Team"})
}

/// A team with its robots `ci` and `other`, and one caller for each part somebody can have towards a cluster of it.
struct Cast {
    app: App,
    ann: String,
    callers: Vec<(&'static str, String)>,
}

impl Cast {
    async fn new(env: &Env) -> Cast {
        let app = env.app().await;
        let ann = unique("ann");
        let jwt = |name: &str, groups: &[&str]| app.idp.jwt(&unique(name), groups);
        let lead = jwt("lea", &["pay-lead"]);
        let mut callers = vec![
            ("ann", app.idp.jwt(&ann, &["dev", "pay"])),
            ("member", jwt("ben", &["pay"])),
            ("reader", jwt("vic", &["pay-view"])),
            ("lead and member", jwt("mae", &["pay", "pay-lead"])),
            ("other lead", jwt("shi", &["dev", "ship", "ship-lead"])),
            ("outsider", jwt("out", &["dev"])),
            ("admin", jwt("root", &["ops"])),
            ("admin and reader", jwt("rue", &["ops", "pay-view"])),
            ("static admin", STATIC_ADMIN.to_string()),
        ];
        let both = jwt("mia", &["pay", "pay-lead"]);
        for name in ["ci", "other"] {
            app.robot(&lead, &app.pay, name).await;
            callers.push((name, app.robot_token(&both, &app.pay, name, ALL).await));
        }
        callers.push(("lead", lead));
        Cast { app, ann, callers }
    }

    fn owner(&self, kind: &'static str) -> (&'static str, &str) {
        match kind {
            "User" => (kind, &self.ann),
            "Team" => (kind, &self.app.pay),
            _ => (kind, "ci"),
        }
    }

    async fn cluster(&self, kind: &'static str) -> String {
        let name = unique("c");
        self.app
            .kubectl_create_for(&name, self.owner(kind), &self.app.pay)
            .await;
        self.app.operator(&name).await;
        name
    }

    fn token(&self, who: &str) -> &str {
        &self.callers.iter().find(|(n, _)| *n == who).unwrap().1
    }
}

/// The table "Rules of the console" of the design: what each caller gets for read, keep, delete and connect.
fn expected(kind: &str, who: &str) -> [u16; 5] {
    let [read, keep, delete, connect] = cells(kind, who);
    [read, keep, delete, connect, connect]
}

fn cells(kind: &str, who: &str) -> [u16; 4] {
    let full = [200, 200, 202, 200];
    let managed = [200, 200, 202, 403];
    let none = [404; 4];
    let personal = kind == "User";
    match who {
        "ann" => full,
        "member" if personal => none,
        "member" => full,
        "reader" if personal => [404, 403, 403, 403],
        "reader" => [200, 403, 403, 403],
        "lead" => managed,
        "lead and member" if personal => managed,
        "lead and member" => full,
        "admin" | "admin and reader" | "static admin" => managed,
        "ci" if kind == "Robot" => full,
        "ci" | "other" | "other lead" | "outsider" => none,
        _ => unreachable!(),
    }
}

#[tokio::test]
async fn every_cell_of_the_rules_holds_over_rest_and_mcp() {
    let env = env_or_skip!();
    let cast = Cast::new(&env).await;
    let app = &cast.app;
    for kind in ["User", "Team", "Robot"] {
        let shared = cast.cluster(kind).await;
        for (who, token) in &cast.callers {
            let want = expected(kind, who);
            for (i, tool) in [
                "get_cluster",
                "keep_cluster",
                "delete_cluster",
                "get_kubeconfig",
                "credential",
            ]
            .into_iter()
            .enumerate()
            {
                for mcp in [false, true] {
                    if mcp && tool == "credential" {
                        continue;
                    }
                    let name = match tool == "delete_cluster" && want[i] == 202 {
                        true => cast.cluster(kind).await,
                        false => shared.clone(),
                    };
                    let path = format!("/api/v1/clusters/{name}");
                    let cell = format!("{who}, {tool}, {kind}, mcp: {mcp}");
                    if mcp {
                        let mut args = json!({"name": name});
                        if tool == "delete_cluster" {
                            args["confirm"] = json!(name);
                        }
                        let r = app.mcp(token, tool, args).await;
                        let code = &r.body["result"]["structuredContent"]["code"];
                        let refusal = match want[i] {
                            404 => json!("not_found"),
                            403 => json!("forbidden"),
                            _ => Value::Null,
                        };
                        assert_eq!(*code, refusal, "{cell}: {}", r.text);
                        assert_eq!(
                            r.body["result"]["isError"] == true,
                            want[i] >= 300,
                            "{cell}"
                        );
                        continue;
                    }
                    let r = match tool {
                        "get_cluster" => app.get(&path, token).await,
                        "keep_cluster" => app.post(&format!("{path}/keep"), token, json!({})).await,
                        "delete_cluster" => app.delete(token, &name).await,
                        "get_kubeconfig" => app.kubeconfig(token, &name).await,
                        _ => app.credential(token, &name).await,
                    };
                    assert_eq!(r.status, want[i], "{cell}: {}", r.text);
                    if tool == "get_cluster" && r.status == 200 {
                        let actions = &r.body["actions"];
                        let shown = ["keep", "delete", "kubeconfig"].map(|a| actions[a] == true);
                        assert_eq!(shown, [1, 2, 3].map(|n| want[n] < 300), "{cell}");
                    }
                }
            }
            let list = app.get("/api/v1/clusters?limit=500", token).await;
            let listed = list.text.contains(&format!("\"{shared}\""));
            assert_eq!(listed, want[0] == 200, "{who}, list, {kind}");
        }
        assert_eq!(
            app.get(&format!("/api/v1/clusters/{shared}"), cast.token("ann"))
                .await
                .status,
            200
        );
    }
}

#[tokio::test]
async fn only_who_has_the_right_on_both_sides_changes_the_owner() {
    let env = env_or_skip!();
    let cast = Cast::new(&env).await;
    let app = &cast.app;
    let targets = [
        ("Team", team()),
        ("Robot", robot("other")),
        ("User", person("someone")),
    ];
    for kind in ["User", "Team", "Robot"] {
        let shared = cast.cluster(kind).await;
        for (who, token) in &cast.callers {
            for (to, body) in &targets {
                let body = match *to {
                    "User" => person(&unique("someone")),
                    _ => body.clone(),
                };
                let want = match *who {
                    "admin" | "admin and reader" => 200,
                    "lead" | "lead and member" if *to != "User" => 200,
                    "ann" if kind == "User" && *to == "Team" => 200,
                    "reader" => 403,
                    "ann" | "lead" | "lead and member" | "static admin" => 403,
                    "member" if kind != "User" => 403,
                    "ci" if kind == "Robot" => 403,
                    _ => 404,
                };
                // To give a cluster to its owner changes nothing, for everybody who may update it.
                let same = kind == "Team" && *to == "Team";
                let want = if same && want == 403 && *who != "reader" {
                    200
                } else {
                    want
                };
                let name = match want == 200 && !same {
                    true => cast.cluster(kind).await,
                    false => shared.clone(),
                };
                let cell = format!("{who}, {kind} to {to}");
                let r = app.give(token, &name, body).await;
                assert_eq!(r.status, want, "{cell}: {}", r.text);
                if want == 200 {
                    let owner = app.owner(&name).await;
                    assert_eq!(owner.0, *to, "{cell}");
                }
                let view = app.get(&format!("/api/v1/clusters/{shared}"), token).await;
                if view.status == 200 && !same {
                    let offered = view.body["actions"]["owner"].as_array().unwrap();
                    assert_eq!(
                        offered.contains(&json!(to)),
                        want == 200,
                        "{cell}: {}",
                        view.text
                    );
                }
            }
        }
        let (kind, name) = cast.owner(kind);
        assert_eq!(
            app.owner(&shared).await,
            (kind.to_string(), name.to_string())
        );
    }

    let name = cast.cluster("User").await;
    let admin = cast.token("admin");
    for (body, status, reason) in [
        (
            json!({"kind": "Team", "name": app.ship}),
            400,
            "bad_request",
        ),
        (robot("nobody"), 404, "not_found"),
        (person("system:masters"), 400, "owner_name_not_supported"),
        (json!({"kind": "User"}), 400, "bad_request"),
        (
            json!({"kind": "Team", "team": app.ship}),
            422,
            "bad_request",
        ),
    ] {
        let r = app.give(admin, &name, body).await;
        assert_eq!((r.status, code(&r)), (status, reason), "{}", r.text);
    }
    // A robot or a person with the name of the team is not the team.
    app.robot(cast.token("lead"), &app.pay, &app.pay).await;
    for to in [robot(&app.pay), person(&app.pay)] {
        let r = app.give(cast.token("ann"), &name, to).await;
        assert_eq!(
            (r.status, code(&r)),
            (403, "owner_not_allowed"),
            "{}",
            r.text
        );
    }
    let left = app.idp.jwt(&cast.ann, &["dev"]);
    let r = app.give(&left, &name, team()).await;
    assert_eq!(
        (r.status, code(&r)),
        (403, "owner_not_allowed"),
        "{}",
        r.text
    );
}

#[tokio::test]
async fn a_cluster_without_a_team_goes_to_a_team_once_and_in_one_write() {
    let env = env_or_skip!();
    let cast = Cast::new(&env).await;
    let app = &cast.app;
    let (ann, admin) = (cast.token("ann"), cast.token("admin"));
    let name = unique("loose");
    let created = app.create(ann, &name).await;
    assert_eq!(
        created.body["actions"]["owner"],
        json!(["Team"]),
        "{}",
        created.text
    );
    let team = |t: &str| json!({"kind": "Team", "name": t});
    for (who, owner, status, reason) in [
        ("ann", json!({"kind": "Team"}), 400, "team_required"),
        ("ann", team(&app.ship), 403, "owner_not_allowed"),
        ("ann", team("no-such-team"), 403, "owner_not_allowed"),
        ("admin", team("no-such-team"), 404, "not_found"),
        ("admin", robot("ci"), 400, "team_required"),
        ("lead", team(&app.pay), 404, "not_found"),
        ("member", team(&app.pay), 404, "not_found"),
    ] {
        let r = app.give(cast.token(who), &name, owner).await;
        assert_eq!((r.status, code(&r)), (status, reason), "{who}: {}", r.text);
    }

    let api: Api<VirtualCluster> = Api::all(app.admin.clone());
    let version = api.get(&name).await.unwrap().metadata.resource_version;
    let only = WatchParams::default().fields(&format!("metadata.name={name}"));
    let mut writes = api.watch(&only, &version.unwrap()).await.unwrap().boxed();
    let r = app.give(ann, &name, team(&app.pay)).await;
    assert_eq!(
        (r.status, &r.body["team"]),
        (200, &json!(app.pay)),
        "{}",
        r.text
    );
    let Some(Ok(WatchEvent::Modified(first))) = writes.next().await else {
        panic!("no write");
    };
    assert_eq!(first.spec.owner.name, app.pay);
    assert_eq!(first.spec.team.as_ref(), Some(&app.pay));
    let annotations = first.metadata.annotations.unwrap();
    assert!(annotations.contains_key("fastcluster.franshub.io/last-activity"));
    let changes = app.audit_events("cluster.owner").await;
    assert_eq!(changes[0]["detail"]["newTeam"], app.pay);
    let r = app.give(admin, &name, team(&app.ship)).await;
    assert_eq!((r.status, code(&r)), (400, "bad_request"), "{}", r.text);

    // The team that receives it needs room, although the person had it.
    let ship = cast.token("other lead");
    for _ in 0..2 {
        assert_eq!(
            app.create_in(ship, &unique("s"), &app.ship).await.status,
            201
        );
    }
    let over = unique("over");
    assert_eq!(app.create(ship, &over).await.status, 201);
    let r = app.give(ship, &over, team(&app.ship)).await;
    assert_eq!((r.status, code(&r)), (409, "limit_exceeded"), "{}", r.text);
    assert_eq!(r.body["details"]["of"], format!("team:{}", app.ship));
    assert_eq!(app.owner(&over).await.0, "User");
}

#[tokio::test]
async fn after_a_hand_over_the_old_owner_is_refused_and_the_new_one_connects() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (ann, ben) = (unique("ann"), unique("ben"));
    let (ann_t, ben_t) = (
        app.idp.jwt(&ann, &["dev", "pay"]),
        app.idp.jwt(&ben, &["pay"]),
    );
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let (agent, _) = app.api_token(&ann_t, ALL).await;
    let (weak, _) = app
        .api_token(&ann_t, &["clusters:read", "clusters:update"])
        .await;
    let name = unique("moved");
    assert_eq!(app.create_in(&ann_t, &name, &app.pay).await.status, 201);
    app.operator(&name).await;
    assert_eq!(app.kubeconfig(&ben_t, &name).await.status, 404);
    for t in [&ann_t, &agent] {
        assert_eq!(app.credential(t, &name).await.status, 200);
    }

    let r = app.give(&admin, &name, person(&ben)).await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert!(r.body["lastActivity"].is_string(), "{}", r.text);
    let path = format!("/api/v1/clusters/{name}");
    for t in [&ann_t, &agent] {
        assert_eq!(app.kubeconfig(t, &name).await.status, 404);
        assert_eq!(app.credential(t, &name).await.status, 404, "at once");
        assert_eq!(app.give(t, &name, person(&ann)).await.status, 404);
        assert_eq!(app.delete(t, &name).await.status, 404);
    }
    assert_eq!(app.get(&path, &ben_t).await.body["own"], true);
    assert_eq!(app.kubeconfig(&ben_t, &name).await.status, 200);
    assert_eq!(app.credential(&ben_t, &name).await.status, 200);
    let changes = app.audit_events("cluster.owner").await;
    assert_eq!(changes.len(), 1);
    let detail = &changes[0]["detail"];
    assert_eq!(
        (&detail["owner"], &detail["newOwner"]),
        (&json!(ann), &json!(ben))
    );

    let second = unique("shared");
    assert_eq!(app.create_in(&ann_t, &second, &app.pay).await.status, 201);
    app.operator(&second).await;
    let tool = "hand_over_cluster";
    let r = app
        .mcp(&agent, tool, json!({"name": second, "confirm": "x"}))
        .await;
    assert_eq!(
        r.body["result"]["structuredContent"]["code"], "confirmation_mismatch",
        "{}",
        r.text
    );
    let args = json!({"name": second, "confirm": second});
    let r = app.mcp(&weak, tool, args.clone()).await;
    assert_eq!(
        r.body["result"]["structuredContent"]["code"], "owner_not_allowed",
        "{}",
        r.text
    );
    let r = app.mcp(&agent, tool, args).await;
    let v = &r.body["result"]["structuredContent"];
    assert_eq!(
        (&v["ownerKind"], &v["own"]),
        (&json!("Team"), &json!(false)),
        "{}",
        r.text
    );
    for t in [&ben_t, &ann_t, &agent] {
        assert_eq!(app.kubeconfig(t, &second).await.status, 200);
    }
    app.cached(&[&second]).await;
    let mut granted = Value::Null;
    for _ in 0..200 {
        let usage = app.get("/api/v1/usage", &ann_t).await;
        granted = usage.body["quota"]["granted"]["clusters"].clone();
        if granted == 0 {
            break;
        }
        tokio::time::sleep(std::time::Duration::from_millis(25)).await;
    }
    assert_eq!(granted, 0, "the cluster counts against the team only");
}

#[tokio::test]
async fn a_change_of_owner_and_every_foreign_action_need_their_audit_record() {
    let env = env_or_skip!();
    let cast = Cast::new(&env).await;
    let app = &cast.app;
    let mut names = Vec::new();
    for kind in ["User", "Team", "Robot"] {
        names.push((kind, cast.cluster(kind).await));
    }
    app.break_audit().await;
    for (kind, name) in &names {
        for who in ["ann", "lead", "admin"] {
            let token = cast.token(who);
            let to = if *kind == "Team" { robot("ci") } else { team() };
            let r = app.give(token, name, to).await;
            if *kind == "User" || who != "ann" {
                assert_eq!(
                    (r.status, code(&r)),
                    (503, "unavailable"),
                    "{who} {kind}: {}",
                    r.text
                );
            }
            if *kind != "User" || who != "ann" {
                let r = app.delete(token, name).await;
                assert_eq!(
                    (r.status, code(&r)),
                    (503, "unavailable"),
                    "{who} {kind}: {}",
                    r.text
                );
            }
        }
        let (kind, owner) = cast.owner(kind);
        assert_eq!(app.owner(name).await, (kind.to_string(), owner.to_string()));
    }
    let r = app.delete(cast.token("ci"), &names[2].1).await;
    assert_eq!(r.status, 202, "its own: {}", r.text);
}

#[tokio::test]
async fn nobody_names_a_foreign_owner_or_team_when_creating() {
    let env = env_or_skip!();
    let cast = Cast::new(&env).await;
    let app = &cast.app;
    let create = async |who: &str, owner: Value, team: Option<&str>| {
        let body = json!({"name": unique("n"), "profile": "small", "owner": owner, "team": team});
        app.post("/api/v1/clusters", cast.token(who), body).await
    };
    let (pay, ship) = (Some(app.pay.as_str()), Some(app.ship.as_str()));
    let named = |name: &str| json!({"kind": "Team", "name": name});
    for (who, owner, team_name, status, reason) in [
        ("ann", person("someone"), pay, 403, "owner_not_allowed"),
        ("ann", robot("ci"), pay, 403, "owner_not_allowed"),
        ("ann", named(&app.ship), pay, 400, "bad_request"),
        ("ann", named(&app.ship), ship, 404, "not_found"),
        ("ann", team(), None, 400, "team_required"),
        ("reader", team(), pay, 403, "forbidden"),
        ("lead", team(), pay, 403, "forbidden"),
        ("ci", team(), pay, 403, "owner_not_allowed"),
        ("ci", robot("other"), None, 403, "owner_not_allowed"),
        ("ci", person("ci"), None, 403, "owner_not_allowed"),
        ("ci", Value::Null, ship, 404, "not_found"),
        ("admin", robot("nobody"), pay, 404, "not_found"),
    ] {
        let cell = format!("{who}: {owner} in {team_name:?}");
        let r = create(who, owner, team_name).await;
        assert_eq!((r.status, code(&r)), (status, reason), "{cell}: {}", r.text);
    }
    for (who, owner, team_name, kind, name) in [
        ("ann", team(), pay, "Team", app.pay.as_str()),
        ("ann", Value::Null, pay, "User", &cast.ann),
        ("ci", Value::Null, None, "Robot", "ci"),
        ("admin", robot("ci"), pay, "Robot", "ci"),
    ] {
        let r = create(who, owner, team_name).await;
        assert_eq!(r.status, 201, "{}", r.text);
        assert_eq!(
            (&r.body["ownerKind"], &r.body["owner"]),
            (&json!(kind), &json!(name))
        );
        assert_eq!(r.body["team"], app.pay);
    }
}

#[tokio::test]
async fn a_robot_works_with_its_own_clusters_and_nothing_else() {
    let env = env_or_skip!();
    let cast = Cast::new(&env).await;
    let app = &cast.app;
    let (ci, lead) = (cast.token("ci"), cast.token("lead"));
    let foreign = cast.cluster("Team").await;
    let name = unique("run");
    let args = json!({"name": name, "profile": "small"});
    let r = app.mcp(ci, "create_cluster", args.clone()).await;
    assert_eq!(
        r.body["result"]["structuredContent"]["own"], true,
        "{}",
        r.text
    );
    let r = app.mcp(ci, "create_cluster", args).await;
    assert_eq!(
        r.body["result"]["structuredContent"]["code"], "already_yours",
        "{}",
        r.text
    );
    let r = app.create(cast.token("other"), &name).await;
    assert_eq!((r.status, code(&r)), (409, "name_taken"), "{}", r.text);
    app.operator(&name).await;
    assert_eq!(app.kubeconfig(ci, &name).await.status, 200);
    let created = app.audit_events("cluster.create").await;
    assert_eq!(created[0]["principal"], format!("robot:{}/ci", app.pay));

    let me = app.get("/api/v1/me", ci).await;
    assert_eq!(
        me.body["robot"],
        json!({"team": app.pay, "name": "ci"}),
        "{}",
        me.text
    );
    assert_eq!(
        (&me.body["owner"], &me.body["permissions"]["global"]),
        (&Value::Null, &json!([]))
    );
    let r = app.get("/api/v1/usage", ci).await;
    assert_eq!(r.body["scope"], format!("team:{}", app.pay), "{}", r.text);
    assert_eq!(
        (&r.body["members"], &r.body["clusters"]),
        (&Value::Null, &json!([]))
    );
    let r = app.get("/api/v1/profiles", ci).await;
    assert_eq!(
        r.body["limits"]["clusters"], 4,
        "the limit of the team: {}",
        r.text
    );

    app.sql("update console_token_grants set permissions = permissions || array['teams:lead', 'clusters:admin', 'tokens:admin', 'tokens:read', 'tokens:write', 'audit:read', 'usage:read']")
        .await;
    assert_eq!(app.delete(ci, &foreign).await.status, 404);
    assert_eq!(app.get("/api/v1/audit", ci).await.status, 403);
    assert_eq!(app.get("/api/v1/tokens", ci).await.status, 403);
    assert_eq!(app.get("/api/v1/people", ci).await.status, 403);
    assert_eq!(app.get("/api/v1/robots", ci).await.body["items"], json!([]));
    let token = json!({"name": "x", "permissions": ["clusters:read"]});
    let robots = format!("/api/v1/robots/{}", app.pay);
    for (path, body) in [
        ("/api/v1/tokens".to_string(), token.clone()),
        (format!("{robots}/ci/tokens"), token.clone()),
        (
            "/api/v1/robots".to_string(),
            json!({"team": app.pay, "name": "new"}),
        ),
    ] {
        assert_eq!(app.post(&path, ci, body).await.status, 403, "{path}");
    }
    let r = app
        .call(Method::DELETE, &format!("{robots}/other"), ci, None)
        .await;
    assert_eq!(r.status, 403, "{}", r.text);

    let narrow = app
        .robot_token(lead, &app.pay, "ci", &["clusters:read"])
        .await;
    let path = format!("/api/v1/clusters/{name}");
    assert_eq!(app.get(&path, &narrow).await.status, 200);
    assert_eq!(app.kubeconfig(&narrow, &name).await.status, 403);
    assert_eq!(app.delete(&narrow, &name).await.status, 403);

    // The same name in another team, or as a person, is somebody else.
    let ship = cast.token("other lead");
    app.robot(ship, &app.ship, "ci").await;
    let twin = app.robot_token(ship, &app.ship, "ci", ALL).await;
    let namesake = app.idp.jwt("ci", &["dev"]);
    for t in [&twin, &namesake] {
        assert_eq!(app.get(&path, t).await.status, 404);
        assert_eq!(app.delete(t, &name).await.status, 404);
    }

    let mut without = app.clone();
    without.state.teams = Default::default();
    without.router = fastcluster_console::app::router(without.state.clone());
    assert_eq!(without.get(&path, ci).await.status, 401, "the team is gone");
}

#[tokio::test]
async fn robots_are_managed_by_the_lead_of_their_team_on_every_replica() {
    let env = env_or_skip!();
    let a = env.app().await;
    let b = env.replica(&a.database, &a.idp).await;
    let jwt = |name: &str, groups: &[&str]| a.idp.jwt(&unique(name), groups);
    let lead = jwt("lea", &["pay", "pay-lead"]);
    let leader = unique("dev");
    let both = a.idp.jwt(&leader, &["dev", "pay-lead"]);
    let (agent, _) = a.api_token(&both, ALL).await;
    let body = json!({"team": a.pay, "name": "ci"});
    let token = json!({"name": "x", "permissions": ["clusters:read"]});
    let robots = format!("/api/v1/robots/{}", a.pay);
    let refusals = [
        (jwt("ben", &["pay"]), 403, 403),
        (jwt("shi", &["dev", "ship-lead"]), 404, 404),
        (jwt("out", &["dev"]), 404, 404),
        (agent, 403, 403),
        (STATIC_DEV.to_string(), 403, 404),
    ];
    for (t, status, _) in &refusals {
        let r = a.post("/api/v1/robots", t, body.clone()).await;
        assert_eq!(r.status, *status, "{}", r.text);
    }
    a.robot(&lead, &a.pay, "ci").await;
    let r = b.post("/api/v1/robots", &lead, body.clone()).await;
    assert_eq!((r.status, code(&r)), (409, "robot_exists"), "{}", r.text);
    for (name, status) in [("Upper", 400), ("a:b", 400), ("", 400)] {
        let r = a
            .post(
                "/api/v1/robots",
                &lead,
                json!({"team": a.pay, "name": name}),
            )
            .await;
        assert_eq!(r.status, status, "{name}: {}", r.text);
    }
    let admin = jwt("root", &["ops"]);
    let r = a
        .post(
            "/api/v1/robots",
            &admin,
            json!({"team": "no-team", "name": "ci"}),
        )
        .await;
    assert_eq!(r.status, 404, "{}", r.text);
    for (t, create, delete) in &refusals {
        let r = b
            .post(&format!("{robots}/ci/tokens"), t, token.clone())
            .await;
        assert_eq!(r.status, *create, "{}", r.text);
        let r = b
            .call(Method::DELETE, &format!("{robots}/ci"), t, None)
            .await;
        assert_eq!(r.status, *delete, "{}", r.text);
        assert!(
            !b.get("/api/v1/robots", t)
                .await
                .text
                .contains("\"name\":\"ci\"")
        );
    }
    for p in ["teams:lead", "clusters:admin", "tokens:write", "usage:read"] {
        let body = json!({"name": "x", "permissions": ["clusters:read", p]});
        let r = a.post(&format!("{robots}/ci/tokens"), &admin, body).await;
        assert_eq!((r.status, code(&r)), (403, "forbidden"), "{p}: {}", r.text);
    }

    let one = a.robot_token(&lead, &a.pay, "ci", ALL).await;
    let two = b.robot_token(&lead, &a.pay, "ci", ALL).await;
    let name = unique("kept");
    assert_eq!(b.create(&one, &name).await.status, 201);
    for app in [&a, &b] {
        for t in [&one, &two] {
            assert_eq!(app.get("/api/v1/me", t).await.status, 200);
        }
    }
    a.cached(&[&name]).await;
    let list = a.get("/api/v1/robots", &lead).await;
    let row = &list.body["items"][0];
    assert_eq!(row["clusters"], json!([name]), "{}", list.text);
    let ids = row["tokens"].as_array().unwrap();
    assert_eq!(ids.len(), 2);
    let id = &ids[1]["id"];
    let path = format!("/api/v1/tokens/{}", id.as_str().unwrap());
    for (t, _, _) in &refusals {
        let r = b.call(Method::DELETE, &path, t, None).await;
        assert!([403, 404].contains(&r.status), "{}", r.text);
    }
    assert!(
        !a.get("/api/v1/tokens", &admin)
            .await
            .text
            .contains("robot:")
    );
    assert_eq!(b.call(Method::DELETE, &path, &lead, None).await.status, 204);
    assert_eq!(b.get("/api/v1/me", &one).await.status, 401, "the older one");
    assert_eq!(b.get("/api/v1/me", &two).await.status, 200);

    let r = a
        .call(Method::DELETE, &format!("{robots}/ci"), &lead, None)
        .await;
    assert_eq!(r.status, 204, "{}", r.text);
    for app in [&a, &b] {
        assert_eq!(app.get("/api/v1/me", &two).await.status, 401);
    }
    assert_eq!(a.owner(&name).await, ("Robot".into(), "ci".into()));
    assert_eq!(
        b.give(&lead, &name, robot("ci")).await.status,
        200,
        "unchanged"
    );
    b.robot(&lead, &a.pay, "ci").await;
    assert_eq!(
        b.get("/api/v1/me", &two).await.status,
        401,
        "a new robot of the name"
    );
    let new = b.robot_token(&lead, &a.pay, "ci", ALL).await;
    assert_eq!(a.delete(&new, &name).await.status, 202);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_change_of_owner_and_a_create_cannot_pass_a_limit_together() {
    let env = env_or_skip!();
    let first = env.app().await;
    let second = env.replica(&first.database, &first.idp).await;
    let admin = first.idp.jwt(&unique("root"), &["ops"]);
    let ben = unique("ben");
    let ben_t = first.idp.jwt(&ben, &["dev"]);
    let mut waiting = Vec::new();
    for _ in 0..6 {
        let name = unique("w");
        first.kubectl_create(&name, "somebody", &first.pay).await;
        waiting.push(name);
    }
    let mut tasks = Vec::new();
    for (i, name) in waiting.iter().cloned().enumerate() {
        let (one, two) = match i % 2 == 0 {
            true => (first.clone(), second.clone()),
            false => (second.clone(), first.clone()),
        };
        let (admin, to, ben_t) = (admin.clone(), person(&ben), ben_t.clone());
        tasks.push(tokio::spawn(
            async move { one.give(&admin, &name, to).await },
        ));
        tasks.push(tokio::spawn(async move {
            two.create(&ben_t, &unique("w")).await
        }));
    }
    let mut done = 0;
    for t in tasks {
        let r = t.await.unwrap();
        if r.status < 300 {
            done += 1;
            continue;
        }
        assert_eq!((r.status, code(&r)), (409, "limit_exceeded"), "{}", r.text);
        assert_eq!(r.body["details"]["of"], format!("owner:{ben}"));
    }
    assert_eq!(done, 3);
    let live = first.state.clusters.live_list().await.unwrap();
    let owned = live.iter().filter(|c| c.spec.owner.person() == Some(&ben));
    assert_eq!(owned.count(), 3);
}

#[tokio::test]
async fn an_administrator_ends_the_access_of_a_person_who_leaves() {
    let env = env_or_skip!();
    let a = env.app().await;
    let b = env.replica(&a.database, &a.idp).await;
    let (pat, kim) = (unique("pat"), unique("kim"));
    let pat_cookie = a.idp.sign_in(&a, &pat, &["dev", "pay"]).await;
    let pat_second = b.idp.sign_in(&b, &pat, &["dev", "pay"]).await;
    let kim_cookie = a.idp.sign_in(&a, &kim, &["dev"]).await;
    let pat_t = a.idp.jwt(&pat, &["dev", "pay"]);
    let (token, _) = a.api_token(&pat_t, &["clusters:read"]).await;
    let name = unique("left");
    assert_eq!(a.create_in(&pat_t, &name, &a.pay).await.status, 201);
    b.cached(&[&name]).await;

    let admin = a.idp.jwt(&unique("root"), &["ops"]);
    let lead = a.idp.jwt(&unique("lea"), &["pay-lead"]);
    let path = format!("/api/v1/people/{pat}/access");
    for t in [&lead, &a.idp.jwt(&kim, &["dev"]), &token] {
        assert_eq!(b.get("/api/v1/people", t).await.status, 403);
        assert_eq!(b.call(Method::DELETE, &path, t, None).await.status, 403);
    }
    let me = async |app: &App, cookie: &str| {
        app.request(Method::GET, "/api/v1/me", &[("cookie", cookie)], None)
            .await
            .status
    };
    assert_eq!(me(&b, &pat_cookie).await, 200);
    let people = b.get("/api/v1/people", &admin).await;
    let row = people.body["items"].as_array().unwrap();
    let row = row.iter().find(|p| p["name"] == pat).unwrap();
    assert_eq!(
        *row,
        json!({"name": pat, "sessions": 2, "tokens": 1, "robotTokens": 0, "clusters": 1, "account": true, "local": null})
    );

    let r = b.call(Method::DELETE, &path, &admin, None).await;
    let gone = json!({"sessions": 2, "tokens": 1, "robotTokens": []});
    assert_eq!(r.body, gone, "{}", r.text);
    for app in [&a, &b] {
        assert_eq!(me(app, &pat_cookie).await, 401);
        assert_eq!(me(app, &pat_second).await, 401);
        assert_eq!(me(app, &kim_cookie).await, 200);
    }
    assert_eq!(b.get("/api/v1/me", &token).await.status, 401);
    let ended = a.audit_events("access.end").await;
    assert_eq!(
        (ended.len(), &ended[0]["detail"]["owner"]),
        (1, &json!(pat))
    );
    assert_eq!(b.give(&admin, &name, team()).await.status, 200);
}

/// The value of a token is known to whoever created it, so the token of a robot ends with the access of its creator.
#[tokio::test]
async fn the_robot_tokens_that_a_person_created_end_with_their_access() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (lea, lou) = (unique("lea"), unique("lou"));
    let lea_t = app.idp.jwt(&lea, &["pay", "pay-lead"]);
    let lou_t = app.idp.jwt(&lou, &["pay", "pay-lead"]);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    app.robot(&lea_t, &app.pay, "ci").await;
    let first = app.robot_token(&lea_t, &app.pay, "ci", ALL).await;
    let other = app.robot_token(&lou_t, &app.pay, "ci", ALL).await;

    let robots = async || {
        let list = app.get("/api/v1/robots", &lou_t).await;
        list.body["items"][0].clone()
    };
    let listed = robots().await;
    let token = async |creator: &str| {
        let robot = robots().await;
        let tokens = robot["tokens"].as_array().unwrap();
        let found = tokens.iter().find(|t| t["createdBy"] == creator);
        found.unwrap().clone()
    };
    assert_eq!(listed["createdBy"], lea);
    let (of_lea, of_lou) = (token(&lea).await, token(&lou).await);
    assert_eq!(
        (&of_lea["status"], &of_lou["status"]),
        (&json!("active"), &json!("active"))
    );
    let people = app.get("/api/v1/people", &admin).await;
    let row = people.body["items"].as_array().unwrap();
    let row = row.iter().find(|p| p["name"] == lea).unwrap();
    assert_eq!(
        (&row["tokens"], &row["robotTokens"]),
        (&json!(0), &json!(1))
    );

    let path = format!("/api/v1/people/{lea}/access");
    let r = app.call(Method::DELETE, &path, &admin, None).await;
    let gone =
        json!([{"id": of_lea["id"], "name": "pipeline", "robot": {"team": app.pay, "name": "ci"}}]);
    assert_eq!(
        r.body,
        json!({"sessions": 0, "tokens": 0, "robotTokens": gone}),
        "{}",
        r.text
    );
    let ended = app.audit_events("access.end").await;
    assert_eq!(ended[0]["detail"]["robotTokens"], gone);
    assert_eq!(app.get("/api/v1/clusters", &first).await.status, 401);
    assert_eq!(
        app.get("/api/v1/clusters", &other).await.status,
        200,
        "the robot goes on"
    );
    assert_eq!(token(&lea).await["status"], "revoked");
    assert_eq!(token(&lou).await["status"], "active");
}

#[tokio::test]
async fn a_robot_and_a_person_with_the_same_name_keep_their_own_tokens() {
    let env = env_or_skip!();
    let app = env.app().await;
    let lead = app.idp.jwt(&unique("lea"), &["pay-lead"]);
    let other = app.idp.jwt(&unique("lou"), &["ship", "ship-lead"]);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    app.robot(&lead, &app.pay, "ci").await;
    let name = format!("robot:{}/ci", app.pay);
    let person = app.idp.jwt(&name, &["dev"]);
    let can = &["clusters:read"];
    let all = format!("/api/v1/tokens?owner={name}");
    let (as_user, as_robot) = (format!("{all}&kind=User"), format!("{all}&kind=Robot"));
    // Who asks, for what, the answer, and whether the tokens of the robot and of the person still work.
    for (who, path, status, robot_works, person_works) in [
        (&person, &all, 200, true, false),
        (&person, &as_user, 200, true, false),
        (&person, &as_robot, 403, true, true),
        (&other, &all, 403, true, true),
        (&other, &as_robot, 403, true, true),
        (&lead, &all, 200, false, true),
        (&lead, &as_user, 403, true, true),
        (&admin, &all, 200, false, true),
        (&admin, &as_robot, 200, false, true),
        (&admin, &as_user, 200, true, false),
    ] {
        let of_robot = app.robot_token(&lead, &app.pay, "ci", can).await;
        let (of_person, _) = app.api_token(&person, can).await;
        let r = app.call(Method::DELETE, path, who, None).await;
        assert_eq!(r.status, status, "{path}: {}", r.text);
        for (token, works) in [(&of_robot, robot_works), (&of_person, person_works)] {
            let status = if works { 200 } else { 401 };
            assert_eq!(
                app.get("/api/v1/clusters", token).await.status,
                status,
                "{path}"
            );
        }
    }
    let kinds: Vec<_> = app
        .audit_events("token.revoke")
        .await
        .iter()
        .map(|e| e["detail"]["ownerKind"].as_str().unwrap().to_string())
        .collect();
    assert_eq!(kinds, ["User", "User", "Robot", "Robot", "Robot", "User"]);
    let missing = format!("/api/v1/tokens?owner=robot:{}/none&kind=Robot", app.pay);
    let r = app.call(Method::DELETE, &missing, &admin, None).await;
    assert_eq!(r.status, 404, "{}", r.text);
}

/// Whoever creates a token of a robot can use it, so it gives nothing that its creator does not have in the team.
#[tokio::test]
async fn a_robot_gets_only_permissions_that_the_creator_of_the_token_has() {
    let env = env_or_skip!();
    let app = env.app().await;
    let jwt = |name: &str, groups: &[&str]| app.idp.jwt(&unique(name), groups);
    let ann = jwt("ann", &["pay"]);
    let lead = jwt("lea", &["pay-lead"]);
    let name = unique("c");
    assert_eq!(app.create_in(&ann, &name, &app.pay).await.status, 201);
    app.robot(&lead, &app.pay, "ci").await;
    assert_eq!(app.give(&lead, &name, robot("ci")).await.status, 200);

    let path = format!("/api/v1/robots/{}/ci/tokens", app.pay);
    let ask = async |who: &str, permissions: &[&str]| {
        let body = json!({"name": "x", "permissions": permissions});
        app.post(&path, who, body).await
    };
    // Rights without a team are not rights in the team, and neither are those in another one.
    for groups in [
        &["pay-lead"][..],
        &["pay-lead", "pay-view"],
        &["pay-lead", "dev"],
        &["pay-lead", "ship"],
    ] {
        let lead = jwt("lou", groups);
        for p in ["clusters:connect", "clusters:create"] {
            let r = ask(&lead, &["clusters:read", p]).await;
            assert_eq!((r.status, code(&r)), (403, "forbidden"), "{p}: {}", r.text);
            assert!(r.text.contains(p), "{}", r.text);
        }
        let own = ["clusters:read", "clusters:update", "clusters:delete"];
        let r = ask(&lead, &own).await;
        assert_eq!(r.status, 201, "{}", r.text);
        let token = r.body["token"].as_str().unwrap();
        assert_eq!(app.credential(token, &name).await.status, 403);
        let list = app.get("/api/v1/robots", &lead).await;
        assert_eq!(
            list.body["items"][0]["grantable"],
            json!(own),
            "{}",
            list.text
        );
    }
    for groups in [&["pay-lead", "pay"][..], &["ops"]] {
        let who = jwt("max", groups);
        let list = app.get("/api/v1/robots", &who).await;
        let robots = list.body["items"].as_array().unwrap();
        let ours = robots.iter().find(|r| r["team"] == app.pay).unwrap();
        assert_eq!(
            ours["grantable"].as_array().unwrap().len(),
            5,
            "{}",
            list.text
        );
        let r = ask(&who, ALL).await;
        assert_eq!(r.status, 201, "{}", r.text);
        let token = r.body["token"].as_str().unwrap();
        assert_eq!(app.credential(token, &name).await.status, 200);
    }
}

#[tokio::test]
async fn a_cluster_for_another_owner_and_a_token_need_their_audit_record() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev", "pay", "pay-lead"]);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    for t in [&ann, &admin] {
        assert_eq!(app.get("/api/v1/me", t).await.status, 200);
    }
    app.robot(&ann, &app.pay, "ci").await;
    app.break_audit().await;
    let (shared, foreign) = (unique("s"), unique("f"));
    let cluster = |name: &str, owner: Value| json!({"name": name, "profile": "small", "team": app.pay, "owner": owner});
    let robots = format!("/api/v1/robots/{}/ci/tokens", app.pay);
    let token = json!({"name": "x", "permissions": ["clusters:read"]});
    for (who, path, body) in [
        (&ann, "/api/v1/clusters", cluster(&shared, team())),
        (&admin, "/api/v1/clusters", cluster(&foreign, person("sam"))),
        (&ann, "/api/v1/tokens", token.clone()),
        (&ann, robots.as_str(), token),
    ] {
        let r = app.post(path, who, body).await;
        assert_eq!(
            (r.status, code(&r)),
            (503, "unavailable"),
            "{path}: {}",
            r.text
        );
    }
    for name in [&shared, &foreign] {
        let r = app.get(&format!("/api/v1/clusters/{name}"), &admin).await;
        assert_eq!(r.status, 404, "{}", r.text);
    }
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    let tokens: i64 = sqlx::query_scalar("select count(*) from platform_api_tokens")
        .fetch_one(&pool)
        .await
        .unwrap();
    assert_eq!(tokens, 0);
}
