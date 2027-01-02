//! Messages to the webhook of the administrator before a cluster ends and after it has ended. One replica at a time looks at
//! the clusters and writes each message into the database in the transaction that remembers it, so it is there once, also
//! after a restart. Any replica delivers it.

use std::collections::{HashMap, HashSet};
use std::path::PathBuf;
use std::time::Duration;

use anyhow::{Context, bail};
use axum::http::header;
use chrono::{DateTime, SecondsFormat, TimeDelta, Utc};
use franshub_access::{AuditEvent, AuditStore};
use futures::StreamExt;
use ring::hmac;
use serde_json::json;
use sqlx::{PgConnection, Row};
use tokio::time::{Interval, MissedTickBehavior};
use url::Url;
use uuid::Uuid;

use crate::app::AppState;
use crate::cluster::version;
use crate::config;
use crate::crd::VirtualCluster;
use crate::lifetime::{Ending, ending, length};
use crate::model::{Sensitive, bounded};
use crate::service::{name_of, parse_time, uid_of};

pub const SIGNATURE: &str = "X-FastCluster-Signature";
const LOCK: i64 = 0x6661_7374_636c_7503;
const LOOK_EVERY: Duration = Duration::from_secs(30);
const DELIVER_EVERY: Duration = Duration::from_secs(10);
const TIMEOUT: Duration = Duration::from_secs(10);
const CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
const SHORTEST_KEY: usize = 32;
/// Messages that one replica takes at a time, and how many it sends together.
const BATCH: usize = 16;
const TOGETHER: usize = 4;
/// Longer than a batch can take. Then the message is free for another try, because the replica that took it is gone.
const TAKEN_MINUTES: i64 = 1;
/// The pauses after a failed try. After the last one there is one more try.
const PAUSES_MINUTES: [i64; 4] = [1, 5, 15, 30];
/// Hours before the end, the shortest first.
const WARNINGS: [(i32, &str); 3] = [(1, "1h"), (24, "24h"), (7 * 24, "7d")];
/// How much the clocks may differ, as in the operator.
const CLOCKS: TimeDelta = TimeDelta::minutes(3);
/// A receiver refuses a message after two hours. The rest is for the clocks and for the way.
const TOO_OLD: TimeDelta = TimeDelta::minutes(115);
/// Older memories are of no use.
const FORGET: TimeDelta = TimeDelta::days(1);

pub const SCHEMA: &[&str] = &[
    "create table if not exists console_notices (uid text primary key, version bigint not null, cluster text not null, owner_kind text not null, owner text not null, team text, ends_at timestamptz, reason text, warned bigint, warned_for timestamptz, closed_at timestamptz)",
    "create table if not exists console_deliveries (id uuid primary key, uid text not null, cluster text not null, event text not null, body text not null, attempts integer not null default 0, next_at timestamptz not null, created_at timestamptz not null, failed text)",
    "create index if not exists console_deliveries_next on console_deliveries (next_at)",
];

/// The receiver. Its address may hold a secret, so no message of the console shows it.
pub struct Webhook {
    url: Url,
    secret_file: PathBuf,
    http: reqwest::Client,
}

impl Webhook {
    pub fn new(cfg: &config::Webhook) -> anyhow::Result<Self> {
        let url = cfg.address()?;
        franshub_http::install_crypto_provider();
        let mut http = reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .connect_timeout(CONNECT_TIMEOUT)
            .timeout(TIMEOUT)
            .user_agent(concat!("fastcluster-console/", env!("CARGO_PKG_VERSION")));
        // A proxy would see the message and its signature in plain text.
        if url.scheme() == "http" {
            http = http.no_proxy();
        }
        if let Some(path) = &cfg.ca_file {
            let pem = std::fs::read(path).context("notifications.webhook.caFile")?;
            for c in reqwest::Certificate::from_pem_bundle(&pem)? {
                http = http.add_root_certificate(c);
            }
        }
        let webhook = Self {
            url,
            secret_file: cfg.secret_file.clone(),
            http: http.build()?,
        };
        webhook.key().context("notifications.webhook.secretFile")?;
        Ok(webhook)
    }

    fn key(&self) -> anyhow::Result<hmac::Key> {
        let secret = Sensitive::new(std::fs::read_to_string(&self.secret_file)?);
        let secret = secret.expose().trim().as_bytes();
        if secret.len() < SHORTEST_KEY {
            bail!("the key has less than {SHORTEST_KEY} characters");
        }
        Ok(hmac::Key::new(hmac::HMAC_SHA256, secret))
    }

    /// The error has no text of the receiver and not its address.
    async fn send(&self, body: String) -> Result<(), String> {
        let key = self.key().map_err(|_| "the key cannot be read")?;
        let signature = hmac::sign(&key, body.as_bytes());
        let hex: String = signature
            .as_ref()
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect();
        let request = self
            .http
            .post(self.url.clone())
            .header(header::CONTENT_TYPE, "application/json")
            .header(SIGNATURE, format!("sha256={hex}"))
            .body(body);
        // The answer is dropped with its body unread.
        match request.send().await {
            Ok(answer) if answer.status().is_success() => Ok(()),
            Ok(answer) => Err(format!("status {}", answer.status().as_u16())),
            Err(e) if e.is_timeout() => Err("no answer in time".into()),
            Err(_) => Err("no connection".into()),
        }
    }
}

/// What the console remembers of a cluster, also when it is gone.
#[derive(Clone, Debug, PartialEq)]
struct Notice {
    uid: String,
    version: i64,
    cluster: String,
    owner_kind: String,
    owner: String,
    team: Option<String>,
    ends_at: Option<DateTime<Utc>>,
    reason: Option<String>,
    /// The shortest warning so far, in hours, and the end that it was about.
    warned: Option<i64>,
    warned_for: Option<DateTime<Utc>>,
    closed: bool,
}

fn notice(r: &sqlx::postgres::PgRow) -> sqlx::Result<Notice> {
    let closed: Option<DateTime<Utc>> = r.try_get("closed_at")?;
    Ok(Notice {
        uid: r.try_get("uid")?,
        version: r.try_get("version")?,
        cluster: r.try_get("cluster")?,
        owner_kind: r.try_get("owner_kind")?,
        owner: r.try_get("owner")?,
        team: r.try_get("team")?,
        ends_at: r.try_get("ends_at")?,
        reason: r.try_get("reason")?,
        warned: r.try_get("warned")?,
        warned_for: r.try_get("warned_for")?,
        closed: closed.is_some(),
    })
}

/// The shortest warning whose time has come. One that is as long as the lifetime would come after every use.
fn due(remaining: TimeDelta, length: TimeDelta, hour: TimeDelta) -> Option<(i32, &'static str)> {
    let fits = |hours: i32| {
        let ahead = hour * hours;
        remaining <= ahead && ahead < length
    };
    let found = WARNINGS.into_iter().find(|(hours, _)| fits(*hours));
    found.filter(|_| remaining > TimeDelta::zero())
}

impl Notice {
    /// The state of a cluster now, and whether its end has moved since the last warning.
    fn of(
        vc: &VirtualCluster,
        end: Option<Ending>,
        before: Option<&Notice>,
        hour: TimeDelta,
    ) -> (Self, bool) {
        let owner = &vc.spec.owner;
        let warned_for = before.and_then(|b| b.warned_for);
        // The start of a notice period moves an end by minutes, an activity after a warning by about an hour at least.
        let moved = match (warned_for, end) {
            (Some(was), Some(end)) => (was - end.at).abs() >= hour / 2,
            (Some(_), None) => true,
            (None, _) => false,
        };
        let new = Self {
            uid: uid_of(vc).into(),
            version: i64::try_from(version(&vc.metadata)).unwrap_or(i64::MAX),
            cluster: bounded(name_of(vc), 64),
            owner_kind: format!("{:?}", owner.kind),
            owner: bounded(&owner.name, 253),
            team: vc.spec.team.as_deref().map(|t| bounded(t, 63)),
            ends_at: end.map(|e| e.at),
            reason: end.map(|e| e.reason.as_str().into()),
            warned: before.and_then(|b| b.warned).filter(|_| !moved),
            warned_for: warned_for.filter(|_| !moved),
            closed: false,
        };
        (new, moved)
    }

    async fn store(&self, tx: &mut PgConnection) -> sqlx::Result<()> {
        sqlx::query("insert into console_notices (uid, version, cluster, owner_kind, owner, team, ends_at, reason, warned, warned_for) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) on conflict (uid) do update set version = excluded.version, owner_kind = excluded.owner_kind, owner = excluded.owner, team = excluded.team, ends_at = excluded.ends_at, reason = excluded.reason, warned = excluded.warned, warned_for = excluded.warned_for")
            .bind(&self.uid)
            .bind(self.version)
            .bind(&self.cluster)
            .bind(&self.owner_kind)
            .bind(&self.owner)
            .bind(&self.team)
            .bind(self.ends_at)
            .bind(&self.reason)
            .bind(self.warned)
            .bind(self.warned_for)
            .execute(tx)
            .await
            .map(|_| ())
    }

    async fn forget_warnings(&self, tx: &mut PgConnection) -> sqlx::Result<()> {
        sqlx::query("delete from console_deliveries where uid = $1 and event = 'cluster.expiring'")
            .bind(&self.uid)
            .execute(tx)
            .await
            .map(|_| ())
    }

    /// The cluster is gone or being deleted. The row stays for a day, because the cache of another replica may be behind.
    async fn close(&self, tx: &mut PgConnection, now: DateTime<Utc>) -> sqlx::Result<()> {
        self.forget_warnings(tx).await?;
        sqlx::query("update console_notices set closed_at = $2 where uid = $1")
            .bind(&self.uid)
            .bind(now)
            .execute(tx)
            .await
            .map(|_| ())
    }

    /// The body is stored as it is sent, so that every try has the same id and the same signature.
    async fn announce(
        &self,
        tx: &mut PgConnection,
        now: DateTime<Utc>,
        event: &str,
        warning: Option<&str>,
        origin: &str,
    ) -> sqlx::Result<()> {
        let id = Uuid::now_v7();
        let time = |t: DateTime<Utc>| t.to_rfc3339_opts(SecondsFormat::Secs, true);
        let link = warning.map(|_| format!("{origin}/clusters/{}", self.cluster));
        let body = json!({
            "id": id,
            "event": event,
            "at": time(now),
            "cluster": self.cluster,
            "uid": self.uid,
            "owner": self.owner,
            "ownerKind": self.owner_kind,
            "team": self.team,
            "endsAt": self.ends_at.map(time),
            "reason": self.reason,
            "warning": warning,
            "link": link,
        });
        sqlx::query("insert into console_deliveries (id, uid, cluster, event, body, next_at, created_at) values ($1, $2, $3, $4, $5, $6, $6)")
            .bind(id)
            .bind(&self.uid)
            .bind(&self.cluster)
            .bind(event)
            .bind(body.to_string())
            .bind(now)
            .execute(tx)
            .await
            .map(|_| ())
    }
}

/// The clusters that the console remembers and that do not exist any more. The cache alone does not decide that.
async fn gone(s: &AppState, cached: &HashSet<&str>) -> anyhow::Result<Vec<String>> {
    let mut missing: Vec<String> =
        sqlx::query_scalar("select uid from console_notices where closed_at is null")
            .fetch_all(s.db.pool())
            .await?;
    missing.retain(|uid| !cached.contains(uid.as_str()));
    if !missing.is_empty() {
        let live = s.clusters.live_list().await;
        let live = live.map_err(|_| anyhow::anyhow!("the clusters cannot be read"))?;
        let live: HashSet<&str> = live.iter().map(uid_of).collect();
        missing.retain(|uid| !live.contains(uid.as_str()));
    }
    Ok(missing)
}

/// Looks at every cluster once and writes the messages that are due. An unchanged cluster writes nothing.
pub async fn look(s: &AppState, now: DateTime<Utc>) -> anyhow::Result<()> {
    if !s.clusters.ready() || s.clusters.stale_since().is_some() {
        return Ok(());
    }
    let all = s.clusters.cached_list();
    let all = all.map_err(|_| anyhow::anyhow!("the clusters are not there yet"))?;
    let gone = gone(s, &all.iter().map(|vc| uid_of(vc)).collect()).await?;
    let origin = s.cfg.origin();
    let hour = s.cfg.lifetime_hour();

    let mut tx = s.db.pool().begin().await?;
    let alone: bool = sqlx::query_scalar("select pg_try_advisory_xact_lock($1)")
        .bind(LOCK)
        .fetch_one(&mut *tx)
        .await?;
    if !alone {
        return Ok(());
    }
    sqlx::query("delete from console_notices where closed_at < $1")
        .bind(now - FORGET)
        .execute(&mut *tx)
        .await?;
    let known: HashMap<String, Notice> = sqlx::query("select * from console_notices")
        .fetch_all(&mut *tx)
        .await?
        .iter()
        .map(|r| notice(r).map(|n| (n.uid.clone(), n)))
        .collect::<sqlx::Result<_>>()?;

    for vc in &all {
        let before = known.get(uid_of(vc));
        if before.is_some_and(|b| {
            b.closed || u64::try_from(b.version).unwrap_or(0) > version(&vc.metadata)
        }) {
            continue;
        }
        let deleted = vc.metadata.deletion_timestamp.as_ref();
        if let Some(deleted) = deleted.and_then(|t| parse_time(&t.0.to_string())) {
            // Before its end somebody has deleted it. Otherwise the message comes when it is gone.
            if let Some(b) = before
                && b.ends_at.is_none_or(|end| deleted + CLOCKS < end)
            {
                b.close(&mut tx, now).await?;
            }
            continue;
        }
        let end = ending(vc, now, hour).filter(|e| !e.held);
        let (mut new, moved) = Notice::of(vc, end, before, hour);
        if moved {
            new.forget_warnings(&mut tx).await?;
        }
        if let Some(end) = end
            && let Some(length) = length(vc, end.reason, hour)
            && let Some((hours, name)) = due(end.at - now, length, hour)
            && new.warned.is_none_or(|last| i64::from(hours) < last)
        {
            new.announce(&mut tx, now, "cluster.expiring", Some(name), &origin)
                .await?;
            new.warned = Some(i64::from(hours));
            new.warned_for = Some(new.warned_for.unwrap_or(end.at));
        }
        let same = before.is_some_and(|b| {
            let version = new.version;
            Notice {
                version,
                ..b.clone()
            } == new
        });
        if !same {
            new.store(&mut tx).await?;
        }
    }
    for old in gone.iter().filter_map(|uid| known.get(uid)) {
        if old.closed {
            continue;
        }
        let over = |end: DateTime<Utc>| end <= now + CLOCKS && end > now - FORGET;
        old.close(&mut tx, now).await?;
        if old.ends_at.is_some_and(over) {
            old.announce(&mut tx, now, "cluster.expired", None, &origin)
                .await?;
        }
    }
    tx.commit().await?;
    Ok(())
}

struct Delivery {
    id: Uuid,
    cluster: String,
    event: String,
    body: String,
    attempts: i32,
    created_at: DateTime<Utc>,
    /// The audit record of a message that was given up and is not recorded yet.
    failed: Option<String>,
}

/// Sends what is due and returns how many messages that were. No connection to the database is held while the receiver
/// takes its time.
pub async fn deliver(s: &AppState, now: DateTime<Utc>) -> anyhow::Result<usize> {
    let Some(webhook) = &s.webhook else {
        return Ok(0);
    };
    let taken: Vec<Delivery> = sqlx::query("update console_deliveries set attempts = attempts + 1, next_at = $1 + make_interval(mins => $2) where id in (select id from console_deliveries where next_at <= $1 order by next_at limit $3 for update skip locked) returning id, cluster, event, body, attempts, created_at, failed")
        .bind(now)
        .bind(TAKEN_MINUTES as i32)
        .bind(BATCH as i64)
        .fetch_all(s.db.pool())
        .await?
        .iter()
        .map(|r| {
            Ok(Delivery {
                id: r.try_get("id")?,
                cluster: r.try_get("cluster")?,
                event: r.try_get("event")?,
                body: r.try_get("body")?,
                attempts: r.try_get("attempts")?,
                created_at: r.try_get("created_at")?,
                failed: r.try_get("failed")?,
            })
        })
        .collect::<sqlx::Result<_>>()?;
    let count = taken.len();
    futures::stream::iter(taken)
        .for_each_concurrent(TOGETHER, |d| async move {
            let id = d.id;
            if let Err(e) = attempt(s, webhook, d, now).await {
                tracing::warn!(error = %e, %id, "recording the delivery of a notification failed");
            }
        })
        .await;
    Ok(count)
}

async fn attempt(
    s: &AppState,
    webhook: &Webhook,
    d: Delivery,
    now: DateTime<Utc>,
) -> sqlx::Result<()> {
    if let Some(failed) = &d.failed {
        return give_up(s, &d, failed).await;
    }
    let tries = PAUSES_MINUTES.len() + 1;
    let attempts = usize::try_from(d.attempts).unwrap_or(usize::MAX);
    let mut sent = attempts;
    let mut pause = PAUSES_MINUTES.get(attempts.saturating_sub(1));
    let result = if attempts > tries {
        // The last try ended with its replica.
        sent = tries;
        Err("the last try was interrupted".to_string())
    } else if now - d.created_at > TOO_OLD {
        sent = attempts.saturating_sub(1);
        pause = None;
        Err("too old".to_string())
    } else {
        webhook.send(d.body.clone()).await
    };
    let count = |outcome: &'static str| {
        metrics::counter!("fastcluster_console_notifications_total", "result" => outcome)
            .increment(1);
    };
    let why = match result {
        Ok(()) => {
            count("delivered");
            return forget(s, d.id).await;
        }
        Err(why) => why,
    };
    if let Some(minutes) = pause {
        count("retry");
        tracing::warn!(cluster = %d.cluster, event = %d.event, attempts, why, "a notification was not delivered; trying again");
        return sqlx::query("update console_deliveries set next_at = $2 where id = $1")
            .bind(d.id)
            .bind(now + TimeDelta::minutes(*minutes))
            .execute(s.db.pool())
            .await
            .map(|_| ());
    }
    let failed = json!({"id": d.id, "event": d.event, "attempts": sent, "reason": why}).to_string();
    sqlx::query("update console_deliveries set failed = $2 where id = $1")
        .bind(d.id)
        .bind(&failed)
        .execute(s.db.pool())
        .await?;
    count("failed");
    give_up(s, &d, &failed).await
}

/// The message stays until the audit log has the record. The next round tries that again and sends nothing.
async fn give_up(s: &AppState, d: &Delivery, failed: &str) -> sqlx::Result<()> {
    let mut event = AuditEvent::anonymous(
        "fastcluster-console",
        Some("system"),
        "notification.failed",
        serde_json::from_str(failed).unwrap_or_default(),
    );
    event.scope = Some(d.cluster.clone());
    if s.audit.append(&event).await.is_err() {
        tracing::warn!(cluster = %d.cluster, id = %d.id, "recording a failed notification failed; trying again");
        return Ok(());
    }
    forget(s, d.id).await
}

async fn forget(s: &AppState, id: Uuid) -> sqlx::Result<()> {
    sqlx::query("delete from console_deliveries where id = $1")
        .bind(id)
        .execute(s.db.pool())
        .await
        .map(|_| ())
}

/// Waits for the next turn; false when the console stops.
async fn turn(s: &AppState, tick: &mut Interval) -> bool {
    tokio::select! {
        biased;
        _ = s.stop.cancelled() => false,
        _ = tick.tick() => true,
    }
}

fn every(pause: Duration) -> Interval {
    let mut tick = tokio::time::interval(pause);
    tick.set_missed_tick_behavior(MissedTickBehavior::Delay);
    tick
}

fn report(done: anyhow::Result<usize>) -> usize {
    done.unwrap_or_else(|e| {
        tracing::warn!(error = %format!("{e:#}"), "notifications about the end of clusters failed; trying again");
        0
    })
}

/// Runs until the console stops, and ends only between two rounds.
pub async fn run(s: AppState) {
    if s.webhook.is_none() {
        return;
    }
    let looking = async {
        let mut tick = every(LOOK_EVERY);
        while turn(&s, &mut tick).await {
            report(look(&s, Utc::now()).await.map(|()| 0));
        }
    };
    let delivering = async {
        let mut tick = every(DELIVER_EVERY);
        while turn(&s, &mut tick).await {
            while report(deliver(&s, Utc::now()).await) == BATCH && !s.stop.is_cancelled() {}
        }
    };
    tokio::join!(looking, delivering);
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Runs itself again with a proxy in the environment that nobody answers at.
    #[test]
    fn a_webhook_on_the_same_machine_gets_its_messages_past_a_proxy() {
        const AGAIN: &str = "FASTCLUSTER_TEST_BEHIND_A_PROXY";
        if std::env::var_os(AGAIN).is_none() {
            let name =
                "notices::tests::a_webhook_on_the_same_machine_gets_its_messages_past_a_proxy";
            let mut again = std::process::Command::new(std::env::current_exe().unwrap());
            again.args(["--exact", name]).env(AGAIN, "1");
            for proxy in ["HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"] {
                again.env(proxy, "http://127.0.0.1:1");
            }
            let done = again.env_remove("NO_PROXY").env_remove("no_proxy").output();
            let done = done.unwrap();
            let text = String::from_utf8_lossy(&done.stdout);
            assert!(done.status.success() && text.contains("1 passed"), "{text}");
            return;
        }
        franshub_http::install_crypto_provider();
        let rt = tokio::runtime::Builder::new_current_thread();
        let rt = { rt }.enable_all().build().unwrap();
        rt.block_on(async {
            let receiver = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            let url = format!("http://{}/hook", receiver.local_addr().unwrap());
            let app = axum::Router::new().fallback(async || axum::http::StatusCode::NO_CONTENT);
            tokio::spawn(async move { axum::serve(receiver, app).await });
            assert!(reqwest::get(&url).await.is_err(), "the proxy is in use");
            let key = std::env::temp_dir().join(format!("fastcluster-key-{}", Uuid::now_v7()));
            std::fs::write(&key, "k".repeat(32)).unwrap();
            let webhook = Webhook::new(&config::Webhook {
                url: Sensitive::new(url),
                secret_file: key.clone(),
                ca_file: None,
            });
            assert_eq!(webhook.unwrap().send("{}".into()).await, Ok(()));
            std::fs::remove_file(&key).unwrap();
        });
    }

    #[test]
    fn the_console_does_not_start_without_a_usable_key() {
        let dir = std::env::temp_dir().join(format!("fastcluster-webhook-{}", Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let file = |name: &str, text: &str| {
            std::fs::write(dir.join(name), text).unwrap();
            dir.join(name)
        };
        let start = |secret_file: PathBuf, ca_file| {
            let url = Sensitive::new("https://hooks.example.com/private-part".into());
            let cfg = config::Webhook {
                url,
                secret_file,
                ca_file,
            };
            let done = Webhook::new(&cfg).map(|_| ()).map_err(|e| format!("{e:#}"));
            assert!(!format!("{done:?}").contains("private-part"));
            done
        };
        let good = file("good", &format!("{}\n", "k".repeat(32)));
        start(good.clone(), None).unwrap();
        let blank = format!("{}{}", "k".repeat(31), " ".repeat(9));
        assert!(start(file("short", &blank), None).is_err());
        assert!(start(dir.join("missing"), None).is_err());
        assert!(start(good, Some(dir.join("missing"))).is_err());
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn a_warning_is_the_shortest_one_that_fits_the_lifetime() {
        let hours = TimeDelta::hours;
        let name = |remaining, length| due(remaining, hours(length), hours(1)).map(|d| d.1);
        let month = 30 * 24;
        for (remaining, length, want) in [
            (hours(169), month, None),
            (hours(168), month, Some("7d")),
            (hours(25), month, Some("7d")),
            (hours(24), month, Some("24h")),
            (hours(1), month, Some("1h")),
            (TimeDelta::seconds(1), month, Some("1h")),
            (TimeDelta::zero(), month, None),
            (hours(-1), month, None),
            (hours(168), 168, None),
            (hours(24), 168, Some("24h")),
            (hours(24), 24, None),
            (hours(1), 24, Some("1h")),
            (hours(1), 1, None),
        ] {
            assert_eq!(name(remaining, length), want, "{remaining} of {length}");
        }
        let short = TimeDelta::minutes(2);
        let name = |seconds| due(TimeDelta::seconds(seconds), short * 4, short).map(|d| d.1);
        assert_eq!((name(121), name(120)), (None, Some("1h")));
    }
}
