//! What the conditions of a cluster mean for the person who uses it, what helps, and who can do it. The texts here are
//! fixed: the messages of the conditions stay with the conditions.

use chrono::{DateTime, Duration, Utc};

use crate::crd::{Condition, VirtualCluster};
use crate::model::{Health, HealthNote, HealthState, WhoActs, bounded};
use crate::service::{created_at, parse_time};

/// A new cluster is normally ready within two minutes.
const LONG_START: Duration = Duration::minutes(10);

struct Text {
    state: HealthState,
    summary: &'static str,
    advice: &'static str,
    who: WhoActs,
}

const fn text(
    state: HealthState,
    who: WhoActs,
    summary: &'static str,
    advice: &'static str,
) -> Option<Text> {
    Some(Text {
        state,
        summary,
        advice,
        who,
    })
}

/// What a condition says that is not as it should be. A condition that this console does not know says nothing here.
fn meaning(c: &Condition) -> Option<Text> {
    use HealthState::{Attention, Broken, Starting, Updating};
    use WhoActs::{Administrator, Nobody, You};
    match (c.r#type.as_str(), c.status.as_str(), c.reason.as_str()) {
        ("NamespaceConflict", "True", "NamespaceRetained") => text(
            Broken,
            You,
            "The cluster cannot start: the host still keeps volumes of an earlier cluster with this name.",
            "Delete this cluster and create one with another name. To use this name, an administrator has to remove the kept volumes first.",
        ),
        ("NamespaceConflict", "True", _) => text(
            Broken,
            You,
            "The cluster cannot start: its name is in use on the host for something else.",
            "Delete this cluster and create one with another name.",
        ),
        ("SyncPaused", "True", _) => text(
            Broken,
            Administrator,
            "The cluster is paused: changes that you make in it do not reach the host, so new Pods do not start.",
            "Pods that run already go on. Do not delete the cluster before its data is safe; an administrator has to look at its control plane.",
        ),
        ("ControlPlaneCurrent", "False", "Updating") => text(
            Updating,
            Nobody,
            "The control plane is being updated. kubectl can fail for about a minute.",
            "Wait and try again. Your applications go on running.",
        ),
        ("ControlPlaneCurrent", "False", "Stalled") => text(
            Attention,
            Administrator,
            "An update of the control plane does not finish.",
            "An administrator has to look at the control plane on the host.",
        ),
        ("ControlPlaneCurrent", "False", _) => text(
            HealthState::Ok,
            Nobody,
            "An update of the control plane waits for its turn.",
            "Nothing to do. When it begins, kubectl can fail for about a minute.",
        ),
        ("Ready", "False", "ReconcileFailed") => text(
            Broken,
            Administrator,
            "The host cannot bring the cluster into order.",
            "The console tries again by itself. If this stays for some minutes, an administrator has to look at the message.",
        ),
        ("Ready", "False", _) => text(
            Broken,
            Administrator,
            "The control plane does not answer, so kubectl can fail.",
            "It normally comes back by itself within some minutes. If not, an administrator has to look at it.",
        ),
        ("QuotaApplied", "False", _) => text(
            Starting,
            Nobody,
            "The budget is not in force yet.",
            "Nothing to do. Pods can wait until it is.",
        ),
        ("EgressApplied", "False", _) => text(
            Attention,
            Administrator,
            "The network rules of the profile are not in force for every Pod.",
            "Connections that the profile allows can fail. An administrator has to look at the message.",
        ),
        ("RoutingReady", "False", "KindNotServed" | "KindNotReadable") => text(
            Attention,
            You,
            "Applications get no address: the cluster does not offer HTTPRoute in the form that the host expects.",
            "If you installed your own definition of HTTPRoute, delete the CustomResourceDefinition httproutes.gateway.networking.k8s.io. The right one comes back by itself, but your HTTPRoutes go with the old one: apply them again. If you did not, ask your administrator.",
        ),
        ("RoutingReady", "False", _) => text(
            Attention,
            Administrator,
            "Applications get no address.",
            "Applications still answer inside the cluster and with kubectl port-forward. An administrator has to look at the Gateway of the installation.",
        ),
        ("HostObjectsHeld", "True", _) => text(
            Attention,
            Administrator,
            "The host has objects that this cluster no longer knows, and keeps them to lose no data.",
            "A Pod that needs one of their volumes waits. An administrator has to decide about these objects.",
        ),
        _ => None,
    }
}

fn starting(age: Option<Duration>) -> HealthNote {
    let long = age.is_some_and(|a| a > LONG_START);
    let (state, who, summary, advice) = match long {
        false => (
            HealthState::Starting,
            WhoActs::Nobody,
            "The cluster is starting.",
            "This normally takes about a minute. The page shows when it is ready.",
        ),
        true => (
            HealthState::Attention,
            WhoActs::Administrator,
            "The cluster takes longer to start than usual.",
            "The host may have no room for its control plane. An administrator has to look at it.",
        ),
    };
    HealthNote {
        state,
        condition: Some("Ready".into()),
        summary: summary.into(),
        advice: advice.into(),
        who,
        since: None,
    }
}

/// The worst of the notes is the state of the cluster, and the worst comes first.
pub fn of(vc: &VirtualCluster, refused: usize, now: DateTime<Utc>) -> Health {
    if vc.metadata.deletion_timestamp.is_some() {
        return Health {
            state: HealthState::Deleting,
            notes: Vec::new(),
        };
    }
    let status = vc.status.as_ref();
    let conditions = status.and_then(|s| s.conditions.as_deref());
    let conditions = conditions.unwrap_or_default();
    let is = |kind: &str, status: &str| {
        let found = conditions.iter().find(|c| c.r#type == kind);
        found.is_some_and(|c| c.status == status)
    };
    // The phase stays Ready when the control plane goes away later, so before that the cluster has never been ready.
    let been_ready = status.and_then(|s| s.phase.as_deref()) == Some("Ready");
    let blocked = is("NamespaceConflict", "True");
    let updating = conditions
        .iter()
        .any(|c| c.r#type == "ControlPlaneCurrent" && c.reason == "Updating");
    let failed = conditions
        .iter()
        .any(|c| c.r#type == "Ready" && c.reason == "ReconcileFailed");
    let mut notes = Vec::new();
    if !been_ready && !blocked && !failed && !is("Ready", "True") {
        notes.push(starting(created_at(vc).map(|c| now - c)));
    }
    for c in conditions {
        let explained = match c.r#type.as_str() {
            "Ready" => blocked || (updating && !failed) || (!been_ready && !failed),
            "EgressApplied" => blocked || !been_ready,
            "QuotaApplied" | "ControlPlaneCurrent" => !been_ready,
            _ => false,
        };
        if explained {
            continue;
        }
        if let Some(t) = meaning(c) {
            let since = c.last_transition_time.as_deref().and_then(parse_time);
            notes.push(HealthNote {
                state: t.state,
                condition: Some(bounded(&c.r#type, 128)),
                summary: t.summary.into(),
                advice: t.advice.into(),
                who: t.who,
                since,
            });
        }
    }
    if refused > 0 {
        notes.push(HealthNote {
            state: HealthState::Attention,
            condition: None,
            summary: "The host refuses fields of objects in the cluster.".into(),
            advice: "The list of refused fields says what to change in each.".into(),
            who: WhoActs::You,
            since: None,
        });
    }
    notes.sort_by_key(|n| std::cmp::Reverse(n.state));
    Health {
        state: notes.first().map_or(HealthState::Ok, |n| n.state),
        notes,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn vc(phase: Option<&str>, conditions: &[(&str, &str, &str)]) -> VirtualCluster {
        let conditions: Vec<_> = conditions
            .iter()
            .map(|(t, s, r)| {
                json!({"type": t, "status": s, "reason": r, "message": "<b>secret of the host</b>",
                    "lastTransitionTime": "2026-12-30T10:00:00Z"})
            })
            .collect();
        serde_json::from_value(json!({
            "apiVersion": "fastcluster.franshub.io/v1beta1", "kind": "VirtualCluster",
            "metadata": {"name": "demo", "creationTimestamp": "2026-12-30T09:59:00Z"},
            "spec": {"owner": {"kind": "User", "name": "mia"},
                "budget": {"cpu": "1", "memory": "1Gi", "storage": "1Gi", "pods": 5}},
            "status": {"phase": phase, "conditions": conditions},
        }))
        .unwrap()
    }

    fn at(text: &str) -> DateTime<Utc> {
        parse_time(text).unwrap()
    }

    fn state(
        phase: Option<&str>,
        conditions: &[(&str, &str, &str)],
    ) -> (HealthState, Vec<WhoActs>) {
        let h = of(&vc(phase, conditions), 0, at("2026-12-30T10:00:30Z"));
        let text = serde_json::to_string(&h).unwrap();
        assert!(!text.contains("secret"), "{text}");
        (h.state, h.notes.iter().map(|n| n.who).collect())
    }

    #[test]
    fn a_cluster_in_order_has_no_notes() {
        let good = [
            ("Ready", "True", "Available"),
            ("ControlPlaneReady", "True", "Available"),
            ("QuotaApplied", "True", "Applied"),
            ("SyncPaused", "False", "DatabaseKnown"),
            ("HostObjectsHeld", "False", "None"),
            ("EgressApplied", "True", "Applied"),
            ("ControlPlaneCurrent", "True", "Current"),
            ("RoutingReady", "True", "Available"),
            ("Expiring", "True", "Idle"),
            ("Later", "False", "Unknown"),
        ];
        assert_eq!(state(Some("Ready"), &good), (HealthState::Ok, vec![]));
    }

    #[test]
    fn every_reason_says_who_acts() {
        use HealthState::*;
        use WhoActs::*;
        for (kind, status, reason, wanted, who) in [
            (
                "Ready",
                "False",
                "ControlPlaneNotReady",
                Broken,
                Administrator,
            ),
            ("Ready", "False", "ReconcileFailed", Broken, Administrator),
            (
                "SyncPaused",
                "True",
                "DatabaseUnknown",
                Broken,
                Administrator,
            ),
            ("ControlPlaneCurrent", "False", "Updating", Updating, Nobody),
            (
                "ControlPlaneCurrent",
                "False",
                "Stalled",
                Attention,
                Administrator,
            ),
            ("ControlPlaneCurrent", "False", "Waiting", Ok, Nobody),
            ("QuotaApplied", "False", "Pending", Starting, Nobody),
            (
                "EgressApplied",
                "False",
                "EntryNotApplied",
                Attention,
                Administrator,
            ),
            (
                "RoutingReady",
                "False",
                "NoGateway",
                Attention,
                Administrator,
            ),
            ("RoutingReady", "False", "KindNotServed", Attention, You),
            (
                "HostObjectsHeld",
                "True",
                "VirtualObjectMissing",
                Attention,
                Administrator,
            ),
        ] {
            let got = state(Some("Ready"), &[(kind, status, reason)]);
            assert_eq!(got, (wanted, vec![who]), "{kind} {reason}");
        }
        for reason in ["NamespaceRetained", "NamespaceForeign"] {
            let got = state(
                Some("Blocked"),
                &[
                    ("NamespaceConflict", "True", reason),
                    ("Ready", "False", reason),
                    ("EgressApplied", "False", reason),
                ],
            );
            assert_eq!(got, (Broken, vec![You]), "{reason}");
        }
    }

    #[test]
    fn an_update_explains_why_the_cluster_is_not_ready() {
        let got = state(
            Some("Ready"),
            &[
                ("Ready", "False", "ControlPlaneNotReady"),
                ("ControlPlaneCurrent", "False", "Updating"),
            ],
        );
        assert_eq!(got, (HealthState::Updating, vec![WhoActs::Nobody]));
    }

    #[test]
    fn a_new_cluster_starts_and_a_slow_one_needs_an_administrator() {
        let new = [
            ("Ready", "False", "ControlPlaneNotReady"),
            ("QuotaApplied", "False", "Pending"),
        ];
        for (phase, conditions) in [(None, &[][..]), (Some("Provisioning"), &new[..])] {
            let got = state(phase, conditions);
            assert_eq!(got, (HealthState::Starting, vec![WhoActs::Nobody]));
            let late = of(&vc(phase, conditions), 0, at("2026-12-30T10:20:00Z"));
            assert_eq!(late.state, HealthState::Attention);
            assert_eq!(late.notes[0].who, WhoActs::Administrator);
        }
        let failed = [("Ready", "False", "ReconcileFailed")];
        assert_eq!(state(Some("Provisioning"), &failed).0, HealthState::Broken);
    }

    #[test]
    fn the_worst_comes_first_and_refused_fields_count() {
        let all = [
            ("ControlPlaneCurrent", "False", "Waiting"),
            ("HostObjectsHeld", "True", "VirtualObjectMissing"),
            ("SyncPaused", "True", "DatabaseUnknown"),
        ];
        let h = of(&vc(Some("Ready"), &all), 2, at("2026-12-30T10:00:30Z"));
        let order: Vec<_> = h.notes.iter().map(|n| n.state).collect();
        use HealthState::*;
        assert_eq!(order, [Broken, Attention, Attention, Ok]);
        assert_eq!(h.notes[0].since, Some(at("2026-12-30T10:00:00Z")));
        assert_eq!(h.state, Broken);
    }

    /// The mocks of the UI answer with these texts, so its pictures and tests show what the server says.
    #[test]
    fn the_mocks_of_the_ui_say_the_same() {
        let path = concat!(env!("CARGO_MANIFEST_DIR"), "/ui/src/mocks/health.json");
        let mocks: Vec<serde_json::Value> =
            serde_json::from_str(&std::fs::read_to_string(path).unwrap()).unwrap();
        assert!(!mocks.is_empty());
        for m in mocks {
            let of = |key: &str| m[key].as_str().unwrap().to_owned();
            let phase = match of("condition").as_str() {
                "NamespaceConflict" => "Blocked",
                _ => "Ready",
            };
            let conditions = [(&*of("condition"), &*of("status"), &*of("reason"))];
            let h = super::of(&vc(Some(phase), &conditions), 0, Utc::now());
            let note = serde_json::to_value(&h.notes[0]).unwrap();
            for key in ["condition", "state", "who", "summary", "advice"] {
                assert_eq!(note[key], m[key], "{key} of {}", m["reason"]);
            }
        }
    }
}
