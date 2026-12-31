use std::collections::BTreeMap;
use std::future::Future;

use anyhow::Context as _;
use axum::http::StatusCode;
use base64::Engine as _;
use base64::engine::general_purpose::STANDARD;
use chrono::{DateTime, Duration, SecondsFormat, Utc};
use franshub_access::AuditFilter;
use franshub_http::ApiError;
use k8s_openapi::apimachinery::pkg::api::resource::Quantity;
use k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta;
use rustls::pki_types::pem::{PemObject, SectionKind};
use serde_json::{Value, json};

use crate::access::{
    AUDIT_READ, Action, CLUSTERS_ADMIN, CLUSTERS_CREATE, CLUSTERS_READ, Caller,
    owner_name_supported,
};
use crate::app::AppState;
use crate::cluster::KubeError;
use crate::config::{Profile, dns_label};
use crate::crd::{
    ANNOTATION_LAST_ACTIVITY, ANNOTATION_PROFILE, Budget, DeletionPolicy, Isolation, Lifetime,
    Owner, OwnerKind, Routing, StorageClass, VirtualCluster, VirtualClusterSpec,
};
use crate::credential;
use crate::db::RobotName;
use crate::error::{ErrorCode, error, not_found, unavailable};
use crate::lifetime::ending;
use crate::limits::{self, Amount, belongs, total};
use crate::model::{self, LimitKind, VolumePolicy, bounded};
use crate::{health, names, refusals, usage};

const DEFAULT_LIST: u32 = 100;
const MAX_LIST: u32 = 500;
const MAX_EVENTS: usize = 100;
const MAX_HOSTNAMES: usize = 20;
const ATTEMPTS: u32 = 4;
const INSTALL_HINT: &str = "kubectl needs the program fastcluster to connect to this cluster. How to install it and sign in: https://github.com/frans-hub-io/fastcluster. A pipeline or an agent sets FC_CONSOLE and FC_TOKEN instead of signing in";
/// The annotation is written at most this often.
const KEEP_EVERY: Duration = Duration::minutes(5);

pub async fn detached<T: Send + 'static>(
    f: impl Future<Output = Result<T, ApiError>> + Send + 'static,
) -> Result<T, ApiError> {
    tokio::spawn(f)
        .await
        .unwrap_or_else(|_| Err(ApiError::internal()))
}

pub async fn refused<T>(
    s: &AppState,
    caller: &Caller,
    action: &str,
    target: Option<&str>,
    result: Result<T, ApiError>,
) -> Result<T, ApiError> {
    refused_with(s, caller, action, target, json!({}), result).await
}

/// Records a refusal with more detail than its reason.
pub async fn refused_with<T>(
    s: &AppState,
    caller: &Caller,
    action: &str,
    target: Option<&str>,
    mut detail: Value,
    result: Result<T, ApiError>,
) -> Result<T, ApiError> {
    if let Err(e) = &result {
        detail["reason"] = json!(e.body().code);
        detail["status"] = json!(e.status().as_u16());
        let mut cluster = target;
        if !(action.starts_with("cluster.") || action == "credential.issue") {
            detail["target"] = json!(cluster.take().map(|t| bounded(t, 64)));
        }
        let _ = s
            .audit
            .record(caller, &format!("{action}.denied"), cluster, detail)
            .await;
    }
    result
}

pub fn name_of(vc: &VirtualCluster) -> &str {
    vc.metadata.name.as_deref().unwrap_or_default()
}

pub fn uid_of(vc: &VirtualCluster) -> &str {
    vc.metadata.uid.as_deref().unwrap_or_default()
}

pub fn created_at(vc: &VirtualCluster) -> Option<DateTime<Utc>> {
    vc.metadata
        .creation_timestamp
        .as_ref()
        .and_then(|t| parse_time(&t.0.to_string()))
}

pub fn parse_time(s: &str) -> Option<DateTime<Utc>> {
    DateTime::parse_from_rfc3339(s)
        .ok()
        .map(|t| t.with_timezone(&Utc))
}

pub fn profile_of<'a>(s: &'a AppState, vc: &VirtualCluster) -> Option<&'a Profile> {
    let name = vc.metadata.annotations.as_ref()?.get(ANNOTATION_PROFILE)?;
    s.cfg.profiles.iter().find(|p| p.name == *name)
}

pub fn health_of(vc: &VirtualCluster) -> model::Health {
    let refused = vc.status.as_ref().and_then(|s| s.refused.clone());
    let refused = refusals::view(refused.unwrap_or_default());
    health::of(vc, refused.len(), Utc::now())
}

/// The API keeps volumes when the field is unset.
fn volumes(vc: &VirtualCluster) -> VolumePolicy {
    let policy = vc.spec.deletion_policy.as_ref();
    match policy.and_then(|p| p.persistent_volume_claims.as_deref()) {
        Some("Delete") => VolumePolicy::Delete,
        _ => VolumePolicy::Retain,
    }
}

/// Written by the console, or by the automation of an administrator. Anything that is not a time counts as absent.
pub fn last_activity(vc: &VirtualCluster) -> Option<DateTime<Utc>> {
    let annotations = vc.metadata.annotations.as_ref()?;
    parse_time(annotations.get(ANNOTATION_LAST_ACTIVITY)?)
}

/// What the status says about application addresses. It comes from inside the cluster, so a name that this cluster cannot
/// have is left out. Without the domain that is every name.
fn applications(vc: &VirtualCluster, domain: Option<&str>) -> Option<model::Applications> {
    let gateway = vc.spec.routing.as_ref()?.gateway.as_deref();
    if gateway != Some(model::RoutingGateway::Shared.as_str()) {
        return None;
    }
    let told = vc.status.as_ref().and_then(|s| s.routing.clone());
    let told = told.unwrap_or_default();
    let mut hostnames = told.hostnames;
    hostnames.retain(|h| domain.is_some_and(|d| names::is_hostname_of(h, name_of(vc), d)));
    hostnames.truncate(MAX_HOSTNAMES);
    Some(model::Applications {
        count: told.count.max(hostnames.len() as i32),
        hostnames,
        domain: domain.map(Into::into),
    })
}

pub fn view(s: &AppState, caller: &Caller, vc: &VirtualCluster) -> model::Cluster {
    let status = vc.status.clone().unwrap_or_default();
    let own = caller.is_owner(&vc.spec);
    let allowed = |a| caller.decide(a, Some(&vc.spec)).is_ok();
    let q = |q: &Quantity| bounded(&q.0, 64);
    let b = &vc.spec.budget;
    let used = status.used.map(|u| {
        let get = |k: &str| u.get(k).map(q);
        model::Usage {
            cpu: get("cpu"),
            memory: get("memory"),
            ephemeral_storage: get("ephemeral-storage"),
            storage: get("storage"),
            pods: get("pods"),
        }
    });
    let deleting = vc.metadata.deletion_timestamp.is_some();
    let end = ending(vc, Utc::now(), s.cfg.lifetime_hour());
    let lifetime = vc.spec.lifetime.as_ref();
    model::Cluster {
        name: name_of(vc).to_string(),
        owner: bounded(&vc.spec.owner.name, 253),
        owner_kind: vc.spec.owner.kind,
        team: vc.spec.team.as_deref().map(|t| bounded(t, 63)),
        own,
        profile: profile_of(s, vc).map(|p| p.name.clone()),
        kubernetes_version: vc.spec.kubernetes_version.clone(),
        budget: model::Budget {
            cpu: q(&b.cpu),
            memory: q(&b.memory),
            storage: q(&b.storage),
            ephemeral_storage: b.ephemeral_storage.as_ref().map(q).unwrap_or_default(),
            pods: b.pods,
        },
        used,
        pod_security: vc
            .spec
            .isolation
            .as_ref()
            .and_then(|i| i.pod_security.clone()),
        phase: status.phase.map(|p| bounded(&p, 64)),
        deleting,
        endpoint: status.endpoint.map(|e| bounded(&e, 512)),
        created_at: created_at(vc),
        expires_at: end.map(|e| e.at),
        expiry_reason: end.map(|e| e.reason),
        expiring: end.is_some_and(|e| e.soon),
        max_age: lifetime.and_then(|l| l.max_age.clone()),
        idle_timeout: lifetime.and_then(|l| l.idle_timeout.clone()),
        last_activity: last_activity(vc),
        volumes: volumes(vc),
        egress: vc
            .spec
            .egress
            .clone()
            .and_then(|e| serde_json::from_value(e).ok()),
        egress_applied: status
            .conditions
            .iter()
            .flatten()
            .any(|c| c.r#type == "EgressApplied" && c.status == "True"),
        applications: applications(vc, s.cfg.applications.domain.as_deref()),
        refused: refusals::view(status.refused.unwrap_or_default()),
        health: health_of(vc),
        conditions: status
            .conditions
            .unwrap_or_default()
            .into_iter()
            .take(32)
            .map(|c| model::Condition {
                r#type: bounded(&c.r#type, 128),
                status: bounded(&c.status, 16),
                reason: bounded(&c.reason, 128),
                message: bounded(&c.message, 512),
                last_transition_time: c.last_transition_time.map(|t| bounded(&t, 64)),
            })
            .collect(),
        actions: model::Actions {
            keep: !deleting && allowed(Action::Keep),
            delete: !deleting && allowed(Action::Delete),
            kubeconfig: !deleting && allowed(Action::Connect),
            owner: if deleting {
                Vec::new()
            } else {
                new_owners(s, caller, vc)
            },
        },
    }
}

pub fn list(
    s: &AppState,
    caller: &Caller,
    query: &model::ListQuery,
) -> Result<model::ClusterList, ApiError> {
    caller.require_anywhere(CLUSTERS_READ)?;
    let limit = query.limit.unwrap_or(DEFAULT_LIST);
    if !(1..=MAX_LIST).contains(&limit) {
        return Err(error(ErrorCode::BadRequest, "limit must be 1 to 500"));
    }
    let after = query.after.as_deref().unwrap_or_default();
    let mut all = s.clusters.cached_list()?;
    all.retain(|vc| name_of(vc) > after && caller.decide(Action::Read, Some(&vc.spec)).is_ok());
    all.sort_by(|a, b| name_of(a).cmp(name_of(b)));
    let more = all.len() > limit as usize;
    all.truncate(limit as usize);
    let next = more
        .then(|| all.last().map(|vc| name_of(vc).to_string()))
        .flatten();
    Ok(model::ClusterList {
        items: all.iter().map(|vc| view(s, caller, vc)).collect(),
        next,
        stale_since: s.clusters.stale_since(),
    })
}

pub async fn live(
    s: &AppState,
    caller: &Caller,
    action: Action,
    name: &str,
) -> Result<VirtualCluster, ApiError> {
    caller.require_anywhere(action.permission())?;
    let vc = s.clusters.live_get(name).await?;
    caller.decide(action, vc.as_ref().map(|v| &v.spec))?;
    vc.ok_or_else(|| not_found("cluster"))
}

pub async fn get(s: &AppState, caller: &Caller, name: &str) -> Result<model::Cluster, ApiError> {
    caller.require_anywhere(CLUSTERS_READ)?;
    if s.clusters.stale_since().is_none()
        && let Some(vc) = s.clusters.cached_get(name)
        && caller.decide(Action::Read, Some(&vc.spec)).is_ok()
    {
        return Ok(view(s, caller, &vc));
    }
    let vc = live(s, caller, Action::Read, name).await?;
    Ok(view(s, caller, &vc))
}

pub async fn events(
    s: &AppState,
    caller: &Caller,
    name: &str,
) -> Result<model::EventList, ApiError> {
    let vc = live(s, caller, Action::Read, name).await?;
    let items = events_of(s, &vc).await?;
    Ok(model::EventList { items })
}

pub async fn events_of(s: &AppState, vc: &VirtualCluster) -> Result<Vec<model::Event>, ApiError> {
    let mut items: Vec<model::Event> = s
        .clusters
        .events(uid_of(vc))
        .await?
        .into_iter()
        .map(|e| {
            let last_seen = e
                .last_timestamp
                .map(|t| t.0.to_string())
                .or_else(|| e.event_time.map(|t| t.0.to_string()))
                .or_else(|| e.first_timestamp.map(|t| t.0.to_string()));
            model::Event {
                r#type: bounded(e.type_.as_deref().unwrap_or_default(), 32),
                reason: bounded(e.reason.as_deref().unwrap_or_default(), 128),
                message: bounded(e.message.as_deref().unwrap_or_default(), 1024),
                count: e
                    .count
                    .or_else(|| e.series.and_then(|s| s.count))
                    .unwrap_or(1),
                last_seen,
            }
        })
        .collect();
    items.sort_by(|a, b| b.last_seen.cmp(&a.last_seen));
    items.truncate(MAX_EVENTS);
    Ok(items)
}

pub fn profiles(s: &AppState, caller: &Caller) -> Result<model::ProfileList, ApiError> {
    caller.require_anywhere(CLUSTERS_READ)?;
    let (kind, subject) = match &caller.robot {
        Some(robot) => (LimitKind::Team, Some(robot.team.as_str())),
        None => (LimitKind::Owner, caller.person.as_deref()),
    };
    let limit = limits::effective(&s.cfg, kind, subject.unwrap_or_default()).amount;
    let (granted, remaining) = match subject {
        Some(subject) => {
            let all = s.clusters.cached_list()?;
            let mine = all
                .iter()
                .map(AsRef::as_ref)
                .filter(|vc| belongs(vc, kind, subject));
            let granted = total(mine, Amount::granted);
            (granted, granted.left_of(limit))
        }
        None => Default::default(),
    };
    Ok(model::ProfileList {
        items: s
            .cfg
            .profiles
            .iter()
            .map(|p| model::Profile {
                name: p.name.clone(),
                description: p.description.clone(),
                budget: p.budget.clone(),
                max_age: p.max_age.clone(),
                idle_timeout: p.idle_timeout.clone(),
                versions: p.versions.clone(),
                pod_security: p.pod_security.clone(),
                storage_classes: p.storage_classes.clone(),
                volumes: p.volumes,
                egress: p.egress.clone(),
                routing: p.routing.clone(),
            })
            .collect(),
        require_team: s.cfg.limits.require_team,
        limits: limit.totals(),
        used: granted.totals(),
        remaining: remaining.totals(),
    })
}

pub async fn create(
    s: AppState,
    caller: Caller,
    request: Result<model::CreateCluster, ApiError>,
) -> Result<model::Cluster, ApiError> {
    detached(async move {
        let target = request.as_ref().ok().map(|r| bounded(&r.name, 64));
        let result = create_inner(&s, &caller, request).await;
        refused(&s, &caller, "cluster.create", target.as_deref(), result).await
    })
    .await
}

async fn create_inner(
    s: &AppState,
    caller: &Caller,
    request: Result<model::CreateCluster, ApiError>,
) -> Result<model::Cluster, ApiError> {
    caller.require_anywhere(CLUSTERS_CREATE)?;
    let req = request?;
    let team = match &caller.robot {
        Some(robot) => Some(req.team.unwrap_or_else(|| robot.team.clone())),
        None => req.team,
    };
    match team.as_deref() {
        None => {
            caller.require(CLUSTERS_CREATE)?;
            if s.cfg.limits.require_team {
                return Err(error(
                    ErrorCode::TeamRequired,
                    "choose a team: this installation has no clusters without one",
                ));
            }
        }
        Some(team) if usage::may_create(s, caller, team) => {}
        Some(team) if caller.teams.contains_key(team) => {
            return Err(crate::error::forbidden_permission(CLUSTERS_CREATE));
        }
        Some(_) => return Err(not_found("team")),
    }
    let own = caller.as_owner();
    let owner = match req.owner {
        None => own.clone().ok_or_else(|| {
            error(
                ErrorCode::NoOwner,
                "this token does not act for a person or a robot, so it cannot own a cluster",
            )
        })?,
        Some(owner) => {
            let owner = owner.resolve(team.as_deref())?;
            let shared = owner.kind == OwnerKind::Team && caller.robot.is_none();
            let administrator = caller.signed_in() && caller.has(CLUSTERS_ADMIN);
            if own.as_ref() != Some(&owner) && !shared && !administrator {
                return Err(error(
                    ErrorCode::OwnerNotAllowed,
                    "you can create a cluster for yourself or for the team; only a signed-in administrator can choose another owner",
                ));
            }
            owner
        }
    };
    receiver(s, &owner, team.as_deref()).await?;
    let name = req.name.as_str();
    if !dns_label(name) || name.len() > 40 || name.ends_with("-system") || name.contains("--") {
        return Err(error(
            ErrorCode::BadRequest,
            "the name must have 1 to 40 lowercase letters, digits or dashes, start and end with a letter or digit, not have two dashes in a row and not end with -system",
        ));
    }
    let profile = s
        .cfg
        .profiles
        .iter()
        .find(|p| p.name == req.profile)
        .ok_or_else(|| error(ErrorCode::UnknownProfile, "no such profile"))?;
    let version = match req.kubernetes_version {
        Some(v) if profile.versions.contains(&v) => v,
        Some(_) => {
            return Err(error(
                ErrorCode::BadRequest,
                "the profile does not offer this Kubernetes version",
            ));
        }
        None => profile.versions.first().cloned().unwrap_or_default(),
    };
    let b = &profile.budget;
    let q = |v: &str| Quantity(v.to_string());
    let vc = VirtualCluster {
        metadata: ObjectMeta {
            name: Some(name.to_string()),
            annotations: Some(BTreeMap::from([(
                ANNOTATION_PROFILE.to_string(),
                profile.name.clone(),
            )])),
            ..ObjectMeta::default()
        },
        spec: VirtualClusterSpec {
            owner: owner.clone(),
            team,
            kubernetes_version: Some(version),
            budget: Budget {
                cpu: q(&b.cpu),
                memory: q(&b.memory),
                ephemeral_storage: Some(q(&b.ephemeral_storage)),
                storage: q(&b.storage),
                pods: b.pods,
            },
            isolation: Some(Isolation {
                pod_security: Some(profile.pod_security.clone()),
            }),
            egress: Some(serde_json::to_value(&profile.egress).map_err(|_| ApiError::internal())?),
            routing: Some(Routing {
                gateway: Some(profile.routing.gateway.as_str().into()),
            }),
            lifetime: Some(Lifetime {
                idle_timeout: profile.idle_timeout.clone(),
                max_age: Some(profile.max_age.clone()),
            }),
            storage_classes: Some(
                profile
                    .storage_classes
                    .iter()
                    .map(|c| StorageClass {
                        name: c.name.clone(),
                        default: c.default,
                    })
                    .collect(),
            ),
            deletion_policy: Some(DeletionPolicy {
                persistent_volume_claims: Some(profile.volumes.as_str().into()),
            }),
        },
        status: None,
    };
    let mut detail = json!({
        "owner": owner.name,
        "ownerKind": owner.kind,
        "team": vc.spec.team,
        "profile": profile.name,
        "maxAge": profile.max_age,
        "idleTimeout": profile.idle_timeout,
        "egress": profile.egress,
        "routing": profile.routing,
    });
    // As for every change to a cluster of somebody else, the record comes first, and nothing happens without it.
    let foreign = own.as_ref() != Some(&owner);
    if foreign {
        detail["createdBy"] = json!(caller.principal.name);
    }
    let created = {
        let _local = s.create_lock.lock().await;
        let mut lock = ownership_lock(s).await?;
        // The name may have been released while this request waited, and then somebody else can have it.
        if let Some(id) = caller.person_id {
            let person = s.db.person_by_id(id).await.map_err(|e| {
                tracing::error!(error = %e, "reading a person failed");
                unavailable("authentication")
            })?;
            person.ok_or_else(ApiError::unauthorized)?;
        }
        let all = s.clusters.live_list().await?;
        let taken = all.iter().find(|c| name_of(c) == name);
        if let Some(yours) = taken.and_then(|c| already_yours(caller, c, &owner)) {
            return Err(yours);
        }
        // The limits come before the name of somebody else, so nobody at a limit can ask for names.
        within_limits(s, &all, None, &vc)?;
        within_reserved(s, &mut lock, &all, &vc).await?;
        // Also while the cluster is being deleted: it can be gone a moment later, and then the name is still not free.
        if taken.is_some() {
            return Err(KubeError::Exists.into());
        }
        let holder = names::holder(&owner, vc.spec.team.as_deref());
        let free = names::free_at(&mut lock, name, &holder);
        if let Some(at) = free.await.map_err(names_unavailable)? {
            let _ = lock.commit().await;
            return Err(name_kept(at));
        }
        if foreign {
            s.audit
                .record(caller, "cluster.create", Some(name), detail.clone())
                .await
                .map_err(|_| unavailable("the audit log"))?;
        }
        let created = match s.clusters.create(&vc).await {
            Ok(created) => Ok(created),
            Err(e) => after_failed_create(s, caller, &vc, e).await,
        };
        if let Ok(vc) = &created {
            name_taken_by(&mut lock, vc).await;
        }
        let _ = lock.commit().await;
        created?
    };
    // The record of a cluster for somebody else is older than its UID, so a second one has it.
    let action = if foreign {
        "cluster.created"
    } else {
        "cluster.create"
    };
    detail["uid"] = json!(uid_of(&created));
    let _ = s.audit.record(caller, action, Some(name), detail).await;
    Ok(view(s, caller, &created))
}

pub async fn ownership_lock(
    s: &AppState,
) -> Result<sqlx::Transaction<'static, sqlx::Postgres>, ApiError> {
    s.db.creation_lock().await.map_err(|e| {
        tracing::warn!(error = %e, "taking the creation lock failed");
        error(ErrorCode::Busy, "cluster creation is busy; try again")
    })
}

fn names_unavailable(e: sqlx::Error) -> ApiError {
    tracing::error!(error = %e, "reading the names of clusters failed");
    unavailable("the list of cluster names")
}

/// Says when the name is free, and not whose it was.
fn name_kept(at: DateTime<Utc>) -> ApiError {
    let at = names::shown(at);
    let text = at.format("%Y-%m-%d %H:%M UTC");
    let message = format!(
        "this cluster name is not available before {text}, because it was in use a short time ago; choose another one"
    );
    let details = json!({"freeAt": at.format("%Y-%m-%dT%H:00:00Z").to_string()});
    error(ErrorCode::NameTaken, message).with_details(details)
}

/// The change has happened, so an error is only logged. The next look at the names repeats what is missing.
async fn name_taken_by(db: &mut sqlx::PgConnection, vc: &VirtualCluster) {
    if let Err(e) = names::record(db, [vc]).await {
        tracing::warn!(error = %e, cluster = %name_of(vc), "recording the holder of a name failed");
    }
}

/// Checks the limits that `after` counts against and `before` did not. Needs the ownership lock.
fn within_limits(
    s: &AppState,
    all: &[VirtualCluster],
    before: Option<&VirtualCluster>,
    after: &VirtualCluster,
) -> Result<(), ApiError> {
    let subjects = [
        after.spec.owner.person().map(|n| (LimitKind::Owner, n)),
        after.spec.team.as_deref().map(|n| (LimitKind::Team, n)),
    ];
    for (kind, name) in subjects.into_iter().flatten() {
        if before.is_some_and(|vc| belongs(vc, kind, name)) {
            continue;
        }
        let granted = total(
            all.iter().filter(|c| belongs(c, kind, name)),
            Amount::granted,
        );
        let limit = limits::effective(&s.cfg, kind, name).amount;
        limits::exceeded(kind, name, granted, Amount::granted(after), limit)?;
    }
    Ok(())
}

/// Bounds the names of deleted clusters that one owner keeps from everybody else. At the bound the owner gets no further
/// name; no reservation ends early, and a deletion always works. Needs the ownership lock.
async fn within_reserved(
    s: &AppState,
    lock: &mut sqlx::PgConnection,
    all: &[VirtualCluster],
    after: &VirtualCluster,
) -> Result<(), ApiError> {
    let (owner, team) = (&after.spec.owner, after.spec.team.as_deref());
    let holder = names::holder(owner, team);
    let existing: Vec<&str> = all.iter().map(name_of).collect();
    let reserved = names::reserved(lock, &holder, name_of(after), &existing);
    let max = s.cfg.limits.reserved_names_per_owner;
    let Some(used) = reserved.await.map_err(names_unavailable)? else {
        return Ok(());
    };
    if used < i64::from(max) {
        return Ok(());
    }
    let of = match owner.kind {
        OwnerKind::User => format!("owner:{}", owner.name),
        OwnerKind::Team => format!("team:{}", owner.name),
        OwnerKind::Robot => format!("robot:{}/{}", team.unwrap_or_default(), owner.name),
    };
    Err(error(
        ErrorCode::LimitExceeded,
        "too many names of deleted clusters are reserved for this owner; use one of them again, or ask an administrator to free some",
    )
    .with_details(json!({"limit": "reservedNames", "max": max.to_string(), "used": used.to_string(), "of": of})))
}

/// Whether somebody can own a cluster of this team. That a person exists only the identity provider knows.
async fn receiver(s: &AppState, owner: &Owner, team: Option<&str>) -> Result<(), ApiError> {
    match owner.kind {
        OwnerKind::User if !owner_name_supported(&owner.name) => Err(error(
            ErrorCode::OwnerNameNotSupported,
            "the user name cannot own a cluster: it must start with a letter or digit, use only letters, digits and . _ % + @ -, and have at most 253 characters",
        )),
        OwnerKind::Robot => {
            let name = RobotName {
                team: team.unwrap_or_default().to_string(),
                name: owner.name.clone(),
            };
            let found = s.db.robot(&name).await.map_err(|e| {
                tracing::error!(error = %e, "reading a robot failed");
                unavailable("the list of robots")
            })?;
            found.map(|_| ()).ok_or_else(|| not_found("robot"))
        }
        _ => Ok(()),
    }
}

/// The cluster of the caller, or the one of the team when the caller wanted another for the team and may see it.
fn already_yours(caller: &Caller, vc: &VirtualCluster, wanted: &Owner) -> Option<ApiError> {
    let own = caller.is_owner(&vc.spec);
    let shared = wanted.kind == OwnerKind::Team
        && vc.spec.owner == *wanted
        && caller.decide(Action::Read, Some(&vc.spec)).is_ok();
    if !own && !shared {
        return None;
    }
    let deleting = vc.metadata.deletion_timestamp.is_some();
    let message = match (deleting, own) {
        (true, true) => {
            "your cluster with this name is still being deleted; try again when it is gone"
        }
        (true, false) => {
            "the cluster of the team with this name is still being deleted; try again when it is gone"
        }
        (false, true) => "you already have a cluster with this name",
        (false, false) => "the team already has a cluster with this name",
    };
    let details = json!({"cluster": name_of(vc), "deleting": deleting});
    Some(error(ErrorCode::AlreadyYours, message).with_details(details))
}

/// A create that got no answer may have worked, and the name was free a moment ago under the same lock.
async fn after_failed_create(
    s: &AppState,
    caller: &Caller,
    wanted: &VirtualCluster,
    e: KubeError,
) -> Result<VirtualCluster, ApiError> {
    if !matches!(e, KubeError::Exists | KubeError::Other) {
        return Err(e.into());
    }
    let Ok(Some(found)) = s.clusters.live_get(name_of(wanted)).await else {
        return Err(e.into());
    };
    let profile = |vc: &VirtualCluster| {
        let annotations = vc.metadata.annotations.as_ref();
        annotations.and_then(|a| a.get(ANNOTATION_PROFILE)).cloned()
    };
    let same = found.spec.owner == wanted.spec.owner
        && found.spec.team == wanted.spec.team
        && profile(&found) == profile(wanted);
    if e == KubeError::Other && same {
        return Ok(found);
    }
    Err(already_yours(caller, &found, &wanted.spec.owner).unwrap_or_else(|| e.into()))
}

/// Writes the audit record of a change to a cluster. For a cluster of somebody else, which one of a team or a robot is to
/// a person, and for a change of owner that happens before the change, and the change fails without it; if the change then
/// fails, a second record says so.
struct Trail {
    action: &'static str,
    detail: Option<Value>,
}

impl Trail {
    fn new(action: &'static str) -> Self {
        Self {
            action,
            detail: None,
        }
    }

    async fn before(
        &mut self,
        s: &AppState,
        caller: &Caller,
        vc: &VirtualCluster,
    ) -> Result<(), ApiError> {
        if caller.is_owner(&vc.spec) {
            return Ok(());
        }
        self.first(s, caller, vc, change_detail(vc)).await
    }

    async fn first(
        &mut self,
        s: &AppState,
        caller: &Caller,
        vc: &VirtualCluster,
        detail: Value,
    ) -> Result<(), ApiError> {
        if self.detail.as_ref() == Some(&detail) {
            return Ok(());
        }
        s.audit
            .record(caller, self.action, Some(name_of(vc)), detail.clone())
            .await
            .map_err(|_| unavailable("the audit log"))?;
        self.detail = Some(detail);
        Ok(())
    }

    async fn after(self, s: &AppState, caller: &Caller, vc: &VirtualCluster) {
        if self.detail.is_none() {
            let detail = change_detail(vc);
            let _ = s
                .audit
                .record(caller, self.action, Some(name_of(vc)), detail)
                .await;
        }
    }
}

fn change_detail(vc: &VirtualCluster) -> Value {
    json!({
        "owner": vc.spec.owner.name,
        "ownerKind": vc.spec.owner.kind,
        "team": vc.spec.team,
        "volumes": volumes(vc),
        "uid": uid_of(vc),
    })
}

/// Records that somebody who may use the cluster still needs it. That moves an end for idleness and no other.
pub async fn keep(s: AppState, caller: Caller, name: String) -> Result<model::Cluster, ApiError> {
    detached(async move {
        let result = keep_inner(&s, &caller, &name).await;
        refused(&s, &caller, "cluster.keep", Some(&name), result).await
    })
    .await
}

async fn keep_inner(s: &AppState, caller: &Caller, name: &str) -> Result<model::Cluster, ApiError> {
    let mut trail = Trail::new("cluster.keep");
    for attempt in 1.. {
        let vc = live(s, caller, Action::Keep, name).await?;
        if vc.metadata.deletion_timestamp.is_some() {
            return Err(error(ErrorCode::Conflict, "the cluster is being deleted"));
        }
        let now = Utc::now();
        if recently_active(&vc, now) {
            return Ok(view(s, caller, &vc));
        }
        trail.before(s, caller, &vc).await?;
        let at = now.to_rfc3339_opts(SecondsFormat::Secs, true);
        match s.clusters.update(&vc, &at, None).await {
            Ok(updated) => {
                trail.after(s, caller, &vc).await;
                return Ok(view(s, caller, &updated));
            }
            Err(KubeError::Conflict) if attempt < ATTEMPTS => {}
            Err(e) => return Err(e.into()),
        }
    }
    Err(ApiError::internal())
}

/// Gives a cluster to another owner. Its team stays, or is set for good when it has none.
pub async fn change_owner(
    s: AppState,
    caller: Caller,
    name: String,
    request: Result<model::OwnerRef, ApiError>,
) -> Result<model::Cluster, ApiError> {
    detached(async move {
        let result = change_owner_inner(&s, &caller, &name, request).await;
        refused(&s, &caller, "cluster.owner", Some(&name), result).await
    })
    .await
}

/// The kinds of owner that the caller may give the cluster to.
fn new_owners(s: &AppState, caller: &Caller, vc: &VirtualCluster) -> Vec<OwnerKind> {
    let may = |to: Owner| caller.decide_owner(Some(&vc.spec), &to).is_ok();
    let mut kinds = Vec::new();
    let to_team = match vc.spec.team.as_deref() {
        Some(team) => vc.spec.owner.kind != OwnerKind::Team && may(Owner::team(team)),
        None => s.teams.iter().any(|t| may(Owner::team(t))),
    };
    if to_team {
        kinds.push(OwnerKind::Team);
    }
    if vc.spec.team.is_some() && may(Owner::robot("")) {
        kinds.push(OwnerKind::Robot);
    }
    if may(Owner::user("")) {
        kinds.push(OwnerKind::User);
    }
    kinds
}

/// The new owner, after every check that needs no lock.
async fn new_owner(
    s: &AppState,
    caller: &Caller,
    vc: &VirtualCluster,
    request: &model::OwnerRef,
) -> Result<Owner, ApiError> {
    caller.decide(Action::ChangeOwner, Some(&vc.spec))?;
    let chosen = request
        .name
        .as_deref()
        .filter(|_| request.kind == OwnerKind::Team);
    let team = vc.spec.team.as_deref().or(chosen);
    let owner = request.clone().resolve(team)?;
    if owner != vc.spec.owner {
        caller.decide_owner(Some(&vc.spec), &owner)?;
        if vc.spec.team.is_none() && team.is_some_and(|t| !s.teams.contains(t)) {
            return Err(not_found("team"));
        }
        receiver(s, &owner, team).await?;
        if vc.metadata.deletion_timestamp.is_some() {
            return Err(error(ErrorCode::Conflict, "the cluster is being deleted"));
        }
    }
    Ok(owner)
}

async fn change_owner_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
    request: Result<model::OwnerRef, ApiError>,
) -> Result<model::Cluster, ApiError> {
    let vc = live(s, caller, Action::ChangeOwner, name).await?;
    let request = request?;
    // A repeated request, for example after an answer that got lost, finds the work done.
    if new_owner(s, caller, &vc, &request).await? == vc.spec.owner {
        return Ok(view(s, caller, &vc));
    }
    let _local = s.create_lock.lock().await;
    let mut lock = ownership_lock(s).await?;
    let result = give(s, &mut lock, caller, name, &request).await;
    let _ = lock.commit().await;
    result
}

/// Needs the ownership lock. Decides again with what is true now.
async fn give(
    s: &AppState,
    lock: &mut sqlx::PgConnection,
    caller: &Caller,
    name: &str,
    request: &model::OwnerRef,
) -> Result<model::Cluster, ApiError> {
    let mut trail = Trail::new("cluster.owner");
    for attempt in 1.. {
        let all = s.clusters.live_list().await?;
        let vc = all
            .iter()
            .find(|c| name_of(c) == name)
            .ok_or_else(|| not_found("cluster"))?;
        let owner = new_owner(s, caller, vc, request).await?;
        if owner == vc.spec.owner {
            return Ok(view(s, caller, vc));
        }
        let mut after = vc.clone();
        if owner.kind == OwnerKind::Team {
            after.spec.team = Some(owner.name.clone());
        }
        after.spec.owner = owner.clone();
        within_limits(s, &all, Some(vc), &after)?;
        within_reserved(s, lock, &all, &after).await?;
        let mut detail = change_detail(vc);
        detail["newOwner"] = json!(owner.name);
        detail["newOwnerKind"] = json!(owner.kind);
        detail["newTeam"] = json!(after.spec.team);
        trail.first(s, caller, vc, detail).await?;
        let at = Utc::now().to_rfc3339_opts(SecondsFormat::Secs, true);
        match s.clusters.update(vc, &at, Some(&after.spec)).await {
            Ok(updated) => {
                name_taken_by(lock, &updated).await;
                return Ok(view(s, caller, &updated));
            }
            Err(KubeError::Conflict) if attempt < ATTEMPTS => {}
            Err(e) => return Err(e.into()),
        }
    }
    Err(ApiError::internal())
}

pub async fn delete(
    s: AppState,
    caller: Caller,
    name: String,
    confirm: Option<String>,
) -> Result<VolumePolicy, ApiError> {
    detached(async move {
        let result = delete_inner(&s, &caller, &name, confirm).await;
        refused(&s, &caller, "cluster.delete", Some(&name), result).await
    })
    .await
}

pub fn not_confirmed() -> ApiError {
    error(
        ErrorCode::ConfirmationMismatch,
        "the confirmation must repeat the cluster name",
    )
}

async fn delete_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
    confirm: Option<String>,
) -> Result<VolumePolicy, ApiError> {
    let mut trail = Trail::new("cluster.delete");
    for attempt in 1.. {
        let vc = live(s, caller, Action::Delete, name).await?;
        if confirm.as_deref().is_some_and(|c| c != name) {
            return Err(not_confirmed());
        }
        trail.before(s, caller, &vc).await?;
        // A cluster that `kubectl` has just created or given away may not be known yet.
        match s.db.pool().acquire().await {
            Ok(mut db) => names::record_before_deletion(&mut db, &vc).await,
            Err(e) => Err(e),
        }
        .unwrap_or_else(|e| tracing::warn!(error = %e, "recording the holder of a name failed"));
        let version = vc.metadata.resource_version.clone().unwrap_or_default();
        match s.clusters.delete(name, uid_of(&vc), &version).await {
            Ok(()) => {
                trail.after(s, caller, &vc).await;
                return Ok(volumes(&vc));
            }
            Err(KubeError::Conflict) if attempt < ATTEMPTS => {}
            Err(e) => return Err(e.into()),
        }
    }
    Err(ApiError::internal())
}

/// The certificate authority as it goes into a kubeconfig. A key can never slip into that file this way.
fn authority(encoded: &str) -> Option<String> {
    let pem = STANDARD.decode(encoded).ok()?;
    let mut parts = <(SectionKind, Vec<u8>)>::pem_slice_iter(&pem).peekable();
    parts.peek()?;
    parts
        .all(|p| p.is_ok_and(|(kind, _)| kind == SectionKind::Certificate))
        .then(|| STANDARD.encode(&pem))
}

/// A file without a secret: kubectl runs `fastcluster` for every credential.
pub async fn kubeconfig(
    s: &AppState,
    caller: &Caller,
    name: &str,
) -> Result<model::Kubeconfig, ApiError> {
    let vc = live(s, caller, Action::Connect, name).await?;
    let status = vc.status.unwrap_or_default();
    let server = status.endpoint.filter(|e| e.starts_with("https://"));
    let authority = status.certificate_authority.as_deref().and_then(authority);
    let (Some(server), Some(authority), None) =
        (server, authority, &vc.metadata.deletion_timestamp)
    else {
        return Err(error(
            ErrorCode::KubeconfigNotReady,
            "the kubeconfig is not ready; try again later",
        ));
    };
    // kubectl reads words such as `yes` and `0123` as another type unless they have quotes.
    let [entry, server, authority, origin, name, hint] = [
        &format!("fastcluster-{name}"),
        &server,
        &authority,
        &s.cfg.origin(),
        name,
        INSTALL_HINT,
    ]
    .map(|text| serde_json::Value::from(text).to_string());
    let text = format!(
        r#"apiVersion: "v1"
kind: "Config"
clusters:
- name: {entry}
  cluster:
    server: {server}
    certificate-authority-data: {authority}
users:
- name: {entry}
  user:
    exec:
      apiVersion: "client.authentication.k8s.io/v1"
      command: "fastcluster"
      args:
      - "credential"
      - "--console"
      - {origin}
      - {name}
      interactiveMode: "Never"
      provideClusterInfo: false
      installHint: {hint}
contexts:
- name: {entry}
  context:
    cluster: {entry}
    user: {entry}
current-context: {entry}
"#
    );
    Ok(model::Kubeconfig { kubeconfig: text })
}

/// A credential for the virtual API server of a cluster. Who may have one is decided here with the cluster, the owner
/// and the caller as they are now.
pub async fn credential(
    s: AppState,
    caller: Caller,
    name: String,
) -> Result<model::Credential, ApiError> {
    detached(async move {
        let result = credential_inner(&s, &caller, &name).await;
        let limited = matches!(&result, Err(e) if e.status() == StatusCode::TOO_MANY_REQUESTS);
        let who = format!("refused {}", caller.principal.name);
        // kubectl asks again for every command, so refusals must not fill the log either.
        if result.is_err() && (limited || s.credentials.take(&who).is_err()) {
            return result;
        }
        refused(&s, &caller, "credential.issue", Some(&name), result).await
    })
    .await
}

async fn credential_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
) -> Result<model::Credential, ApiError> {
    let vc = live(s, caller, Action::Connect, name).await?;
    if vc.metadata.deletion_timestamp.is_some() {
        return Err(error(ErrorCode::Conflict, "the cluster is being deleted"));
    }
    let subject = credential::subject(caller)?;
    let uid = uid_of(&vc);
    let path = s.cfg.credentials.key_file.as_deref();
    let draft = path
        .context("credentials.keyFile is not set")
        .and_then(|path| s.issuer.draft(path, &s.cfg.origin(), caller, uid))
        .map_err(|e| {
            tracing::error!(error = %e, "signing a credential failed");
            unavailable("the key for credentials")
        })?;
    if !draft.again {
        s.credentials
            .take(&format!("{subject} {uid}"))
            .map_err(crate::guard::too_many)?;
        let detail = json!({
            "owner": vc.spec.owner.name,
            "ownerKind": vc.spec.owner.kind,
            "uid": uid,
            "jti": draft.issued.id,
            "expiresAt": draft.issued.expires_at,
        });
        s.audit
            .record(caller, "credential.issue", Some(name), detail)
            .await
            .map_err(|_| unavailable("the audit log"))?;
    }
    let issued = s.issuer.keep(draft);
    let noted = note_activity(s, &vc).await;
    let end = ending(
        noted.as_ref().unwrap_or(&vc),
        Utc::now(),
        s.cfg.lifetime_hour(),
    )
    .filter(|e| e.soon);
    Ok(model::Credential {
        token: model::Sensitive::new(issued.token),
        expires_at: issued.expires_at,
        cluster_ends: end.map(|e| model::ClusterEnd {
            at: e.at,
            reason: e.reason,
        }),
    })
}

fn recently_active(vc: &VirtualCluster, now: DateTime<Utc>) -> bool {
    last_activity(vc).is_some_and(|at| at <= now && now - at < KEEP_EVERY)
}

/// Returns the cluster as it is after the write. A conflict means that somebody else has just written the object; the next
/// credential tries again.
async fn note_activity(s: &AppState, vc: &VirtualCluster) -> Option<VirtualCluster> {
    let now = Utc::now();
    if recently_active(vc, now) {
        return None;
    }
    let at = now.to_rfc3339_opts(SecondsFormat::Secs, true);
    match s.clusters.update(vc, &at, None).await {
        Ok(updated) => return Some(updated),
        Err(KubeError::Conflict | KubeError::NotFound) => {}
        Err(_) => tracing::warn!(cluster = %name_of(vc), "recording activity failed"),
    }
    None
}

pub async fn audit_log(
    s: &AppState,
    caller: &Caller,
    q: model::AuditQuery,
) -> Result<model::AuditList, ApiError> {
    caller.require(AUDIT_READ)?;
    let filter = AuditFilter {
        action: q.action,
        principal: q.principal,
        scope: q.cluster,
        since: q.since,
        until: q.until,
        before: q.before,
        limit: Some(q.limit.unwrap_or(50).clamp(1, 200)),
    };
    let page = franshub_access::AuditStore::query(s.audit.as_ref(), &filter)
        .await
        .map_err(|e| {
            tracing::error!(error = %e, "reading the audit log failed");
            unavailable("the audit log")
        })?;
    Ok(model::AuditList {
        items: page
            .events
            .into_iter()
            .map(|e| model::AuditRecord {
                id: e.id,
                at: e.at,
                principal: e.principal,
                principal_kind: e.principal_kind,
                roles: e.roles,
                cluster: e.scope,
                action: e.action,
                detail: e.detail,
            })
            .collect(),
        next_before: page.next_before,
    })
}
