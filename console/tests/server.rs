mod common;

use axum::http::{Method, header};
use common::*;
use serde_json::{Value, json};

fn code(r: &Resp) -> &str {
    r.body["code"].as_str().unwrap_or_default()
}

#[tokio::test]
async fn every_rest_route_and_mcp_refuse_a_caller_without_credentials() {
    let env = env_or_skip!();
    let app = env.app().await;
    let doc: Value = serde_json::from_str(&fastcluster_console::openapi::json()).unwrap();
    let mut seen = 0;
    for (path, item) in doc["paths"].as_object().unwrap() {
        let path = path
            .replace("{name}", "x")
            .replace("{id}", "x")
            .replace("{team}", "x");
        for method in item.as_object().unwrap().keys() {
            let method = Method::from_bytes(method.to_uppercase().as_bytes()).unwrap();
            for headers in [vec![], vec![("authorization", "Bearer wrong-value")]] {
                let r = app
                    .request(method.clone(), &path, &headers, Some(json!({})))
                    .await;
                assert_eq!(r.status, 401, "{method} {path}: {}", r.text);
                assert_eq!(
                    r.body,
                    json!({"code": "unauthorized", "message": "authentication required"})
                );
            }
            seen += 1;
        }
    }
    assert_eq!(seen, 25);
    let r = app
        .request(Method::POST, "/mcp", &[], Some(json!({})))
        .await;
    assert_eq!(r.status, 401);
}

#[tokio::test]
async fn a_second_user_cannot_tell_a_foreign_cluster_from_a_missing_one() {
    let env = env_or_skip!();
    let app = env.app().await;
    let alice = app.idp.jwt(&unique("alice"), &["dev"]);
    let bob = app.idp.jwt(&unique("bob"), &["dev"]);
    let name = unique("mine");
    let missing = unique("none");
    let r = app.create(&alice, &name).await;
    assert_eq!(r.status, 201, "{}", r.text);
    app.operator(&name, None, None).await;
    let routes: [(Method, &str, Option<Value>); 6] = [
        (Method::GET, "", None),
        (Method::DELETE, "", None),
        (Method::POST, "/keep", None),
        (Method::GET, "/events", None),
        (
            Method::POST,
            "/kubeconfig",
            Some(json!({"kind": "temporary"})),
        ),
        (Method::POST, "/kubeconfig", Some(json!({"kind": "signin"}))),
    ];
    for (method, suffix, body) in routes {
        let foreign = app
            .call(
                method.clone(),
                &format!("/api/v1/clusters/{name}{suffix}"),
                &bob,
                body.clone(),
            )
            .await;
        let absent = app
            .call(
                method.clone(),
                &format!("/api/v1/clusters/{missing}{suffix}"),
                &bob,
                body,
            )
            .await;
        assert_eq!(foreign.status, 404, "{method} {suffix}: {}", foreign.text);
        assert_eq!(
            (foreign.status, &foreign.body),
            (absent.status, &absent.body)
        );
    }
    for tool in ["get_cluster", "get_kubeconfig"] {
        let a = app.mcp(&bob, tool, json!({"name": name})).await;
        let b = app.mcp(&bob, tool, json!({"name": missing})).await;
        assert_eq!(a.body["error"]["data"]["code"], "not_found", "{}", a.text);
        assert_eq!(a.body, b.body);
    }
    let a = app
        .mcp(
            &bob,
            "delete_cluster",
            json!({"name": name, "confirm": name}),
        )
        .await;
    assert_eq!(a.body["error"]["data"]["code"], "not_found", "{}", a.text);
    let list = app.get("/api/v1/clusters?limit=500", &bob).await;
    assert_eq!(list.body["items"], json!([]));
    assert_eq!(
        app.get(&format!("/api/v1/clusters/{name}"), &alice)
            .await
            .status,
        200
    );
    let denied = app.audit_events("cluster.delete.denied").await;
    assert_eq!(denied.len(), 3, "{denied:?}");
    assert!(
        !app.audit_events("kubeconfig.download.denied")
            .await
            .is_empty()
    );
}

#[tokio::test]
async fn an_administrator_sees_and_deletes_but_gets_no_foreign_kubeconfig() {
    let env = env_or_skip!();
    let app = env.app().await;
    let admin_name = unique("root");
    let owner = unique("carol");
    let admin = app.idp.jwt(&admin_name, &["ops"]);
    let carol = app.idp.jwt(&owner, &["dev"]);
    let name = unique("theirs");
    let r = app
        .post(
            "/api/v1/clusters",
            &admin,
            json!({"name": name, "profile": "small", "owner": {"kind": "User", "name": owner}}),
        )
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    assert_eq!(r.body["owner"], owner);
    assert_eq!(r.body["actions"]["kubeconfig"], false);
    let created = app.audit_events("cluster.create").await;
    assert_eq!(created[0]["detail"]["createdBy"], admin_name);
    assert_eq!(created[0]["detail"]["owner"], owner);
    app.operator(&name, None, None).await;
    assert_eq!(
        app.get(&format!("/api/v1/clusters/{name}"), &admin)
            .await
            .status,
        200
    );
    let r = app.kubeconfig(&admin, &name).await;
    assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
    let r = app
        .mcp(&admin, "get_kubeconfig", json!({"name": name}))
        .await;
    assert_eq!(r.body["error"]["data"]["code"], "forbidden", "{}", r.text);
    let (agent, _) = app
        .api_token(&admin, &["clusters:read", "clusters:connect"])
        .await;
    assert_eq!(app.kubeconfig(&agent, &name).await.status, 404);
    assert_eq!(app.kubeconfig(&carol, &name).await.status, 200);
    let r = app
        .call(
            Method::DELETE,
            &format!("/api/v1/clusters/{name}"),
            &admin,
            None,
        )
        .await;
    assert_eq!(r.status, 202, "{}", r.text);
    let mut status = 0;
    for _ in 0..200 {
        status = app
            .get(&format!("/api/v1/clusters/{name}"), &carol)
            .await
            .status;
        if status == 404 {
            break;
        }
        tokio::time::sleep(std::time::Duration::from_millis(25)).await;
    }
    assert_eq!(status, 404);
}

#[tokio::test]
async fn the_owner_is_set_by_the_server() {
    let env = env_or_skip!();
    let app = env.app().await;
    let dave = unique("dave");
    let token = app.idp.jwt(&dave, &["dev"]);
    let other = json!({"name": unique("x"), "profile": "small", "owner": {"kind": "User", "name": "someone-else"}});
    let r = app.post("/api/v1/clusters", &token, other.clone()).await;
    assert_eq!(
        (r.status, code(&r)),
        (403, "owner_not_allowed"),
        "{}",
        r.text
    );
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let (agent, _) = app.api_token(&admin, &["clusters:create"]).await;
    for t in [agent.as_str(), STATIC_ADMIN] {
        let r = app.post("/api/v1/clusters", t, other.clone()).await;
        assert_eq!(
            (r.status, code(&r)),
            (403, "owner_not_allowed"),
            "{}",
            r.text
        );
    }
    for t in [STATIC_ADMIN, STATIC_DEV] {
        let r = app.create(t, &unique("x")).await;
        assert_eq!((r.status, code(&r)), (403, "no_owner"), "{}", r.text);
        let r = app
            .post(
                "/api/v1/tokens",
                t,
                json!({"name": "a", "permissions": ["clusters:read"]}),
            )
            .await;
        assert_eq!(
            (r.status, code(&r)),
            (403, "sign_in_required"),
            "{}",
            r.text
        );
    }
    let odd = app.idp.jwt("odd name!", &["dev"]);
    let r = app.create(&odd, &unique("x")).await;
    assert_eq!(
        (r.status, code(&r)),
        (400, "owner_name_not_supported"),
        "{}",
        r.text
    );
    assert_eq!(
        app.get("/api/v1/me", &odd).await.body["ownerSupported"],
        false
    );
    assert_eq!(app.audit_events("cluster.create.denied").await.len(), 6);
    let r = app
        .post(
            "/api/v1/clusters",
            &token,
            json!({"name": unique("y"), "profile": "small", "owner": {"kind": "User", "name": dave}}),
        )
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
}

#[tokio::test]
async fn tokens_are_a_subset_of_their_owner_and_follow_it() {
    let env = env_or_skip!();
    let app = env.app().await;
    let erin = unique("erin");
    let session = app.idp.jwt(&erin, &["dev", "view"]);
    let name = unique("tok");
    assert_eq!(app.create(&session, &name).await.status, 201);
    app.operator(&name, None, None).await;
    let (plain, plain_id) = app
        .api_token(
            &session,
            &[
                "clusters:read",
                "clusters:create",
                "tokens:read",
                "tokens:write",
            ],
        )
        .await;
    let r = app.kubeconfig(&plain, &name).await;
    assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
    let r = app
        .mcp(&plain, "get_kubeconfig", json!({"name": name}))
        .await;
    assert_eq!(r.body["error"]["data"]["code"], "forbidden", "{}", r.text);
    let r = app
        .call(
            Method::DELETE,
            &format!("/api/v1/clusters/{name}"),
            &plain,
            None,
        )
        .await;
    assert_eq!(r.status, 403);
    let r = app
        .post(
            "/api/v1/tokens",
            &plain,
            json!({"name": "child", "permissions": ["clusters:read"]}),
        )
        .await;
    assert_eq!(
        (r.status, code(&r)),
        (403, "sign_in_required"),
        "{}",
        r.text
    );
    let r = app
        .post(
            "/api/v1/tokens",
            &session,
            json!({"name": "big", "permissions": ["clusters:admin"]}),
        )
        .await;
    assert_eq!(r.status, 403, "{}", r.text);
    let me = app.get("/api/v1/me", &plain).await;
    assert_eq!(me.body["owner"], erin);
    assert_eq!(me.body["authMethod"], "managedToken");

    let (full, _) = app
        .api_token(&session, &["clusters:read", "clusters:connect"])
        .await;
    let r = app
        .mcp(&full, "get_kubeconfig", json!({"name": name}))
        .await;
    assert!(
        r.body["result"]["structuredContent"]["kubeconfig"].is_string(),
        "{}",
        r.text
    );
    let downloads = app.audit_events("kubeconfig.download").await;
    assert_eq!(downloads[0]["principal"], erin);
    assert_eq!(downloads[0]["principal_kind"], "apiToken");
    assert_eq!(downloads[0]["detail"]["auth"], "managedToken");
    assert_eq!(downloads[0]["detail"]["channel"], "mcp");

    let mallory = app.idp.jwt(&unique("mallory"), &["dev"]);
    let r = app
        .call(
            Method::DELETE,
            &format!("/api/v1/tokens/{plain_id}"),
            &mallory,
            None,
        )
        .await;
    assert_eq!(r.status, 404);
    assert_eq!(
        app.get("/api/v1/tokens", &mallory).await.body["items"],
        json!([])
    );

    app.get("/api/v1/me", &app.idp.jwt(&erin, &["view"])).await;
    let r = app.kubeconfig(&full, &name).await;
    assert_eq!(r.status, 403, "rights shrink with the owner: {}", r.text);
    assert_eq!(app.get("/api/v1/clusters", &full).await.status, 200);

    let session = app.idp.jwt(&erin, &["dev", "view"]);
    assert_eq!(app.get("/api/v1/me", &session).await.status, 200);
    assert_eq!(
        app.kubeconfig(&full, &name).await.status,
        403,
        "a token never regains rights"
    );
    let r = app
        .call(
            Method::DELETE,
            &format!("/api/v1/tokens/{plain_id}"),
            &session,
            None,
        )
        .await;
    assert_eq!(r.status, 204, "{}", r.text);
    assert_eq!(app.get("/api/v1/me", &plain).await.status, 401);
    assert_eq!(app.audit_events("token.revoke").await.len(), 1);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn twenty_parallel_creates_on_two_replicas_stay_within_the_limits() {
    let env = env_or_skip!();
    let first = env.app().await;
    let second = env.replica(&first.database, &first.idp).await;
    for (profile, expected) in [("small", 3), ("huge", 0)] {
        let owner = unique("frank");
        let token = first.idp.jwt(&owner, &["dev"]);
        let tasks: Vec<_> = (0..20)
            .map(|i| {
                let app = if i % 2 == 0 {
                    first.clone()
                } else {
                    second.clone()
                };
                let token = token.clone();
                let name = unique("par");
                tokio::spawn(async move {
                    app.post(
                        "/api/v1/clusters",
                        &token,
                        json!({"name": name, "profile": profile}),
                    )
                    .await
                })
            })
            .collect();
        let mut created = 0;
        for t in tasks {
            let r = t.await.unwrap();
            match r.status {
                201 => created += 1,
                _ => assert_eq!((r.status, code(&r)), (409, "limit_exceeded"), "{}", r.text),
            }
        }
        assert_eq!(created, expected, "{profile}");
    }
}

#[tokio::test]
async fn only_the_kubeconfig_of_this_cluster_is_returned() {
    let env = env_or_skip!();
    let app = env.app().await;
    let gina = app.idp.jwt(&unique("gina"), &["dev"]);
    let name = unique("kc");
    assert_eq!(app.create(&gina, &name).await.status, 201);
    let r = app.kubeconfig(&gina, &name).await;
    assert_eq!(code(&r), "kubeconfig_not_ready", "{}", r.text);
    let wrong = app
        .operator(&name, Some("00000000-0000-0000-0000-000000000000"), None)
        .await;
    let r = app.kubeconfig(&gina, &name).await;
    assert_eq!((r.status, code(&r)), (409, "kubeconfig_not_ready"));
    assert!(!r.text.contains(&wrong.key_data));
    app.operator(&name, None, Some("fastcluster:somebody"))
        .await;
    assert_eq!(app.kubeconfig(&gina, &name).await.status, 409);
    let good = app.operator(&name, None, None).await;
    let r = app.kubeconfig(&gina, &name).await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert_eq!(r.headers[header::CACHE_CONTROL], "no-store");
    assert_eq!(r.body["kubeconfig"], good.kubeconfig);
    assert!(r.body["expiresAt"].is_string());
    let r = app
        .post(
            &format!("/api/v1/clusters/{name}/kubeconfig"),
            &gina,
            json!({"kind": "signin"}),
        )
        .await;
    assert_eq!((r.status, code(&r)), (501, "kubeconfig_kind_unavailable"));

    app.break_audit().await;
    let r = app.kubeconfig(&gina, &name).await;
    assert_eq!((r.status, code(&r)), (503, "unavailable"), "{}", r.text);
    assert!(!r.text.contains(&good.key_data));
}

#[tokio::test]
async fn browser_sign_in_works_and_no_secret_reaches_logs_or_audit() {
    let env = env_or_skip!();
    let app = env.app().await;
    let hana = unique("hana");
    let cookie = app.idp.sign_in(&app, &hana, &["dev"]).await;
    let with = |csrf: bool| {
        let mut h = vec![("cookie", cookie.as_str())];
        if csrf {
            h.push(("x-franshub-request", "1"));
        }
        h
    };
    let me = app
        .request(Method::GET, "/api/v1/me", &with(false), None)
        .await;
    assert_eq!(me.body["owner"], hana, "{}", me.text);
    assert_eq!(me.body["authMethod"], "session");
    assert_eq!(me.body["kind"], "user");
    assert!(me.body["permissions"]["global"].is_array());
    let name = unique("web");
    let body = json!({"name": name, "profile": "small"});
    let r = app
        .request(
            Method::POST,
            "/api/v1/clusters",
            &with(false),
            Some(body.clone()),
        )
        .await;
    assert_eq!(r.status, 403, "{}", r.text);
    let r = app
        .request(Method::POST, "/api/v1/clusters", &with(true), Some(body))
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    let issued = app.operator(&name, None, None).await;
    let r = app
        .request(
            Method::POST,
            &format!("/api/v1/clusters/{name}/kubeconfig"),
            &with(true),
            Some(json!({"kind": "temporary"})),
        )
        .await;
    assert_eq!(r.status, 200, "{}", r.text);
    let r = app
        .request(
            Method::POST,
            "/api/v1/tokens",
            &with(true),
            Some(json!({"name": "ci", "permissions": ["clusters:read", "clusters:connect"]})),
        )
        .await;
    let token = r.body["token"].as_str().unwrap().to_string();
    assert!(token.starts_with("fc_"));
    let r = app
        .mcp(&token, "get_kubeconfig", json!({"name": name}))
        .await;
    assert!(r.text.contains(&issued.key_data), "{}", r.text);
    let jwt = app.idp.jwt(&hana, &["dev"]);
    app.get("/api/v1/me", &jwt).await;
    app.post(
        &format!("/api/v1/clusters/{name}/kubeconfig"),
        &jwt,
        json!({"kind": token}),
    )
    .await;
    let r = app
        .request(Method::POST, "/auth/logout", &with(true), None)
        .await;
    assert_eq!(r.status, 200, "{}", r.text);
    assert_eq!(
        app.request(Method::GET, "/api/v1/me", &with(false), None)
            .await
            .status,
        401
    );

    let audit = app.audit_text().await;
    for action in [
        "auth.login",
        "auth.logout",
        "auth.denied",
        "cluster.create",
        "kubeconfig.download",
        "token.create",
    ] {
        assert!(
            !app.audit_events(action).await.is_empty(),
            "{action}: {audit}"
        );
    }
    let logs = logs();
    assert!(logs.contains("kubeconfig.download"));
    let session = cookie.split_once('=').unwrap().1;
    for secret in [
        issued.key_data.as_str(),
        token.as_str(),
        session,
        jwt.as_str(),
        CLIENT_SECRET,
        STATIC_ADMIN,
        STATIC_DEV,
    ] {
        assert!(!audit.contains(secret), "secret in the audit log");
        assert!(!logs.contains(secret), "secret in the logs");
    }
}

#[tokio::test]
async fn mcp_refuses_foreign_origins_hosts_and_cookies() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ivan = unique("ivan");
    let token = app.idp.jwt(&ivan, &["dev"]);
    let auth = format!("Bearer {token}");
    let call = json!({"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}});
    let base = [
        ("authorization", auth.as_str()),
        ("accept", "application/json, text/event-stream"),
    ];
    let ok = app
        .request(Method::POST, "/mcp", &base, Some(call.clone()))
        .await;
    assert_eq!(ok.status, 200, "{}", ok.text);
    assert_eq!(ok.body["result"]["tools"].as_array().unwrap().len(), 10);
    let mut foreign = base.to_vec();
    foreign.push(("origin", "https://evil.example.com"));
    let r = app
        .request(Method::POST, "/mcp", &foreign, Some(call.clone()))
        .await;
    assert_eq!(r.status, 403, "{}", r.text);
    let mut own = base.to_vec();
    own.push(("origin", ORIGIN));
    assert_eq!(
        app.request(Method::POST, "/mcp", &own, Some(call.clone()))
            .await
            .status,
        200
    );
    let mut host = base.to_vec();
    host.push(("host", "evil.example.com"));
    host.push(("origin", "https://evil.example.com"));
    let r = app
        .request(Method::POST, "/mcp", &host, Some(call.clone()))
        .await;
    assert_eq!(
        (r.status, code(&r)),
        (421, "misdirected_request"),
        "{}",
        r.text
    );
    let cookie = app.idp.sign_in(&app, &ivan, &["dev"]).await;
    let r = app
        .request(
            Method::POST,
            "/mcp",
            &[("cookie", &cookie), ("x-franshub-request", "1")],
            Some(call),
        )
        .await;
    assert_eq!(r.status, 401);
}

#[tokio::test]
async fn lifecycle_events_keeping_and_limits_of_requests() {
    let env = env_or_skip!();
    let app = env.app().await;
    let judy = app.idp.jwt(&unique("judy"), &["dev"]);
    let name = unique("life");
    let r = app
        .post(
            "/api/v1/clusters",
            &judy,
            json!({"name": name, "profile": "small"}),
        )
        .await;
    assert_eq!(r.status, 201, "{}", r.text);
    let created: chrono::DateTime<chrono::Utc> =
        r.body["createdAt"].as_str().unwrap().parse().unwrap();
    let end = r.body["expiresAt"].clone();
    let days = end
        .as_str()
        .unwrap()
        .parse::<chrono::DateTime<chrono::Utc>>()
        .unwrap()
        - created;
    assert_eq!(days.num_days(), 7, "the maxAge of the profile: {}", r.text);
    let r = app
        .post(
            "/api/v1/clusters",
            &judy,
            json!({"name": unique("life"), "profile": "small", "ttl": "9d"}),
        )
        .await;
    assert_eq!(r.status, 422, "a caller does not choose the lifetime");
    let r = app
        .create(&app.idp.jwt(&unique("kim"), &["dev"]), &name)
        .await;
    assert_eq!((r.status, code(&r)), (409, "name_taken"), "{}", r.text);
    let profiles = app.get("/api/v1/profiles", &judy).await;
    for _ in 0..50 {
        if app.get("/api/v1/profiles", &judy).await.body["used"]["clusters"] == 1 {
            break;
        }
        tokio::time::sleep(std::time::Duration::from_millis(50)).await;
    }
    assert_eq!(
        profiles.body["limits"]["memory"], "8Gi",
        "{}",
        profiles.text
    );
    assert_eq!(
        app.get("/api/v1/profiles", &judy).await.body["remaining"]["cpu"],
        "3"
    );

    let path = format!("/api/v1/clusters/{name}");
    assert_eq!(
        app.get(&path, &judy).await.body["lastActivity"],
        Value::Null
    );
    let keep = format!("{path}/keep");
    let first = app.post(&keep, &judy, json!({})).await;
    assert!(first.body["lastActivity"].is_string(), "{}", first.text);
    assert_eq!(
        first.body["expiresAt"], end,
        "keeping does not move the end"
    );
    let r = app.mcp(&judy, "keep_cluster", json!({"name": name})).await;
    let again = &r.body["result"]["structuredContent"];
    assert_eq!(
        again["lastActivity"], first.body["lastActivity"],
        "{}",
        r.text
    );
    assert_eq!(
        app.audit_events("cluster.keep").await.len(),
        1,
        "one write in five minutes"
    );
    assert_eq!(app.get(&path, &judy).await.body["name"], name);
    let issued = app.operator(&name, None, None).await;
    app.event(&issued.uid, &name, &"long ".repeat(200)).await;
    let r = app.get(&format!("{path}/events"), &judy).await;
    assert_eq!(r.body["items"].as_array().unwrap().len(), 1, "{}", r.text);
    assert!(r.body["items"][0]["message"].as_str().unwrap().len() <= 1024);
    let r = app.mcp(&judy, "get_cluster", json!({"name": name})).await;
    let v = &r.body["result"]["structuredContent"];
    assert_eq!(
        v["untrusted"]["events"][0]["reason"], "Testing",
        "{}",
        r.text
    );
    assert_eq!(v["cluster"]["conditions"], json!([]));
    let r = app
        .mcp(
            &judy,
            "delete_cluster",
            json!({"name": name, "confirm": "no"}),
        )
        .await;
    assert_eq!(
        r.body["error"]["data"]["code"], "confirmation_mismatch",
        "{}",
        r.text
    );
    let r = app
        .mcp(
            &judy,
            "delete_cluster",
            json!({"name": name, "confirm": name}),
        )
        .await;
    assert_eq!(
        r.body["result"]["structuredContent"]["deleting"], true,
        "{}",
        r.text
    );

    let viewer = app.idp.jwt(&unique("vera"), &["view"]);
    assert_eq!(app.create(&viewer, &unique("v")).await.status, 403);
    assert_eq!(app.get("/api/v1/audit", &judy).await.status, 403);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let r = app
        .get(
            &format!("/api/v1/audit?cluster={name}&action=cluster.*&limit=2"),
            &admin,
        )
        .await;
    assert_eq!(r.body["items"].as_array().unwrap().len(), 2, "{}", r.text);
    assert!(r.body["nextBefore"].is_number());
    let r = app
        .post(
            "/api/v1/clusters",
            &judy,
            json!({"name": "a".repeat(70000)}),
        )
        .await;
    assert_eq!(
        (r.status, code(&r)),
        (413, "payload_too_large"),
        "{}",
        r.text
    );
    let r = app.create(&judy, "../secrets").await;
    assert_eq!(r.status, 400);
    let r = app.get("/api/v1/clusters?limit=0", &judy).await;
    assert_eq!(r.status, 400);
}

#[tokio::test]
async fn failed_authentication_is_rate_limited() {
    let env = env_or_skip!();
    let app = env.app().await;
    let mut limited = 0;
    for _ in 0..40 {
        let r = app.get("/api/v1/me", "wrong-token-value").await;
        match r.status {
            401 => {}
            429 => {
                assert!(r.headers.contains_key(header::RETRY_AFTER));
                limited += 1;
            }
            s => panic!("{s}"),
        }
    }
    assert!((9..=10).contains(&limited), "{limited}");
    assert!(app.audit_events("auth.denied").await.len() <= 31);

    let nina = app.idp.jwt(&unique("nina"), &["dev"]);
    let r = app.get("/api/v1/me", &nina).await;
    assert_eq!(r.status, 200, "a valid caller of the address: {}", r.text);
    let r = app.get("/api/v1/me", "wrong-token-value").await;
    assert_eq!(r.status, 429);
    let r = app
        .request(Method::GET, "/api/v1/me", &[("cookie", "theme=dark")], None)
        .await;
    assert_eq!(r.status, 401, "a request without a credential: {}", r.text);
}

#[tokio::test]
async fn a_created_cluster_has_its_storage_classes_and_leaves_no_volumes() {
    let env = env_or_skip!();
    let app = env.app().await;
    let nora = app.idp.jwt(&unique("nora"), &["dev"]);
    let resource = kube::api::ApiResource::erase::<fastcluster_console::crd::VirtualCluster>(&());
    let api: kube::Api<kube::api::DynamicObject> =
        kube::Api::all_with(app.admin.clone(), &resource);
    for (profile, volumes, classes) in [
        (
            "small",
            "Delete",
            json!([{"name": "fast", "default": true}, {"name": "bulk", "default": false}]),
        ),
        ("bare", "Delete", json!([])),
    ] {
        let name = unique("vol");
        let r = app
            .post(
                "/api/v1/clusters",
                &nora,
                json!({"name": name, "profile": profile}),
            )
            .await;
        assert_eq!(r.status, 201, "{}", r.text);
        assert_eq!(r.body["volumes"], volumes);
        let spec = api.get(&name).await.unwrap().data["spec"].clone();
        assert_eq!(
            spec["deletionPolicy"]["persistentVolumeClaims"], volumes,
            "{spec}"
        );
        assert_eq!(spec["storageClasses"], classes, "{spec}");
        let r = app
            .mcp(
                &nora,
                "delete_cluster",
                json!({"name": name, "confirm": name}),
            )
            .await;
        let answer = &r.body["result"]["structuredContent"];
        assert_eq!(answer["volumes"], volumes, "{}", r.text);
    }
}

#[tokio::test]
async fn a_token_loses_the_groups_of_its_owner_on_every_replica() {
    let env = env_or_skip!();
    let a = env.app().await;
    let b = env.replica(&a.database, &a.idp).await;
    let erin = unique("erin");
    let viewer = a.idp.jwt(&erin, &["view"]);
    assert_eq!(a.get("/api/v1/me", &viewer).await.status, 200);
    let developer = a.idp.jwt(&erin, &["dev", "view"]);
    let name = unique("two");
    assert_eq!(b.create(&developer, &name).await.status, 201);
    b.operator(&name, None, None).await;
    let (token, _) = b
        .api_token(
            &developer,
            &["clusters:read", "clusters:connect", "clusters:create"],
        )
        .await;
    assert_eq!(b.kubeconfig(&token, &name).await.status, 200);
    let viewer = a.idp.jwt(&erin, &["view"]);
    assert_eq!(a.get("/api/v1/me", &viewer).await.status, 200);
    for app in [&a, &b] {
        assert_eq!(app.kubeconfig(&token, &name).await.status, 403);
        assert_eq!(app.create(&token, &unique("two")).await.status, 403);
        assert_eq!(app.get("/api/v1/clusters", &token).await.status, 200);
    }
}

#[tokio::test]
async fn no_token_reaches_beyond_the_clusters_of_its_owner() {
    let env = env_or_skip!();
    let app = env.app().await;
    let root = unique("root");
    let admin = app.idp.jwt(&root, &["ops"]);
    let vic = app.idp.jwt(&unique("vic"), &["dev"]);
    let (foreign, own) = (unique("theirs"), unique("mine"));
    assert_eq!(app.create(&vic, &foreign).await.status, 201);
    app.api_token(&vic, &["clusters:read"]).await;
    let excluded = [
        "clusters:admin",
        "tokens:admin",
        "audit:read",
        "teams:lead",
        "usage:read",
    ];
    let info = app.get("/api/v1/info", &admin).await;
    let offered: Vec<_> = info.body["tokens"]["permissions"]
        .as_array()
        .unwrap()
        .iter()
        .map(|p| p["name"].as_str().unwrap())
        .collect();
    assert!(offered.contains(&"clusters:connect"));
    for p in excluded {
        assert!(!offered.contains(&p), "{p}");
        let body = json!({"name": "x", "permissions": ["clusters:read", p]});
        let r = app.post("/api/v1/tokens", &admin, body).await;
        assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
        assert!(r.text.contains("a token cannot carry"), "{}", r.text);
    }

    let (token, _) = app
        .api_token(
            &admin,
            &[
                "clusters:read",
                "clusters:create",
                "clusters:delete",
                "tokens:read",
            ],
        )
        .await;
    app.sql("update console_token_grants set permissions = permissions || array['clusters:admin', 'tokens:admin', 'audit:read', 'teams:lead', 'usage:read']")
        .await;
    assert_eq!(app.create(&token, &own).await.status, 201);
    app.cached(&[&foreign, &own]).await;
    assert_eq!(app.get("/api/v1/audit", &token).await.status, 403);
    let all = "/api/v1/usage?scope=all";
    assert_eq!(app.get(all, &token).await.status, 404);
    assert_eq!(app.delete(&token, &foreign).await.status, 404);
    let tokens = app.get("/api/v1/tokens", &token).await;
    let items = tokens.body["items"].as_array().unwrap();
    assert_eq!(items.len(), 1, "{}", tokens.text);
    assert_eq!(items[0]["permissions"].as_array().unwrap().len(), 4);

    let usage = app.get("/api/v1/usage", &token).await;
    assert_eq!(usage.body["quota"]["granted"]["clusters"], 1);
    let r = app.mcp(&token, "get_usage", json!({})).await;
    let v = &r.body["result"]["structuredContent"];
    assert_eq!(v["scope"], format!("owner:{root}"), "{}", r.text);
    for t in [&admin, STATIC_ADMIN] {
        assert_eq!(app.get("/api/v1/audit", t).await.status, 200);
        assert_eq!(app.get(all, t).await.status, 200);
    }
}

#[tokio::test]
async fn only_an_administrator_revokes_all_tokens_of_somebody_else() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (pat, quinn) = (unique("pat"), unique("quinn"));
    let pat_t = app.idp.jwt(&pat, &["dev"]);
    let quinn_t = app.idp.jwt(&quinn, &["dev"]);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let (one, _) = app.api_token(&pat_t, &["clusters:read"]).await;
    let (two, _) = app.api_token(&pat_t, &["clusters:read"]).await;
    let (other, _) = app
        .api_token(&quinn_t, &["clusters:read", "tokens:write"])
        .await;
    let path = format!("/api/v1/tokens?owner={pat}");
    for t in [&quinn_t, &other] {
        let r = app.call(Method::DELETE, &path, t, None).await;
        assert_eq!((r.status, code(&r)), (403, "forbidden"), "{}", r.text);
    }
    let r = app
        .call(Method::DELETE, "/api/v1/tokens", &admin, None)
        .await;
    assert_eq!(r.status, 400, "{}", r.text);
    assert_eq!(app.get("/api/v1/me", &one).await.status, 200);
    let r = app.call(Method::DELETE, &path, &admin, None).await;
    assert_eq!(r.body, json!({"revoked": 2}), "{}", r.text);
    for (t, status) in [(&one, 401), (&two, 401), (&other, 200)] {
        assert_eq!(app.get("/api/v1/me", t).await.status, status);
    }
    let events = app.audit_events("token.revoke").await;
    assert_eq!(events.len(), 1);
    assert_eq!(events[0]["detail"]["owner"], pat);
    assert_eq!(events[0]["detail"]["ids"].as_array().unwrap().len(), 2);
    let own = format!("/api/v1/tokens?owner={quinn}");
    let r = app.call(Method::DELETE, &own, &quinn_t, None).await;
    assert_eq!(r.body, json!({"revoked": 1}), "{}", r.text);
}

#[tokio::test]
async fn a_change_to_a_foreign_cluster_needs_its_audit_record() {
    let env = env_or_skip!();
    let app = env.app().await;
    let rita = app.idp.jwt(&unique("rita"), &["dev", "pay"]);
    let admin = app.idp.jwt(&unique("root"), &["ops"]);
    let lead = app.idp.jwt(&unique("lea"), &["pay-lead"]);
    let (name, second) = (unique("aud"), unique("aud"));
    for n in [&name, &second] {
        assert_eq!(app.create_in(&rita, n, &app.pay).await.status, 201);
    }
    assert_eq!(app.delete(&lead, &second).await.status, 202);
    assert_eq!(app.audit_events("cluster.delete").await.len(), 1);
    app.break_audit().await;
    let path = format!("/api/v1/clusters/{name}");
    for t in [&admin, &lead, STATIC_ADMIN] {
        for r in [
            app.delete(t, &name).await,
            app.post(&format!("{path}/keep"), t, json!({})).await,
        ] {
            assert_eq!((r.status, code(&r)), (503, "unavailable"), "{}", r.text);
        }
    }
    let r = app.get(&path, &rita).await;
    assert_eq!(r.body["deleting"], false, "{}", r.text);
    assert_eq!(r.body["lastActivity"], Value::Null, "{}", r.text);
    assert_eq!(app.delete(&rita, &name).await.status, 202, "their own");
}
