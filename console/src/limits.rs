use franshub_http::ApiError;
use serde_json::json;

use crate::config::Config;
use crate::crd::VirtualCluster;
use crate::error::{ErrorCode, error};
use crate::model::{self, LimitKind, LimitedResource, OriginKind};
use crate::quantity::{format_bytes, format_count, milli, parse_milli};

/// Stands for a quantity that cannot be read or is absurdly large, so that it blocks instead of being ignored.
const HUGE: i128 = 1_000_000_000_000_000_000_000;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Amount {
    pub clusters: u32,
    pub cpu: i128,
    pub memory: i128,
    pub storage: i128,
}

fn bounded_milli(v: Option<i128>) -> i128 {
    v.unwrap_or(HUGE).clamp(0, HUGE)
}

impl Amount {
    pub fn granted(vc: &VirtualCluster) -> Self {
        let b = &vc.spec.budget;
        Self {
            clusters: 1,
            cpu: bounded_milli(milli(&b.cpu)),
            memory: bounded_milli(milli(&b.memory)),
            storage: bounded_milli(milli(&b.storage)),
        }
    }

    pub fn used(vc: &VirtualCluster) -> Self {
        let used = vc.status.as_ref().and_then(|s| s.used.as_ref());
        let get = |k: &str| {
            used.and_then(|u| u.get(k))
                .map_or(0, |q| bounded_milli(milli(q)))
        };
        Self {
            clusters: 0,
            cpu: get("cpu"),
            memory: get("memory"),
            storage: get("storage"),
        }
    }

    pub fn parse(clusters: u32, cpu: &str, memory: &str, storage: &str) -> Self {
        let get = |v: &str| parse_milli(v).unwrap_or(0).clamp(0, HUGE);
        Self {
            clusters,
            cpu: get(cpu),
            memory: get(memory),
            storage: get(storage),
        }
    }

    fn zip(self, o: Self, clusters: fn(u32, u32) -> u32, rest: fn(i128, i128) -> i128) -> Self {
        Self {
            clusters: clusters(self.clusters, o.clusters),
            cpu: rest(self.cpu, o.cpu),
            memory: rest(self.memory, o.memory),
            storage: rest(self.storage, o.storage),
        }
    }

    pub fn plus(self, o: Self) -> Self {
        self.zip(o, u32::saturating_add, i128::saturating_add)
    }

    pub fn left_of(self, limit: Self) -> Self {
        limit.zip(self, u32::saturating_sub, |a, b| (a - b).max(0))
    }

    /// The highest share of a limit that is taken, in percent, and the resource it is about. It passes 100 when a limit
    /// was lowered.
    pub fn share_of(self, limit: Self) -> (f64, Option<LimitedResource>) {
        use LimitedResource::*;
        let mut highest = (0.0, None);
        for (resource, part, whole) in [
            (Clusters, self.clusters.into(), limit.clusters.into()),
            (Cpu, self.cpu, limit.cpu),
            (Memory, self.memory, limit.memory),
            (Storage, self.storage, limit.storage),
        ] {
            let share = match (part, whole) {
                (0, _) => 0.0,
                (_, 0) => 100.0,
                _ => (part as f64 / whole as f64 * 1000.0).round() / 10.0,
            };
            if share > highest.0 {
                highest = (share, Some(resource));
            }
        }
        highest
    }

    pub fn totals(&self) -> model::Totals {
        model::Totals {
            clusters: self.clusters,
            cpu: format_count(self.cpu),
            memory: format_bytes(self.memory),
            storage: format_bytes(self.storage),
        }
    }

    pub fn resources(&self) -> model::Resources {
        model::Resources {
            cpu: format_count(self.cpu),
            memory: format_bytes(self.memory),
            storage: format_bytes(self.storage),
        }
    }
}

pub fn total<'a>(
    clusters: impl Iterator<Item = &'a VirtualCluster>,
    of: fn(&VirtualCluster) -> Amount,
) -> Amount {
    clusters.map(of).fold(Amount::default(), Amount::plus)
}

/// A cluster of a person counts against that person and, when set, the team. One of a team or a robot counts against the
/// team only.
pub fn belongs(vc: &VirtualCluster, kind: LimitKind, name: &str) -> bool {
    match kind {
        LimitKind::Owner => vc.spec.owner.person() == Some(name),
        LimitKind::Team => vc.spec.team.as_deref() == Some(name),
    }
}

pub struct Effective {
    pub amount: Amount,
    pub origin: model::LimitOrigin,
}

/// The limit of a person or a team in the configuration.
pub fn effective(cfg: &Config, kind: LimitKind, name: &str) -> Effective {
    let l = &cfg.limits;
    let (amount, kind) = match kind {
        LimitKind::Owner => {
            let t = &l.total_per_owner;
            let a = Amount::parse(l.clusters_per_owner, &t.cpu, &t.memory, &t.storage);
            (a, OriginKind::Default)
        }
        LimitKind::Team => match l.teams.get(name) {
            Some(t) => {
                let a = Amount::parse(t.clusters, &t.cpu, &t.memory, &t.storage);
                (a, OriginKind::Configuration)
            }
            None => {
                let t = &l.total_per_team;
                let a = Amount::parse(l.clusters_per_team, &t.cpu, &t.memory, &t.storage);
                (a, OriginKind::Default)
            }
        },
    };
    Effective {
        amount,
        origin: model::LimitOrigin { kind },
    }
}

pub fn subject(kind: LimitKind, name: &str) -> String {
    format!("{}:{name}", kind.as_str())
}

pub fn exceeded(
    kind: LimitKind,
    name: &str,
    granted: Amount,
    add: Amount,
    limit: Amount,
) -> Result<(), ApiError> {
    let next = granted.plus(add);
    let (what, max, used) = if next.clusters > limit.clusters {
        (
            "clusters",
            limit.clusters.to_string(),
            granted.clusters.to_string(),
        )
    } else if next.cpu > limit.cpu {
        ("cpu", format_count(limit.cpu), format_count(granted.cpu))
    } else if next.memory > limit.memory {
        (
            "memory",
            format_bytes(limit.memory),
            format_bytes(granted.memory),
        )
    } else if next.storage > limit.storage {
        (
            "storage",
            format_bytes(limit.storage),
            format_bytes(granted.storage),
        )
    } else {
        return Ok(());
    };
    let of = match kind {
        LimitKind::Owner => "per owner".to_string(),
        LimitKind::Team => format!("of the team {name}"),
    };
    Err(error(
        ErrorCode::LimitExceeded,
        format!("the limit on {what} {of} would be exceeded"),
    )
    .with_details(json!({"limit": what, "max": max, "used": used, "of": subject(kind, name)})))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn a(clusters: u32, cpu: &str) -> Amount {
        Amount::parse(clusters, cpu, "1Gi", "1Gi")
    }

    #[test]
    fn shares_and_remainders_survive_a_lowered_limit() {
        use LimitedResource::*;
        let wide = |clusters, cpu| Amount::parse(clusters, cpu, "4Gi", "4Gi");
        assert_eq!(a(1, "2").share_of(wide(4, "4")), (50.0, Some(Cpu)));
        assert_eq!(a(3, "6").share_of(wide(4, "4")), (150.0, Some(Cpu)));
        assert_eq!(a(3, "1").share_of(wide(4, "4")), (75.0, Some(Clusters)));
        assert_eq!(Amount::default().share_of(Amount::default()), (0.0, None));
        assert_eq!(a(1, "0").share_of(wide(0, "4")), (100.0, Some(Clusters)));
        assert_eq!(a(3, "6").left_of(a(2, "4")), Amount::default());
    }

    #[test]
    fn an_unreadable_quantity_blocks() {
        let add = Amount {
            cpu: bounded_milli(None),
            ..Amount::default()
        };
        assert!(
            exceeded(
                LimitKind::Team,
                "t",
                Amount::default(),
                add,
                a(9, "1000000")
            )
            .is_err()
        );
        assert_eq!(bounded_milli(Some(-5)), 0);
    }
}
