use std::net::IpAddr;
use std::sync::Arc;

use async_trait::async_trait;
use chrono::{DateTime, Utc};
use franshub_access::{AuditEvent, AuditFilter, AuditPage, AuditStore};
use franshub_store_pg::PgPlatformStore;
use serde_json::{Value, json};

use crate::access::Caller;
use crate::model::bounded;

pub const TARGET: &str = "audit";

tokio::task_local! {
    pub static CLIENT: IpAddr;
}

#[derive(Debug)]
pub struct Audit {
    store: Arc<PgPlatformStore>,
}

impl Audit {
    pub fn new(store: Arc<PgPlatformStore>) -> Self {
        Self { store }
    }

    pub async fn record(
        &self,
        caller: &Caller,
        action: &str,
        cluster: Option<&str>,
        detail: Value,
    ) -> anyhow::Result<()> {
        let mut d = match detail {
            Value::Object(m) => m,
            _ => serde_json::Map::new(),
        };
        d.insert("auth".into(), json!(caller.auth_label()));
        d.insert("channel".into(), json!(caller.channel.as_str()));
        d.insert("clientAddress".into(), json!(caller.client.to_string()));
        if let Some((id, name)) = &caller.token {
            d.insert("tokenId".into(), json!(id));
            d.insert("tokenName".into(), json!(name));
        }
        let mut e = AuditEvent::new(&caller.principal, action, None, Value::Object(d));
        e.scope = cluster.map(|c| bounded(c, 64));
        self.append(&e).await.map(|_| ())
    }
}

#[async_trait]
impl AuditStore for Audit {
    async fn append(&self, event: &AuditEvent) -> anyhow::Result<i64> {
        let mut e = event.clone();
        e.principal = bounded(&e.principal, 253);
        if let Value::Object(d) = &mut e.detail {
            if let Ok(ip) = CLIENT.try_with(|ip| *ip) {
                d.entry("clientAddress")
                    .or_insert_with(|| json!(ip.to_string()));
            }
            if e.action.starts_with("auth.") {
                d.entry("auth").or_insert_with(|| json!("browser"));
            }
        }
        tracing::info!(
            target: TARGET,
            at = %e.at.to_rfc3339(),
            principal = %e.principal,
            principal_kind = e.principal_kind.as_deref().unwrap_or_default(),
            roles = %e.roles,
            action = %e.action,
            cluster = e.scope.as_deref().unwrap_or_default(),
            detail = %e.detail,
            "audit event"
        );
        let stored = self.store.append(&e).await;
        if let Err(err) = &stored {
            metrics::counter!("store_errors_total", "store" => "audit").increment(1);
            tracing::error!(error = %err, action = %e.action, "storing an audit event failed");
        }
        stored
    }

    async fn query(&self, filter: &AuditFilter) -> anyhow::Result<AuditPage> {
        self.store.query(filter).await
    }

    async fn purge_older_than(&self, at: DateTime<Utc>) -> anyhow::Result<u64> {
        self.store.purge_older_than(at).await
    }
}
