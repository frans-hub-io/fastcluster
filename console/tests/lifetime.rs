//! When clusters end, what counts as activity, and the messages to the webhook, with a clock that the tests move.

mod common;

use std::collections::{HashMap, VecDeque};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use axum::Router;
use axum::body::Bytes;
use axum::extract::State;
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use chrono::{DateTime, SecondsFormat, TimeDelta, Utc};
use common::*;
use fastcluster_console::config::{Config, Webhook};
use fastcluster_console::crd::VirtualCluster;
use fastcluster_console::model::Sensitive;
use fastcluster_console::{lease, notices};
use k8s_openapi::api::coordination::v1::Lease;
use kube::api::{Api, DeleteParams, Patch, PostParams};
use ring::hmac;
use serde_json::{Value, json};

const SECRET: &str = "a-key-for-the-signature-with-40-letters-";
const PRIVATE_PATH: &str = "/hooks/part-of-the-address-that-nobody-may-see";
const ACTIVITY: &str = "fastcluster.franshub.io/last-activity";

/// What the receiver does with a message.
#[derive(Clone, Copy)]
enum Answer {
    Status(u16),
    Redirect,
    Nothing,
    Endless,
}

#[derive(Clone)]
struct Receiver {
    origin: String,
    got: Arc<Mutex<Vec<(String, HeaderMap, Bytes)>>>,
    /// Answers for the next messages about a cluster; every other message is accepted. The tests share the clusters.
    next: Arc<Mutex<HashMap<String, VecDeque<Answer>>>>,
}

async fn receive(
    State(r): State<Receiver>,
    uri: axum::http::Uri,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let message: Value = serde_json::from_slice(&body).unwrap();
    r.got.lock().unwrap().push((uri.to_string(), headers, body));
    let answer = {
        let mut next = r.next.lock().unwrap();
        let of = next.get_mut(message["cluster"].as_str().unwrap());
        of.and_then(VecDeque::pop_front)
    };
    match answer.unwrap_or(Answer::Status(204)) {
        Answer::Status(status) => StatusCode::from_u16(status).unwrap().into_response(),
        Answer::Redirect => (
            StatusCode::TEMPORARY_REDIRECT,
            [("location", format!("{}/elsewhere", r.origin))],
        )
            .into_response(),
        Answer::Nothing => std::future::pending().await,
        Answer::Endless => {
            let chunks = futures::stream::repeat_with(|| {
                Ok::<_, std::io::Error>(Bytes::from(vec![b'x'; 65536]))
            });
            axum::body::Body::from_stream(chunks).into_response()
        }
    }
}

impl Receiver {
    async fn start() -> Self {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let r = Self {
            origin: format!("http://{}", listener.local_addr().unwrap()),
            got: Arc::default(),
            next: Arc::default(),
        };
        let app = Router::new().fallback(receive).with_state(r.clone());
        tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
        r
    }

    fn answers(&self, cluster: &str, list: &[Answer]) {
        let list = list.iter().copied().collect();
        self.next.lock().unwrap().insert(cluster.into(), list);
    }

    /// The edit of a configuration that sends to this receiver.
    fn configure(&self) -> impl FnOnce(&mut Config) + use<> {
        let file = std::env::temp_dir().join(unique("webhook-key"));
        std::fs::write(&file, format!("{SECRET}\n")).unwrap();
        let url = format!("{}{PRIVATE_PATH}", self.origin);
        move |c| {
            c.notifications.webhook = Some(Webhook {
                url: Sensitive::new(url),
                secret_file: file,
                ca_file: None,
            });
        }
    }

    /// The messages about one cluster. Every one is signed, goes to the configured address and carries no other secret.
    fn about(&self, cluster: &str) -> Vec<Value> {
        let key = hmac::Key::new(hmac::HMAC_SHA256, SECRET.as_bytes());
        let mut found = Vec::new();
        for (uri, headers, body) in self.got.lock().unwrap().iter() {
            assert_eq!(uri, PRIVATE_PATH);
            let signature = headers[notices::SIGNATURE].to_str().unwrap();
            let hex = signature.strip_prefix("sha256=").unwrap();
            assert_eq!(hex.len(), 64);
            let bytes: Vec<u8> = (0..32)
                .map(|i| u8::from_str_radix(&hex[2 * i..2 * i + 2], 16).unwrap())
                .collect();
            hmac::verify(&key, body, &bytes).unwrap();
            let mut names: Vec<&str> = headers.keys().map(|k| k.as_str()).collect();
            names.sort_unstable();
            let known = [
                "accept",
                "content-length",
                "content-type",
                "host",
                "user-agent",
                "x-fastcluster-signature",
            ];
            assert_eq!(names, known);
            let message: Value = serde_json::from_slice(body).unwrap();
            if message["cluster"] == cluster {
                found.push(message);
            }
        }
        found
    }

    /// The events about a cluster, a warning with its name.
    fn told(&self, cluster: &str) -> Vec<String> {
        let name = |m: Value| match m["warning"].as_str() {
            Some(warning) => warning.to_string(),
            None => m["event"].as_str().unwrap().to_string(),
        };
        self.about(cluster).into_iter().map(name).collect()
    }
}

fn text(t: DateTime<Utc>) -> String {
    t.to_rfc3339_opts(SecondsFormat::Secs, true)
}

fn clusters(app: &App) -> Api<VirtualCluster> {
    Api::all(app.admin.clone())
}

/// Creates a cluster past the console, so that its lifetime is free.
async fn cluster(apps: &[&App], prefix: &str, lifetime: Value) -> String {
    let name = unique(prefix);
    let vc = json!({
        "apiVersion": "fastcluster.franshub.io/v1beta1", "kind": "VirtualCluster",
        "metadata": {"name": name},
        "spec": {"owner": {"kind": "User", "name": "ann@example.com"}, "team": apps[0].pay, "lifetime": lifetime,
            "budget": {"cpu": "1", "memory": "1Gi", "storage": "1Gi", "pods": 5}},
    });
    let vc = serde_json::from_value(vc).unwrap();
    clusters(apps[0])
        .create(&PostParams::default(), &vc)
        .await
        .unwrap();
    for app in apps {
        app.cached(&[&name]).await;
    }
    name
}

/// Writes the status as the operator does and waits until every replica has seen it.
async fn status(apps: &[&App], name: &str, status: Value) {
    let patch = Patch::Merge(json!({"status": status}));
    let done = clusters(apps[0])
        .patch_status(name, &Default::default(), &patch)
        .await
        .unwrap();
    for app in apps {
        app.has_version(name, done.metadata.resource_version.as_deref())
            .await;
    }
}

async fn ends(apps: &[&App], name: &str, reason: &str, at: DateTime<Utc>) {
    let end = json!({"expiresAt": text(at), "expiryReason": reason});
    status(apps, name, end).await;
}

/// Every replica looks at the clusters and delivers, at the same time and more than once.
async fn at(apps: &[&App], now: DateTime<Utc>) {
    for _ in 0..2 {
        let looks = apps.iter().map(|a| notices::look(&a.state, now));
        futures::future::try_join_all(looks).await.unwrap();
        let sends = apps.iter().map(|a| notices::deliver(&a.state, now));
        futures::future::try_join_all(sends).await.unwrap();
    }
}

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

async fn activity(app: &App, name: &str) -> Option<String> {
    let vc = clusters(app).get(name).await.unwrap();
    vc.metadata.annotations.unwrap_or_default().remove(ACTIVITY)
}

#[tokio::test]
async fn the_profile_sets_the_lifetime_and_every_answer_shows_the_end() {
    let env = env_or_skip!();
    let app = env.app().await;
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let name = unique("life");
    let r = app.create(&ann, &name).await;
    assert_eq!(r.status, 201, "{}", r.text);
    let vc = clusters(&app).get(&name).await.unwrap();
    let lifetime = serde_json::to_value(vc.spec.lifetime).unwrap();
    assert_eq!(lifetime, json!({"idleTimeout": "1d", "maxAge": "7d"}));
    let created = &app.audit_events("cluster.create").await[0]["detail"];
    assert_eq!(
        (&created["idleTimeout"], &created["maxAge"]),
        (&json!("1d"), &json!("7d"))
    );
    let r = app.get("/api/v1/profiles", &ann).await;
    let idle = |i: usize| r.body["items"][i]["idleTimeout"].clone();
    assert_eq!((idle(0), idle(1)), (json!("1d"), Value::Null));

    let path = format!("/api/v1/clusters/{name}");
    let end = Utc::now() + TimeDelta::hours(5);
    let since = Utc::now() - TimeDelta::hours(7);
    let expiring = json!([{"type": "Expiring", "status": "True", "reason": "Idle", "message": "m",
        "lastTransitionTime": text(since)}]);
    let told = json!({"expiresAt": text(end), "expiryReason": "Idle", "lastActivity": text(end - TimeDelta::days(1)),
        "idleNoticeSince": text(since), "conditions": expiring});
    status(&[&app], &name, told).await;
    let shows = |c: &Value, at: DateTime<Utc>, reason: &str, expiring: bool| {
        assert_eq!(
            (&c["expiresAt"], &c["expiryReason"], &c["expiring"]),
            (&json!(text(at)), &json!(reason), &json!(expiring)),
            "{c}"
        );
        assert_eq!(
            (&c["idleTimeout"], &c["maxAge"]),
            (&json!("1d"), &json!("7d"))
        );
    };
    shows(&app.get(&path, &ann).await.body, end, "Idle", true);
    let list = app.get("/api/v1/clusters", &ann).await;
    shows(&list.body["items"][0], end, "Idle", true);
    let r = app.mcp(&ann, "list_clusters", json!({})).await;
    let items = &r.body["result"]["structuredContent"]["items"];
    shows(&items[0], end, "Idle", true);
    let r = app.mcp(&ann, "get_cluster", json!({"name": name})).await;
    let shown = &r.body["result"]["structuredContent"]["cluster"];
    shows(shown, end, "Idle", true);

    // Keeping it moves the end at once, before the operator has looked.
    let r = app.mcp(&ann, "keep_cluster", json!({"name": name})).await;
    let kept = &r.body["result"]["structuredContent"];
    let at = kept["lastActivity"].as_str().unwrap();
    let at = at.parse::<DateTime<Utc>>().unwrap();
    shows(kept, at + TimeDelta::days(1), "Idle", false);
}

#[tokio::test]
async fn only_a_credential_keep_and_a_new_owner_are_activity() {
    let env = env_or_skip!();
    let app = env.app().await;
    let (owner, stranger) = (unique("ann"), unique("bob"));
    let ann = app.idp.jwt(&owner, &["dev", "pay"]);
    let bob = app.idp.jwt(&stranger, &["dev"]);
    let ops = app.idp.jwt(&unique("ops"), &["ops"]);
    let mut names = Vec::new();
    for _ in 0..3 {
        let name = unique("used");
        let r = app.create_in(&ann, &name, &app.pay).await;
        assert_eq!(r.status, 201, "{}", r.text);
        app.operator(&name).await;
        names.push(name);
    }
    for name in &names {
        let path = format!("/api/v1/clusters/{name}");
        for read in [
            path.clone(),
            format!("{path}/events"),
            format!("{path}/kubeconfig"),
            "/api/v1/clusters".into(),
            "/api/v1/usage".into(),
        ] {
            let r = app.get(&read, &ann).await;
            assert_eq!(r.status, 200, "{read}: {}", r.text);
        }
        for tool in ["get_cluster", "get_kubeconfig"] {
            let r = app.mcp(&ann, tool, json!({"name": name})).await;
            assert!(r.body["result"].is_object(), "{}", r.text);
        }
        assert_eq!(app.credential(&bob, name).await.status, 404);
        assert_eq!(app.credential(&ops, name).await.status, 403);
        let r = app.post(&format!("{path}/keep"), &bob, json!({})).await;
        assert_eq!(r.status, 404);
        assert_eq!(activity(&app, name).await, None, "nobody has used {name}");
    }
    let path = format!("/api/v1/clusters/{}/keep", names[0]);
    assert_eq!(app.post(&path, &ann, json!({})).await.status, 200);
    assert_eq!(app.credential(&ann, &names[1]).await.status, 200);
    let r = app.give(&ann, &names[2], json!({"kind": "Team"})).await;
    assert_eq!(r.status, 200, "{}", r.text);
    for name in &names {
        assert!(activity(&app, name).await.is_some(), "{name}");
    }
}

#[tokio::test]
async fn each_warning_comes_once_and_signed_from_several_replicas_and_after_a_restart() {
    let env = env_or_skip!();
    let receiver = Receiver::start().await;
    let one = env.app_with(receiver.configure(), Faults::default()).await;
    let other = env
        .replica_with(&one.database, &one.idp, receiver.configure())
        .await;
    let both = [&one, &other];
    let name = cluster(&both, "old", json!({"maxAge": "30d", "idleTimeout": "7d"})).await;
    let short = cluster(&both, "short", json!({"maxAge": "24h"})).await;
    let forever = cluster(&both, "forever", json!({})).await;
    let end = Utc::now() + TimeDelta::days(30);
    ends(&both, &name, "MaxAge", end).await;
    ends(&both, &short, "MaxAge", end).await;

    let mut want: Vec<&str> = Vec::new();
    for (before, new) in [
        (TimeDelta::days(8), None),
        (TimeDelta::days(7), Some("7d")),
        (TimeDelta::days(2), None),
        (TimeDelta::hours(24), Some("24h")),
        (TimeDelta::hours(2), None),
        (TimeDelta::hours(1), Some("1h")),
        (TimeDelta::minutes(1), None),
    ] {
        at(&both, end - before).await;
        want.extend(new);
        assert_eq!(receiver.told(&name), want, "{before} before the end");
    }
    assert_eq!(receiver.told(&short), ["1h"], "24 hours are its whole life");
    assert!(receiver.told(&forever).is_empty());

    let messages = receiver.about(&name);
    let first = &messages[0];
    let uid = clusters(&one).get(&name).await.unwrap().metadata.uid;
    let at_text = text(end - TimeDelta::days(7));
    assert_eq!(
        *first,
        json!({
            "id": first["id"], "event": "cluster.expiring", "at": at_text, "cluster": name, "uid": uid,
            "owner": "ann@example.com", "ownerKind": "User", "team": one.pay, "endsAt": text(end),
            "reason": "MaxAge", "warning": "7d", "link": format!("{ORIGIN}/clusters/{name}"),
        })
    );
    assert_ne!(messages[1]["id"], first["id"]);

    let restarted = env
        .replica_with(&one.database, &one.idp, receiver.configure())
        .await;
    at(&[&restarted], end - TimeDelta::minutes(1)).await;
    assert_eq!(receiver.told(&name), want);
}

#[tokio::test]
async fn an_activity_forgets_the_warnings_and_a_late_notice_period_repeats_them() {
    let env = env_or_skip!();
    let receiver = Receiver::start().await;
    let app = env.app_with(receiver.configure(), Faults::default()).await;
    let app = [&app];
    let name = cluster(&app, "idle", json!({"idleTimeout": "7d"})).await;
    let end = Utc::now() + TimeDelta::days(7);
    ends(&app, &name, "Idle", end).await;
    at(&app, end - TimeDelta::hours(24)).await;
    assert_eq!(receiver.told(&name), ["24h"]);

    // The operator starts the notice period a little later, which is no new end.
    let begun = |at: DateTime<Utc>| json!({"idleNoticeSince": text(at)});
    let late = end - TimeDelta::hours(24) + TimeDelta::minutes(2);
    status(&app, &name, begun(late)).await;
    at(&app, end - TimeDelta::hours(23)).await;
    assert_eq!(receiver.told(&name), ["24h"]);

    // The next warning does not get through before somebody uses the cluster, so it never comes.
    receiver.answers(&name, &[Answer::Status(500)]);
    notices::look(&app[0].state, end - TimeDelta::minutes(50))
        .await
        .unwrap();
    notices::deliver(&app[0].state, end - TimeDelta::minutes(50))
        .await
        .unwrap();
    assert_eq!(receiver.told(&name), ["24h", "1h"]);
    let moved = end + TimeDelta::days(7);
    let used = json!({"expiresAt": text(moved), "expiryReason": "Idle", "idleNoticeSince": null});
    status(&app, &name, used).await;
    at(&app, end - TimeDelta::minutes(40)).await;
    at(&app, end).await;
    assert_eq!(receiver.told(&name), ["24h", "1h"]);
    at(&app, moved - TimeDelta::hours(24)).await;
    assert_eq!(receiver.told(&name), ["24h", "1h", "24h"]);

    // The console was away. Without a notice period nothing is announced, and a new one is a full one.
    at(&app, moved + TimeDelta::days(2)).await;
    assert_eq!(receiver.told(&name).len(), 3);
    let back = moved + TimeDelta::days(2);
    status(&app, &name, begun(back)).await;
    at(&app, back + TimeDelta::minutes(1)).await;
    assert_eq!(receiver.told(&name), ["24h", "1h", "24h", "24h"]);
    let last = receiver.about(&name).pop().unwrap();
    assert_eq!(last["endsAt"], text(back + TimeDelta::hours(24)));
}

#[tokio::test]
async fn a_message_is_tried_five_times_and_then_audited() {
    let env = env_or_skip!();
    let receiver = Receiver::start().await;
    let one = env.app_with(receiver.configure(), Faults::default()).await;
    let other = env
        .replica_with(&one.database, &one.idp, receiver.configure())
        .await;
    let both = [&one, &other];
    let name = cluster(&both, "deaf", json!({"maxAge": "30d"})).await;
    let end = Utc::now() + TimeDelta::days(30);
    ends(&both, &name, "MaxAge", end).await;
    let answers = [
        Answer::Redirect,
        Answer::Status(500),
        Answer::Status(404),
        Answer::Status(302),
        Answer::Redirect,
    ];
    receiver.answers(&name, &answers);
    let start = end - TimeDelta::hours(24);
    let mut tries = Vec::new();
    for minute in 0..120 {
        at(&both, start + TimeDelta::minutes(minute)).await;
        let count = receiver.about(&name).len();
        tries.resize(count, minute);
    }
    assert_eq!(tries, [0, 1, 6, 21, 51], "growing pauses, and an end");
    let sent = receiver.about(&name);
    assert!(sent.iter().all(|m| m == &sent[0]), "the same message");

    let failed = one.audit_events("notification.failed").await;
    let [failed] = &failed[..] else {
        panic!("{failed:?}");
    };
    assert_eq!(failed["principal"], "fastcluster-console");
    assert_eq!(failed["scope"], name);
    let detail = &failed["detail"];
    assert_eq!(
        (&detail["event"], &detail["attempts"], &detail["reason"]),
        (&json!("cluster.expiring"), &json!(5), &json!("status 307"))
    );
    // The next warning is a message of its own.
    at(&both, end - TimeDelta::minutes(55)).await;
    assert_eq!(receiver.told(&name).pop().unwrap(), "1h");
    let shown = format!("{}\n{}", one.audit_text().await, logs());
    assert!(!shown.contains(PRIVATE_PATH) && !shown.contains(SECRET));
}

#[tokio::test]
async fn a_receiver_that_hangs_or_never_ends_blocks_nothing() {
    let env = env_or_skip!();
    let receiver = Receiver::start().await;
    let app = env.app_with(receiver.configure(), Faults::default()).await;
    let all = [&app];
    let end = Utc::now() + TimeDelta::days(30);
    let now = end - TimeDelta::hours(24);
    let endless = cluster(&all, "endless", json!({"maxAge": "30d"})).await;
    ends(&all, &endless, "MaxAge", end).await;
    receiver.answers(&endless, &[Answer::Endless]);
    let sent = tokio::time::timeout(Duration::from_secs(5), at(&all, now)).await;
    sent.expect("the body of an answer is not read");
    assert_eq!(receiver.told(&endless), ["24h"]);

    let hanging = cluster(&all, "hanging", json!({"maxAge": "30d"})).await;
    ends(&all, &hanging, "MaxAge", end).await;
    receiver.answers(&hanging, &[Answer::Nothing]);
    notices::look(&app.state, now).await.unwrap();
    let state = app.state.clone();
    let sending = tokio::spawn(async move { notices::deliver(&state, now).await.unwrap() });
    for _ in 0..200 {
        if !receiver.about(&hanging).is_empty() {
            break;
        }
        tokio::time::sleep(Duration::from_millis(25)).await;
    }
    let ann = app.idp.jwt(&unique("ann"), &["dev"]);
    let quick = async {
        notices::look(&app.state, now).await.unwrap();
        notices::deliver(&app.state, now).await.unwrap();
        app.create(&ann, &unique("meanwhile")).await.status
    };
    let quick = tokio::time::timeout(Duration::from_secs(5), quick).await;
    assert_eq!(quick.expect("nothing waits for the receiver"), 201);
    assert!(!sending.is_finished());
    let sent = tokio::time::timeout(Duration::from_secs(12), sending).await;
    sent.expect("a try has an end").unwrap();
    assert_eq!(receiver.told(&hanging), ["24h"]);
    at(&all, now + TimeDelta::minutes(1)).await;
    assert_eq!(receiver.told(&hanging), ["24h", "24h"], "tried again");
}

#[tokio::test]
async fn an_expired_cluster_is_announced_when_it_is_gone_and_a_deleted_one_is_not() {
    let env = env_or_skip!();
    let receiver = Receiver::start().await;
    let one = env.app_with(receiver.configure(), Faults::default()).await;
    let other = env
        .replica_with(&one.database, &one.idp, receiver.configure())
        .await;
    let both = [&one, &other];
    let end = Utc::now() + TimeDelta::days(30);
    let mut names = Vec::new();
    for prefix in ["expired", "deleted", "slow", "away"] {
        let name = cluster(&both, prefix, json!({"maxAge": "30d"})).await;
        ends(&both, &name, "MaxAge", end).await;
        names.push(name);
    }
    let [expired, deleted, slow, away] = &names[..] else {
        panic!("{names:?}");
    };
    let hold = |finalizers: Value| Patch::Merge(json!({"metadata": {"finalizers": finalizers}}));
    let api = clusters(&one);
    let held = hold(json!(["example.com/hold"]));
    api.patch(slow, &Default::default(), &held).await.unwrap();
    at(&both, end - TimeDelta::hours(1)).await;

    // Somebody deletes two before their end. One takes until after it.
    for name in [deleted, slow] {
        api.delete(name, &DeleteParams::default()).await.unwrap();
    }
    gone(&both, deleted).await;
    for app in &both {
        for _ in 0..200 {
            let vc = app.state.clusters.cached_get(slow).unwrap();
            if vc.metadata.deletion_timestamp.is_some() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
    }
    at(&both, end - TimeDelta::minutes(30)).await;
    api.patch(slow, &Default::default(), &hold(Value::Null))
        .await
        .unwrap();
    api.delete(expired, &DeleteParams::default()).await.unwrap();
    for name in [slow, expired] {
        gone(&both, name).await;
    }
    at(&both, end + TimeDelta::minutes(1)).await;
    at(&both, end + TimeDelta::minutes(2)).await;
    assert_eq!(receiver.told(expired), ["1h", "cluster.expired"]);
    let message = receiver.about(expired).pop().unwrap();
    assert_eq!(
        (&message["endsAt"], &message["reason"], &message["link"]),
        (&json!(text(end)), &json!("MaxAge"), &Value::Null)
    );
    assert_eq!(receiver.told(deleted), ["1h"]);
    assert_eq!(receiver.told(slow), ["1h"]);
    // Nobody wants to hear days later what happened while the console was away.
    api.delete(away, &DeleteParams::default()).await.unwrap();
    gone(&both, away).await;
    at(&both, end + TimeDelta::days(3)).await;
    assert_eq!(receiver.told(away), ["1h"]);
}

#[tokio::test]
async fn the_running_console_warns_by_itself_and_only_with_a_webhook() {
    let env = env_or_skip!();
    let receiver = Receiver::start().await;
    let one = env.app_with(receiver.configure(), Faults::default()).await;
    let other = env
        .replica_with(&one.database, &one.idp, receiver.configure())
        .await;
    let quiet = env.replica(&one.database, &one.idp).await;
    let name = cluster(&[&one, &other, &quiet], "live", json!({"maxAge": "2d"})).await;
    let end = Utc::now() + TimeDelta::minutes(30);
    ends(&[&one, &other, &quiet], &name, "MaxAge", end).await;
    let done = tokio::time::timeout(Duration::from_secs(2), notices::run(quiet.state.clone()));
    done.await.expect("nothing to do without a webhook");
    let running: Vec<_> = [&one, &other]
        .map(|a| tokio::spawn(notices::run(a.state.clone())))
        .into();
    tokio::time::sleep(Duration::from_secs(12)).await;
    assert_eq!(receiver.told(&name), ["1h"]);
    for app in [&one, &other] {
        app.state.stop.cancel();
    }
    for task in running {
        let ended = tokio::time::timeout(Duration::from_secs(5), task).await;
        ended.expect("it stops with the console").unwrap();
    }
}

#[tokio::test]
async fn a_message_that_its_receiver_must_refuse_for_its_age_is_not_sent_but_recorded() {
    let env = env_or_skip!();
    let receiver = Receiver::start().await;
    let app = env.app_with(receiver.configure(), Faults::default()).await;
    let all = [&app];
    let end = Utc::now() + TimeDelta::days(30);
    let start = end - TimeDelta::hours(24);
    let mut names = Vec::new();
    for prefix in ["late", "never"] {
        let name = cluster(&all, prefix, json!({"maxAge": "30d"})).await;
        ends(&all, &name, "MaxAge", end).await;
        names.push(name);
    }
    // Two tries fail for the first, and there is none for the second. Then the console is away.
    let failing = [Answer::Status(500), Answer::Status(500)];
    receiver.answers(&names[0], &failing);
    notices::look(&app.state, start).await.unwrap();
    app.sql("update console_deliveries set next_at = next_at + interval '1 day' where cluster like 'never%'")
        .await;
    for minute in [0, 114] {
        let now = start + TimeDelta::minutes(minute);
        notices::deliver(&app.state, now).await.unwrap();
    }
    assert_eq!(receiver.told(&names[0]).len(), 2, "still young enough");

    // The audit log does not take the record at first.
    let back = start + TimeDelta::hours(30);
    app.sql("alter table platform_audit rename to away").await;
    notices::deliver(&app.state, back).await.unwrap();
    app.sql("alter table away rename to platform_audit").await;
    assert!(app.audit_events("notification.failed").await.is_empty());
    for minute in [2, 4, 6] {
        let now = back + TimeDelta::minutes(minute);
        notices::deliver(&app.state, now).await.unwrap();
    }
    assert_eq!(receiver.told(&names[0]).len(), 2);
    assert!(receiver.told(&names[1]).is_empty());
    let failed = app.audit_events("notification.failed").await;
    for (name, attempts) in [(&names[0], 2), (&names[1], 0)] {
        let of: Vec<_> = failed.iter().filter(|e| e["scope"] == **name).collect();
        let [one] = &of[..] else {
            panic!("{name}: {failed:?}");
        };
        let detail = &one["detail"];
        assert_eq!(
            (&detail["attempts"], &detail["reason"]),
            (&json!(attempts), &json!("too old"))
        );
    }
}

#[tokio::test]
async fn while_the_identity_provider_is_away_the_lease_is_not_renewed() {
    let env = env_or_skip!();
    let app = env.app().await;
    let name = unique("lease");
    let admin: Api<Lease> = Api::namespaced(app.admin.clone(), "default");
    let console: Api<Lease> = Api::default_namespaced(app.state.clusters.client());
    let empty = serde_json::from_value(json!({"metadata": {"name": name}})).unwrap();
    admin.create(&Default::default(), &empty).await.unwrap();
    let start = Utc::now();
    let turn = async |seconds: i64| {
        let now = start + TimeDelta::seconds(seconds);
        lease::turn(&app.state, &console, &name, now).await.is_ok()
    };
    // The seconds of acquireTime and renewTime.
    let times = async || {
        let spec = admin.get(&name).await.unwrap().spec.unwrap();
        [spec.acquire_time, spec.renew_time]
            .map(|t| (t.unwrap().0.as_microsecond() - start.timestamp_micros()) / 1_000_000)
    };
    let quick = tokio::time::timeout(Duration::from_secs(4), turn(0)).await;
    assert!(quick.expect("a provider that answers holds nothing up"));
    assert_eq!(times().await, [0, 0]);

    app.idp.change(|d| d.away = true);
    for seconds in [30, 60, 90] {
        assert!(!turn(seconds).await);
    }
    assert_eq!(times().await, [0, 0]);
    app.idp.change(|d| d.away = false);
    assert!(turn(120).await);
    assert_eq!(times().await, [0, 120], "a short failure is no gap");

    app.idp.change(|d| d.hangs = true);
    let bounded = tokio::time::timeout(Duration::from_secs(10), turn(150)).await;
    assert!(!bounded.expect("the question has an end"));
    app.idp.change(|d| d.hangs = false);
    assert!(app.state.ready().await, "the console itself is well");
    assert!(turn(420).await);
    assert_eq!(
        times().await,
        [420, 420],
        "every notice period starts again"
    );

    // A provider that signs nobody in is not seen.
    app.idp.change(|d| d.fails = Some((500, "server_error")));
    assert!(turn(450).await);
}

#[tokio::test]
async fn a_rehearsal_is_told_to_people_and_to_programs() {
    let env = env_or_skip!();
    for minutes in [60, 1] {
        let app = env
            .app_with(|c| c.lifetime_hour_minutes = minutes, Faults::default())
            .await;
        let ann = app.idp.jwt(&unique("ann"), &["dev"]);
        let name = unique("life");
        assert_eq!(app.create(&ann, &name).await.status, 201);
        let info = app.get("/api/v1/info", &ann).await;
        assert_eq!(info.body["lifetimeHourMinutes"], minutes);
        for (tool, args) in [
            ("list_clusters", json!({})),
            ("get_cluster", json!({"name": name})),
        ] {
            let r = app.mcp(&ann, tool, args).await;
            let told = &r.body["result"]["structuredContent"];
            assert_eq!(told["lifetimeHourMinutes"], minutes, "{}", r.text);
        }
    }
}
