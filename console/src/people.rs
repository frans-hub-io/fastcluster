use std::collections::BTreeMap;

use franshub_http::ApiError;
use serde_json::json;

use crate::access::{CLUSTERS_ADMIN, Caller, TOKENS_ADMIN};
use crate::app::AppState;
use crate::error::{ErrorCode, error, not_found, unavailable};
use crate::model;
use crate::service::{detached, ownership_lock, refused};
use crate::tokens::{self, store_error};

/// Everybody who has signed in, has an active token, created one for a robot or owns a cluster.
pub async fn list(s: &AppState, caller: &Caller) -> Result<model::PersonList, ApiError> {
    caller.require(TOKENS_ADMIN)?;
    caller.require(CLUSTERS_ADMIN)?;
    let mut people: BTreeMap<String, model::Person> = BTreeMap::new();
    for (name, n) in s.db.sessions().await.map_err(store_error)? {
        people.entry(name).or_default().sessions = n.max(0) as u64;
    }
    for name in s.db.people().await.map_err(store_error)? {
        people.entry(name).or_default().account = true;
    }
    for (grant, token) in s.db.active_tokens(None).await.map_err(store_error)? {
        match grant.robot {
            None => people.entry(grant.owner).or_default().tokens += 1,
            Some(_) => people.entry(token.created_by).or_default().robot_tokens += 1,
        }
    }
    for vc in s.clusters.cached_list()? {
        if let Some(name) = vc.spec.owner.person() {
            people.entry(name.to_string()).or_default().clusters += 1;
        }
    }
    let items = people
        .into_iter()
        .map(|(name, p)| model::Person { name, ..p })
        .collect();
    Ok(model::PersonList { items })
}

/// Ends the sessions and revokes the tokens of a person, with those that they created for robots. The identity provider
/// decides whether they can sign in again.
pub async fn end_access(
    s: AppState,
    caller: Caller,
    person: String,
) -> Result<model::EndedAccess, ApiError> {
    detached(async move {
        let result = end_access_inner(&s, &caller, &person).await;
        refused(&s, &caller, "access.end", Some(&person), result).await
    })
    .await
}

async fn end_access_inner(
    s: &AppState,
    caller: &Caller,
    person: &str,
) -> Result<model::EndedAccess, ApiError> {
    caller.require(TOKENS_ADMIN)?;
    // The sessions go first, because a session can create a token.
    let sessions = s.db.end_sessions(person).await.map_err(store_error)?;
    let (mut held, read) = match s.db.active_tokens(Some(person)).await {
        Ok(held) => (held, Ok(())),
        Err(e) => (Vec::new(), Err(store_error(e))),
    };
    let (revoked, result) = tokens::revoke_active(s, &held).await;
    held.retain(|(g, _)| revoked.contains(&g.token_id));
    let mut ids = Vec::new();
    let mut robot_tokens = Vec::new();
    for (g, _) in held {
        match g.robot {
            None => ids.push(g.token_id),
            Some(robot) => robot_tokens.push(model::RevokedRobotToken {
                id: g.token_id,
                name: g.name,
                robot: robot.into(),
            }),
        }
    }
    let detail = json!({"owner": person, "sessions": sessions, "tokenIds": ids, "robotTokens": robot_tokens});
    let _ = s.audit.record(caller, "access.end", None, detail).await;
    read.and(result)?;
    Ok(model::EndedAccess {
        sessions,
        tokens: ids.len() as u64,
        robot_tokens,
    })
}

/// Lets another account of the identity provider have the name.
pub async fn release(s: AppState, caller: Caller, person: String) -> Result<(), ApiError> {
    detached(async move {
        let result = release_inner(&s, &caller, &person).await;
        refused(&s, &caller, "access.release", Some(&person), result).await
    })
    .await
}

async fn release_inner(s: &AppState, caller: &Caller, person: &str) -> Result<(), ApiError> {
    caller.require(TOKENS_ADMIN)?;
    caller.require(CLUSTERS_ADMIN)?;
    let lock = ownership_lock(s).await?;
    let all = s.clusters.live_list().await?;
    if all.iter().any(|vc| vc.spec.owner.person() == Some(person)) {
        return Err(error(
            ErrorCode::ClustersOwned,
            "this person still owns clusters, and the next one with the name would get them; give them to another owner or delete them first",
        ));
    }
    if !s
        .db
        .people()
        .await
        .map_err(store_error)?
        .iter()
        .any(|n| n == person)
    {
        return Err(not_found("person"));
    }
    s.audit
        .record(caller, "access.release", None, json!({"owner": person}))
        .await
        .map_err(|_| unavailable("the audit log"))?;
    s.db.release_name(person).await.map_err(store_error)?;
    let _ = lock.commit().await;
    Ok(())
}
