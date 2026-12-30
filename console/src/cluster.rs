use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use axum::http::StatusCode;
use chrono::{DateTime, Utc};
use franshub_http::ApiError;
use futures::StreamExt;
use k8s_openapi::api::core::v1::{Event, Node, Secret};
use k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta;
use kube::api::{Api, DeleteParams, ListParams, Patch, PatchParams, PostParams, Preconditions};
use kube::runtime::reflector::{self, ObjectRef, Store};
use kube::runtime::{WatchStreamExt, watcher};
use serde_json::json;
use tokio_util::sync::CancellationToken;

use crate::config::dns_label;
use crate::crd::{
    ANNOTATION_LAST_ACTIVITY, KUBECONFIG_SECRET, VirtualCluster, VirtualClusterSpec,
    system_namespace,
};
use crate::error::{ErrorCode, error, unavailable};

const CALL_TIMEOUT: Duration = Duration::from_secs(15);
const PAGE: u32 = 500;
/// Kubernetes keeps the events of cluster-scoped objects here.
const EVENTS_NAMESPACE: &str = "default";
const MAX_EVENTS: u32 = 500;
const CHECK_EVERY: Duration = Duration::from_secs(20);
/// How long a change may take from the API server into the cache.
const CACHE_DELAY: Duration = Duration::from_secs(1);
const STALE_AFTER: Duration = Duration::from_secs(60);
const CAPACITY_AGE: Duration = Duration::from_secs(60);

#[derive(Debug, PartialEq, Eq)]
pub enum KubeError {
    NotFound,
    Conflict,
    Exists,
    Invalid(String),
    Forbidden,
    Other,
}

impl From<KubeError> for ApiError {
    fn from(e: KubeError) -> Self {
        match e {
            KubeError::NotFound => crate::error::not_found("cluster"),
            KubeError::Conflict => error(
                ErrorCode::Conflict,
                "the cluster changed at the same time; try again",
            ),
            KubeError::Exists => error(ErrorCode::NameTaken, "this cluster name is not available"),
            KubeError::Invalid(m) => error(
                ErrorCode::BadRequest,
                format!("the API server rejected the cluster: {m}"),
            ),
            KubeError::Forbidden | KubeError::Other => unavailable("the Kubernetes API"),
        }
    }
}

fn classify(e: kube::Error) -> KubeError {
    match e {
        kube::Error::Api(status) => match StatusCode::from_u16(status.code) {
            Ok(StatusCode::NOT_FOUND) => KubeError::NotFound,
            Ok(StatusCode::CONFLICT) if status.reason == "AlreadyExists" => KubeError::Exists,
            Ok(StatusCode::CONFLICT) => KubeError::Conflict,
            Ok(StatusCode::UNPROCESSABLE_ENTITY) => {
                KubeError::Invalid(crate::model::bounded(&status.message, 512))
            }
            Ok(StatusCode::FORBIDDEN) => {
                tracing::error!(
                    reason = %status.reason,
                    "the Kubernetes API forbids the call; check the RBAC of the console"
                );
                KubeError::Forbidden
            }
            _ => {
                tracing::error!(code = status.code, reason = %status.reason, "Kubernetes API call failed");
                KubeError::Other
            }
        },
        _ => {
            tracing::error!("Kubernetes API call failed before an answer was read");
            KubeError::Other
        }
    }
}

async fn call<T>(f: impl Future<Output = kube::Result<T>>) -> Result<T, KubeError> {
    match tokio::time::timeout(CALL_TIMEOUT, f).await {
        Ok(r) => r.map_err(classify),
        Err(_) => {
            tracing::error!("Kubernetes API call timed out");
            Err(KubeError::Other)
        }
    }
}

/// What the nodes that take ordinary Pods can allocate, in thousandths.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Capacity {
    pub nodes: u32,
    pub cpu: i128,
    pub memory: i128,
}

fn capacity(nodes: &[Node]) -> Capacity {
    let mut sum = Capacity::default();
    for node in nodes {
        let spec = node.spec.clone().unwrap_or_default();
        let closed = spec.unschedulable == Some(true)
            || spec
                .taints
                .unwrap_or_default()
                .iter()
                .any(|t| t.effect != "PreferNoSchedule");
        if closed {
            continue;
        }
        let allocatable = node.status.as_ref().and_then(|s| s.allocatable.as_ref());
        let get = |k: &str| {
            allocatable
                .and_then(|a| a.get(k))
                .and_then(crate::quantity::milli)
                .unwrap_or(0)
        };
        sum.nodes += 1;
        sum.cpu = sum.cpu.saturating_add(get("cpu"));
        sum.memory = sum.memory.saturating_add(get("memory"));
    }
    sum
}

type CachedCapacity = Arc<tokio::sync::Mutex<Option<(Instant, Option<Capacity>)>>>;

#[derive(Clone)]
pub struct Clusters {
    client: kube::Client,
    store: Store<VirtualCluster>,
    ready: Arc<AtomicBool>,
    confirmed: Arc<Mutex<Instant>>,
    stale_after: Duration,
    capacity: CachedCapacity,
}

fn version(meta: &ObjectMeta) -> u64 {
    let raw = meta.resource_version.as_deref();
    raw.and_then(|v| v.parse().ok()).unwrap_or(0)
}

impl Clusters {
    pub fn start(client: kube::Client, stop: CancellationToken) -> Self {
        let (store, writer) = reflector::store();
        let api: Api<VirtualCluster> = Api::all(client.clone());
        let stream = watcher(api, watcher::Config::default())
            .default_backoff()
            .reflect(writer)
            .applied_objects();
        let ready = Arc::new(AtomicBool::new(false));
        let flag = ready.clone();
        let reader = store.clone();
        let stopped = stop.clone();
        tokio::spawn(async move {
            if reader.wait_until_ready().await.is_ok() {
                flag.store(true, Ordering::SeqCst);
            }
        });
        tokio::spawn(async move {
            let run = stream.for_each(|r| async move {
                if r.is_err() {
                    metrics::counter!("fastcluster_console_watch_errors_total").increment(1);
                    tracing::warn!("watching virtual clusters failed; retrying");
                }
            });
            tokio::select! {
                _ = stop.cancelled() => {}
                _ = run => {}
            }
        });
        let clusters = Self {
            client,
            store,
            ready,
            confirmed: Arc::new(Mutex::new(Instant::now())),
            stale_after: STALE_AFTER,
            capacity: Arc::default(),
        };
        let checked = clusters.clone();
        tokio::spawn(async move {
            let run = async {
                loop {
                    tokio::time::sleep(CHECK_EVERY).await;
                    checked.check().await;
                }
            };
            tokio::select! {
                _ = stopped.cancelled() => {}
                _ = run => {}
            }
        });
        clusters
    }

    pub fn with_stale_after(mut self, limit: Duration) -> Self {
        self.stale_after = limit;
        self
    }

    /// Compares the cache with a fresh list. A watch that hangs reports no error, so its errors alone would not tell.
    pub async fn check(&self) {
        let current = match self.versions().await {
            Ok((listed, at)) => {
                tokio::time::sleep(CACHE_DELAY).await;
                let cached: HashMap<String, u64> = self
                    .store
                    .state()
                    .iter()
                    .map(|vc| {
                        let uid = vc.metadata.uid.clone().unwrap_or_default();
                        (uid, version(&vc.metadata))
                    })
                    .collect();
                listed
                    .iter()
                    .all(|(uid, v)| cached.get(uid).is_some_and(|c| c >= v))
                    && cached
                        .iter()
                        .all(|(uid, v)| listed.contains_key(uid) || *v > at)
            }
            Err(_) => false,
        };
        let mut confirmed = self.confirmed.lock().unwrap_or_else(|e| e.into_inner());
        if current {
            *confirmed = Instant::now();
        } else {
            tracing::warn!("the cached clusters differ from those of the Kubernetes API");
        }
        metrics::gauge!("fastcluster_console_cache_age_seconds")
            .set(confirmed.elapsed().as_secs_f64());
    }

    async fn versions(&self) -> Result<(HashMap<String, u64>, u64), KubeError> {
        let api = self.api();
        let mut params = ListParams::default().limit(PAGE);
        let mut all = HashMap::new();
        loop {
            let page = call(api.list_metadata(&params)).await?;
            all.extend(page.items.into_iter().map(|o| {
                let v = version(&o.metadata);
                (o.metadata.uid.unwrap_or_default(), v)
            }));
            match page.metadata.continue_.filter(|c| !c.is_empty()) {
                Some(c) => params = params.continue_token(&c),
                None => {
                    let at = page.metadata.resource_version.as_deref();
                    return Ok((all, at.and_then(|v| v.parse().ok()).unwrap_or(0)));
                }
            }
        }
    }

    /// Since when the cache may be out of date; `None` while it is at most a minute old.
    pub fn stale_since(&self) -> Option<DateTime<Utc>> {
        let confirmed = *self.confirmed.lock().unwrap_or_else(|e| e.into_inner());
        let age = confirmed.elapsed();
        (age > self.stale_after).then(|| Utc::now() - age)
    }

    pub fn ready(&self) -> bool {
        self.ready.load(Ordering::SeqCst)
    }

    fn api(&self) -> Api<VirtualCluster> {
        Api::all(self.client.clone())
    }

    pub fn cached_list(&self) -> Result<Vec<Arc<VirtualCluster>>, ApiError> {
        if !self.ready() {
            return Err(unavailable("the cluster list"));
        }
        Ok(self.store.state())
    }

    pub fn cached_get(&self, name: &str) -> Option<Arc<VirtualCluster>> {
        self.store.get(&ObjectRef::new(name))
    }

    pub async fn live_get(&self, name: &str) -> Result<Option<VirtualCluster>, KubeError> {
        if !dns_label(name) {
            return Ok(None);
        }
        call(self.api().get_opt(name)).await
    }

    pub async fn live_list(&self) -> Result<Vec<VirtualCluster>, KubeError> {
        let api = self.api();
        let mut params = ListParams::default().limit(PAGE);
        let mut all = Vec::new();
        loop {
            let page = call(api.list(&params)).await?;
            all.extend(page.items);
            match page.metadata.continue_.filter(|c| !c.is_empty()) {
                Some(c) => params = params.continue_token(&c),
                None => return Ok(all),
            }
        }
    }

    /// Read at most once a minute; `None` when the nodes cannot be read.
    pub async fn capacity(&self) -> Option<Capacity> {
        let mut cached = self.capacity.lock().await;
        if let Some((at, value)) = *cached
            && at.elapsed() < CAPACITY_AGE
        {
            return value;
        }
        let api: Api<Node> = Api::all(self.client.clone());
        let value = call(api.list(&ListParams::default()))
            .await
            .ok()
            .map(|l| capacity(&l.items));
        *cached = Some((Instant::now(), value));
        value
    }

    pub async fn create(&self, vc: &VirtualCluster) -> Result<VirtualCluster, KubeError> {
        call(self.api().create(&PostParams::default(), vc)).await
    }

    /// Records that the cluster is in use and, when given, its new owner and team. That is one write: a new owner must not
    /// get a cluster that is about to end for idleness. Only for the object that `vc` was read from.
    pub async fn update(
        &self,
        vc: &VirtualCluster,
        at: &str,
        new: Option<&VirtualClusterSpec>,
    ) -> Result<VirtualCluster, KubeError> {
        let name = vc.metadata.name.as_deref().unwrap_or_default();
        let mut patch = json!({
            "metadata": {
                "uid": vc.metadata.uid,
                "resourceVersion": vc.metadata.resource_version,
                "annotations": {ANNOTATION_LAST_ACTIVITY: at},
            },
        });
        if let Some(new) = new {
            patch["spec"] = json!({"owner": new.owner});
            if let Some(team) = &new.team {
                patch["spec"]["team"] = json!(team);
            }
        }
        call(
            self.api()
                .patch(name, &PatchParams::default(), &Patch::Merge(patch)),
        )
        .await
    }

    pub async fn delete(&self, name: &str, uid: &str, version: &str) -> Result<(), KubeError> {
        let params = DeleteParams {
            preconditions: Some(Preconditions {
                uid: Some(uid.to_string()),
                resource_version: Some(version.to_string()),
            }),
            ..DeleteParams::default()
        };
        call(self.api().delete(name, &params)).await.map(|_| ())
    }

    pub async fn kubeconfig_secret(&self, cluster: &str) -> Result<Option<Secret>, KubeError> {
        if !dns_label(cluster) {
            return Ok(None);
        }
        let api: Api<Secret> = Api::namespaced(self.client.clone(), &system_namespace(cluster));
        match call(api.get_opt(KUBECONFIG_SECRET)).await {
            Err(KubeError::Forbidden) => Ok(None),
            other => other,
        }
    }

    pub async fn events(&self, uid: &str) -> Result<Vec<Event>, KubeError> {
        let api: Api<Event> = Api::namespaced(self.client.clone(), EVENTS_NAMESPACE);
        let params = ListParams::default()
            .fields(&format!(
                "involvedObject.kind=VirtualCluster,involvedObject.uid={uid}"
            ))
            .limit(MAX_EVENTS);
        Ok(call(api.list(&params)).await?.items)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn capacity_counts_only_nodes_that_take_ordinary_pods() {
        let node = |spec: serde_json::Value| -> Node {
            serde_json::from_value(json!({
                "metadata": {}, "spec": spec,
                "status": {"allocatable": {"cpu": "3920m", "memory": "15Gi"}},
            }))
            .unwrap()
        };
        let sum = capacity(&[
            node(json!({})),
            node(json!({"taints": [{"key": "a", "effect": "PreferNoSchedule"}]})),
            node(json!({"taints": [{"key": "a", "effect": "NoSchedule"}]})),
            node(json!({"unschedulable": true})),
        ]);
        assert_eq!((sum.nodes, sum.cpu), (2, 7840));
        assert_eq!(crate::quantity::format_bytes(sum.memory), "30Gi");
    }
}
