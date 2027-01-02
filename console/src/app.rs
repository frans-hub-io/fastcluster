use std::collections::BTreeSet;
use std::future::Future;
use std::sync::Arc;
use std::time::Duration;

use anyhow::Context;
use axum::Router;
use axum::extract::State;
use axum::http::StatusCode;
use axum::middleware;
use axum::routing::get;
use chrono::Utc;
use franshub_access::{AccessPolicy, AuditStore};
use franshub_auth::{Platform, PlatformSettings, StaticTokens};
use franshub_http::{
    ApiError, SecurityHeaders, ServeOptions, TlsFiles, body_limit, request_timeout,
    security_headers,
};
use franshub_oidc::{Oidc, OidcConfig, OidcRuntime, OidcSettings, SessionSettings, WebSessions};
use franshub_store_pg::PgPlatformStore;
use tokio::net::TcpListener;
use tokio::sync::Semaphore;
use tokio_util::sync::CancellationToken;

use crate::access::{catalog, check_bindings, known_teams};
use crate::audit::Audit;
use crate::cluster::Clusters;
use crate::config::Config;
use crate::credential::Issuer;
use crate::db::Db;
use crate::error::{ErrorCode, error};
use crate::guard::{self, Buckets};
use crate::local::{self, FirstAdministrator, Local};
use crate::notices::{self, Webhook};
use crate::provider::Provider;
use crate::{api, lease, mcp, names, signin, tokens, ui, usage};

/// The base of the cookie names.
const COOKIE: &str = "fastcluster";
const MAX_BODY: usize = 64 * 1024;
const LOGINS_PER_WINDOW: u32 = 30;
const LOGIN_WINDOW_SECONDS: f64 = 600.0;
/// Codes that a person looks at in the same time. Each sign-in of a program takes two.
const LOGIN_CODES_PER_WINDOW: u32 = 20;
/// Questions of programs that wait for a person, for each address.
const LOGIN_POLLS_PER_SECOND: u32 = 10;
/// Credential checks at a time for all addresses that failed too often.
const SUSPECT_CHECKS: usize = 4;
/// New credentials of one principal for one cluster, on each replica.
const CREDENTIALS_PER_MINUTE: u32 = 30;
/// How long a console that stops waits for its last messages.
const MESSAGES_END: Duration = Duration::from_secs(12);
const MAINTAIN_EVERY: Duration = Duration::from_secs(3600);

#[derive(Clone)]
pub struct AppState {
    pub cfg: Arc<Config>,
    pub platform: Arc<Platform>,
    pub clusters: Clusters,
    pub db: Db,
    pub audit: Arc<Audit>,
    pub oidc: Option<Arc<OidcRuntime>>,
    pub provider: Option<Arc<Provider>>,
    /// Set when people can sign in with a local account.
    pub local: Option<Arc<Local>>,
    pub issuer: Arc<Issuer>,
    pub webhook: Option<Arc<Webhook>>,
    pub credentials: Arc<Buckets>,
    pub hosts: Arc<Vec<String>>,
    pub failures: Arc<Buckets>,
    pub failure_audit: Arc<Buckets>,
    pub logins: Arc<Buckets>,
    pub login_starts: Arc<Buckets>,
    pub login_polls: Arc<Buckets>,
    pub login_guesses: Arc<Buckets>,
    pub suspects: Arc<Semaphore>,
    pub teams: Arc<BTreeSet<String>>,
    pub create_lock: Arc<tokio::sync::Mutex<()>>,
    pub stop: CancellationToken,
}

impl AppState {
    pub async fn ready(&self) -> bool {
        self.clusters.ready() && self.db.ping().await && !self.stop.is_cancelled()
    }
}

pub struct Inputs {
    pub policy: Arc<AccessPolicy>,
    pub static_tokens: StaticTokens,
    pub oidc: Option<OidcConfig>,
    pub first_administrator: Option<FirstAdministrator>,
    pub webhook: Option<Webhook>,
}

pub fn inputs(cfg: &Config, env: &dyn Fn(&str) -> Option<String>) -> anyhow::Result<Inputs> {
    let policy = AccessPolicy::load(Arc::new(catalog()?), &cfg.access.file)?;
    cfg.validate_teams(&known_teams(&policy))?;
    let static_tokens = match &cfg.access.static_tokens_file {
        Some(f) => StaticTokens::from_file(f, &policy)?,
        None => StaticTokens::none(),
    };
    check_bindings(&policy, &static_tokens)?;
    let oidc = match OidcConfig::from_env(crate::config::ENV_PREFIX, env)? {
        None => None,
        Some(mut c) => {
            if c.redirect_url.is_empty() {
                c.redirect_url = format!("{}{}", cfg.origin(), franshub_oidc::CALLBACK_PATH);
            }
            c.cookie_name.get_or_insert_with(|| COOKIE.into());
            OidcSettings::new(c.clone())?;
            Some(c)
        }
    };
    if static_tokens.is_empty() && oidc.is_none() && cfg.sign_in.local.is_none() {
        anyhow::bail!("configure local accounts, OIDC sign-in or a static tokens file");
    }
    let first = cfg.sign_in.local.as_ref();
    let first = first.and_then(|l| l.first_administrator.as_ref());
    let first_administrator = first
        .map(|f| FirstAdministrator::read(&f.name, &f.password_file))
        .transpose()?;
    Ok(Inputs {
        policy: Arc::new(policy),
        static_tokens,
        oidc,
        first_administrator,
        webhook: match &cfg.notifications.webhook {
            Some(w) => Some(Webhook::new(w)?),
            None => None,
        },
    })
}

fn allowed_hosts(cfg: &Config) -> Vec<String> {
    let mut hosts = cfg.server.allowed_hosts.clone();
    let u = &cfg.server.public_url;
    if let Some(h) = u.host_str() {
        match u.port() {
            Some(p) => hosts.push(format!("{h}:{p}")),
            None => {
                let default = u.port_or_known_default().unwrap_or(443);
                hosts.push(h.to_string());
                hosts.push(format!("{h}:{default}"));
            }
        }
    }
    hosts
}

fn client_secret(c: &OidcConfig) -> anyhow::Result<crate::model::Sensitive> {
    let text = match (&c.client_secret, &c.client_secret_file) {
        (Some(s), _) => s.clone(),
        (None, Some(f)) => {
            std::fs::read_to_string(f).with_context(|| format!("reading {}", f.display()))?
        }
        (None, None) => String::new(),
    };
    Ok(crate::model::Sensitive::new(text.trim().to_string()))
}

pub async fn build(
    cfg: Config,
    inputs: Inputs,
    client: kube::Client,
    database_url: &crate::model::Sensitive,
    stop: CancellationToken,
) -> anyhow::Result<AppState> {
    let db = Db::connect(database_url)
        .await
        .context("connecting to PostgreSQL")?;
    let store = Arc::new(PgPlatformStore::new(db.pool().clone()));
    let audit = Arc::new(Audit::new(store.clone()));
    let policy = inputs.policy;
    let teams = Arc::new(known_teams(&policy));
    let mut provider = None;
    let oidc = match inputs.oidc {
        None => None,
        Some(c) => {
            let secret = client_secret(&c)?;
            let client = Oidc::new(OidcSettings::new(c)?)?;
            provider = Some(Arc::new(Provider::new(client.clone(), secret)?));
            let rt = Arc::new(
                OidcRuntime::new(client, store.clone(), policy.clone())
                    .with_audit(audit.clone())
                    .with_allowed_origins(cfg.allowed_origins()),
            );
            rt.start().await?;
            Some(rt)
        }
    };
    let local = match cfg.sign_in.local {
        Some(_) => Some(Arc::new(Local::new()?)),
        None => None,
    };
    if let (Some(local), Some(first)) = (&local, &inputs.first_administrator) {
        local::first_administrator(&db, &audit, local, first)
            .await
            .context("creating the first local administrator")?;
    }
    let mut builder = Platform::builder(policy.clone())
        .static_tokens(inputs.static_tokens)
        .managed_tokens(store.clone(), tokens::PREFIX)
        .audit(audit.clone())
        .settings(PlatformSettings {
            token_max_days: cfg.tokens.max_days,
            allowed_origins: cfg.allowed_origins(),
            ..PlatformSettings::default()
        });
    if let Some(rt) = &oidc {
        builder = builder.oidc(rt.clone());
    } else if local.is_some() {
        let mut settings = SessionSettings::new(COOKIE)?;
        settings.insecure_cookie = cfg.server.public_url.scheme() == "http";
        let web = WebSessions::new(store, policy, settings)
            .with_audit(audit.clone())
            .with_allowed_origins(cfg.allowed_origins());
        let web = Arc::new(web);
        web.start();
        builder = builder.sessions(web);
    }
    let platform = Arc::new(builder.build()?);
    let per_minute = cfg.server.auth_failures_per_minute.max(1);
    let in_window = |n: u32| Arc::new(Buckets::new(f64::from(n) / LOGIN_WINDOW_SECONDS, n));
    let state = AppState {
        hosts: Arc::new(allowed_hosts(&cfg)),
        failures: Arc::new(Buckets::new(f64::from(per_minute) / 60.0, per_minute)),
        failure_audit: Arc::new(Buckets::new(2.0, 100)),
        logins: in_window(LOGINS_PER_WINDOW),
        login_starts: in_window(LOGINS_PER_WINDOW),
        login_polls: Arc::new(Buckets::new(
            f64::from(LOGIN_POLLS_PER_SECOND),
            LOGIN_POLLS_PER_SECOND * 10,
        )),
        login_guesses: in_window(LOGIN_CODES_PER_WINDOW),
        suspects: Arc::new(Semaphore::new(SUSPECT_CHECKS)),
        teams,
        create_lock: Arc::default(),
        clusters: Clusters::start(client, stop.clone()),
        cfg: Arc::new(cfg),
        platform,
        db,
        audit,
        oidc,
        provider,
        local,
        issuer: Arc::default(),
        webhook: inputs.webhook.map(Arc::new),
        credentials: Arc::new(Buckets::new(
            f64::from(CREDENTIALS_PER_MINUTE) / 60.0,
            CREDENTIALS_PER_MINUTE,
        )),
        stop,
    };
    tokio::spawn(maintain(state.clone()));
    tokio::spawn(usage::watch(state.clone()));
    tokio::spawn(lease::keep(state.clone()));
    tokio::spawn(names::run(state.clone()));
    Ok(state)
}

async fn maintain(s: AppState) {
    let mut tick = tokio::time::interval(MAINTAIN_EVERY);
    loop {
        tokio::select! {
            _ = s.stop.cancelled() => return,
            _ = tick.tick() => {}
        }
        s.platform.maintain().await;
        if let Err(e) = crate::identity::end_robot_tokens(&s).await {
            tracing::warn!(error = %e, "ending the tokens of robots failed");
        }
        if let Err(e) = s.db.purge_grants().await {
            tracing::warn!(error = %e, "purging token grants failed");
        }
        if let Err(e) = s.db.purge_people().await {
            tracing::warn!(error = %e, "purging refresh tokens failed");
        }
        if let Err(e) = s.db.purge_logins().await {
            tracing::warn!(error = %e, "purging sign-ins of programs failed");
        }
        let cutoff = Utc::now() - chrono::Duration::days(i64::from(s.cfg.audit.retention_days));
        if let Err(e) = s.audit.purge_older_than(cutoff).await {
            tracing::warn!(error = %e, "purging old audit events failed");
        }
    }
}

async fn route_not_found() -> ApiError {
    ApiError::not_found("route")
}

async fn method_not_allowed() -> ApiError {
    error(ErrorCode::MethodNotAllowed, "method not allowed")
}

pub fn router(state: AppState) -> Router {
    let headers = Arc::new(SecurityHeaders {
        hsts: (state.cfg.server.public_url.scheme() == "https")
            .then(|| Duration::from_secs(365 * 24 * 3600)),
        ..SecurityHeaders::default()
    });
    let permits = Arc::new(Semaphore::new(state.cfg.server.max_concurrent_requests));
    let timeout = Duration::from_secs(state.cfg.server.request_timeout_seconds);
    let routes = api::router()
        .method_not_allowed_fallback(method_not_allowed)
        .merge(mcp::router(&state))
        .merge(signin::router(&state))
        .merge(ui::router::<AppState>())
        .fallback(route_not_found)
        .with_state(state.clone())
        .layer(body_limit(MAX_BODY))
        .layer(middleware::from_fn_with_state(headers, security_headers))
        .layer(middleware::from_fn(franshub_observe::http_metrics));
    Router::new()
        .fallback_service(routes)
        .layer(middleware::from_fn_with_state(
            state.clone(),
            guard::login_limit,
        ))
        .layer(middleware::from_fn_with_state(state.clone(), guard::hosts))
        .layer(middleware::from_fn_with_state(timeout, request_timeout))
        .layer(middleware::from_fn_with_state(permits, guard::concurrency))
        .layer(middleware::from_fn_with_state(state, guard::client_addr))
        .layer(middleware::from_fn(franshub_observe::request_id))
}

async fn ready(State(s): State<AppState>) -> (StatusCode, &'static str) {
    if s.ready().await {
        (StatusCode::OK, "ready")
    } else {
        (StatusCode::SERVICE_UNAVAILABLE, "not ready")
    }
}

pub fn ops_router(state: AppState, metrics: Option<Router>) -> Router {
    let r = Router::new()
        .route("/healthz", get(|| async { "ok" }))
        .route("/readyz", get(ready))
        .with_state(state);
    match metrics {
        Some(m) => r.merge(m),
        None => r,
    }
}

pub async fn serve(
    state: AppState,
    metrics: Option<Router>,
    shutdown: impl Future<Output = ()> + Send,
) -> anyhow::Result<()> {
    let cfg = state.cfg.clone();
    let tls = match &cfg.server.tls {
        Some(t) => Some(franshub_http::server_config(&TlsFiles {
            cert_file: t.cert_file.clone(),
            key_file: t.key_file.clone(),
            client_ca_file: None,
            client_auth_required: false,
        })?),
        None => None,
    };
    let main = TcpListener::bind(cfg.server.listen)
        .await
        .with_context(|| format!("server.listen: {}", cfg.server.listen))?;
    let ops = TcpListener::bind(cfg.server.ops_listen)
        .await
        .with_context(|| format!("server.opsListen: {}", cfg.server.ops_listen))?;
    let stop_ops = CancellationToken::new();
    let ops_task = tokio::spawn(franshub_http::serve(
        ops,
        ops_router(state.clone(), metrics),
        None,
        stop_ops.clone().cancelled_owned(),
        ServeOptions::default(),
    ));
    let messages = tokio::spawn(notices::run(state.clone()));
    let stop = state.stop.clone();
    tracing::info!(listen = %cfg.server.listen, ops = %cfg.server.ops_listen, version = crate::VERSION, "the console is serving");
    let signal = async move {
        shutdown.await;
        stop.cancel();
    };
    franshub_http::serve(main, router(state), tls, signal, ServeOptions::default()).await;
    // A message that is on its way is not sent again by another replica.
    let _ = tokio::time::timeout(MESSAGES_END, messages).await;
    stop_ops.cancel();
    let _ = ops_task.await;
    Ok(())
}
