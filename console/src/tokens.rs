use chrono::{Duration, Utc};
use franshub_auth::{ApiToken, TokenService, TokenStatus, hash_token, stored_precision};
use franshub_http::ApiError;
use serde_json::json;
use uuid::Uuid;

use crate::access::{
    CLUSTERS_ADMIN, CLUSTERS_CONNECT, Caller, ROBOT_PERMISSIONS, TOKENS_ADMIN, TOKENS_READ,
    TOKENS_WRITE, token_may_carry,
};
use crate::app::AppState;
use crate::crd::OwnerKind;
use crate::db::{Grant, Robot, RobotName};
use crate::error::{ErrorCode, error, not_found, unavailable};
use crate::model::{self, Sensitive};
use crate::robots;
use crate::service::{detached, refused, refused_with};

pub const PREFIX: &str = "fc_";
const DEFAULT_DAYS: u32 = 30;
const MAX_ACTIVE_PER_OWNER: usize = 50;

pub fn default_days(s: &AppState) -> u32 {
    DEFAULT_DAYS.min(s.cfg.tokens.max_days)
}

pub fn choices(s: &AppState, caller: &Caller) -> Vec<model::PermissionChoice> {
    offered(s, |p| token_may_carry(p) && caller.anywhere(p))
}

pub fn robot_choices(s: &AppState) -> Vec<model::PermissionChoice> {
    offered(s, |p| ROBOT_PERMISSIONS.contains(&p))
}

/// A robot gets no right through a token that its creator does not have in the team.
fn may_grant(caller: &Caller, team: &str, permission: &str) -> bool {
    caller.in_team(permission, team) || caller.has(CLUSTERS_ADMIN)
}

/// What the caller can put into a token of a robot of this team.
pub fn grantable(caller: &Caller, team: &str) -> Vec<String> {
    ROBOT_PERMISSIONS
        .iter()
        .filter(|p| may_grant(caller, team, p))
        .map(|p| p.to_string())
        .collect()
}

fn offered(s: &AppState, carried: impl Fn(&str) -> bool) -> Vec<model::PermissionChoice> {
    s.platform
        .policy()
        .catalog()
        .permissions()
        .filter(|p| carried(p.permission.as_str()))
        .map(|p| model::PermissionChoice {
            name: p.permission.as_str().to_string(),
            description: p.description.clone(),
            default: ![CLUSTERS_CONNECT, TOKENS_WRITE].contains(&p.permission.as_str()),
        })
        .collect()
}

fn service(s: &AppState) -> Result<&TokenService, ApiError> {
    s.platform
        .tokens()
        .map(|t| t.as_ref())
        .ok_or_else(ApiError::internal)
}

pub fn store_error(e: impl std::fmt::Display) -> ApiError {
    tracing::error!(error = %e, "the token store failed");
    unavailable("the token store")
}

pub fn info(grant: &Grant, t: &ApiToken) -> model::Token {
    let status = t.status(Utc::now());
    model::Token {
        id: t.id,
        name: grant.name.clone(),
        owner: grant.owner.clone(),
        created_by: t.created_by.clone(),
        permissions: grant
            .permissions
            .iter()
            .filter(|p| token_may_carry(p))
            .cloned()
            .collect(),
        description: t.description.clone(),
        created_at: t.created_at,
        expires_at: t.expires_at,
        last_used_at: t.last_used_at,
        revoked_at: t.revoked_at.filter(|_| status == TokenStatus::Revoked),
        status: match status {
            TokenStatus::Active => model::TokenState::Active,
            TokenStatus::Expired => model::TokenState::Expired,
            TokenStatus::Revoked => model::TokenState::Revoked,
        },
    }
}

/// Every active token of a person, without those of robots.
async fn active_of(s: &AppState, person: &str) -> Result<Vec<(Grant, ApiToken)>, ApiError> {
    let mut held =
        s.db.active_tokens(Some(person))
            .await
            .map_err(store_error)?;
    held.retain(|(g, _)| g.robot_id.is_none());
    Ok(held)
}

pub async fn list(s: &AppState, caller: &Caller) -> Result<model::TokenList, ApiError> {
    caller.require_anywhere(TOKENS_READ)?;
    let owner = if caller.has(TOKENS_ADMIN) {
        None
    } else {
        match caller.person.as_deref() {
            Some(p) => Some(p),
            None => return Ok(model::TokenList { items: Vec::new() }),
        }
    };
    Ok(model::TokenList {
        items: s
            .db
            .tokens(owner)
            .await
            .map_err(store_error)?
            .iter()
            .map(|(g, t)| info(g, t))
            .collect(),
    })
}

pub async fn create(
    s: AppState,
    caller: Caller,
    request: Result<model::CreateToken, ApiError>,
) -> Result<model::CreatedToken, ApiError> {
    detached(async move {
        let mut recorded = None;
        let result = create_inner(&s, &caller, request, &mut recorded).await;
        not_created(&s, &caller, None, recorded, result).await
    })
    .await
}

/// The audit log has a token before it exists. When there is none in the end, the refusal names the same id.
pub async fn not_created<T>(
    s: &AppState,
    caller: &Caller,
    robot: Option<&str>,
    recorded: Option<Uuid>,
    result: Result<T, ApiError>,
) -> Result<T, ApiError> {
    let more = recorded.map_or(json!({}), |id| json!({"id": id}));
    refused_with(s, caller, "token.create", robot, more, result).await
}

async fn create_inner(
    s: &AppState,
    caller: &Caller,
    request: Result<model::CreateToken, ApiError>,
    recorded: &mut Option<Uuid>,
) -> Result<model::CreatedToken, ApiError> {
    caller.require_anywhere(TOKENS_WRITE)?;
    let owner = caller.person.clone().filter(|_| caller.signed_in());
    let owner = owner.ok_or_else(|| {
        error(
            ErrorCode::SignInRequired,
            "tokens can only be created by a signed-in person",
        )
    })?;
    let req = request?;
    let holder = Holder::Person(&owner);
    issue(s, caller, holder, req, None, recorded).await
}

/// Whom a new token acts for.
pub enum Holder<'a> {
    Person(&'a str),
    Robot(&'a Robot),
}

pub fn description(text: Option<String>) -> Result<Option<String>, ApiError> {
    let text = text.map(|d| d.trim().to_string()).filter(|d| !d.is_empty());
    if text
        .as_ref()
        .is_some_and(|d| d.len() > 512 || d.chars().any(char::is_control))
    {
        return Err(error(
            ErrorCode::BadRequest,
            "description is at most 512 bytes without control characters",
        ));
    }
    Ok(text)
}

/// The caller has been checked: a signed-in person for themselves, or somebody who manages the robot. `recorded` gets the
/// id as soon as the audit log has it. `lasts` replaces the days of the request.
pub async fn issue(
    s: &AppState,
    caller: &Caller,
    holder: Holder<'_>,
    req: model::CreateToken,
    lasts: Option<Duration>,
    recorded: &mut Option<Uuid>,
) -> Result<model::CreatedToken, ApiError> {
    let bad = |m: &str| error(ErrorCode::BadRequest, m);
    let creator = caller.person_id.ok_or_else(ApiError::unauthorized)?;
    let name = req.name.trim().to_string();
    if name.is_empty()
        || name.len() > 64
        || !name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, ' ' | '-' | '_' | '.' | '@'))
    {
        return Err(bad(
            "name must be 1 to 64 letters, digits, spaces or - _ . @",
        ));
    }
    let description = description(req.description)?;
    let mut permissions = req.permissions;
    permissions.sort();
    permissions.dedup();
    let known = s.platform.policy().catalog();
    if permissions.is_empty()
        || permissions.len() > 32
        || permissions
            .iter()
            .any(|p| !known.permissions().any(|k| k.permission.as_str() == p))
    {
        return Err(bad(
            "permissions must be a non-empty list of known permissions",
        ));
    }
    match holder {
        Holder::Person(_) => {
            if let Some(p) = permissions.iter().find(|p| !token_may_carry(p)) {
                return Err(error(
                    ErrorCode::Forbidden,
                    format!(
                        "a token cannot carry {p}; for automation an administrator configures a static token"
                    ),
                ));
            }
            if let Some(missing) = permissions.iter().find(|p| !caller.anywhere(p)) {
                return Err(crate::error::forbidden_permission(missing));
            }
        }
        Holder::Robot(robot) => {
            if let Some(p) = permissions
                .iter()
                .find(|p| !ROBOT_PERMISSIONS.contains(&p.as_str()))
            {
                return Err(error(
                    ErrorCode::Forbidden,
                    format!("a token of a robot cannot carry {p}"),
                ));
            }
            let team = &robot.name.team;
            if let Some(p) = permissions.iter().find(|p| !may_grant(caller, team, p)) {
                return Err(error(
                    ErrorCode::Forbidden,
                    format!(
                        "you can give a robot only permissions that you have in its team, and you do not have {p} there"
                    ),
                ));
            }
        }
    }
    let max = s.cfg.tokens.max_days;
    let days = req.expires_in_days.unwrap_or_else(|| default_days(s));
    if days == 0 || days > max {
        return Err(bad(&format!("expiresInDays must be 1 to {max}")));
    }
    let now = stored_precision(Utc::now());
    let active = match holder {
        Holder::Person(owner) => active_of(s, owner).await?,
        Holder::Robot(robot) => {
            let held = s.db.active_robot_tokens(robot.id).await;
            held.map_err(store_error)?
        }
    };
    if active.len() >= MAX_ACTIVE_PER_OWNER {
        return Err(error(
            ErrorCode::TokenLimit,
            "too many active tokens; revoke one first",
        ));
    }
    let svc = service(s)?;
    let value = svc.format().generate();
    let id = Uuid::now_v7();
    let grant = match holder {
        Holder::Person(owner) => Grant {
            token_id: id,
            name,
            owner: owner.to_string(),
            groups: caller.principal.groups.clone(),
            permissions,
            robot_id: None,
            robot: None,
            person_id: caller.person_id,
        },
        Holder::Robot(robot) => Grant {
            token_id: id,
            name,
            owner: robot.name.to_string(),
            groups: Vec::new(),
            permissions,
            robot_id: Some(robot.id),
            robot: Some(robot.name.clone()),
            person_id: None,
        },
    };
    let token = ApiToken {
        id,
        name: id.to_string(),
        sha256: hash_token(value.expose()),
        role: "api-token".into(),
        scopes: Vec::new(),
        global: true,
        description,
        created_by: caller.principal.name.clone(),
        created_at: now,
        expires_at: now + lasts.unwrap_or(Duration::days(i64::from(days))),
        last_used_at: None,
        revoked_at: None,
        revoked: false,
        parent_id: None,
    };
    s.audit
        .record(
            caller,
            "token.create",
            None,
            json!({
                "id": id,
                "name": grant.name,
                "owner": grant.owner,
                "permissions": grant.permissions,
                "expiresAt": token.expires_at,
            }),
        )
        .await
        .map_err(|_| unavailable("the audit log"))?;
    *recorded = Some(id);
    // The token comes before its grant: it does nothing without one, and whoever finds the grant also finds the token.
    if !svc.store().create(&token, now).await.map_err(store_error)? {
        return Err(ApiError::internal());
    }
    let robot = match holder {
        Holder::Robot(robot) => Some(robot),
        Holder::Person(_) => None,
    };
    let creator = (creator, caller.epoch);
    let granted = s.db.insert_grant(&grant, creator, robot).await;
    let refusal = match granted {
        Ok(true) => None,
        Ok(false) => Some(ApiError::unauthorized()),
        Err(e) => {
            let gone = e.as_database_error();
            Some(match gone.is_some_and(|d| d.is_foreign_key_violation()) {
                true => not_found("robot"),
                false => store_error(e),
            })
        }
    };
    if let Some(e) = refusal {
        let _ = svc.store().revoke(id, now).await;
        return Err(e);
    }
    svc.forget(&token.sha256);
    svc.note_created();
    Ok(model::CreatedToken {
        token: Sensitive::new(value.expose().to_string()),
        info: info(&grant, &token),
    })
}

pub async fn revoke(s: AppState, caller: Caller, id: String) -> Result<(), ApiError> {
    detached(async move {
        let result = revoke_inner(&s, &caller, &id).await;
        refused(&s, &caller, "token.revoke", Some(&id), result).await
    })
    .await
}

async fn revoke_inner(s: &AppState, caller: &Caller, id: &str) -> Result<(), ApiError> {
    let id = Uuid::parse_str(id).map_err(|_| not_found("token"));
    // Whoever holds a token can end it, whatever it may do otherwise.
    let itself = matches!((&caller.token, &id), (Some((own, _)), Ok(id)) if own == id);
    // A lead without tokens of their own still revokes those of the robots.
    if !itself && !robots::manages_any(caller) {
        caller.require_anywhere(TOKENS_WRITE)?;
    }
    let id = id?;
    let grant = s.db.grant(id).await.map_err(store_error)?;
    let grant = grant
        .filter(|g| {
            let mine = match &g.robot {
                Some(robot) => robots::manages(caller, &robot.team),
                None => caller.owns(&g.owner) && caller.anywhere(TOKENS_WRITE),
            };
            itself || mine || caller.has(TOKENS_ADMIN)
        })
        .ok_or_else(|| not_found("token"))?;
    let svc = service(s)?;
    let token = svc
        .store()
        .get(id)
        .await
        .map_err(store_error)?
        .ok_or_else(|| not_found("token"))?;
    let revoked = svc
        .store()
        .revoke(id, stored_precision(Utc::now()))
        .await
        .map_err(store_error)?;
    svc.forget(&token.sha256);
    if revoked {
        let _ = s
            .audit
            .record(
                caller,
                "token.revoke",
                None,
                json!({"id": id, "name": grant.name, "owner": grant.owner}),
            )
            .await;
    }
    Ok(())
}

/// Every active token of a person, or of a robot by the name `robot:<team>/<name>`, for the day they leave or lose a device.
pub async fn revoke_all(
    s: AppState,
    caller: Caller,
    owner: Result<model::OwnerQuery, ApiError>,
) -> Result<model::RevokedTokens, ApiError> {
    detached(async move {
        let target = owner.as_ref().ok().map(|q| q.owner.clone());
        let result = revoke_all_inner(&s, &caller, owner).await;
        refused(&s, &caller, "token.revoke", target.as_deref(), result).await
    })
    .await
}

async fn revoke_all_inner(
    s: &AppState,
    caller: &Caller,
    owner: Result<model::OwnerQuery, ApiError>,
) -> Result<model::RevokedTokens, ApiError> {
    if !robots::manages_any(caller) {
        caller.require_anywhere(TOKENS_WRITE)?;
    }
    let model::OwnerQuery { owner, kind } = owner?;
    let robot = match (kind, RobotName::parse(&owner)) {
        (Some(OwnerKind::Team), _) => {
            return Err(error(ErrorCode::BadRequest, "a team has no tokens"));
        }
        (Some(OwnerKind::User), _) | (_, None) => None,
        (_, Some(name)) => s.db.robot(&name).await.map_err(store_error)?,
    };
    // A person can have a user name that reads like a robot. Without a right over the robot the name is that person.
    let robot = robot.filter(|r| robots::manages(caller, &r.name.team) || caller.has(TOKENS_ADMIN));
    let (kind, tokens) = match robot {
        Some(robot) => {
            let stopped = s.db.stop_new_robot_tokens(robot.id).await;
            stopped.map_err(store_error)?;
            let held = s.db.active_robot_tokens(robot.id).await;
            (OwnerKind::Robot, held.map_err(store_error)?)
        }
        None if kind == Some(OwnerKind::Robot) => {
            caller.require(TOKENS_ADMIN)?;
            return Err(not_found("robot"));
        }
        None => {
            if !(caller.owns(&owner) && caller.anywhere(TOKENS_WRITE)) {
                caller.require(TOKENS_ADMIN)?;
            }
            s.db.stop_new_tokens(&owner).await.map_err(store_error)?;
            (OwnerKind::User, active_of(s, &owner).await?)
        }
    };
    let (ids, result) = revoke_active(s, &tokens).await;
    if !ids.is_empty() {
        let detail = json!({"owner": owner, "ownerKind": kind, "all": true, "ids": ids});
        let _ = s.audit.record(caller, "token.revoke", None, detail).await;
    }
    result?;
    Ok(model::RevokedTokens { revoked: ids.len() })
}

/// Revokes the active ones among these tokens. The ids are of those that were revoked, also when it then fails.
pub async fn revoke_active(
    s: &AppState,
    tokens: &[(Grant, ApiToken)],
) -> (Vec<Uuid>, Result<(), ApiError>) {
    let mut ids = Vec::new();
    let svc = match service(s) {
        Ok(svc) => svc,
        Err(e) => return (ids, Err(e)),
    };
    let now = stored_precision(Utc::now());
    for (grant, token) in tokens {
        if token.status(now) != TokenStatus::Active {
            continue;
        }
        if let Err(e) = svc.store().revoke(grant.token_id, now).await {
            return (ids, Err(store_error(e)));
        }
        svc.forget(&token.sha256);
        ids.push(grant.token_id);
    }
    (ids, Ok(()))
}

/// Forgets tokens that the database has just revoked.
pub fn forget(s: &AppState, tokens: &[(Grant, ApiToken)]) {
    if let Ok(svc) = service(s) {
        for (_, token) in tokens {
            svc.forget(&token.sha256);
        }
    }
}

/// The tokens of robots as the audit log names them.
pub fn of_robots(tokens: &[(Grant, ApiToken)]) -> Vec<model::RevokedRobotToken> {
    let named = |(grant, _): &(Grant, ApiToken)| {
        Some(model::RevokedRobotToken {
            id: grant.token_id,
            name: grant.name.clone(),
            robot: grant.robot.clone()?.into(),
        })
    };
    tokens.iter().filter_map(named).collect()
}
