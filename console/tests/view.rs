//! What the console tells a person about a cluster, about themselves and about a refused sign-in.

mod common;

use axum::http::{Method, header};
use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use common::{App, Resp, unique};
use serde_json::{Value, json};

async fn timeline(app: &App, token: &str, name: &str) -> Resp {
    app.get(&format!("/api/v1/clusters/{name}/timeline"), token)
        .await
}

fn kinds(r: &Resp) -> Vec<&str> {
    let items = r.body["items"].as_array().expect("items");
    items.iter().map(|e| e["kind"].as_str().unwrap()).collect()
}

fn entry<'a>(r: &'a Resp, kind: &str) -> &'a Value {
    let items = r.body["items"].as_array().unwrap();
    let found = items.iter().find(|e| e["kind"] == kind);
    found.unwrap_or_else(|| panic!("no {kind}: {}", r.text))
}

#[tokio::test]
async fn the_timeline_shows_nothing_about_other_people_without_the_audit_right() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (pay, pay_view) = (app.pay.clone(), "pay-view");
    let (mia, ola, root) = (unique("mia"), unique("ola"), unique("root"));
    let owner = app.idp.jwt(&mia, &["dev", "pay"]);
    let colleague = app.idp.jwt(&ola, &["dev", "pay"]);
    let reader = app.idp.jwt(&unique("vic"), &[pay_view]);
    let lead = app.idp.jwt(&unique("lea"), &["pay-lead"]);
    let admin = app.idp.jwt(&root, &["ops"]);
    let name = unique("line");
    let r = app.create_in(&owner, &name, &pay).await;
    assert_eq!(r.status, 201, "{}", r.text);
    let (uid, _) = app.operator(&name).await;
    app.event(&uid, &name, "<b>from the host</b>").await;
    for _ in 0..2 {
        assert_eq!(app.credential(&owner, &name).await.status, 200);
    }

    // Not a cluster of theirs yet, so it does not exist for them.
    for token in [&colleague, &reader] {
        assert_eq!(timeline(&app, token, &name).await.status, 404);
    }
    let r = app
        .give(&admin, &name, json!({"kind": "User", "name": ola}))
        .await;
    assert_eq!(r.status, 200, "{}", r.text);
    let r = app.give(&colleague, &name, json!({"kind": "Team"})).await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert_eq!(app.credential(&colleague, &name).await.status, 200);
    app.sql("update platform_audit set at = at - interval '1 second'")
        .await;

    let all = timeline(&app, &admin, &name).await;
    assert_eq!(all.status, 200, "{}", all.text);
    let created = entry(&all, "Created");
    assert_eq!(
        (&created["by"], &created["you"]),
        (&json!(mia), &json!(false))
    );
    let issued = kinds(&all)
        .iter()
        .filter(|k| **k == "CredentialIssued")
        .count();
    assert_eq!(issued, 2, "{}", all.text);
    assert!(
        all.text.contains(&format!("\"toName\":\"{ola}\"")),
        "{}",
        all.text
    );

    for (token, who, credentials) in [
        (&owner, "former owner", 1),
        (&colleague, "colleague", 1),
        (&reader, "reader", 0),
        (&lead, "lead", 0),
    ] {
        let r = timeline(&app, token, &name).await;
        assert_eq!(r.status, 200, "{who}: {}", r.text);
        for hidden in [
            mia.as_str(),
            &ola,
            &root,
            "clientAddress",
            "127.0.0.1",
            "jti",
            "sub-",
        ] {
            assert!(!r.text.contains(hidden), "{who} sees {hidden}: {}", r.text);
        }
        let mine: Vec<_> = kinds(&r)
            .into_iter()
            .filter(|k| *k == "CredentialIssued")
            .collect();
        assert_eq!(mine.len(), credentials, "{who}: {}", r.text);
        assert_eq!(entry(&r, "Created")["you"], json!(who == "former owner"));
        assert_eq!(entry(&r, "Event")["message"], "<b>from the host</b>");
        // The newest change of owner is the one to the team, whose name everybody here knows.
        let to = entry(&r, "OwnerChanged");
        assert_eq!(
            (&to["toKind"], &to["toName"]),
            (&json!("Team"), &json!(pay))
        );
        assert_eq!(to["you"], json!(who == "colleague"));
    }
    let robot = app.api_token(&colleague, &["clusters:read"]).await.0;
    let r = timeline(&app, &robot, &name).await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert!(!r.text.contains(&mia), "{}", r.text);
}

#[tokio::test]
async fn the_timeline_of_a_cluster_does_not_show_an_earlier_one_with_its_name() {
    let env = env_or_skip!();
    let app = env.app().await;
    let mia = unique("mia");
    let owner = app.idp.jwt(&mia, &["dev"]);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let name = unique("again");
    assert_eq!(app.create(&owner, &name).await.status, 201);
    app.operator(&name).await;
    assert_eq!(app.credential(&owner, &name).await.status, 200);
    let keep = format!("/api/v1/clusters/{name}/keep");
    assert_eq!(
        app.call(Method::POST, &keep, &owner, None).await.status,
        200
    );
    assert_eq!(app.delete(&owner, &name).await.status, 202);
    assert_eq!(app.create(&owner, &name).await.status, 201);
    for token in [&owner, &admin] {
        let r = timeline(&app, token, &name).await;
        assert_eq!(kinds(&r), ["Created"], "{}", r.text);
        assert_eq!(r.body["more"], false);
    }
    // One that kubectl made has a beginning too, by nobody that the console knows.
    let other = unique("byhand");
    app.kubectl_create(&other, &mia, &app.pay).await;
    let r = timeline(&app, &owner, &other).await;
    let created = entry(&r, "Created");
    assert_eq!(
        (&created["you"], &created["by"]),
        (&json!(false), &Value::Null)
    );
}

#[tokio::test]
async fn repeated_records_are_one_entry_for_each_day() {
    let env = env_or_skip!();
    let app = env.app().await;
    let mia = unique("mia");
    let owner = app.idp.jwt(&mia, &["dev"]);
    let name = unique("busy");
    assert_eq!(app.create(&owner, &name).await.status, 201);
    let (uid, _) = app.operator(&name).await;
    let pool = sqlx::PgPool::connect(&app.database).await.unwrap();
    sqlx::query("insert into platform_audit (at, principal, principal_kind, roles, scope, action, detail) select date_trunc('day', now() at time zone 'utc') at time zone 'utc' + interval '1 day' + n * interval '10 minutes', $1, 'user', 'developer', $2, 'credential.issue', jsonb_build_object('uid', $3::text) from generate_series(1, 200) n")
        .bind(&mia)
        .bind(&name)
        .bind(&uid)
        .execute(&pool)
        .await
        .unwrap();
    let r = timeline(&app, &owner, &name).await;
    assert_eq!(
        kinds(&r),
        ["CredentialIssued", "CredentialIssued", "Created"],
        "{}",
        r.text
    );
    let counts: Vec<_> = r.body["items"].as_array().unwrap()[..2]
        .iter()
        .map(|e| e["count"].as_i64().unwrap())
        .collect();
    assert_eq!(counts.iter().sum::<i64>(), 200);
    assert!(r.body["items"][0]["firstAt"].is_string());
}

#[tokio::test]
async fn health_is_in_the_cluster_and_in_the_usage_without_the_text_of_the_host() {
    let env = env_or_skip!();
    let app = env.app().await;
    let owner = app.idp.jwt(&unique("mia"), &["dev"]);
    let auditor = app.idp.jwt(&unique("aud"), &["audit"]);
    let name = unique("sick");
    let r = app.create(&owner, &name).await;
    assert_eq!(r.body["health"]["state"], "Starting", "{}", r.text);
    let api: kube::Api<fastcluster_console::crd::VirtualCluster> =
        kube::Api::all(app.admin.clone());
    let patch = json!({"status": {"phase": "Ready", "conditions": [
        {"type": "SyncPaused", "status": "True", "reason": "DatabaseUnknown", "message": "text of the host",
            "lastTransitionTime": "2026-12-30T10:00:00Z"}]}});
    let done = api
        .patch_status(&name, &Default::default(), &kube::api::Patch::Merge(patch))
        .await
        .unwrap();
    app.has_version(&name, done.metadata.resource_version.as_deref())
        .await;
    let r = app.get(&format!("/api/v1/clusters/{name}"), &owner).await;
    let health = &r.body["health"];
    assert_eq!(health["state"], "Broken", "{}", r.text);
    assert_eq!(health["notes"][0]["who"], "Administrator");
    assert_eq!(health["notes"][0]["condition"], "SyncPaused");
    assert!(!health.to_string().contains("text of the host"));
    let r = app.get("/api/v1/usage?scope=all", &auditor).await;
    let rows = r.body["clusters"].as_array().unwrap();
    let row = rows.iter().find(|c| c["name"] == name).unwrap();
    assert_eq!(
        (&row["health"], &row["profile"]),
        (&json!("Broken"), &json!("small"))
    );
    assert_eq!(
        (&row["expiring"], &row["open"]),
        (&json!(false), &json!(false))
    );
}

#[tokio::test]
async fn a_person_sees_the_groups_that_arrived_and_the_roles_they_give() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (pay, ship) = (app.pay.clone(), app.ship.clone());
    let mia = app
        .idp
        .jwt(&unique("mia"), &["dev", "pay", "pay-lead", "elsewhere"]);
    let r = app.get("/api/v1/me", &mia).await;
    assert_eq!(
        r.body["groups"],
        json!(["dev", "pay", "pay-lead", "elsewhere"])
    );
    assert_eq!(r.body["globalRoles"], json!(["developer"]));
    assert_eq!(
        r.body["teamRoles"],
        json!({&pay: ["developer", "team-lead"]})
    );
    let every = app.idp.jwt(&unique("eve"), &["every-lead"]);
    let r = app.get("/api/v1/me", &every).await;
    assert_eq!(
        r.body["teamRoles"],
        json!({&pay: ["team-lead"], &ship: ["team-lead"]})
    );
    let token = app.api_token(&mia, &["clusters:read"]).await.0;
    let r = app.get("/api/v1/me", &token).await;
    assert_eq!(r.body["groups"], json!([]));
    assert_eq!(r.body["teamRoles"], json!({}));
}

fn cookie(r: &Resp, part: &str) -> String {
    let all = r.headers.get_all(header::SET_COOKIE).iter();
    all.filter_map(|v| v.to_str().ok())
        .find(|c| c.contains(part))
        .unwrap_or_else(|| panic!("no cookie {part}"))
        .to_string()
}

#[tokio::test]
async fn a_refused_browser_sees_which_groups_arrived_and_nobody_else_does() {
    let env = env_or_skip!();
    let app = env
        .app_with(
            |c| {
                c.support.text = Some("Ask the platform team".into());
                c.support.url = Some("https://help.example.com/fastcluster".into());
            },
            Default::default(),
        )
        .await;
    let help = async |cookie: &str| {
        let headers = [("cookie", cookie)];
        app.request(Method::GET, "/api/v1/sign-in-help", &headers, None)
            .await
    };
    let zoe = unique("zoe");
    // The console reads at most 256 groups of a person.
    let mut groups = vec!["staff".to_string(), "Команда".to_string()];
    groups.extend((0..300).map(|n| format!("a-long-name-of-a-group-{n:04}")));
    let arrived: Vec<&str> = groups.iter().map(String::as_str).collect();
    let r = app
        .idp
        .callback(&app, &format!("sub-{zoe}"), &zoe, &arrived)
        .await;
    let to = r.headers[header::LOCATION].to_str().unwrap();
    assert!(to.ends_with("?loginError=no_access"), "{to}");
    let set = cookie(&r, "_refused=");
    assert!(set.starts_with("__Host-") && set.contains("HttpOnly") && set.contains("Secure"));
    assert!(
        set.contains("Max-Age=600") && set.len() < 4096,
        "{}",
        set.len()
    );
    let mine = set.split(';').next().unwrap();

    let r = help(mine).await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert_eq!(r.headers[header::CACHE_CONTROL], "no-store");
    let refused = &r.body["refused"];
    assert_eq!(
        (&refused["name"], &refused["groupCount"]),
        (&json!(zoe), &json!(256))
    );
    let shown = refused["groups"].as_array().unwrap();
    assert_eq!((&shown[0], &shown[1]), (&json!("staff"), &json!("Команда")));
    assert!((10..=50).contains(&shown.len()), "{}", shown.len());
    assert_eq!(r.body["support"]["text"], "Ask the platform team");
    for other in [
        "",
        "__Host-fastcluster_refused=%%%",
        "__Host-fastcluster_refused=e30",
    ] {
        let r = help(other).await;
        assert_eq!(
            (r.status, &r.body["refused"]),
            (200, &Value::Null),
            "{other}"
        );
    }
    // Nobody signs what comes back from the browser, so its number has an end too.
    let value = json!({"name": zoe, "groups": ["staff"], "groupCount": u64::MAX}).to_string();
    let value = URL_SAFE_NO_PAD.encode(value);
    let r = help(&format!("__Host-fastcluster_refused={value}")).await;
    assert_eq!(r.body["refused"]["groupCount"], 10_000, "{}", r.text);
    let failed = app.audit_events("auth.login_failed").await;
    assert_eq!(failed[0]["detail"]["groups"][0], "staff", "{failed:?}");
    assert_eq!(failed[0]["detail"]["groupCount"], 256);

    // The next sign-in that works takes the cookie away.
    let r = app
        .idp
        .callback(&app, &format!("sub-{zoe}"), &zoe, &["dev"])
        .await;
    assert!(cookie(&r, "_refused=").contains("Max-Age=0"));
    let dev = app.idp.jwt(&zoe, &["dev"]);
    let r = app.get("/api/v1/info", &dev).await;
    assert_eq!(
        r.body["support"]["url"],
        "https://help.example.com/fastcluster"
    );
}

/// The commands that the UI gives for a pipeline, with the real program. kubectl is a script that runs the credential
/// command of the kubeconfig, as kubectl does.
#[tokio::test]
async fn the_commands_for_a_pipeline_work_with_the_token_of_the_owner() {
    let env = env_or_skip!();
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let origin = format!("http://{}", listener.local_addr().unwrap());
    let app = env
        .app_with(
            |c| {
                c.server.public_url = origin.parse().unwrap();
                c.server.allowed_hosts = vec![common::HOST.into()];
            },
            Default::default(),
        )
        .await;
    let service = app.router.clone();
    let service = service.into_make_service_with_connect_info::<std::net::SocketAddr>();
    tokio::spawn(async move { axum::serve(listener, service).await.unwrap() });

    let (pay, mia) = (app.pay.clone(), unique("mia"));
    let owner = app.idp.jwt(&mia, &["dev", "pay"]);
    let lead = app.idp.jwt(&unique("lea"), &["dev", "pay", "pay-lead"]);
    let ci = unique("ci");
    app.robot(&lead, &pay, &ci).await;
    let can = ["clusters:create", "clusters:read", "clusters:connect"];
    let robot = app.robot_token(&lead, &pay, &ci, &can).await;
    let (of_robot, of_mia) = (unique("byci"), unique("bymia"));
    assert_eq!(app.create(&robot, &of_robot).await.status, 201);
    assert_eq!(app.create_in(&owner, &of_mia, &pay).await.status, 201);
    app.operator(&of_robot).await;
    app.operator(&of_mia).await;
    let person = app
        .api_token(&owner, &["clusters:read", "clusters:connect"])
        .await
        .0;

    let home = std::env::temp_dir().join(unique("pipeline"));
    std::fs::create_dir_all(home.join("bin")).unwrap();
    let program = std::env::var("FASTCLUSTER_TEST_PROGRAM").expect("run hack/test.sh");
    std::os::unix::fs::symlink(&program, home.join("bin/fastcluster")).unwrap();
    let kubectl = home.join("bin/kubectl");
    let script = "#!/bin/sh\necho \"kubectl $*\"\nexec fastcluster credential --console \"$FC_CONSOLE\" \"$CLUSTER\"\n";
    std::fs::write(&kubectl, script).unwrap();
    let mode = std::os::unix::fs::PermissionsExt::from_mode(0o755);
    std::fs::set_permissions(&kubectl, mode).unwrap();
    let path = format!(
        "{}:{}",
        home.join("bin").display(),
        std::env::var("PATH").unwrap()
    );
    let snippet = include_str!("../ui/src/snippets/pipeline.sh");
    for (cluster, token, works) in [
        (&of_robot, &robot, true),
        (&of_mia, &person, true),
        // What the page says: a robot does not reach the cluster of a person in its team.
        (&of_mia, &robot, false),
    ] {
        let commands = snippet
            .replace("__CONSOLE__", &origin)
            .replace("__CLUSTER__", cluster);
        assert!(!commands.contains("__"), "{commands}");
        let done = tokio::process::Command::new("sh")
            .args(["-e", "-c", &commands])
            .env_clear()
            .env("PATH", &path)
            .env("HOME", &home)
            .env("FC_TOKEN", token)
            .env("CLUSTER", cluster)
            .output()
            .await
            .unwrap();
        let out = String::from_utf8_lossy(&done.stdout);
        assert_eq!(done.status.success(), works, "{cluster}: {done:?}");
        assert_eq!(out.contains("ExecCredential"), works, "{out}");
    }
    std::fs::remove_dir_all(&home).unwrap();
}
