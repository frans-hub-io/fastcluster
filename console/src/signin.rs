//! `/auth/callback`, in place of the one of the platform, which keeps no refresh token and no `sub`. Everything else of a
//! sign-in stays with the platform.

use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use axum::Router;
use axum::extract::{Query, State};
use axum::http::{Extensions, HeaderMap, HeaderValue, StatusCode, header};
use axum::response::{IntoResponse, Response};
use axum::routing::get;
use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use franshub_access::{AuditEvent, AuditStore};
use franshub_http::ClientAddr;
use franshub_oidc::session::PendingLogin;
use franshub_oidc::{CALLBACK_PATH, Oidc, OidcRuntime, cookie_value};
use serde::Deserialize;
use serde_json::json;

use crate::app::AppState;
use crate::identity::{self, SignedIn};
use crate::model::{RefusedSignIn, bounded};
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
    /// What the person gets to see, and the audit log too, when no binding fits.
    arrived: Option<Box<RefusedSignIn>>,
}

const MAX_GROUPS: usize = 50;
/// A browser keeps no cookie above 4096 bytes, and this one is base64.
const MAX_GROUP_BYTES: usize = 2000;

fn arrived(name: &str, groups: &[String]) -> RefusedSignIn {
    let mut size = 0;
    let shown = groups.iter().take(MAX_GROUPS).map(|g| bounded(g, 200));
    RefusedSignIn {
        name: bounded(name, 253),
        groups: shown
            .take_while(|g| {
                size += serde_json::to_string(g).map_or(usize::MAX / 2, |t| t.len());
                size <= MAX_GROUP_BYTES
            })
            .collect(),
        group_count: groups.len(),
    }
}

/// Only the browser that was refused has this cookie, and nothing trusts it: the page shows it back to that browser.
fn refused_cookie_name(oidc: &Oidc) -> String {
    let prefix = if oidc.settings.insecure_cookie {
        ""
    } else {
        "__Host-"
    };
    format!("{prefix}{}_refused", oidc.settings.cookie_name)
}

/// More groups than a sign-in brings. The number comes back from the browser.
const MOST_GROUPS: usize = 10_000;
const REFUSED_FOR: Duration = Duration::from_secs(600);

fn refused_cookie(oidc: &Oidc, arrived: Option<&RefusedSignIn>) -> String {
    let name = refused_cookie_name(oidc);
    match arrived.and_then(|a| serde_json::to_vec(a).ok()) {
        Some(json) => oidc.cookie(&name, &URL_SAFE_NO_PAD.encode(json), REFUSED_FOR),
        None => oidc.cookie(&name, "", Duration::ZERO),
    }
}

pub fn refused(s: &AppState, headers: &HeaderMap) -> Option<RefusedSignIn> {
    let oidc = &s.oidc.as_ref()?.oidc;
    let value = cookie_value(headers, &refused_cookie_name(oidc))?;
    let read: RefusedSignIn = serde_json::from_slice(&URL_SAFE_NO_PAD.decode(value).ok()?).ok()?;
    let shown = arrived(&read.name, &read.groups);
    Some(RefusedSignIn {
        group_count: read.group_count.clamp(shown.groups.len(), MOST_GROUPS),
        ..shown
    })
}

impl Failed {
    fn quiet(code: &'static str) -> Self {
        Self {
            code,
            result: code,
            audit: None,
            arrived: None,
        }
    }

    fn token(reason: impl Into<String>) -> Self {
        Self {
            code: "failed",
            result: "token_error",
            audit: Some((None, reason.into())),
            arrived: None,
        }
    }

    fn person(code: &'static str, result: &'static str, name: &str, reason: &str) -> Self {
        Self {
            code,
            result,
            audit: Some((Some(name.into()), reason.into())),
            arrived: None,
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
    let pending = rt.take_login(headers, state).await;
    let pending = pending.map_err(|e| unavailable("reading a pending login", e))?;
    pending.ok_or_else(|| {
        tracing::warn!(target: "audit", "sign-in callback rejected: unknown, used or expired state, or another browser");
        Failed::quiet("invalid_state")
    })
}

/// The new session and where the browser goes.
async fn sign_in(
    s: &AppState,
    rt: &OidcRuntime,
    provider: &Provider,
    client: ClientAddr,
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
            arrived: None,
        });
    }
    let code = q.code.filter(|c| !c.is_empty() && c.len() <= 4096);
    let code = code.ok_or_else(|| Failed::quiet("invalid_state"))?;
    let turn = rt.oidc.exchange_turn(client).await.ok_or_else(|| {
        tracing::warn!("too many sign-ins at once: one ended without a token request");
        Failed::quiet("unavailable")
    })?;
    let tokens = provider.exchange(&code, &pending.verifier).await;
    drop(turn);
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
        Failed {
            arrived: Some(Box::new(arrived(&name, &groups))),
            ..Failed::person("no_access", "no_binding", &name, reason)
        }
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
        let reason = "the user name belongs to another account";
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
    extensions: Extensions,
    headers: HeaderMap,
    Query(q): Query<Callback>,
) -> Response {
    let (Some(rt), Some(provider)) = (&s.oidc, &s.provider) else {
        return franshub_http::ApiError::not_found("route").into_response();
    };
    let oidc = &rt.oidc;
    let no_login = oidc.cookie(&oidc.login_cookie_name(), "", Duration::ZERO);
    let done = sign_in(&s, rt, provider, ClientAddr::of(&extensions), &headers, q).await;
    let result = done.as_ref().map_or_else(|f| f.result, |_| "success");
    metrics::counter!("oidc_logins_total", "result" => result).increment(1);
    match done {
        Ok((session, to)) => {
            let ttl = oidc.settings.session_ttl;
            let cookie = oidc.cookie(&oidc.session_cookie_name(), &session, ttl);
            redirect(&to, &[cookie, no_login, refused_cookie(oidc, None)])
        }
        Err(f) => {
            let audit = f
                .audit
                .filter(|(name, _)| name.is_some() || rt.audits_unknown_failure());
            if let Some((name, reason)) = audit {
                let name = name.as_deref().unwrap_or("unknown");
                let mut detail = json!({"reason": reason});
                if let Some(arrived) = &f.arrived {
                    detail["groups"] = json!(arrived.groups);
                    detail["groupCount"] = json!(arrived.group_count);
                }
                let event = AuditEvent::anonymous(name, Some("user"), "auth.login_failed", detail);
                let _ = s.audit.append(&event).await;
            }
            let to = format!("{}?loginError={}", oidc.settings.return_prefix, f.code);
            redirect(&to, &[no_login, refused_cookie(oidc, f.arrived.as_deref())])
        }
    }
}

pub fn router(state: &AppState) -> Router<AppState> {
    let platform = state.platform.oidc_router::<()>();
    if state.provider.is_none() {
        // Without the two also the sign-out is off, unless there are local accounts.
        return state.platform.oidc_router();
    }
    Router::new()
        .route(CALLBACK_PATH, get(callback))
        .route_service("/auth/login", platform.clone())
        .route_service("/auth/logout", platform)
}
