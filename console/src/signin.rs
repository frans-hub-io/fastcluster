//! `/auth/callback`, in place of the one of the platform, which keeps no refresh token and no `sub`. Everything else of a
//! sign-in stays with the platform.

use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use axum::Router;
use axum::extract::{Query, State};
use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
use axum::response::{IntoResponse, Response};
use axum::routing::get;
use franshub_access::{AuditEvent, AuditStore};
use franshub_oidc::session::{PendingLogin, digest};
use franshub_oidc::{CALLBACK_PATH, OidcRuntime, cookie_value};
use serde::Deserialize;
use serde_json::json;

use crate::app::AppState;
use crate::identity::{self, SignedIn};
use crate::provider::{Failure, Provider};

#[derive(Deserialize)]
struct Callback {
    code: Option<String>,
    state: Option<String>,
    error: Option<String>,
}

/// Why a sign-in ended: the code for the page, the result for the metric, and what goes into the audit log.
struct Failed {
    code: &'static str,
    result: &'static str,
    audit: Option<(Option<String>, String)>,
}

impl Failed {
    fn quiet(code: &'static str) -> Self {
        Self {
            code,
            result: code,
            audit: None,
        }
    }

    fn token(reason: impl Into<String>) -> Self {
        Self {
            code: "failed",
            result: "token_error",
            audit: Some((None, reason.into())),
        }
    }

    fn person(code: &'static str, result: &'static str, name: &str, reason: &str) -> Self {
        Self {
            code,
            result,
            audit: Some((Some(name.into()), reason.into())),
        }
    }
}

fn unavailable(what: &str, e: impl std::fmt::Display) -> Failed {
    metrics::counter!("store_errors_total", "store" => "sessions").increment(1);
    tracing::error!(error = %e, "{what} failed");
    Failed::quiet("unavailable")
}

fn redirect(location: &str, cookies: &[String]) -> Response {
    let mut r = StatusCode::FOUND.into_response();
    let headers = r.headers_mut();
    if let Ok(v) = HeaderValue::from_str(location) {
        headers.insert(header::LOCATION, v);
    }
    headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    for c in cookies {
        if let Ok(v) = HeaderValue::from_str(c) {
            headers.append(header::SET_COOKIE, v);
        }
    }
    r
}

async fn pending(
    rt: &OidcRuntime,
    headers: &HeaderMap,
    state: Option<&str>,
) -> Result<PendingLogin, Failed> {
    let pending = match state {
        Some(state) => rt.sessions().take_login(state).await,
        None => Ok(None),
    };
    let pending = pending.map_err(|e| unavailable("reading a pending login", e))?;
    pending
        .filter(|p| {
            cookie_value(headers, &rt.oidc.login_cookie_name())
                .is_some_and(|b| digest(b) == p.browser)
        })
        .ok_or_else(|| {
            tracing::warn!(target: "audit", "sign-in callback rejected: unknown, used or expired state, or another browser");
            Failed::quiet("invalid_state")
        })
}

/// The new session and where the browser goes.
async fn sign_in(
    s: &AppState,
    rt: &OidcRuntime,
    provider: &Provider,
    headers: &HeaderMap,
    q: Callback,
) -> Result<(String, String), Failed> {
    let pending = pending(rt, headers, q.state.as_deref()).await?;
    if let Some(e) = q.error {
        let plain = |c: &char| c.is_ascii_alphanumeric() || *c == '_';
        let code: String = e.chars().filter(plain).take(64).collect();
        return Err(Failed {
            code: "idp_error",
            result: "idp_error",
            audit: Some((None, format!("identity provider error {code}"))),
        });
    }
    let code = q.code.filter(|c| !c.is_empty() && c.len() <= 4096);
    let code = code.ok_or_else(|| Failed::quiet("invalid_state"))?;
    let tokens = provider.exchange(&code, &pending.verifier).await;
    let tokens = tokens.map_err(|e| {
        match e {
            Failure::Refused(code) => tracing::warn!(%code, "code exchange refused"),
            Failure::Unavailable(e) => tracing::warn!(error = %e, "code exchange failed"),
        }
        Failed::token("code exchange failed")
    })?;
    let id_token = tokens.id.clone();
    let id_token = id_token.ok_or_else(|| Failed::token("no ID token"))?;
    let client = &provider.settings().client_id;
    let claims = provider
        .oidc
        .validate(&id_token, client, Some(&pending.nonce), true)
        .await
        .map_err(|e| {
            tracing::warn!(error = %e, "ID token rejected");
            Failed::token(format!("ID token rejected: {e}"))
        })?;
    let subject = identity::subject(&claims).ok_or_else(|| Failed::token("no sub claim"))?;
    let (name, groups) = identity::read(provider, &claims, &tokens, subject)
        .await
        .map_err(|e| {
            tracing::warn!(error = %e, "userinfo request failed");
            Failed::token("userinfo request failed")
        })?;
    let issuer = &provider.settings().issuer;
    let known = s.db.person_by_subject(issuer, subject).await;
    let known = known.map_err(|e| unavailable("reading a person", e))?;
    // The rights hang on the first name of a person; a later one could belong to somebody else tomorrow.
    let name = known.map(|p| p.name).or(name).ok_or_else(|| {
        let claim = &provider.settings().username_claim;
        Failed::token(format!("no {claim} claim"))
    })?;
    let principal = rt.policy().user_principal(&name, &groups).ok_or_else(|| {
        let reason = "no binding for the user or its groups";
        Failed::person("no_access", "no_binding", &name, reason)
    })?;
    if tokens.refresh.is_none() {
        static TOLD: AtomicBool = AtomicBool::new(false);
        if !TOLD.swap(true, Ordering::Relaxed) {
            tracing::warn!(
                "the identity provider gives no refresh token: sessions and personal tokens end one hour after each sign-in; see offline_access in docs/console.md"
            );
        }
    }
    let who = SignedIn {
        issuer,
        subject,
        name: &name,
        groups: &groups,
    };
    let taken = || {
        let reason = "the user name belongs to another account of the identity provider";
        Failed::person("name_taken", "name_taken", &name, reason)
    };
    let known = s.db.known(&who).await;
    let known = known.map_err(|e| unavailable("storing a person", e))?;
    let (person, first) = known.ok_or_else(taken)?;
    if first {
        identity::note_account(s, &who, "browser").await;
    }
    let person = s.db.sign_in(person.id, &groups, tokens.refresh.as_ref());
    let person = person.await;
    let person = person.map_err(|e| unavailable("storing a person", e))?;
    let person = person.ok_or_else(taken)?;
    let session = rt
        .sessions()
        .create(&person.name, groups.clone(), Some(id_token))
        .await
        .map_err(|e| unavailable("storing a session", e))?;
    if let Err(e) = s.db.bind_session(&session, person.id).await {
        let _ = rt.sessions().delete(&session).await;
        return Err(unavailable("storing a session", e));
    }
    let detail = json!({"groups": groups, "sub": subject});
    let event = AuditEvent::new(&principal, "auth.login", None, detail);
    let _ = s.audit.append(&event).await;
    Ok((session, pending.return_to))
}

async fn callback(
    State(s): State<AppState>,
    headers: HeaderMap,
    Query(q): Query<Callback>,
) -> Response {
    let (Some(rt), Some(provider)) = (&s.oidc, &s.provider) else {
        return franshub_http::ApiError::not_found("route").into_response();
    };
    let oidc = &rt.oidc;
    let no_login = oidc.cookie(&oidc.login_cookie_name(), "", Duration::ZERO);
    let done = sign_in(&s, rt, provider, &headers, q).await;
    let result = done.as_ref().map_or_else(|f| f.result, |_| "success");
    metrics::counter!("oidc_logins_total", "result" => result).increment(1);
    match done {
        Ok((session, to)) => {
            let ttl = oidc.settings.session_ttl;
            let cookie = oidc.cookie(&oidc.session_cookie_name(), &session, ttl);
            redirect(&to, &[cookie, no_login])
        }
        Err(f) => {
            if let Some((name, reason)) = f.audit {
                let name = name.as_deref().unwrap_or("unknown");
                let detail = json!({"reason": reason});
                let event = AuditEvent::anonymous(name, Some("user"), "auth.login_failed", detail);
                let _ = s.audit.append(&event).await;
            }
            let to = format!("{}?loginError={}", oidc.settings.return_prefix, f.code);
            redirect(&to, &[no_login])
        }
    }
}

pub fn router(state: &AppState) -> Router<AppState> {
    let platform = state.platform.oidc_router::<()>();
    if state.provider.is_none() {
        return state.platform.oidc_router();
    }
    Router::new()
        .route(CALLBACK_PATH, get(callback))
        .route_service("/auth/login", platform.clone())
        .route_service("/auth/logout", platform)
}
