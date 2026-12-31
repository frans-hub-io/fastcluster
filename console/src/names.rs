//! The name of a cluster is part of the host names of its applications. So it stays with its last owner for seven days
//! after the cluster is gone: nobody else receives the bookmarks and cookies of its users. PostgreSQL knows the holder of
//! every name, also of clusters that `kubectl` creates, so the rule holds on every replica and after a restart.

use std::collections::{BTreeSet, HashMap};
use std::time::Duration;

use chrono::{DateTime, Utc};
use sqlx::PgConnection;
use tokio::time::MissedTickBehavior;

use crate::app::AppState;
use crate::config::dns_label;
use crate::crd::{Owner, OwnerKind, VirtualCluster};
use crate::service::name_of;

const LOOK_EVERY: Duration = Duration::from_secs(30);
const MAX_HOSTNAME: usize = 253;

pub const SCHEMA: &[&str] = &[
    // Without a holder the name belongs to an account that no longer exists.
    "create table if not exists console_names (name text primary key, holder text, gone_at timestamptz)",
];

macro_rules! kept_for {
    () => {
        "interval '168 hours'"
    };
}

/// A person, a team and a robot with the same name are three holders. A slash is in none of the names.
pub fn holder(owner: &Owner, team: Option<&str>) -> String {
    match owner.kind {
        OwnerKind::User => format!("User/{}", owner.name),
        OwnerKind::Team => format!("Team/{}", owner.name),
        OwnerKind::Robot => format!("Robot/{}/{}", team.unwrap_or_default(), owner.name),
    }
}

fn holder_of(vc: &VirtualCluster) -> String {
    holder(&vc.spec.owner, vc.spec.team.as_deref())
}

/// Records who has the names of clusters that exist.
pub async fn record<'a>(
    db: &mut PgConnection,
    clusters: impl IntoIterator<Item = &'a VirtualCluster>,
) -> sqlx::Result<()> {
    let (names, holders): (Vec<String>, Vec<String>) = clusters
        .into_iter()
        .map(|vc| (name_of(vc).to_string(), holder_of(vc)))
        .unzip();
    sqlx::query("insert into console_names (name, holder) select * from unnest($1::text[], $2::text[]) on conflict (name) do update set holder = excluded.holder, gone_at = null where console_names.gone_at is not null or console_names.holder is distinct from excluded.holder")
        .bind(names)
        .bind(holders)
        .execute(db)
        .await
        .map(|_| ())
}

/// When a name without a cluster is free for this owner; `None` when it is free now. Needs the ownership lock and its
/// commit, because a cluster that went unnoticed counts as gone from now on.
pub async fn free_at(
    db: &mut PgConnection,
    name: &str,
    wanted: &str,
) -> sqlx::Result<Option<DateTime<Utc>>> {
    sqlx::query("update console_names set gone_at = now() where name = $1 and gone_at is null")
        .bind(name)
        .execute(&mut *db)
        .await?;
    sqlx::query_scalar(concat!(
        "select gone_at + ",
        kept_for!(),
        " from console_names where name = $1 and holder is distinct from $2 and gone_at > now() - ",
        kept_for!()
    ))
    .bind(name)
    .bind(wanted)
    .fetch_optional(db)
    .await
}

/// The next account with the name of a person is somebody else.
pub async fn forget_person(db: &mut PgConnection, name: &str) -> sqlx::Result<()> {
    sqlx::query("update console_names set holder = null where holder = $1")
        .bind(holder(&Owner::user(name), None))
        .execute(db)
        .await
        .map(|_| ())
}

#[derive(sqlx::FromRow)]
struct Known {
    name: String,
    holder: Option<String>,
    gone: bool,
    over: bool,
}

/// Follows the clusters that come, change and go without this console. When nothing has changed it takes no lock and
/// writes nothing.
pub async fn look(s: &AppState) -> anyhow::Result<()> {
    if !s.clusters.ready() || s.clusters.stale_since().is_some() {
        return Ok(());
    }
    let known: Vec<Known> = sqlx::query_as(concat!(
        "select name, holder, gone_at is not null as gone, coalesce(gone_at <= now() - ",
        kept_for!(),
        ", false) as over from console_names"
    ))
    .fetch_all(s.db.pool())
    .await?;
    let cached = s.clusters.cached_list();
    let cached = cached.map_err(|_| anyhow::anyhow!("the clusters are not there yet"))?;
    let names: BTreeSet<&str> = cached.iter().map(|vc| name_of(vc)).collect();
    let over = known.iter().any(|k| k.over);
    let left = known
        .iter()
        .any(|k| !k.gone && !names.contains(k.name.as_str()));
    let known: HashMap<&str, &Known> = known.iter().map(|k| (k.name.as_str(), k)).collect();
    let new = cached.iter().any(|vc| {
        known
            .get(name_of(vc))
            .is_none_or(|k| k.gone || k.holder.as_ref() != Some(&holder_of(vc)))
    });
    if !(over || left || new) {
        return Ok(());
    }
    // Under the lock no console creates a cluster or changes an owner. The next look comes soon when it is taken.
    let Some(mut tx) = s.db.try_creation_lock().await? else {
        return Ok(());
    };
    let live = s.clusters.live_list().await;
    let live = live.map_err(|_| anyhow::anyhow!("the clusters cannot be read"))?;
    record(&mut tx, &live).await?;
    let names: Vec<&str> = live.iter().map(name_of).collect();
    sqlx::query(
        "update console_names set gone_at = now() where gone_at is null and name <> all($1)",
    )
    .bind(names)
    .execute(&mut *tx)
    .await?;
    sqlx::query(concat!(
        "delete from console_names where gone_at <= now() - ",
        kept_for!()
    ))
    .execute(&mut *tx)
    .await?;
    tx.commit().await?;
    Ok(())
}

/// Runs until the console stops.
pub async fn run(s: AppState) {
    let mut tick = tokio::time::interval(LOOK_EVERY);
    tick.set_missed_tick_behavior(MissedTickBehavior::Delay);
    loop {
        tokio::select! {
            _ = s.stop.cancelled() => return,
            _ = tick.tick() => {}
        }
        if let Err(e) = look(&s).await {
            tracing::warn!(error = %format!("{e:#}"), "following the names of clusters failed; trying again");
        }
    }
}

/// Whether an application of this cluster can have the host name: `<cluster>.<domain>` or `<label>--<cluster>.<domain>`.
pub fn is_hostname_of(hostname: &str, cluster: &str) -> bool {
    let Some((first, domain)) = hostname.split_once('.') else {
        return false;
    };
    let label = first
        .strip_suffix(cluster)
        .is_some_and(|l| l.is_empty() || l.strip_suffix("--").is_some_and(dns_label));
    hostname.len() <= MAX_HOSTNAME
        && label
        && dns_label(first)
        && !first.starts_with("xn--")
        && domain.split('.').all(dns_label)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_host_name_belongs_to_its_cluster() {
        for good in [
            "demo.apps.example.com",
            "web--demo.apps.example.com",
            "a-b--demo.example",
        ] {
            assert!(is_hostname_of(good, "demo"), "{good}");
        }
        let long = format!("demo.{}example.com", "a.".repeat(130));
        for bad in [
            "",
            "demo",
            "demo.",
            ".demo",
            "other.example.com",
            "web-demo.example.com",
            "--demo.example.com",
            "xn--demo.example.com",
            "demo--web.example.com",
            "demo.example.com/path",
            "demo.example.com:8443",
            "demo.example.com.",
            "*.example.com",
            "Demo.example.com",
            "javascript:alert(1)//demo.example.com",
            "<b>--demo.example.com",
            "user@demo.example.com",
            "demo.ex ample.com",
            "demo.ex\u{430}mple.com",
            long.as_str(),
        ] {
            assert!(!is_hostname_of(bad, "demo"), "{bad}");
        }
    }

    #[test]
    fn owners_of_different_kinds_are_different_holders() {
        let all = [
            holder(&Owner::user("ci"), Some("pay")),
            holder(&Owner::team("ci"), Some("ci")),
            holder(&Owner::robot("ci"), Some("pay")),
            holder(&Owner::robot("ci"), Some("ship")),
        ];
        assert_eq!(all.iter().collect::<BTreeSet<_>>().len(), 4);
        assert_eq!(all[0], holder(&Owner::user("ci"), None));
    }
}
