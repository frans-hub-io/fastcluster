use std::collections::BTreeMap;

use chrono::Utc;
use franshub_auth::TokenStatus;
use franshub_http::ApiError;
use serde_json::json;

use crate::access::{CLUSTERS_ADMIN, Caller, TOKENS_ADMIN};
use crate::app::AppState;
use crate::model;
use crate::service::{detached, refused};
use crate::tokens::{self, store_error};

/// Everybody who has a live session, an active token or a cluster.
pub async fn list(s: &AppState, caller: &Caller) -> Result<model::PersonList, ApiError> {
    caller.require(TOKENS_ADMIN)?;
    caller.require(CLUSTERS_ADMIN)?;
    let mut people: BTreeMap<String, model::Person> = BTreeMap::new();
    for (name, n) in s.db.sessions().await.map_err(store_error)? {
        people.entry(name).or_default().sessions = n.max(0) as u64;
    }
    let now = Utc::now();
    for (grant, token) in tokens::owned(s, None).await? {
        if token.status(now) == TokenStatus::Active {
            people.entry(grant.owner).or_default().tokens += 1;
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

/// Ends the sessions and revokes the tokens of a person. The identity provider decides whether they can sign in again.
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
    let (ids, result) = match tokens::owned(s, Some(person)).await {
        Ok(held) => tokens::revoke_active(s, &held).await,
        Err(e) => (Vec::new(), Err(e)),
    };
    let detail = json!({"owner": person, "sessions": sessions, "tokenIds": ids});
    let _ = s.audit.record(caller, "access.end", None, detail).await;
    result?;
    Ok(model::EndedAccess {
        sessions,
        tokens: ids.len() as u64,
    })
}
