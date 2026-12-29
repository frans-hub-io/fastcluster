use std::collections::HashMap;
use std::net::IpAddr;
use std::sync::Mutex;

use axum::extract::FromRequestParts;
use axum::http::request::Parts;
use axum::http::{HeaderMap, Method, StatusCode, header};
use franshub_access::{
    AccessPolicy, AuditEvent, AuditStore, Catalog, Grants, PermSet, Principal, PrincipalKind,
};
use franshub_auth::AuthMethod;
use franshub_http::ApiError;
use serde_json::json;
use uuid::Uuid;

use crate::app::AppState;
use crate::error::{ErrorCode, error, forbidden_permission, not_found, unavailable};
use crate::guard::ClientAddr;

pub const CLUSTERS_READ: &str = "clusters:read";
pub const CLUSTERS_CREATE: &str = "clusters:create";
pub const CLUSTERS_UPDATE: &str = "clusters:update";
pub const CLUSTERS_DELETE: &str = "clusters:delete";
pub const CLUSTERS_ADMIN: &str = "clusters:admin";
pub const KUBECONFIG_READ: &str = "kubeconfig:read";
pub const TOKENS_READ: &str = "tokens:read";
pub const TOKENS_WRITE: &str = "tokens:write";
pub const TOKENS_ADMIN: &str = "tokens:admin";
pub const AUDIT_READ: &str = "audit:read";

pub fn catalog() -> anyhow::Result<Catalog> {
    Ok(Catalog::builder()
        .permission(CLUSTERS_READ, "Read your own virtual clusters")
        .permission(CLUSTERS_CREATE, "Create virtual clusters")
        .permission(CLUSTERS_UPDATE, "Extend virtual clusters")
        .permission(CLUSTERS_DELETE, "Delete virtual clusters")
        .permission(
            KUBECONFIG_READ,
            "Download the kubeconfig of your own cluster",
        )
        .global_permission(
            CLUSTERS_ADMIN,
            "Read, change and delete the clusters of every owner",
        )
        .global_permission(TOKENS_ADMIN, "Read and revoke the tokens of every owner")
        .global_permission(AUDIT_READ, "Read the audit log")
        .role("viewer", &[CLUSTERS_READ, TOKENS_READ, TOKENS_WRITE])
        .role(
            "developer",
            &[
                CLUSTERS_READ,
                CLUSTERS_CREATE,
                CLUSTERS_UPDATE,
                CLUSTERS_DELETE,
                KUBECONFIG_READ,
                TOKENS_READ,
                TOKENS_WRITE,
            ],
        )
        .role("admin", &["*"])
        .role("api-token", &[CLUSTERS_READ])
        .build()?)
}

pub fn global_permissions(policy: &AccessPolicy, p: &Principal) -> PermSet {
    policy
        .catalog()
        .permissions()
        .map(|i| i.permission.clone())
        .filter(|perm| p.allowed(perm, None))
        .collect()
}

pub fn owner_name_supported(name: &str) -> bool {
    let b = name.as_bytes();
    (1..=253).contains(&b.len())
        && b[0].is_ascii_alphanumeric()
        && b.iter().all(|&c| {
            c.is_ascii_alphanumeric() || matches!(c, b'.' | b'_' | b'%' | b'+' | b'@' | b'-')
        })
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Channel {
    Rest,
    Mcp,
}

impl Channel {
    pub fn as_str(self) -> &'static str {
        match self {
            Channel::Rest => "rest",
            Channel::Mcp => "mcp",
        }
    }
}

#[derive(Clone, Debug)]
pub struct Caller {
    pub principal: Principal,
    pub person: Option<String>,
    pub method: AuthMethod,
    pub token: Option<(Uuid, String)>,
    pub channel: Channel,
    pub client: IpAddr,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Action {
    Read,
    Update,
    Delete,
    Kubeconfig,
}

impl Action {
    pub fn permission(self) -> &'static str {
        match self {
            Action::Read => CLUSTERS_READ,
            Action::Update => CLUSTERS_UPDATE,
            Action::Delete => CLUSTERS_DELETE,
            Action::Kubeconfig => KUBECONFIG_READ,
        }
    }
}

impl Caller {
    pub fn has(&self, permission: &str) -> bool {
        self.principal
            .perms
            .global()
            .iter()
            .any(|p| p.as_str() == permission)
    }

    pub fn require(&self, permission: &str) -> Result<(), ApiError> {
        if self.has(permission) {
            Ok(())
        } else {
            metrics::counter!("auth_denials_total").increment(1);
            Err(forbidden_permission(permission))
        }
    }

    pub fn owns(&self, owner: &str) -> bool {
        self.person.as_deref() == Some(owner)
    }

    pub fn signed_in(&self) -> bool {
        matches!(self.method, AuthMethod::Session | AuthMethod::Bearer)
    }

    pub fn auth_label(&self) -> &'static str {
        match self.method {
            AuthMethod::Session => "browser",
            AuthMethod::Bearer => "bearer",
            AuthMethod::StaticToken => "staticToken",
            AuthMethod::ManagedToken => "managedToken",
        }
    }

    pub fn decide(&self, action: Action, owner: Option<&str>) -> Result<(), ApiError> {
        self.require(action.permission())?;
        let missing = || not_found("cluster");
        let owner = owner.ok_or_else(missing)?;
        if self.owns(owner) {
            return Ok(());
        }
        if !self.has(CLUSTERS_ADMIN) {
            return Err(missing());
        }
        if action == Action::Kubeconfig {
            return Err(error(
                ErrorCode::Forbidden,
                "only the owner of a cluster can download its kubeconfig",
            ));
        }
        Ok(())
    }
}

#[derive(Debug, Default)]
pub struct SeenGroups(Mutex<HashMap<String, Vec<String>>>);

impl SeenGroups {
    fn changed(&self, name: &str, groups: &[String]) -> bool {
        let mut m = self.0.lock().unwrap_or_else(|e| e.into_inner());
        if m.get(name).is_some_and(|g| g == groups) {
            return false;
        }
        if m.len() >= 10_000 {
            m.clear();
        }
        m.insert(name.to_string(), groups.to_vec());
        true
    }

    fn forget(&self, name: &str) {
        self.0
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .remove(name);
    }
}

fn has_credential(headers: &HeaderMap) -> bool {
    headers.contains_key(header::AUTHORIZATION) || headers.contains_key(header::COOKIE)
}

pub async fn authenticate(
    s: &AppState,
    headers: &HeaderMap,
    method: &Method,
    client: IpAddr,
    channel: Channel,
) -> Result<Caller, ApiError> {
    let key = crate::guard::client_key(client);
    let counted = has_credential(headers);
    if counted && let Err(seconds) = s.failures.take(&key) {
        return Err(crate::guard::too_many(seconds));
    }
    let result = resolve(s, headers, method, client, channel).await;
    match &result {
        Err(e) if matches!(e.status(), StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN) => {
            if counted && s.failure_audit.take("all").is_ok() {
                let event = AuditEvent::anonymous(
                    "unknown",
                    None,
                    "auth.denied",
                    json!({
                        "reason": e.body().code,
                        "auth": if headers.contains_key(header::AUTHORIZATION) { "token" } else { "browser" },
                        "channel": channel.as_str(),
                        "clientAddress": client.to_string(),
                    }),
                );
                let _ = s.audit.append(&event).await;
            }
        }
        _ => {
            if counted {
                s.failures.give_back(&key);
            }
        }
    }
    result
}

async fn resolve(
    s: &AppState,
    headers: &HeaderMap,
    method: &Method,
    client: IpAddr,
    channel: Channel,
) -> Result<Caller, ApiError> {
    let auth = s.platform.authenticate(headers, method).await?;
    let mut caller = Caller {
        principal: auth.principal,
        person: None,
        method: auth.method,
        token: None,
        channel,
        client,
    };
    let policy = s.platform.policy();
    match auth.method {
        AuthMethod::Session | AuthMethod::Bearer => {
            let name = caller.principal.name.clone();
            if s.seen_groups.changed(&name, &caller.principal.groups)
                && let Err(e) =
                    s.db.narrow_owner_groups(&name, &caller.principal.groups)
                        .await
            {
                s.seen_groups.forget(&name);
                tracing::warn!(error = %e, "refreshing the groups of a token owner failed");
            }
            caller.person = Some(name);
        }
        AuthMethod::StaticToken => {}
        AuthMethod::ManagedToken => {
            let id = caller
                .principal
                .token_id
                .ok_or_else(ApiError::unauthorized)?;
            let grant = s.db.grant(id).await.map_err(|e| {
                tracing::error!(error = %e, "reading a token grant failed");
                unavailable("authentication")
            })?;
            let grant = grant.ok_or_else(ApiError::unauthorized)?;
            let owner = policy
                .user_principal(&grant.owner, &grant.groups)
                .ok_or_else(ApiError::unauthorized)?;
            let perms: PermSet = global_permissions(policy, &owner)
                .into_iter()
                .filter(|p| grant.permissions.iter().any(|g| g == p.as_str()))
                .collect();
            caller.principal = Principal {
                kind: PrincipalKind::ApiToken,
                name: grant.owner.clone(),
                perms: Grants::global_only(perms),
                roles: owner.roles,
                groups: Vec::new(),
                token_id: Some(id),
            };
            caller.person = Some(grant.owner);
            caller.token = Some((id, grant.name));
        }
    }
    Ok(caller)
}

impl FromRequestParts<AppState> for Caller {
    type Rejection = ApiError;

    async fn from_request_parts(parts: &mut Parts, s: &AppState) -> Result<Self, ApiError> {
        let client = ClientAddr::of(&parts.extensions);
        authenticate(s, &parts.headers, &parts.method, client, Channel::Rest).await
    }
}
