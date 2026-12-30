use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::net::IpAddr;
use std::sync::Mutex;

use axum::extract::FromRequestParts;
use axum::http::request::Parts;
use axum::http::{HeaderMap, Method, StatusCode, header};
use franshub_access::{
    AccessPolicy, AuditEvent, AuditStore, Catalog, Grants, PermSet, Principal, PrincipalKind,
    Scopes,
};
use franshub_auth::AuthMethod;
use franshub_http::ApiError;
use serde_json::json;
use uuid::Uuid;

use crate::app::AppState;
use crate::crd::VirtualClusterSpec;
use crate::error::{ErrorCode, error, forbidden_permission, not_found, unavailable};
use crate::guard::ClientAddr;

pub const CLUSTERS_READ: &str = "clusters:read";
pub const CLUSTERS_CREATE: &str = "clusters:create";
pub const CLUSTERS_UPDATE: &str = "clusters:update";
pub const CLUSTERS_DELETE: &str = "clusters:delete";
pub const CLUSTERS_ADMIN: &str = "clusters:admin";
pub const CLUSTERS_CONNECT: &str = "clusters:connect";
pub const TOKENS_READ: &str = "tokens:read";
pub const TOKENS_WRITE: &str = "tokens:write";
pub const TOKENS_ADMIN: &str = "tokens:admin";
pub const AUDIT_READ: &str = "audit:read";
pub const USAGE_READ: &str = "usage:read";
pub const TEAMS_LEAD: &str = "teams:lead";

pub fn catalog() -> anyhow::Result<Catalog> {
    Ok(Catalog::builder()
        .permission(CLUSTERS_READ, "Read your own virtual clusters")
        .permission(CLUSTERS_CREATE, "Create virtual clusters")
        .permission(
            CLUSTERS_UPDATE,
            "Keep virtual clusters: say that they are still in use",
        )
        .permission(CLUSTERS_DELETE, "Delete virtual clusters")
        .permission(
            CLUSTERS_CONNECT,
            "Download the kubeconfig of your own cluster",
        )
        .permission(
            USAGE_READ,
            "Read the usage of every member of a team, or of everybody when granted globally",
        )
        .permission(
            TEAMS_LEAD,
            "Lead a team: act on the clusters of its members with the permissions held in the team",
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
                CLUSTERS_CONNECT,
                TOKENS_READ,
                TOKENS_WRITE,
            ],
        )
        .role(
            "team-lead",
            &[
                CLUSTERS_READ,
                CLUSTERS_UPDATE,
                CLUSTERS_DELETE,
                USAGE_READ,
                TEAMS_LEAD,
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

/// The teams that exist: the scopes that bindings name. A team that is only written on a cluster is not one of them.
pub fn known_teams(policy: &AccessPolicy) -> BTreeSet<String> {
    policy
        .bindings()
        .iter()
        .filter_map(|b| match &b.scopes {
            Scopes::List(list) => Some(list.iter().cloned()),
            _ => None,
        })
        .flatten()
        .collect()
}

/// What a caller may do in each known team. Global permissions are left out: a global `clusters:read` means the
/// caller's own clusters, not those of every team.
fn team_permissions(known: &BTreeSet<String>, grants: &Grants) -> BTreeMap<String, PermSet> {
    known
        .iter()
        .filter_map(|team| {
            let mut perms = grants.all_scopes().clone();
            perms.extend(grants.scoped().get(team).into_iter().flatten().cloned());
            (!perms.is_empty()).then(|| (team.clone(), perms))
        })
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
    pub teams: BTreeMap<String, PermSet>,
    pub person: Option<String>,
    pub method: AuthMethod,
    pub token: Option<(Uuid, String)>,
    pub channel: Channel,
    pub client: IpAddr,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Action {
    Read,
    Keep,
    Delete,
    Connect,
}

impl Action {
    pub fn permission(self) -> &'static str {
        match self {
            Action::Read => CLUSTERS_READ,
            Action::Keep => CLUSTERS_UPDATE,
            Action::Delete => CLUSTERS_DELETE,
            Action::Connect => CLUSTERS_CONNECT,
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

    pub fn in_team(&self, permission: &str, team: &str) -> bool {
        self.teams
            .get(team)
            .is_some_and(|perms| perms.iter().any(|p| p.as_str() == permission))
    }

    pub fn anywhere(&self, permission: &str) -> bool {
        self.has(permission) || self.teams.keys().any(|t| self.in_team(permission, t))
    }

    pub fn require_anywhere(&self, permission: &str) -> Result<(), ApiError> {
        if self.anywhere(permission) {
            Ok(())
        } else {
            self.require(permission)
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

    pub fn decide(
        &self,
        action: Action,
        cluster: Option<&VirtualClusterSpec>,
    ) -> Result<(), ApiError> {
        let permission = action.permission();
        self.require_anywhere(permission)?;
        let spec = cluster.ok_or_else(|| not_found("cluster"))?;
        let in_team = |p: &str| spec.team.as_deref().is_some_and(|t| self.in_team(p, t));
        let own = spec.owner.person().is_some_and(|p| self.owns(p));
        let admin = self.has(CLUSTERS_ADMIN);
        let lead = in_team(TEAMS_LEAD) && in_team(CLUSTERS_READ);
        if !own && !admin && !lead {
            return Err(not_found("cluster"));
        }
        if !own && action == Action::Connect {
            return Err(error(
                ErrorCode::Forbidden,
                "only the owner of a cluster can download its kubeconfig",
            ));
        }
        let globally = (own || admin) && self.has(permission);
        let through_team = (own || lead) && in_team(permission);
        if globally || through_team {
            Ok(())
        } else {
            Err(forbidden_permission(permission))
        }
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
        teams: team_permissions(&s.teams, &auth.principal.perms),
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
            let narrow = |perms: PermSet| -> PermSet {
                perms
                    .into_iter()
                    .filter(|p| grant.permissions.iter().any(|g| g == p.as_str()))
                    .collect()
            };
            let perms = narrow(global_permissions(policy, &owner));
            caller.teams = team_permissions(&s.teams, &owner.perms)
                .into_iter()
                .map(|(team, perms)| (team, narrow(perms)))
                .filter(|(_, perms)| !perms.is_empty())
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
