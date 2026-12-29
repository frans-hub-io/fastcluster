use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use axum::http::StatusCode;
use franshub_http::ApiError;
use futures::StreamExt;
use k8s_openapi::api::core::v1::{Event, Secret};
use kube::api::{Api, DeleteParams, ListParams, Patch, PatchParams, PostParams, Preconditions};
use kube::runtime::reflector::{self, ObjectRef, Store};
use kube::runtime::{WatchStreamExt, watcher};
use serde_json::json;
use tokio_util::sync::CancellationToken;

use crate::config::dns_label;
use crate::crd::{KUBECONFIG_SECRET, VirtualCluster, system_namespace};
use crate::error::{ErrorCode, error, unavailable};

const CALL_TIMEOUT: Duration = Duration::from_secs(15);
const PAGE: u32 = 500;
/// Kubernetes keeps the events of cluster-scoped objects here.
const EVENTS_NAMESPACE: &str = "default";
const MAX_EVENTS: u32 = 500;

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

#[derive(Clone)]
pub struct Clusters {
    client: kube::Client,
    store: Store<VirtualCluster>,
    ready: Arc<AtomicBool>,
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
        Self {
            client,
            store,
            ready,
        }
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

    pub async fn create(&self, vc: &VirtualCluster) -> Result<VirtualCluster, KubeError> {
        call(self.api().create(&PostParams::default(), vc)).await
    }

    pub async fn set_ttl(
        &self,
        name: &str,
        uid: &str,
        version: &str,
        ttl: &str,
    ) -> Result<VirtualCluster, KubeError> {
        let patch = json!({
            "metadata": {"uid": uid, "resourceVersion": version},
            "spec": {"ttl": ttl},
        });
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
