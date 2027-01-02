use std::collections::{BTreeMap, BTreeSet};
use std::net::IpAddr;

use axum::extract::FromRequestParts;
use axum::http::request::Parts;
use axum::http::{HeaderMap, Method, StatusCode, header};
use franshub_access::{
    AccessPolicy, AuditEvent, AuditStore, Catalog, Grants, PermSet, Principal, PrincipalKind,
    Scopes,
};
use franshub_auth::{AuthMethod, StaticTokens};
use franshub_http::ApiError;
use serde_json::json;
use uuid::Uuid;

use crate::app::AppState;
use crate::crd::{Owner, OwnerKind, VirtualClusterSpec};
use crate::db::RobotName;
use crate::error::{ErrorCode, error, forbidden_permission, not_found, unavailable};
use crate::guard::ClientAddr;
use crate::identity;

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

/// What reaches beyond the clusters of one person. Static tokens cover the automation of administrators.
const NOT_FOR_TOKENS: &[&str] = &[
    CLUSTERS_ADMIN,
    TOKENS_ADMIN,
    AUDIT_READ,
    USAGE_READ,
    TEAMS_LEAD,
];

/// What a token of a robot can carry, always in the team of the robot and only for the clusters that the robot owns.
pub const ROBOT_PERMISSIONS: &[&str] = &[
    CLUSTERS_READ,
    CLUSTERS_CREATE,
    CLUSTERS_UPDATE,
    CLUSTERS_DELETE,
    CLUSTERS_CONNECT,
];

pub fn token_may_carry(permission: &str) -> bool {
    !NOT_FOR_TOKENS.contains(&permission)
}

pub fn catalog() -> anyhow::Result<Catalog> {
    Ok(Catalog::builder()
        .permission(CLUSTERS_READ, "Read your own virtual clusters and those of your team")
        .permission(CLUSTERS_CREATE, "Create virtual clusters")
        .permission(
            CLUSTERS_UPDATE,
            "Keep virtual clusters, and hand your own over to its team",
        )
        .permission(CLUSTERS_DELETE, "Delete virtual clusters")
        .permission(
            CLUSTERS_CONNECT,
            "Connect to your own clusters and to those of your team",
        )
        .permission(
            USAGE_READ,
            "Read the usage of every member of a team, or of everybody when granted globally",
        )
        .permission(
            TEAMS_LEAD,
            "Lead a team: act on the clusters of its members with the permissions held in the team, change owners inside the team and manage its robots",
        )
        .global_permission(
            CLUSTERS_ADMIN,
            "Read, change and delete the clusters of every owner, change owners and manage robots",
        )
        .global_permission(
            TOKENS_ADMIN,
            "Read and revoke the tokens of every owner and end their sessions",
        )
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
        .role("auditor", &[CLUSTERS_READ, USAGE_READ])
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

/// Leading needs a team. Bound globally, the role would show the usage of everybody and reach no cluster.
pub fn check_bindings(policy: &AccessPolicy, tokens: &StaticTokens) -> anyhow::Result<()> {
    let bindings = policy
        .bindings()
        .iter()
        .filter(|b| b.scopes == Scopes::Global)
        .map(|b| (b.subject.to_string(), b.role.as_str()));
    let tokens = tokens
        .roles()
        .map(|(name, role)| (format!("static token {name}"), role));
    for (subject, name) in bindings.chain(tokens) {
        let holds = |p: &str| {
            policy
                .role(name)
                .is_some_and(|r| r.permissions.iter().any(|x| x.as_str() == p))
        };
        if holds(TEAMS_LEAD) && !holds(CLUSTERS_ADMIN) {
            anyhow::bail!(
                "access: {subject} has the role `{name}` globally, but a lead needs teams: bind it with scopes, use `auditor` to show the usage of everybody, or `admin`"
            );
        }
    }
    Ok(())
}

/// What a caller may do in each known team. Global permissions are left out: a global `clusters:read` means the
/// caller's own clusters, not those of every team.
pub fn team_permissions(known: &BTreeSet<String>, grants: &Grants) -> BTreeMap<String, PermSet> {
    known
        .iter()
        .filter_map(|team| {
            let mut perms = grants.all_scopes().clone();
            perms.extend(grants.scoped().get(team).into_iter().flatten().cloned());
            (!perms.is_empty()).then(|| (team.clone(), perms))
        })
        .collect()
}

#[derive(Default)]
pub struct Roles {
    pub global: Vec<String>,
    pub teams: BTreeMap<String, Vec<String>>,
}

/// The names of the roles, for display. A token has no bindings of its own, so its roles are only listed.
pub fn roles(policy: &AccessPolicy, known: &BTreeSet<String>, caller: &Caller) -> Roles {
    let mut roles = Roles::default();
    if !caller.signed_in() {
        roles.global = caller.principal.roles.clone();
        return roles;
    }
    let add = |list: &mut Vec<String>, role: &String| {
        if !list.contains(role) {
            list.push(role.clone());
        }
    };
    let p = &caller.principal;
    for b in policy.bindings_for_user(&p.name, &p.groups) {
        let teams: Vec<_> = match &b.scopes {
            Scopes::Global => {
                add(&mut roles.global, &b.role);
                continue;
            }
            Scopes::List(list) => list.iter().filter(|t| known.contains(*t)).collect(),
            Scopes::All => known.iter().collect(),
        };
        for team in teams {
            add(roles.teams.entry(team.clone()).or_default(), &b.role);
        }
    }
    roles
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
    /// The account at the identity provider or the local one, and its epoch when the request was let in.
    pub person_id: Option<Uuid>,
    pub epoch: i64,
    /// The person has a local account.
    pub local: bool,
    pub robot: Option<RobotName>,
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
    ChangeOwner,
}

impl Action {
    pub fn permission(self) -> &'static str {
        match self {
            Action::Read => CLUSTERS_READ,
            Action::Keep | Action::ChangeOwner => CLUSTERS_UPDATE,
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

    /// Who owns a cluster that the caller creates for themselves.
    pub fn as_owner(&self) -> Option<Owner> {
        match &self.robot {
            Some(robot) => Some(Owner::robot(&robot.name)),
            None => self.person.as_deref().map(Owner::user),
        }
    }

    /// A robot is known by its name and its team; a person or a team of the same name is somebody else.
    pub fn is_owner(&self, spec: &VirtualClusterSpec) -> bool {
        let same_team = match &self.robot {
            Some(robot) => spec.team.as_ref() == Some(&robot.team),
            None => true,
        };
        same_team && self.as_owner().as_ref() == Some(&spec.owner)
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

    /// The rules for a cluster, for every caller and channel. A cluster that the caller may not see answers like one that
    /// does not exist.
    pub fn decide(
        &self,
        action: Action,
        cluster: Option<&VirtualClusterSpec>,
    ) -> Result<(), ApiError> {
        let permission = action.permission();
        self.require_anywhere(permission)?;
        let spec = cluster.ok_or_else(|| not_found("cluster"))?;
        let in_team = |p: &str| spec.team.as_deref().is_some_and(|t| self.in_team(p, t));
        let own = self.is_owner(spec);
        if self.robot.is_some() && !own {
            return Err(not_found("cluster"));
        }
        let personal = spec.owner.kind == OwnerKind::User;
        let member = !personal && in_team(CLUSTERS_READ);
        let lead = in_team(TEAMS_LEAD) && in_team(CLUSTERS_READ);
        let admin = self.has(CLUSTERS_ADMIN);
        if !(own || member || lead || admin) {
            return Err(not_found("cluster"));
        }
        let using = (own && self.has(permission)) || ((own || member) && in_team(permission));
        let managing = (admin && self.has(permission)) || (lead && in_team(permission));
        if using || (managing && action != Action::Connect) {
            Ok(())
        } else if action == Action::Connect && !own && !member {
            Err(error(
                ErrorCode::Forbidden,
                match personal {
                    true => "only the owner of a cluster can connect to it",
                    false => "only members of the team can connect to this cluster",
                },
            ))
        } else {
            Err(forbidden_permission(permission))
        }
    }

    /// Whether the caller may give the cluster to this owner. A cluster without a team gets the one it is given to, for
    /// good, so that needs the right to create clusters there. Only an administrator chooses another person, because the
    /// console cannot tell who else belongs to a team.
    pub fn decide_owner(
        &self,
        cluster: Option<&VirtualClusterSpec>,
        to: &Owner,
    ) -> Result<(), ApiError> {
        self.decide(Action::ChangeOwner, cluster)?;
        let spec = cluster.ok_or_else(|| not_found("cluster"))?;
        let admin = self.signed_in() && self.has(CLUSTERS_ADMIN);
        let lead = to.kind != OwnerKind::User
            && spec
                .team
                .as_deref()
                .is_some_and(|t| self.in_team(TEAMS_LEAD, t));
        let owner = self.robot.is_none()
            && self.is_owner(spec)
            && to.kind == OwnerKind::Team
            && self.in_team(CLUSTERS_CREATE, &to.name);
        if admin || lead || owner {
            return Ok(());
        }
        Err(error(
            ErrorCode::OwnerNotAllowed,
            "you may not give the cluster to this owner: its owner can hand it over to a team of theirs, a lead to the team or one of its robots, and a signed-in administrator to anybody",
        ))
    }
}

fn has_credential(s: &AppState, headers: &HeaderMap) -> bool {
    headers.contains_key(header::AUTHORIZATION)
        || s.platform
            .sessions()
            .is_some_and(|w| w.session_id(headers).is_some())
}

/// A valid credential always passes, because other people can stand behind the same address. After too many failures the
/// checks for such addresses share a few slots, which bounds what further failures cost.
pub async fn authenticate(
    s: &AppState,
    headers: &HeaderMap,
    method: &Method,
    client: IpAddr,
    channel: Channel,
) -> Result<Caller, ApiError> {
    let key = crate::guard::client_key(client);
    let counted = has_credential(s, headers);
    let result = {
        let _slot = match counted && s.failures.exhausted(&key) {
            true => s.suspects.acquire().await.ok(),
            false => None,
        };
        resolve(s, headers, method, client, channel).await
    };
    if let Err(e) = &result
        && counted
        && e.body().code != ErrorCode::SignInAgain.as_str()
        && matches!(e.status(), StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN)
    {
        if e.status() == StatusCode::UNAUTHORIZED
            && let Err(seconds) = s.failures.take(&key)
        {
            return Err(crate::guard::too_many(seconds));
        }
        if s.failure_audit.take("all").is_ok() {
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
        person_id: None,
        epoch: 0,
        local: false,
        robot: None,
        method: auth.method,
        token: None,
        channel,
        client,
    };
    let policy = s.platform.policy();
    match auth.method {
        AuthMethod::Session | AuthMethod::Bearer => {
            let (person, principal) = match auth.method {
                AuthMethod::Session => identity::of_session(s, headers).await?,
                _ => identity::of_bearer(s, headers).await?,
            };
            caller.teams = team_permissions(&s.teams, &principal.perms);
            caller.principal = principal;
            caller.person = Some(person.name);
            caller.person_id = Some(person.id);
            caller.epoch = person.epoch;
            caller.local = person.local;
        }
        AuthMethod::StaticToken => {}
        AuthMethod::ManagedToken => {
            let id = caller
                .principal
                .token_id
                .ok_or_else(ApiError::unauthorized)?;
            let grant = s.db.live_grant(id).await.map_err(|e| {
                tracing::error!(error = %e, "reading a token grant failed");
                unavailable("authentication")
            })?;
            let grant = grant.ok_or_else(ApiError::unauthorized)?;
            if let Some(robot) = grant.robot {
                // A robot lives as long as its team.
                if !s.teams.contains(&robot.team) {
                    return Err(ApiError::unauthorized());
                }
                let perms: PermSet = ROBOT_PERMISSIONS
                    .iter()
                    .filter(|p| grant.permissions.iter().any(|g| g == *p))
                    .map(|p| s.platform.permission(p))
                    .collect();
                caller.teams = BTreeMap::from([(robot.team.clone(), perms)]);
                caller.principal = Principal {
                    kind: PrincipalKind::ApiToken,
                    name: robot.to_string(),
                    perms: Grants::global_only(PermSet::new()),
                    roles: vec!["robot".into()],
                    groups: Vec::new(),
                    token_id: Some(id),
                };
                caller.token = Some((id, grant.name));
                caller.robot = Some(robot);
                return Ok(caller);
            }
            let person = identity::of_token(s, grant.person_id).await?;
            let held = |g: &&String| person.groups.contains(*g);
            let groups: Vec<String> = grant.groups.iter().filter(held).cloned().collect();
            let owner = policy
                .user_principal(&person.name, &groups)
                .ok_or_else(ApiError::unauthorized)?;
            let narrow = |perms: PermSet| -> PermSet {
                perms
                    .into_iter()
                    .filter(|p| token_may_carry(p.as_str()))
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
                name: person.name.clone(),
                perms: Grants::global_only(perms),
                roles: owner.roles,
                groups: Vec::new(),
                token_id: Some(id),
            };
            caller.person = Some(person.name);
            caller.person_id = Some(person.id);
            caller.epoch = person.epoch;
            caller.local = person.local;
            caller.token = Some((id, grant.name));
        }
    }
    Ok(caller)
}

/// The person who confirmed the sign-in of a program, as they are now. Refused when their access has ended since
/// then.
pub async fn of_login(
    s: &AppState,
    person: Uuid,
    epoch: i64,
    client: IpAddr,
) -> Result<Caller, ApiError> {
    let person = identity::of_token(s, Some(person)).await?;
    if person.epoch != epoch {
        return Err(ApiError::unauthorized());
    }
    let principal = identity::principal(s, &person.name, &person.groups)?;
    Ok(Caller {
        teams: team_permissions(&s.teams, &principal.perms),
        principal,
        person: Some(person.name),
        person_id: Some(person.id),
        epoch,
        local: person.local,
        robot: None,
        method: AuthMethod::Session,
        token: None,
        channel: Channel::Rest,
        client,
    })
}

impl FromRequestParts<AppState> for Caller {
    type Rejection = ApiError;

    async fn from_request_parts(parts: &mut Parts, s: &AppState) -> Result<Self, ApiError> {
        let client = ClientAddr::of(&parts.extensions);
        authenticate(s, &parts.headers, &parts.method, client, Channel::Rest).await
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use super::*;

    fn check(role: &str, reach: &str, tokens: &str) -> anyhow::Result<()> {
        let text = format!(
            "roles: [{{name: chief, permissions: ['clusters:*', 'teams:lead']}}, {{name: helper, permissions: ['clusters:read', 'teams:lead']}}]\nbindings: [{{subject: 'group:x', role: {role}, {reach}}}]"
        );
        let policy = AccessPolicy::parse(Arc::new(catalog()?), &text)?;
        check_bindings(&policy, &StaticTokens::parse(tokens, &policy)?)
    }

    #[test]
    fn a_lead_is_bound_to_teams() {
        for role in ["team-lead", "helper"] {
            let e = check(role, "global: true", "").unwrap_err().to_string();
            assert!(e.contains("group:x") && e.contains(role), "{e}");
            check(role, "scopes: [payments]", "").unwrap();
            check(role, "scopes: ['*']", "").unwrap();
        }
        for role in ["admin", "chief", "auditor", "developer"] {
            check(role, "global: true", "").unwrap();
        }
        let token = "ci:team-lead:static-token-value-0001";
        let e = check("admin", "global: true", token).unwrap_err();
        assert!(e.to_string().contains("static token ci"), "{e}");
    }
}
