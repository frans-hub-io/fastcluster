use std::cmp::Ordering;
use std::collections::{BTreeMap, HashMap};
use std::sync::Arc;
use std::time::Duration;

use chrono::{DateTime, TimeDelta, Utc};
use franshub_http::ApiError;

use crate::access::{
    Action, CLUSTERS_ADMIN, CLUSTERS_CREATE, CLUSTERS_READ, Caller, TEAMS_LEAD, USAGE_READ,
};
use crate::app::AppState;
use crate::crd::VirtualCluster;
use crate::error::{ErrorCode, error, not_found, unavailable};
use crate::lifetime::ending;
use crate::limits::{Amount, belongs, effective, total};
use crate::model::{self, LimitKind, bounded};
use crate::quantity::{format_bytes, format_count};
use crate::service::{created_at, health_of, name_of, profile_of, uid_of};

const WATCH_EVERY: Duration = Duration::from_secs(60);

type Objects = Vec<Arc<VirtualCluster>>;

enum Scope {
    Owner(String),
    Team { name: String, members: bool },
    All,
}

impl Scope {
    fn label(&self) -> String {
        match self {
            Self::Owner(n) => format!("owner:{n}"),
            Self::Team { name, .. } => format!("team:{name}"),
            Self::All => "all".into(),
        }
    }

    fn holds(&self, vc: &VirtualCluster) -> bool {
        match self {
            Self::Owner(n) => belongs(vc, LimitKind::Owner, n),
            Self::Team { name, .. } => belongs(vc, LimitKind::Team, name),
            Self::All => true,
        }
    }
}

/// What the caller may see of `raw`. A scope the caller may not see answers like one that does not exist.
fn scope(
    s: &AppState,
    caller: &Caller,
    raw: Option<&str>,
    all: &Objects,
) -> Result<Scope, ApiError> {
    let everything = caller.has(USAGE_READ);
    let hidden = || not_found("usage scope");
    match raw.unwrap_or("me") {
        "me" => {
            caller.require_anywhere(CLUSTERS_READ)?;
            // What a robot owns counts against its team.
            if let Some(robot) = &caller.robot {
                return Ok(Scope::Team {
                    name: robot.team.clone(),
                    members: false,
                });
            }
            caller.person.clone().map(Scope::Owner).ok_or_else(|| {
                error(
                    ErrorCode::NoOwner,
                    "this token does not act for a person, so it has no usage of its own",
                )
            })
        }
        "all" if everything => Ok(Scope::All),
        "all" => Err(hidden()),
        other => match other.split_once(':') {
            Some(("owner", name)) => {
                let own = caller.owns(name) && caller.anywhere(CLUSTERS_READ);
                if own || everything {
                    Ok(Scope::Owner(name.to_string()))
                } else {
                    Err(hidden())
                }
            }
            Some(("team", name)) => {
                let members = everything || caller.in_team(USAGE_READ, name);
                let exists = s.teams.contains(name)
                    || all.iter().any(|vc| belongs(vc, LimitKind::Team, name));
                if exists && (members || caller.in_team(CLUSTERS_READ, name)) {
                    Ok(Scope::Team {
                        name: name.to_string(),
                        members,
                    })
                } else {
                    Err(hidden())
                }
            }
            _ => Err(error(
                ErrorCode::BadRequest,
                "scope is me, owner:<name>, team:<name> or all",
            )),
        },
    }
}

fn quota(s: &AppState, kind: LimitKind, name: &str, all: &Objects) -> model::Quota {
    let mine = || {
        all.iter()
            .map(AsRef::as_ref)
            .filter(|vc| belongs(vc, kind, name))
    };
    let granted = total(mine(), Amount::granted);
    let limit = effective(&s.cfg, kind, name);
    let (share, share_of) = granted.share_of(limit.amount);
    model::Quota {
        limit: limit.amount.totals(),
        origin: limit.origin,
        granted: granted.totals(),
        used: total(mine(), Amount::used).resources(),
        remaining: granted.left_of(limit.amount).totals(),
        share,
        share_of,
    }
}

fn state(vc: &VirtualCluster) -> String {
    let phase = vc.status.as_ref().and_then(|s| s.phase.as_deref());
    match phase {
        _ if vc.metadata.deletion_timestamp.is_some() => "Deleting".into(),
        Some(p) if !p.is_empty() => bounded(p, 64),
        _ => "Pending".into(),
    }
}

fn has_pods(vc: &VirtualCluster) -> bool {
    vc.status
        .as_ref()
        .and_then(|s| s.used.as_ref()?.get("pods"))
        .and_then(crate::quantity::milli)
        .is_some_and(|n| n > 0)
}

fn cluster(
    s: &AppState,
    caller: &Caller,
    vc: &VirtualCluster,
    pods_seen: &HashMap<String, DateTime<Utc>>,
    hour: TimeDelta,
) -> model::ClusterUsage {
    let granted = Amount::granted(vc);
    let used = Amount::used(vc);
    let (share, share_of) = used.share_of(granted);
    let end = ending(vc, Utc::now(), hour);
    model::ClusterUsage {
        name: name_of(vc).to_string(),
        owner: bounded(&vc.spec.owner.name, 253),
        owner_kind: vc.spec.owner.kind,
        team: vc.spec.team.as_deref().map(|t| bounded(t, 63)),
        state: state(vc),
        expires_at: end.map(|e| e.at),
        idle_since: pods_seen.get(uid_of(vc)).copied().filter(|_| !has_pods(vc)),
        granted: granted.resources(),
        used: used.resources(),
        share,
        share_of,
        open: caller.decide(Action::Read, Some(&vc.spec)).is_ok(),
        profile: profile_of(s, vc).map(|p| p.name.clone()),
        health: health_of(vc).state,
        expiring: end.is_some_and(|e| e.soon),
    }
}

/// Clusters of the team itself or of a robot count in the total of the team, not for a person.
fn members(limit: &Amount, clusters: &Objects) -> Vec<model::Member> {
    let mut by_name: BTreeMap<&str, (Amount, Amount)> = BTreeMap::new();
    for vc in clusters {
        let Some(person) = vc.spec.owner.person() else {
            continue;
        };
        let sum = by_name.entry(person).or_default();
        sum.0 = sum.0.plus(Amount::granted(vc));
        sum.1 = sum.1.plus(Amount::used(vc));
    }
    by_name
        .into_iter()
        .map(|(name, (granted, used))| {
            let (share, share_of) = granted.share_of(*limit);
            model::Member {
                name: bounded(name, 253),
                granted: granted.totals(),
                used: used.resources(),
                share,
                share_of,
            }
        })
        .collect()
}

fn names(all: &Objects, kind: LimitKind) -> impl Iterator<Item = &str> {
    all.iter().filter_map(move |vc| match kind {
        LimitKind::Owner => vc.spec.owner.person(),
        LimitKind::Team => vc.spec.team.as_deref(),
    })
}

fn by_share<T>(rows: &mut [T], share: fn(&T) -> f64) {
    rows.sort_by(|a, b| share(b).partial_cmp(&share(a)).unwrap_or(Ordering::Equal));
}

pub async fn report(
    s: &AppState,
    caller: &Caller,
    raw: Option<&str>,
) -> Result<model::UsageReport, ApiError> {
    let all = s.clusters.cached_list()?;
    let scope = scope(s, caller, raw, &all)?;
    let details = !matches!(scope, Scope::Team { members: false, .. });
    let inside: Objects = all.iter().filter(|vc| scope.holds(vc)).cloned().collect();
    let (kind, name) = match &scope {
        Scope::Owner(n) => (Some(LimitKind::Owner), n.as_str()),
        Scope::Team { name, .. } => (Some(LimitKind::Team), name.as_str()),
        Scope::All => (None, ""),
    };
    let mut clusters = Vec::new();
    if details {
        let seen = s.db.activity().await.map_err(|e| {
            tracing::error!(error = %e, "reading the activity of clusters failed");
            unavailable("the usage")
        })?;
        let seen = seen.into_iter().collect();
        let hour = s.cfg.lifetime_hour();
        clusters = inside
            .iter()
            .map(|vc| cluster(s, caller, vc, &seen, hour))
            .collect();
        clusters.sort_by(|a, b| a.name.cmp(&b.name));
        by_share(&mut clusters, |c| c.share);
    }
    let members = matches!(scope, Scope::Team { members: true, .. }).then(|| {
        let limit = effective(&s.cfg, LimitKind::Team, name).amount;
        let mut rows = members(&limit, &inside);
        by_share(&mut rows, |m| m.share);
        rows
    });
    let mut subjects = None;
    let mut host = None;
    if matches!(scope, Scope::All) {
        let mut keys: Vec<(LimitKind, &str)> = names(&all, LimitKind::Owner)
            .map(|n| (LimitKind::Owner, n))
            .chain(names(&all, LimitKind::Team).map(|n| (LimitKind::Team, n)))
            .chain(s.teams.iter().map(|n| (LimitKind::Team, n.as_str())))
            .collect();
        keys.sort_unstable();
        keys.dedup();
        let mut rows: Vec<_> = keys
            .into_iter()
            .map(|(kind, name)| model::SubjectUsage {
                kind,
                name: bounded(name, 253),
                known: kind == LimitKind::Owner || s.teams.contains(name),
                quota: quota(s, kind, name, &all),
            })
            .collect();
        by_share(&mut rows, |r| r.quota.share);
        subjects = Some(rows);
        if s.cfg.host_capacity {
            host = s.clusters.capacity().await.map(|c| model::HostCapacity {
                nodes: c.nodes,
                cpu: format_count(c.cpu),
                memory: format_bytes(c.memory),
            });
        }
    }
    let refs = || inside.iter().map(AsRef::as_ref);
    Ok(model::UsageReport {
        quota: kind.map(|k| quota(s, k, name, &inside)),
        granted: total(refs(), Amount::granted).totals(),
        used: total(refs(), Amount::used).resources(),
        scope: scope.label(),
        clusters,
        members,
        subjects,
        host,
        stale_since: s.clusters.stale_since(),
    })
}

/// The teams of the caller; every team for an administrator, also those that only a cluster names.
pub fn teams(s: &AppState, caller: &Caller) -> Result<model::TeamList, ApiError> {
    let all = s.clusters.cached_list()?;
    let everything = caller.has(USAGE_READ);
    let administrator = everything || caller.has(CLUSTERS_ADMIN);
    let mut seen: Vec<&str> = s.teams.iter().map(String::as_str).collect();
    if administrator {
        seen.extend(names(&all, LimitKind::Team));
        seen.sort_unstable();
        seen.dedup();
    } else {
        seen.retain(|t| caller.in_team(CLUSTERS_READ, t) || caller.in_team(USAGE_READ, t));
    }
    Ok(model::TeamList {
        items: seen
            .into_iter()
            .map(|name| {
                let usage = everything || caller.in_team(USAGE_READ, name);
                model::Team {
                    name: bounded(name, 63),
                    known: s.teams.contains(name),
                    create: may_create(s, caller, name),
                    usage,
                    lead: caller.in_team(TEAMS_LEAD, name),
                    quota: quota(s, LimitKind::Team, name, &all),
                }
            })
            .collect(),
    })
}

pub fn may_create(s: &AppState, caller: &Caller, team: &str) -> bool {
    caller.in_team(CLUSTERS_CREATE, team)
        || (s.teams.contains(team) && caller.has(CLUSTERS_ADMIN) && caller.has(CLUSTERS_CREATE))
}

/// Gauges per known team. The label is from the access bindings, never from a cluster, and there is none per person.
fn gauges(team: &str, granted: Amount, used: Amount, limit: Amount) {
    let set = |metric: &'static str, resource: &'static str, value: f64| {
        metrics::gauge!(metric, "team" => team.to_string(), "resource" => resource).set(value);
    };
    for (metric, a) in [
        ("fastcluster_console_team_granted", granted),
        ("fastcluster_console_team_used", used),
        ("fastcluster_console_team_limit", limit),
    ] {
        if metric != "fastcluster_console_team_used" {
            set(metric, "clusters", f64::from(a.clusters));
        }
        set(metric, "cpu", a.cpu as f64 / 1000.0);
        set(metric, "memory", a.memory as f64 / 1000.0);
        set(metric, "storage", a.storage as f64 / 1000.0);
    }
}

pub async fn record(s: &AppState, now: DateTime<Utc>) -> anyhow::Result<()> {
    if !s.clusters.ready() || s.clusters.stale_since().is_some() {
        return Ok(());
    }
    let all = s
        .clusters
        .cached_list()
        .map_err(|e| anyhow::anyhow!(e.body().message.clone()))?;
    for team in s.teams.iter() {
        let inside = || {
            all.iter()
                .map(AsRef::as_ref)
                .filter(|vc| belongs(vc, LimitKind::Team, team))
        };
        let limit = effective(&s.cfg, LimitKind::Team, team).amount;
        gauges(
            team,
            total(inside(), Amount::granted),
            total(inside(), Amount::used),
            limit,
        );
    }
    let uids: Vec<String> = all.iter().map(|vc| uid_of(vc).to_string()).collect();
    let created: Vec<_> = all.iter().map(|vc| created_at(vc).unwrap_or(now)).collect();
    let busy: Vec<bool> = all.iter().map(|vc| has_pods(vc)).collect();
    s.db.note_activity(&uids, &created, &busy, now).await?;
    Ok(())
}

pub async fn watch(s: AppState) {
    let mut tick = tokio::time::interval(WATCH_EVERY);
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    loop {
        tokio::select! {
            _ = s.stop.cancelled() => return,
            _ = tick.tick() => {}
        }
        if let Err(e) = record(&s, Utc::now()).await {
            tracing::warn!(error = %e, "recording the usage failed");
        }
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use std::sync::Mutex;

    use metrics::{
        Counter, Gauge, GaugeFn, Histogram, Key, KeyName, Metadata, Recorder, SharedString, Unit,
    };

    use super::*;

    #[derive(Clone, Default)]
    pub(crate) struct Seen(pub Arc<Mutex<Vec<(String, f64)>>>);

    struct One(String, Seen);

    impl GaugeFn for One {
        fn increment(&self, _: f64) {}
        fn decrement(&self, _: f64) {}
        fn set(&self, v: f64) {
            self.1.0.lock().unwrap().push((self.0.clone(), v));
        }
    }

    impl Recorder for Seen {
        fn describe_counter(&self, _: KeyName, _: Option<Unit>, _: SharedString) {}
        fn describe_gauge(&self, _: KeyName, _: Option<Unit>, _: SharedString) {}
        fn describe_histogram(&self, _: KeyName, _: Option<Unit>, _: SharedString) {}
        fn register_counter(&self, _: &Key, _: &Metadata<'_>) -> Counter {
            Counter::noop()
        }
        fn register_gauge(&self, key: &Key, _: &Metadata<'_>) -> Gauge {
            let labels: Vec<_> = key
                .labels()
                .map(|l| format!("{}={}", l.key(), l.value()))
                .collect();
            let name = format!("{}{{{}}}", key.name(), labels.join(","));
            Gauge::from_arc(Arc::new(One(name, self.clone())))
        }
        fn register_histogram(&self, _: &Key, _: &Metadata<'_>) -> Histogram {
            Histogram::noop()
        }
    }

    #[test]
    fn team_metrics_have_granted_used_and_limit_in_base_units() {
        let seen = Seen::default();
        metrics::with_local_recorder(&seen, || {
            gauges(
                "payments",
                Amount::parse(2, "1500m", "2Gi", "0"),
                Amount::parse(2, "500m", "1Gi", "0"),
                Amount::parse(5, "10", "20Gi", "1Gi"),
            );
        });
        let seen = seen.0.lock().unwrap();
        for (name, value) in [
            (
                "fastcluster_console_team_granted{team=payments,resource=cpu}",
                1.5,
            ),
            (
                "fastcluster_console_team_used{team=payments,resource=memory}",
                1_073_741_824.0,
            ),
            (
                "fastcluster_console_team_limit{team=payments,resource=clusters}",
                5.0,
            ),
        ] {
            assert!(
                seen.contains(&(name.to_string(), value)),
                "{name}: {seen:?}"
            );
        }
        assert_eq!(seen.len(), 11);
    }
}
