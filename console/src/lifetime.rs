//! When a cluster ends and why. The operator decides; the console repeats what the status says, and adds what the operator
//! does not know yet, because a new activity reaches it only at its next look.

use chrono::{DateTime, Duration, Utc};
use serde::Serialize;
use utoipa::ToSchema;

use crate::config::ttl_seconds;
use crate::crd::VirtualCluster;
use crate::service::{created_at, last_activity, parse_time};

/// The operator says so early that a cluster reaches its greatest age.
const AGE_NOTICE_HOURS: i32 = 7 * 24;
const LONGEST_IDLE_NOTICE_HOURS: i32 = 24;

/// MaxAge: the cluster reaches the greatest age of its profile, and nothing moves that end. Idle: nobody uses it; a
/// credential or keeping it moves the end.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub enum ExpiryReason {
    MaxAge,
    Idle,
}

impl ExpiryReason {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::MaxAge => "MaxAge",
            Self::Idle => "Idle",
        }
    }

    pub fn parse(text: &str) -> Option<Self> {
        [Self::MaxAge, Self::Idle]
            .into_iter()
            .find(|r| r.as_str() == text)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Ending {
    pub at: DateTime<Utc>,
    pub reason: ExpiryReason,
    /// The operator has announced it.
    pub soon: bool,
    /// The time is over, but nobody deletes the cluster before a notice period, and none has begun.
    pub held: bool,
}

fn period(text: Option<&String>, hour: Duration) -> Option<Duration> {
    Duration::try_minutes(ttl_seconds(text?)? / 3600 * hour.num_minutes())
}

/// How long the cluster lasts by the rule that ends it. `hour` is how long an hour of a lifetime lasts.
pub fn length(vc: &VirtualCluster, reason: ExpiryReason, hour: Duration) -> Option<Duration> {
    let lifetime = vc.spec.lifetime.as_ref()?;
    match reason {
        ExpiryReason::MaxAge => period(lifetime.max_age.as_ref(), hour),
        ExpiryReason::Idle => period(lifetime.idle_timeout.as_ref(), hour),
    }
}

fn expiring(vc: &VirtualCluster) -> bool {
    let conditions = vc.status.as_ref().and_then(|s| s.conditions.as_ref());
    let found = conditions.and_then(|c| c.iter().find(|c| c.r#type == "Expiring"));
    found.is_some_and(|c| c.status == "True")
}

/// The end when the cluster was used last at this time: the same rule as in the operator.
fn after(
    vc: &VirtualCluster,
    used: DateTime<Utc>,
    hour: Duration,
) -> Option<(DateTime<Utc>, ExpiryReason)> {
    let end = |from: DateTime<Utc>, reason| {
        let at = from.checked_add_signed(length(vc, reason, hour)?)?;
        Some((at, reason))
    };
    let oldest = created_at(vc).and_then(|c| end(c, ExpiryReason::MaxAge));
    let idle = end(used, ExpiryReason::Idle);
    match (idle, oldest) {
        (Some(idle), Some(oldest)) if idle.0 < oldest.0 => Some(idle),
        (idle, oldest) => oldest.or(idle),
    }
}

pub fn ending(vc: &VirtualCluster, now: DateTime<Utc>, hour: Duration) -> Option<Ending> {
    vc.spec.lifetime.as_ref()?;
    let time = |t: &Option<String>| t.as_deref().and_then(parse_time);
    let status = vc.status.as_ref();
    let seen = status.and_then(|s| time(&s.last_activity));
    let used = last_activity(vc).filter(|at| *at <= now && seen.is_none_or(|seen| *at > seen));
    let told = status.and_then(|s| {
        let reason = ExpiryReason::parse(s.expiry_reason.as_deref()?)?;
        Some((time(&s.expires_at)?, reason))
    });
    let Some((mut at, reason)) = told else {
        let (at, reason) = after(vc, used.or_else(|| created_at(vc))?, hour)?;
        return Some(Ending {
            at,
            reason,
            soon: false,
            held: false,
        });
    };
    let mut held = false;
    if reason == ExpiryReason::Idle {
        if let Some((at, reason)) = used
            .and_then(|used| after(vc, used, hour))
            .filter(|e| e.0 > at)
        {
            return Some(Ending {
                at,
                reason,
                soon: reason == ExpiryReason::MaxAge && at - now <= hour * AGE_NOTICE_HOURS,
                held: false,
            });
        }
        // A notice period that began late, for example after the console was away, lasts longer than the timeout.
        let since = status.and_then(|s| time(&s.idle_notice_since));
        let notice =
            length(vc, reason, hour).map(|idle| (hour * LONGEST_IDLE_NOTICE_HOURS).min(idle / 2));
        let full = since
            .zip(notice)
            .and_then(|(since, n)| since.checked_add_signed(n));
        at = full.map_or(at, |full| full.max(at));
        held = since.is_none() && at <= now;
    }
    Some(Ending {
        at,
        reason,
        soon: expiring(vc),
        held,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{Value, json};

    fn at(hours: i64) -> DateTime<Utc> {
        parse_time("2026-01-01T00:00:00Z").unwrap() + Duration::hours(hours)
    }

    fn cluster(lifetime: Value, activity: Option<&str>, status: Value) -> VirtualCluster {
        let mut vc = json!({
            "apiVersion": "fastcluster.franshub.io/v1beta1", "kind": "VirtualCluster",
            "metadata": {"name": "a", "creationTimestamp": at(0).to_rfc3339(), "annotations": {}},
            "spec": {"owner": {"kind": "User", "name": "ann"}, "lifetime": lifetime,
                "budget": {"cpu": "1", "memory": "1Gi", "storage": "0", "pods": 1}},
            "status": status,
        });
        if let Some(activity) = activity {
            vc["metadata"]["annotations"][crate::crd::ANNOTATION_LAST_ACTIVITY] = json!(activity);
        }
        serde_json::from_value(vc).unwrap()
    }

    fn end(vc: &VirtualCluster, now: i64) -> Option<(i64, &'static str, bool)> {
        let e = ending(vc, at(now), Duration::hours(1))?;
        Some(((e.at - at(0)).num_hours(), e.reason.as_str(), e.soon))
    }

    #[test]
    fn before_the_operator_has_seen_it_the_end_follows_from_the_profile() {
        let both = || json!({"idleTimeout": "2d", "maxAge": "3d"});
        for (lifetime, activity, want) in [
            (json!({}), None, None),
            (json!({"maxAge": "3d"}), None, Some((72, "MaxAge", false))),
            (
                json!({"idleTimeout": "2d"}),
                None,
                Some((48, "Idle", false)),
            ),
            (both(), None, Some((48, "Idle", false))),
            (both(), Some(at(10)), Some((58, "Idle", false))),
            (both(), Some(at(24)), Some((72, "MaxAge", false))),
        ] {
            let activity = activity.map(|a| a.to_rfc3339());
            let vc = cluster(lifetime, activity.as_deref(), Value::Null);
            assert_eq!(end(&vc, 30), want, "{activity:?}");
        }
        assert_eq!(end(&cluster(Value::Null, None, Value::Null), 0), None);
    }

    #[test]
    fn a_rehearsal_shortens_the_hours_of_every_lifetime() {
        let vc = cluster(
            json!({"idleTimeout": "4h", "maxAge": "1d"}),
            None,
            Value::Null,
        );
        let end = |minutes| ending(&vc, at(0), Duration::minutes(minutes)).unwrap().at;
        assert_eq!(end(60), at(4));
        assert_eq!(end(2), at(0) + Duration::minutes(8));
    }

    #[test]
    fn a_new_activity_moves_an_idle_end_and_no_other() {
        let status = |reason: &str, end: i64| {
            json!({"expiresAt": at(end).to_rfc3339(), "expiryReason": reason, "lastActivity": at(0).to_rfc3339(),
                "conditions": [{"type": "Expiring", "status": "True"}]})
        };
        let lifetime = || json!({"idleTimeout": "2d", "maxAge": "30d"});
        let idle = |activity: &str| cluster(lifetime(), Some(activity), status("Idle", 48));
        assert_eq!(
            end(&idle(&at(40).to_rfc3339()), 41),
            Some((88, "Idle", false))
        );
        for no_activity in [at(0).to_rfc3339(), at(50).to_rfc3339(), "soon".into()] {
            assert_eq!(end(&idle(&no_activity), 41), Some((48, "Idle", true)));
        }
        let late = cluster(
            json!({"idleTimeout": "2d", "maxAge": "3d"}),
            Some(&at(40).to_rfc3339()),
            status("Idle", 48),
        );
        assert_eq!(end(&late, 41), Some((72, "MaxAge", true)));
        let old = cluster(
            lifetime(),
            Some(&at(700).to_rfc3339()),
            status("MaxAge", 720),
        );
        assert_eq!(end(&old, 701), Some((720, "MaxAge", true)));
    }

    #[test]
    fn a_late_notice_period_is_a_full_one() {
        let with = |since: Value| {
            let status = json!({"expiresAt": at(48).to_rfc3339(), "expiryReason": "Idle",
                "lastActivity": at(0).to_rfc3339(), "idleNoticeSince": since});
            cluster(json!({"idleTimeout": "2d"}), None, status)
        };
        assert_eq!(
            end(&with(json!(at(24).to_rfc3339())), 30),
            Some((48, "Idle", false))
        );
        assert_eq!(
            end(&with(json!(at(60).to_rfc3339())), 61),
            Some((84, "Idle", false))
        );
        assert_eq!(end(&with(Value::Null), 61), Some((48, "Idle", false)));
        let held = |since: Value, now| {
            ending(&with(since), at(now), Duration::hours(1))
                .unwrap()
                .held
        };
        assert!(held(Value::Null, 61) && !held(Value::Null, 47));
        assert!(!held(json!(at(24).to_rfc3339()), 61));
    }
}
