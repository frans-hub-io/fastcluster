//! What has happened to a cluster, from the audit log and the events of the host. A name is used again after a deletion,
//! so records count only when they carry the UID of the cluster that exists now.
//!
//! Without `audit:read` a reader learns nothing about other people: they are "somebody", their credentials are left out,
//! and a former owner has no name. Refused attempts and addresses are never here.

use chrono::{DateTime, Utc};
use franshub_http::ApiError;
use sqlx::PgPool;

use crate::access::{AUDIT_READ, Action, Caller};
use crate::app::AppState;
use crate::crd::{OwnerKind, VirtualCluster};
use crate::error::unavailable;
use crate::model::{Timeline, TimelineEntry, TimelineKind, bounded};
use crate::service::{self, created_at, live, name_of, parse_time, uid_of};

const MAX_RECORDS: i64 = 200;

#[derive(sqlx::FromRow)]
struct Record {
    action: String,
    principal: String,
    first_at: DateTime<Utc>,
    at: DateTime<Utc>,
    count: i64,
    new_owner: Option<String>,
    new_kind: Option<String>,
}

/// Records that kubectl and pipelines repeat are one line for each day and principal.
const RECORDS: &str = "
with r as (
    select id, at, principal, action, detail,
        case when action in ('credential.issue', 'cluster.keep')
            then to_char(at at time zone 'utc', 'YYYY-MM-DD') else id::text end as part
    from platform_audit
    where scope = $1 and detail->>'uid' = $2 and at >= $3
        and action not like '%.denied'
        and ($4 or action <> 'credential.issue' or principal = $5)
)
select action, principal, min(at) as first_at, max(at) as at, count(*) as count,
    max(detail->>'newOwner') as new_owner, max(detail->>'newOwnerKind') as new_kind
from r group by action, principal, part order by max(id) desc limit $6";

async fn records(
    pool: &PgPool,
    vc: &VirtualCluster,
    caller: &Caller,
    everything: bool,
) -> sqlx::Result<Vec<Record>> {
    let since = created_at(vc).unwrap_or_default() - chrono::Duration::minutes(5);
    sqlx::query_as(RECORDS)
        .bind(name_of(vc))
        .bind(uid_of(vc))
        .bind(since)
        .bind(everything)
        .bind(&caller.principal.name)
        .bind(MAX_RECORDS + 1)
        .fetch_all(pool)
        .await
}

fn entry(kind: TimelineKind, at: DateTime<Utc>) -> TimelineEntry {
    TimelineEntry {
        kind,
        at,
        first_at: None,
        count: 1,
        you: false,
        by: None,
        to_kind: None,
        to_name: None,
        warning: false,
        reason: None,
        message: None,
    }
}

fn owner_kind(text: &str) -> Option<OwnerKind> {
    serde_json::from_value(text.into()).ok()
}

fn shown(r: Record, me: &str, everything: bool) -> Option<TimelineEntry> {
    let kind = match r.action.as_str() {
        "cluster.create" | "cluster.created" => TimelineKind::Created,
        "cluster.keep" => TimelineKind::Kept,
        "cluster.owner" => TimelineKind::OwnerChanged,
        "cluster.delete" => TimelineKind::DeletionRequested,
        "credential.issue" => TimelineKind::CredentialIssued,
        _ if everything => TimelineKind::Other,
        _ => return None,
    };
    let to_kind = r.new_kind.as_deref().and_then(owner_kind);
    let mut e = entry(kind, r.at);
    e.first_at = (r.count > 1).then_some(r.first_at);
    e.count = r.count;
    e.you = r.principal == me;
    e.to_name = r
        .new_owner
        .filter(|_| everything || to_kind == Some(OwnerKind::Team))
        .map(|n| bounded(&n, 253));
    e.to_kind = to_kind;
    e.by = everything.then(|| bounded(&r.principal, 253));
    e.reason = (kind == TimelineKind::Other).then(|| bounded(&r.action, 64));
    Some(e)
}

/// The control plane becomes current for the first time while the cluster starts, which is no update.
fn updated(vc: &VirtualCluster) -> Option<TimelineEntry> {
    let conditions = vc.status.as_ref()?.conditions.as_ref()?;
    let c = conditions
        .iter()
        .find(|c| c.r#type == "ControlPlaneCurrent" && c.status == "True")?;
    let at = parse_time(c.last_transition_time.as_deref()?)?;
    (at - created_at(vc)? > chrono::Duration::hours(1))
        .then(|| entry(TimelineKind::ControlPlaneCurrent, at))
}

pub async fn of(s: &AppState, caller: &Caller, name: &str) -> Result<Timeline, ApiError> {
    let vc = live(s, caller, Action::Read, name).await?;
    let everything = caller.has(AUDIT_READ);
    let found = records(s.db.pool(), &vc, caller, everything).await;
    let mut found = found.map_err(|e| {
        tracing::error!(error = %e, "reading the audit log failed");
        unavailable("the audit log")
    })?;
    let more = found.len() as i64 > MAX_RECORDS;
    found.truncate(MAX_RECORDS as usize);
    let me = caller.principal.name.as_str();
    let mut items: Vec<_> = found
        .into_iter()
        .filter_map(|r| shown(r, me, everything))
        .collect();
    // The record of the creation can be over its retention, and kubectl leaves none.
    if let Some(at) = created_at(&vc) {
        match items.iter_mut().find(|e| e.kind == TimelineKind::Created) {
            Some(e) => e.at = at,
            None => {
                items.push(entry(TimelineKind::Created, at));
            }
        }
    }
    items.extend(updated(&vc));
    let events = service::events_of(s, &vc).await;
    let events_missing = events.is_err();
    for e in events.unwrap_or_default() {
        let Some(at) = e.last_seen.as_deref().and_then(parse_time) else {
            continue;
        };
        items.push(TimelineEntry {
            count: i64::from(e.count),
            warning: e.r#type == "Warning",
            reason: Some(e.reason),
            message: Some(e.message),
            ..entry(TimelineKind::Event, at)
        });
    }
    items.sort_by_key(|e| std::cmp::Reverse(e.at));
    Ok(Timeline {
        items,
        more,
        events_missing,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn record(action: &str, principal: &str, to: Option<(&str, &str)>) -> Record {
        Record {
            action: action.into(),
            principal: principal.into(),
            first_at: Utc::now(),
            at: Utc::now(),
            count: 1,
            new_kind: to.map(|t| t.0.into()),
            new_owner: to.map(|t| t.1.into()),
        }
    }

    #[test]
    fn names_of_people_need_the_right_to_read_the_audit_log() {
        for (to, member, auditor) in [
            (("User", "ola"), None, Some("ola")),
            (("Robot", "ci"), None, Some("ci")),
            (("Team", "payments"), Some("payments"), Some("payments")),
        ] {
            let r = || record("cluster.owner", "boss", Some(to));
            let e = shown(r(), "mia", false).unwrap();
            assert_eq!((e.to_name.as_deref(), e.by.as_deref()), (member, None));
            assert_eq!(e.to_kind, owner_kind(to.0));
            let e = shown(r(), "mia", true).unwrap();
            assert_eq!(
                (e.to_name.as_deref(), e.by.as_deref()),
                (auditor, Some("boss"))
            );
        }
    }

    #[test]
    fn an_unknown_action_is_for_auditors() {
        let r = || record("cluster.later", "boss", None);
        assert!(shown(r(), "boss", false).is_none());
        let e = shown(r(), "mia", true).unwrap();
        assert_eq!(e.kind, TimelineKind::Other);
        assert_eq!(e.reason.as_deref(), Some("cluster.later"));
    }
}
