use std::collections::BTreeMap;
use std::future::Future;

use base64::Engine as _;
use chrono::{DateTime, Duration, SubsecRound, Utc};
use franshub_access::AuditFilter;
use franshub_http::ApiError;
use k8s_openapi::apimachinery::pkg::api::resource::Quantity;
use k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta;
use serde_json::{Value, json};

use crate::access::{
    AUDIT_READ, Action, CLUSTERS_ADMIN, CLUSTERS_CREATE, CLUSTERS_READ, Caller,
    owner_name_supported,
};
use crate::app::AppState;
use crate::cluster::KubeError;
use crate::config::{Profile, dns_label, ttl_seconds};
use crate::crd::{
    ANNOTATION_PROFILE, Budget, DeletionPolicy, Isolation, LABEL_CLUSTER_UID, OWNER_USER_PREFIX,
    StorageClass, VirtualCluster, VirtualClusterSpec,
};
use crate::error::{ErrorCode, error, not_found, unavailable};
use crate::model::{self, VolumePolicy, bounded};
use crate::quantity::{format_bytes, format_count, milli, parse_milli};

const DEFAULT_LIST: u32 = 100;
const MAX_LIST: u32 = 500;
const MAX_EVENTS: usize = 100;
const ATTEMPTS: u32 = 4;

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
    if let Err(e) = &result {
        let mut detail = json!({"reason": e.body().code, "status": e.status().as_u16()});
        let mut cluster = target;
        if action.starts_with("token.") {
            detail["target"] = json!(cluster.take().map(|t| bounded(t, 64)));
        }
        let _ = s
            .audit
            .record(caller, &format!("{action}.denied"), cluster, detail)
            .await;
    }
    result
}

fn name_of(vc: &VirtualCluster) -> &str {
    vc.metadata.name.as_deref().unwrap_or_default()
}

fn uid_of(vc: &VirtualCluster) -> &str {
    vc.metadata.uid.as_deref().unwrap_or_default()
}

fn created_at(vc: &VirtualCluster) -> Option<DateTime<Utc>> {
    vc.metadata
        .creation_timestamp
        .as_ref()
        .and_then(|t| parse_time(&t.0.to_string()))
}

fn parse_time(s: &str) -> Option<DateTime<Utc>> {
    DateTime::parse_from_rfc3339(s)
        .ok()
        .map(|t| t.with_timezone(&Utc))
}

fn profile_of<'a>(s: &'a AppState, vc: &VirtualCluster) -> Option<&'a Profile> {
    let name = vc.metadata.annotations.as_ref()?.get(ANNOTATION_PROFILE)?;
    s.cfg.profiles.iter().find(|p| p.name == *name)
}

/// The API keeps volumes when the field is unset.
fn volumes(vc: &VirtualCluster) -> VolumePolicy {
    let policy = vc.spec.deletion_policy.as_ref();
    match policy.and_then(|p| p.persistent_volume_claims.as_deref()) {
        Some("Delete") => VolumePolicy::Delete,
        _ => VolumePolicy::Retain,
    }
}

fn expiry(created: Option<DateTime<Utc>>, ttl: Option<&str>) -> Option<DateTime<Utc>> {
    created?.checked_add_signed(Duration::try_seconds(ttl_seconds(ttl?)?)?)
}

pub fn view(s: &AppState, caller: &Caller, vc: &VirtualCluster) -> model::Cluster {
    let status = vc.status.clone().unwrap_or_default();
    let own = caller.owns(&vc.spec.owner);
    let allowed = |a| caller.decide(a, Some(&vc.spec.owner)).is_ok();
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
    model::Cluster {
        name: name_of(vc).to_string(),
        owner: bounded(&vc.spec.owner, 253),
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
        ttl: vc.spec.ttl.clone(),
        expires_at: status
            .expires_at
            .as_deref()
            .and_then(parse_time)
            .or_else(|| expiry(created_at(vc), vc.spec.ttl.as_deref())),
        max_ttl: profile_of(s, vc).map(|p| p.max_ttl.clone()),
        volumes: volumes(vc),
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
            extend: !deleting && allowed(Action::Update),
            delete: !deleting && allowed(Action::Delete),
            kubeconfig: !deleting && allowed(Action::Kubeconfig),
        },
    }
}

pub fn list(
    s: &AppState,
    caller: &Caller,
    query: &model::ListQuery,
) -> Result<model::ClusterList, ApiError> {
    caller.require(CLUSTERS_READ)?;
    let limit = query.limit.unwrap_or(DEFAULT_LIST);
    if !(1..=MAX_LIST).contains(&limit) {
        return Err(error(ErrorCode::BadRequest, "limit must be 1 to 500"));
    }
    let after = query.after.as_deref().unwrap_or_default();
    let mut all = s.clusters.cached_list()?;
    all.retain(|vc| {
        name_of(vc) > after && caller.decide(Action::Read, Some(&vc.spec.owner)).is_ok()
    });
    all.sort_by(|a, b| name_of(a).cmp(name_of(b)));
    let more = all.len() > limit as usize;
    all.truncate(limit as usize);
    let next = more
        .then(|| all.last().map(|vc| name_of(vc).to_string()))
        .flatten();
    Ok(model::ClusterList {
        items: all.iter().map(|vc| view(s, caller, vc)).collect(),
        next,
    })
}

async fn live(
    s: &AppState,
    caller: &Caller,
    action: Action,
    name: &str,
) -> Result<VirtualCluster, ApiError> {
    caller.require(action.permission())?;
    let vc = s.clusters.live_get(name).await?;
    caller.decide(action, vc.as_ref().map(|v| v.spec.owner.as_str()))?;
    vc.ok_or_else(|| not_found("cluster"))
}

pub async fn get(s: &AppState, caller: &Caller, name: &str) -> Result<model::Cluster, ApiError> {
    caller.require(CLUSTERS_READ)?;
    if let Some(vc) = s.clusters.cached_get(name)
        && caller.decide(Action::Read, Some(&vc.spec.owner)).is_ok()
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
    let mut items: Vec<model::Event> = s
        .clusters
        .events(uid_of(&vc))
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
    Ok(model::EventList { items })
}

#[derive(Default)]
struct Sum {
    clusters: u32,
    cpu: i128,
    memory: i128,
    storage: i128,
}

fn sum<'a>(owner: &str, clusters: impl Iterator<Item = &'a VirtualCluster>) -> Option<Sum> {
    let mut s = Sum::default();
    for vc in clusters.filter(|c| c.spec.owner == owner) {
        let b = &vc.spec.budget;
        s.clusters = s.clusters.saturating_add(1);
        s.cpu = s.cpu.saturating_add(milli(&b.cpu)?.max(0));
        s.memory = s.memory.saturating_add(milli(&b.memory)?.max(0));
        s.storage = s.storage.saturating_add(milli(&b.storage)?.max(0));
    }
    Some(s)
}

fn maxima(s: &AppState) -> Sum {
    let t = &s.cfg.limits.total_per_owner;
    Sum {
        clusters: s.cfg.limits.clusters_per_owner,
        cpu: parse_milli(&t.cpu).unwrap_or(0),
        memory: parse_milli(&t.memory).unwrap_or(0),
        storage: parse_milli(&t.storage).unwrap_or(0),
    }
}

fn totals(s: &Sum) -> model::Totals {
    model::Totals {
        clusters: s.clusters,
        cpu: format_count(s.cpu),
        memory: format_bytes(s.memory),
        storage: format_bytes(s.storage),
    }
}

pub fn profiles(s: &AppState, caller: &Caller) -> Result<model::ProfileList, ApiError> {
    caller.require(CLUSTERS_READ)?;
    let max = maxima(s);
    let (used, remaining) = match &caller.person {
        Some(person) => {
            let all = s.clusters.cached_list()?;
            let used = sum(person, all.iter().map(|a| a.as_ref()))
                .ok_or_else(|| unavailable("the usage of this owner"))?;
            let left = Sum {
                clusters: max.clusters.saturating_sub(used.clusters),
                cpu: (max.cpu - used.cpu).max(0),
                memory: (max.memory - used.memory).max(0),
                storage: (max.storage - used.storage).max(0),
            };
            (used, left)
        }
        None => (Sum::default(), Sum::default()),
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
                max_ttl: p.max_ttl.clone(),
                default_ttl: p.initial_ttl().to_string(),
                versions: p.versions.clone(),
                pod_security: p.pod_security.clone(),
                storage_classes: p.storage_classes.clone(),
                volumes: p.volumes,
            })
            .collect(),
        limits: totals(&max),
        used: totals(&used),
        remaining: totals(&remaining),
    })
}

fn check_limits(s: &AppState, used: &Sum, profile: &Profile) -> Result<(), ApiError> {
    let max = maxima(s);
    let b = &profile.budget;
    let exceeded = |limit: &str, max: String, used: String| {
        Err(error(
            ErrorCode::LimitExceeded,
            format!("the limit on {limit} per owner would be exceeded"),
        )
        .with_details(json!({"limit": limit, "max": max, "used": used})))
    };
    if used.clusters >= max.clusters {
        return exceeded(
            "clusters",
            max.clusters.to_string(),
            used.clusters.to_string(),
        );
    }
    let over = |used: i128, add: &str, max: i128| {
        parse_milli(add).is_none_or(|a| used.saturating_add(a) > max)
    };
    if over(used.cpu, &b.cpu, max.cpu) {
        return exceeded("cpu", format_count(max.cpu), format_count(used.cpu));
    }
    if over(used.memory, &b.memory, max.memory) {
        return exceeded(
            "memory",
            format_bytes(max.memory),
            format_bytes(used.memory),
        );
    }
    if over(used.storage, &b.storage, max.storage) {
        return exceeded(
            "storage",
            format_bytes(max.storage),
            format_bytes(used.storage),
        );
    }
    Ok(())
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
    caller.require(CLUSTERS_CREATE)?;
    let req = request?;
    let owner = match req.owner.as_deref() {
        Some(other) if !caller.owns(other) => {
            if !(caller.signed_in() && caller.has(CLUSTERS_ADMIN)) {
                return Err(error(
                    ErrorCode::OwnerNotAllowed,
                    "only a signed-in administrator can create a cluster for another owner",
                ));
            }
            other.to_string()
        }
        _ => caller.person.clone().ok_or_else(|| {
            error(
                ErrorCode::NoOwner,
                "this token does not act for a person, so it cannot own a cluster",
            )
        })?,
    };
    if !owner_name_supported(&owner) {
        return Err(error(
            ErrorCode::OwnerNameNotSupported,
            "the user name cannot own a cluster: it must start with a letter or digit, use only letters, digits and . _ % + @ -, and have at most 253 characters",
        ));
    }
    let name = req.name.as_str();
    if !dns_label(name) || name.len() > 40 || name.ends_with("-system") {
        return Err(error(
            ErrorCode::BadRequest,
            "the name must have 1 to 40 lowercase letters, digits or dashes, start and end with a letter or digit, and not end with -system",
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
    let ttl = req.ttl.unwrap_or_else(|| profile.initial_ttl().to_string());
    let within = ttl_seconds(&ttl)
        .zip(ttl_seconds(&profile.max_ttl))
        .is_some_and(|(a, b)| a <= b);
    if !within {
        return Err(error(
            ErrorCode::InvalidTtl,
            format!(
                "ttl is hours or days, such as 8h or 7d, at most {}",
                profile.max_ttl
            ),
        ));
    }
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
            ttl: Some(ttl.clone()),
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
    let created = {
        let _local = s.create_lock.lock().await;
        let lock = s.db.creation_lock().await.map_err(|e| {
            tracing::warn!(error = %e, "taking the creation lock failed");
            error(ErrorCode::Busy, "cluster creation is busy; try again")
        })?;
        let all = s.clusters.live_list().await?;
        let used = sum(&owner, all.iter()).ok_or_else(|| unavailable("the usage of this owner"))?;
        check_limits(s, &used, profile)?;
        let created = s.clusters.create(&vc).await;
        let _ = lock.commit().await;
        created?
    };
    let mut detail = json!({
        "owner": owner,
        "profile": profile.name,
        "ttl": ttl,
        "uid": uid_of(&created),
    });
    if caller.person.as_deref() != Some(owner.as_str()) {
        detail["createdBy"] = json!(caller.principal.name);
    }
    let _ = s
        .audit
        .record(caller, "cluster.create", Some(name), detail)
        .await;
    Ok(view(s, caller, &created))
}

pub async fn extend(
    s: AppState,
    caller: Caller,
    name: String,
    request: Result<model::ExtendCluster, ApiError>,
) -> Result<model::Cluster, ApiError> {
    detached(async move {
        let result = extend_inner(&s, &caller, &name, request).await;
        refused(&s, &caller, "cluster.update", Some(&name), result).await
    })
    .await
}

async fn extend_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
    request: Result<model::ExtendCluster, ApiError>,
) -> Result<model::Cluster, ApiError> {
    let mut request = Some(request);
    let mut ttl = String::new();
    for attempt in 1.. {
        let vc = live(s, caller, Action::Update, name).await?;
        if let Some(r) = request.take() {
            ttl = r?.ttl;
        }
        let seconds = ttl_seconds(&ttl).ok_or_else(|| {
            error(
                ErrorCode::InvalidTtl,
                "ttl is hours or days, such as 8h or 7d",
            )
        })?;
        if vc.metadata.deletion_timestamp.is_some() {
            return Err(error(ErrorCode::Conflict, "the cluster is being deleted"));
        }
        match profile_of(s, &vc) {
            Some(p) if ttl_seconds(&p.max_ttl).is_some_and(|m| seconds <= m) => {}
            Some(p) => {
                return Err(error(
                    ErrorCode::InvalidTtl,
                    format!("the profile allows a ttl of at most {}", p.max_ttl),
                ));
            }
            None if caller.has(CLUSTERS_ADMIN) => {}
            None => {
                return Err(error(
                    ErrorCode::NotExtendable,
                    "the cluster has no known profile; ask an administrator",
                ));
            }
        }
        let current = expiry(created_at(&vc), vc.spec.ttl.as_deref());
        let next = expiry(created_at(&vc), Some(&ttl));
        let later = matches!((current, next), (Some(c), Some(n)) if n > c && n > Utc::now());
        if !later {
            return Err(error(
                ErrorCode::NotAnExtension,
                "the new ttl, counted from creation, must end later than the current one",
            ));
        }
        let version = vc.metadata.resource_version.clone().unwrap_or_default();
        match s.clusters.set_ttl(name, uid_of(&vc), &version, &ttl).await {
            Ok(updated) => {
                let _ = s
                    .audit
                    .record(
                        caller,
                        "cluster.update",
                        Some(name),
                        json!({
                            "owner": updated.spec.owner,
                            "ttl": ttl,
                            "previousTtl": vc.spec.ttl,
                            "uid": uid_of(&vc),
                        }),
                    )
                    .await;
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

async fn delete_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
    confirm: Option<String>,
) -> Result<VolumePolicy, ApiError> {
    for attempt in 1.. {
        let vc = live(s, caller, Action::Delete, name).await?;
        if confirm.as_deref().is_some_and(|c| c != name) {
            return Err(error(
                ErrorCode::ConfirmationMismatch,
                "the confirmation must repeat the cluster name",
            ));
        }
        let version = vc.metadata.resource_version.clone().unwrap_or_default();
        match s.clusters.delete(name, uid_of(&vc), &version).await {
            Ok(()) => {
                let _ = s
                    .audit
                    .record(
                        caller,
                        "cluster.delete",
                        Some(name),
                        json!({
                            "owner": vc.spec.owner,
                            "volumes": volumes(&vc),
                            "uid": uid_of(&vc),
                        }),
                    )
                    .await;
                return Ok(volumes(&vc));
            }
            Err(KubeError::Conflict) if attempt < ATTEMPTS => {}
            Err(e) => return Err(e.into()),
        }
    }
    Err(ApiError::internal())
}

fn certificate(kubeconfig: &str) -> Option<(String, DateTime<Utc>)> {
    let doc: Value = serde_yaml_ng::from_str(kubeconfig).ok()?;
    let data = doc["users"][0]["user"]["client-certificate-data"].as_str()?;
    let pem = base64::engine::general_purpose::STANDARD
        .decode(data)
        .ok()?;
    let (_, pem) = x509_parser::pem::parse_x509_pem(&pem).ok()?;
    let cert = pem.parse_x509().ok()?;
    let name = cert.subject().iter_common_name().next()?.as_str().ok()?;
    let not_after = DateTime::from_timestamp(cert.validity().not_after.timestamp(), 0)?;
    Some((name.to_string(), not_after))
}

pub async fn kubeconfig(
    s: AppState,
    caller: Caller,
    name: String,
    request: Result<model::KubeconfigRequest, ApiError>,
) -> Result<model::Kubeconfig, ApiError> {
    detached(async move {
        let result = kubeconfig_inner(&s, &caller, &name, request).await;
        refused(&s, &caller, "kubeconfig.download", Some(&name), result).await
    })
    .await
}

async fn kubeconfig_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
    request: Result<model::KubeconfigRequest, ApiError>,
) -> Result<model::Kubeconfig, ApiError> {
    let vc = live(s, caller, Action::Kubeconfig, name).await?;
    if request?.kind == model::KubeconfigKind::Signin {
        return Err(error(
            ErrorCode::KubeconfigKindUnavailable,
            "the sign-in kubeconfig is not available yet; use the temporary kind",
        ));
    }
    let not_ready = || {
        error(
            ErrorCode::KubeconfigNotReady,
            "the kubeconfig is not ready; try again later",
        )
    };
    if vc.metadata.deletion_timestamp.is_some() {
        return Err(not_ready());
    }
    let secret = s
        .clusters
        .kubeconfig_secret(name)
        .await?
        .ok_or_else(not_ready)?;
    let uid = uid_of(&vc);
    let labelled = secret
        .metadata
        .labels
        .as_ref()
        .and_then(|l| l.get(LABEL_CLUSTER_UID))
        .is_some_and(|v| !uid.is_empty() && v == uid);
    if !labelled {
        tracing::warn!(cluster = %name, "the kubeconfig Secret does not belong to this cluster");
        return Err(not_ready());
    }
    let text = secret
        .data
        .and_then(|mut d| d.remove(crate::crd::KUBECONFIG_SECRET))
        .and_then(|b| String::from_utf8(b.0).ok())
        .ok_or_else(not_ready)?;
    let (subject, expires_at) = certificate(&text).ok_or_else(not_ready)?;
    let now = Utc::now().trunc_subsecs(0);
    if subject != format!("{OWNER_USER_PREFIX}{}", vc.spec.owner)
        || expires_at <= now
        || expires_at > now + Duration::hours(24) + Duration::minutes(5)
    {
        tracing::warn!(cluster = %name, "the kubeconfig certificate does not fit this cluster");
        return Err(not_ready());
    }
    s.audit
        .record(
            caller,
            "kubeconfig.download",
            Some(name),
            json!({"owner": vc.spec.owner, "kind": "temporary", "uid": uid, "expiresAt": expires_at}),
        )
        .await
        .map_err(|_| unavailable("the audit log"))?;
    Ok(model::Kubeconfig {
        kind: model::KubeconfigKind::Temporary,
        kubeconfig: model::Sensitive::new(text),
        expires_at,
    })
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
