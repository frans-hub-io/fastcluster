use chrono::{Duration, Utc};
use franshub_auth::{ApiToken, TokenService, TokenStatus, hash_token, stored_precision};
use franshub_http::ApiError;
use serde_json::json;
use uuid::Uuid;

use crate::access::{
    CLUSTERS_CONNECT, Caller, TOKENS_ADMIN, TOKENS_READ, TOKENS_WRITE, token_may_carry,
};
use crate::app::AppState;
use crate::db::Grant;
use crate::error::{ErrorCode, error, not_found, unavailable};
use crate::model::{self, Sensitive};
use crate::service::{detached, refused};

pub const PREFIX: &str = "fc_";
const DEFAULT_DAYS: u32 = 30;
const MAX_ACTIVE_PER_OWNER: usize = 50;

pub fn default_days(s: &AppState) -> u32 {
    DEFAULT_DAYS.min(s.cfg.tokens.max_days)
}

pub fn choices(s: &AppState, caller: &Caller) -> Vec<model::PermissionChoice> {
    s.platform
        .policy()
        .catalog()
        .permissions()
        .filter(|p| token_may_carry(p.permission.as_str()))
        .filter(|p| caller.anywhere(p.permission.as_str()))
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

fn store_error(e: impl std::fmt::Display) -> ApiError {
    tracing::error!(error = %e, "the token store failed");
    unavailable("the token store")
}

fn info(grant: &Grant, t: &ApiToken) -> model::Token {
    let status = t.status(Utc::now());
    model::Token {
        id: t.id,
        name: grant.name.clone(),
        owner: grant.owner.clone(),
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

async fn owned(s: &AppState, owner: Option<&str>) -> Result<Vec<(Grant, ApiToken)>, ApiError> {
    let grants = s.db.grants(owner).await.map_err(store_error)?;
    let mut tokens: std::collections::HashMap<Uuid, ApiToken> = service(s)?
        .store()
        .list()
        .await
        .map_err(store_error)?
        .into_iter()
        .map(|t| (t.id, t))
        .collect();
    Ok(grants
        .into_iter()
        .filter_map(|g| tokens.remove(&g.token_id).map(|t| (g, t)))
        .collect())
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
        items: owned(s, owner)
            .await?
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
        let result = create_inner(&s, &caller, request).await;
        refused(&s, &caller, "token.create", None, result).await
    })
    .await
}

async fn create_inner(
    s: &AppState,
    caller: &Caller,
    request: Result<model::CreateToken, ApiError>,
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
    let bad = |m: &str| error(ErrorCode::BadRequest, m);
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
    let description = req
        .description
        .map(|d| d.trim().to_string())
        .filter(|d| !d.is_empty());
    if description
        .as_ref()
        .is_some_and(|d| d.len() > 512 || d.chars().any(char::is_control))
    {
        return Err(bad(
            "description is at most 512 bytes without control characters",
        ));
    }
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
    let max = s.cfg.tokens.max_days;
    let days = req.expires_in_days.unwrap_or_else(|| default_days(s));
    if days == 0 || days > max {
        return Err(bad(&format!("expiresInDays must be 1 to {max}")));
    }
    let now = stored_precision(Utc::now());
    let active = owned(s, Some(&owner))
        .await?
        .iter()
        .filter(|(_, t)| t.status(now) == TokenStatus::Active)
        .count();
    if active >= MAX_ACTIVE_PER_OWNER {
        return Err(error(
            ErrorCode::TokenLimit,
            "too many active tokens; revoke one first",
        ));
    }
    let svc = service(s)?;
    let value = svc.format().generate();
    let id = Uuid::now_v7();
    let grant = Grant {
        token_id: id,
        name,
        owner: owner.clone(),
        groups: caller.principal.groups.clone(),
        permissions,
    };
    s.db.insert_grant(&grant).await.map_err(store_error)?;
    let token = ApiToken {
        id,
        name: id.to_string(),
        sha256: hash_token(value.expose()),
        role: "api-token".into(),
        scopes: Vec::new(),
        global: true,
        description,
        created_by: owner,
        created_at: now,
        expires_at: now + Duration::days(i64::from(days)),
        last_used_at: None,
        revoked_at: None,
        revoked: false,
        parent_id: None,
    };
    if !svc.store().create(&token, now).await.map_err(store_error)? {
        return Err(ApiError::internal());
    }
    svc.forget(&token.sha256);
    svc.note_created();
    let _ = s
        .audit
        .record(
            caller,
            "token.create",
            None,
            json!({
                "id": id,
                "name": grant.name,
                "permissions": grant.permissions,
                "expiresAt": token.expires_at,
            }),
        )
        .await;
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
    caller.require_anywhere(TOKENS_WRITE)?;
    let id = Uuid::parse_str(id).map_err(|_| not_found("token"))?;
    let grant =
        s.db.grant(id)
            .await
            .map_err(store_error)?
            .filter(|g| caller.owns(&g.owner) || caller.has(TOKENS_ADMIN))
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

/// Every active token of a person, for the day they leave or lose a device.
pub async fn revoke_all(
    s: AppState,
    caller: Caller,
    owner: Result<String, ApiError>,
) -> Result<model::RevokedTokens, ApiError> {
    detached(async move {
        let target = owner.as_ref().ok().cloned();
        let result = revoke_all_inner(&s, &caller, owner).await;
        refused(&s, &caller, "token.revoke", target.as_deref(), result).await
    })
    .await
}

async fn revoke_all_inner(
    s: &AppState,
    caller: &Caller,
    owner: Result<String, ApiError>,
) -> Result<model::RevokedTokens, ApiError> {
    caller.require_anywhere(TOKENS_WRITE)?;
    let owner = owner?;
    if !caller.owns(&owner) {
        caller.require(TOKENS_ADMIN)?;
    }
    let svc = service(s)?;
    let now = stored_precision(Utc::now());
    let mut ids = Vec::new();
    let mut result = Ok(());
    for (grant, token) in owned(s, Some(&owner)).await? {
        if token.status(now) != TokenStatus::Active {
            continue;
        }
        result = svc.store().revoke(grant.token_id, now).await.map(|_| ());
        if result.is_err() {
            break;
        }
        svc.forget(&token.sha256);
        ids.push(grant.token_id);
    }
    if !ids.is_empty() {
        let detail = json!({"owner": owner, "all": true, "ids": ids});
        let _ = s.audit.record(caller, "token.revoke", None, detail).await;
    }
    result.map_err(store_error)?;
    Ok(model::RevokedTokens { revoked: ids.len() })
}
