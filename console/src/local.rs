//! Accounts with a password that the console keeps by itself. They are an issuer of their own in `console_people`, next to
//! the identity provider. A name belongs to one account of either kind, because clusters are owned by name.

use std::net::IpAddr;
use std::path::Path;

use anyhow::Context;
use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
use axum::response::{IntoResponse, Response};
use chrono::Utc;
use franshub_access::{AuditEvent, AuditStore};
use franshub_auth::AuthMethod;
use franshub_http::ApiError;
use franshub_local::{Account, Attempts, Busy, Hasher, password};
use franshub_oidc::WebSessions;
use franshub_store_pg::accounts;
use serde_json::{Value, json};
use sqlx::{Postgres, Transaction};
use uuid::Uuid;

use crate::access::{CLUSTERS_ADMIN, Caller, TOKENS_ADMIN, owner_name_supported};
use crate::app::AppState;
use crate::audit::Audit;
use crate::db::Db;
use crate::error::{ErrorCode, error, not_found, unavailable};
use crate::guard::{client_key, too_many};
use crate::identity::{self, end_sessions, lock_local};
use crate::model::{self, Sensitive};
use crate::people::revoke_tokens;
use crate::service::{detached, refused};
use crate::tokens::store_error;

/// The issuer of local accounts. One of an identity provider is always a URL.
pub const ISSUER: &str = "local";
/// The group of the first administrator. It counts only for local accounts: from an identity provider it is ignored.
pub const ADMINISTRATORS: &str = "fastcluster-local-administrators";
/// Each hash takes 19 MiB, which the memory limit in the chart includes.
const HASHES_AT_ONCE: usize = 2;
const MAX_WAITING: usize = 32;
const MAX_GROUPS: usize = 50;
const MAX_GROUP_CHARS: usize = 200;

pub const SCHEMA: &[&str] = &[
    // The first administrator is made once, and not again after somebody has deleted the account.
    "create table if not exists console_first_administrator (made boolean primary key default true check (made), at timestamptz not null default now())",
];

pub struct Local {
    hasher: Hasher,
    attempts: Attempts,
}

impl Local {
    pub fn new() -> anyhow::Result<Self> {
        Ok(Self {
            hasher: Hasher::new(HASHES_AT_ONCE, MAX_WAITING)?,
            attempts: Attempts::default(),
        })
    }

    async fn hash(&self, password: &str) -> Result<String, ApiError> {
        self.hasher.hash(password).await.map_err(not_hashed)
    }
}

/// The account that the chart makes. Its password comes from a file and is a one-time password.
pub struct FirstAdministrator {
    pub name: String,
    pub password: Sensitive,
}

impl FirstAdministrator {
    pub fn read(name: &str, file: &Path) -> anyhow::Result<Self> {
        if !owner_name_supported(name) {
            anyhow::bail!("signIn.local.firstAdministrator.name: {NAME_RULE}");
        }
        let text =
            std::fs::read_to_string(file).with_context(|| format!("reading {}", file.display()))?;
        let text = text.trim();
        password::check(name, text)
            .with_context(|| format!("the first password in {}", file.display()))?;
        Ok(Self {
            name: name.into(),
            password: Sensitive::new(text.into()),
        })
    }
}

const NAME_RULE: &str =
    "a name has 1 to 253 letters, digits or . _ % + @ - and starts with a letter or a digit";

fn busy(_: Busy) -> ApiError {
    error(ErrorCode::Busy, "too many sign-ins at once; try again")
}

fn not_hashed(e: anyhow::Error) -> ApiError {
    match e.downcast::<Busy>() {
        Ok(e) => busy(e),
        Err(e) => {
            tracing::error!(error = %e, "hashing a password failed");
            ApiError::internal()
        }
    }
}

/// The one answer to every failed attempt.
fn wrong() -> ApiError {
    error(
        ErrorCode::WrongPassword,
        "the name or the password is wrong, or the account is disabled",
    )
}

fn off() -> ApiError {
    error(ErrorCode::NotFound, "local accounts are not configured")
}

fn local(s: &AppState) -> Result<&Local, ApiError> {
    s.local.as_deref().ok_or_else(off)
}

fn web(s: &AppState) -> Result<&WebSessions, ApiError> {
    s.platform.sessions().map(|w| w.as_ref()).ok_or_else(off)
}

/// Every change of accounts and every new account of either kind comes after the other.
async fn change(s: &AppState) -> Result<Transaction<'static, Postgres>, ApiError> {
    s.db.names_lock().await.map_err(store_error)
}

async fn find(tx: &mut Transaction<'static, Postgres>, name: &str) -> Result<Account, ApiError> {
    let found = accounts::by_name(&mut **tx, name).await;
    found
        .map_err(store_error)?
        .ok_or_else(|| not_found("local account"))
}

fn administrator(s: &AppState, name: &str, groups: &[String]) -> bool {
    let held = s.platform.policy().user_principal(name, groups);
    held.is_some_and(|p| {
        [TOKENS_ADMIN, CLUSTERS_ADMIN]
            .iter()
            .all(|x| p.allowed(&s.platform.permission(x), None))
    })
}

/// Without an identity provider somebody must be left who can manage the accounts. `after` has the groups of the account
/// when it stays enabled.
pub async fn keep_an_administrator(
    s: &AppState,
    tx: &mut Transaction<'static, Postgres>,
    account: &Account,
    after: Option<&[String]>,
) -> Result<(), ApiError> {
    let can = |a: &Account| !a.disabled && administrator(s, &a.name, &a.groups);
    if s.oidc.is_some()
        || s.local.is_none()
        || !can(account)
        || after.is_some_and(|groups| administrator(s, &account.name, groups))
    {
        return Ok(());
    }
    let all = accounts::list(&mut **tx).await.map_err(store_error)?;
    match all.iter().any(|a| a.id != account.id && can(a)) {
        true => Ok(()),
        false => Err(error(
            ErrorCode::LastAdministrator,
            "this is the last local administrator who can sign in; make another one first",
        )),
    }
}

/// Nobody gives somebody else rights that they do not have themselves, neither with groups nor with a password that they
/// get to see.
fn may_give(s: &AppState, caller: &Caller, name: &str, groups: &[String]) -> Result<(), ApiError> {
    let Some(given) = s.platform.policy().user_principal(name, groups) else {
        return Ok(());
    };
    let held = &caller.principal;
    let catalog = s.platform.policy().catalog();
    let covered = catalog.permissions().all(|i| {
        let p = &i.permission;
        let global = !given.allowed(p, None) || held.allowed(p, None);
        global
            && s.teams
                .iter()
                .map(|t| Some(t.as_str()))
                .all(|team| !given.allowed(p, team) || held.allowed(p, team))
    });
    match covered {
        true => Ok(()),
        false => Err(error(
            ErrorCode::Forbidden,
            "this account has or would get permissions that you do not have",
        )),
    }
}

fn manages(caller: &Caller) -> Result<(), ApiError> {
    caller.require(TOKENS_ADMIN)?;
    caller.require(CLUSTERS_ADMIN)
}

fn checked_groups(groups: Vec<String>) -> Result<Vec<String>, ApiError> {
    let good = |g: &String| {
        !g.is_empty()
            && g.trim() == g
            && g.chars().count() <= MAX_GROUP_CHARS
            && !g.chars().any(char::is_control)
    };
    if groups.len() > MAX_GROUPS || !groups.iter().all(good) {
        return Err(error(
            ErrorCode::BadRequest,
            format!("groups: at most {MAX_GROUPS}, each of 1 to {MAX_GROUP_CHARS} characters"),
        ));
    }
    let mut groups = groups;
    groups.sort();
    groups.dedup();
    Ok(groups)
}

/// Nobody gets access without a record.
async fn record(
    s: &AppState,
    caller: &Caller,
    action: &str,
    detail: Value,
) -> Result<(), ApiError> {
    let done = s.audit.record(caller, action, None, detail).await;
    done.map_err(|_| unavailable("the audit log"))
}

async fn commit(tx: Transaction<'static, Postgres>) -> Result<(), ApiError> {
    tx.commit().await.map_err(store_error)
}

/// Stores the account with its name in both tables. False when the name belongs to somebody, in any case of letters.
async fn insert(tx: &mut Transaction<'static, Postgres>, account: &Account) -> sqlx::Result<bool> {
    let taken: bool = sqlx::query_scalar(
        "select exists (select 1 from console_people where lower(name) = lower($1))",
    )
    .bind(&account.name)
    .fetch_one(&mut **tx)
    .await?;
    if taken || !accounts::insert(&mut **tx, account).await? {
        return Ok(false);
    }
    sqlx::query("insert into console_people (id, issuer, subject, name, groups) values ($1, $2, $3, $4, $5)")
        .bind(Uuid::now_v7())
        .bind(ISSUER)
        .bind(account.id.to_string())
        .bind(&account.name)
        .bind(&account.groups)
        .execute(&mut **tx)
        .await?;
    Ok(true)
}

fn new_account(name: &str, hash: String, groups: Vec<String>) -> Account {
    Account {
        id: Uuid::new_v4(),
        name: name.into(),
        password_hash: hash,
        groups,
        must_change: true,
        disabled: false,
        created_at: Utc::now(),
        last_sign_in_at: None,
    }
}

/// Makes the account of the first administrator, once for the database.
pub async fn first_administrator(
    db: &Db,
    audit: &Audit,
    local: &Local,
    first: &FirstAdministrator,
) -> anyhow::Result<()> {
    let mut tx = db.names_lock().await?;
    let made: bool =
        sqlx::query_scalar("select exists (select 1 from console_first_administrator)")
            .fetch_one(&mut *tx)
            .await?;
    if made {
        return Ok(());
    }
    let hash = local.hasher.hash(first.password.expose()).await?;
    let groups = vec![ADMINISTRATORS.to_string()];
    if !insert(&mut tx, &new_account(&first.name, hash, groups)).await? {
        tracing::error!(
            name = %first.name,
            "the first local administrator is not created, because the name belongs to another account; set another name"
        );
        return Ok(());
    }
    sqlx::query("insert into console_first_administrator default values")
        .execute(&mut *tx)
        .await?;
    system_event(audit, "account.create", &first.name).await?;
    tx.commit().await?;
    Ok(())
}

async fn system_event(audit: &Audit, action: &str, name: &str) -> anyhow::Result<()> {
    let detail = json!({"owner": name});
    let event = AuditEvent::anonymous("fastcluster-console", Some("system"), action, detail);
    audit.append(&event).await.map(|_| ())
}

/// A new one-time password for whoever can run a command in the container, when no administrator can sign in.
pub async fn reset_by_operator(db: &Db, audit: &Audit, name: &str) -> anyhow::Result<String> {
    let password = password::one_time();
    let hash = Local::new()?.hasher.hash(&password).await?;
    let mut tx = db.names_lock().await?;
    let account = accounts::by_name(&mut *tx, name).await?;
    let account = account.context("there is no local account with this name")?;
    lock_local(&mut tx, account.id).await?;
    end_sessions(&mut tx, name).await?;
    accounts::set_password(&mut *tx, account.id, &hash, true).await?;
    system_event(audit, "account.reset_password", name).await?;
    tx.commit().await?;
    Ok(password)
}

async fn failed(s: &AppState, client: IpAddr, account: Option<&Account>, reason: &str) {
    metrics::counter!("local_logins_total", "result" => "failed").increment(1);
    if s.failure_audit.take("password").is_err() {
        return;
    }
    // A name that no account has can be a password in the wrong field, so it is not written down.
    let name = account.map_or("unknown", |a| a.name.as_str());
    let detail = json!({"reason": reason, "local": true, "clientAddress": client.to_string()});
    let event = AuditEvent::anonymous(name, Some("user"), "auth.login_failed", detail);
    let _ = s.audit.append(&event).await;
}

/// The account with this password. Every failure costs the same time and gets the same answer.
async fn verify(
    s: &AppState,
    client: IpAddr,
    name: &str,
    password: &str,
) -> Result<(Account, bool), ApiError> {
    let local = local(s)?;
    let key = client_key(client);
    // Counted before the check, so that attempts at the same time do not pass the limit together.
    s.failures.take(&key).map_err(too_many)?;
    local.attempts.admit(name, &key).await.map_err(busy)?;
    let account = match owner_name_supported(name) {
        true => accounts::by_name(s.db.pool(), name).await,
        false => Ok(None),
    };
    let account = account.map_err(store_error)?;
    let hash = account.as_ref().map(|a| a.password_hash.as_str());
    let checked = local.hasher.check(password, hash).await;
    let checked = checked.map_err(not_hashed)?;
    match account {
        Some(a) if checked.ok && !a.disabled => {
            s.failures.give_back(&key);
            local.attempts.succeeded(name);
            Ok((a, checked.outdated))
        }
        account => {
            let reason = match checked.ok {
                true => "the account is disabled",
                false => "wrong name or password",
            };
            failed(s, client, account.as_ref(), reason).await;
            Err(wrong())
        }
    }
}

/// The hash of a password that the person has chosen.
async fn chosen(s: &AppState, name: &str, old: &str, new: &str) -> Result<String, ApiError> {
    let weak = |why: String| error(ErrorCode::WeakPassword, why);
    password::check(name, new).map_err(|e| weak(e.to_string()))?;
    if new == old {
        return Err(weak(
            "the new password is the old one; choose another".into(),
        ));
    }
    local(s)?.hash(new).await
}

/// Records a sign-in. `None` when the account got another password or was disabled since it was read.
async fn enter(
    s: &AppState,
    account: &Account,
    new_hash: Option<&str>,
    ends_others: bool,
) -> sqlx::Result<Option<(Uuid, i64)>> {
    let mut tx = s.db.pool().begin().await?;
    let Some(person) = lock_local(&mut tx, account.id).await? else {
        return Ok(None);
    };
    if !accounts::signed_in(&mut *tx, account.id, &account.password_hash).await? {
        return Ok(None);
    }
    if let Some(hash) = new_hash {
        accounts::set_password(&mut *tx, account.id, hash, false).await?;
    }
    if ends_others {
        end_sessions(&mut tx, &account.name).await?;
    }
    let epoch: i64 = sqlx::query_scalar("select epoch from console_people where id = $1")
        .bind(person)
        .fetch_one(&mut *tx)
        .await?;
    tx.commit().await?;
    Ok(Some((person, epoch)))
}

/// Ends the sessions of a person with a local account.
async fn put_out(
    tx: &mut Transaction<'static, Postgres>,
    account: &Account,
) -> Result<u64, ApiError> {
    let locked = lock_local(tx, account.id).await;
    locked.map_err(store_error)?;
    end_sessions(tx, &account.name).await.map_err(store_error)
}

/// Opens a session for an account whose password was just checked. Everything that ended its access meanwhile wins.
async fn open_session(
    s: &AppState,
    account: &Account,
    new_hash: Option<&str>,
    ends_others: bool,
) -> Result<String, ApiError> {
    let entered = enter(s, account, new_hash, ends_others).await;
    let (person, epoch) = entered.map_err(store_error)?.ok_or_else(wrong)?;
    let sessions = web(s)?.sessions();
    let failed = |e: anyhow::Error| {
        metrics::counter!("store_errors_total", "store" => "sessions").increment(1);
        tracing::error!(error = %e, "storing a session failed");
        unavailable("authentication")
    };
    let groups = account.groups.clone();
    let session = sessions.create(&account.name, groups, None).await;
    let session = session.map_err(failed)?;
    match s.db.bind_session_at(&session, person, epoch).await {
        Ok(true) => Ok(session),
        done => {
            let _ = sessions.delete(&session).await;
            done.map_err(|e| failed(e.into()))?;
            Err(wrong())
        }
    }
}

fn with_session(s: &AppState, session: &str) -> Result<Response, ApiError> {
    let mut r = StatusCode::NO_CONTENT.into_response();
    let cookie = HeaderValue::from_str(&web(s)?.session_cookie(session));
    let cookie = cookie.map_err(|_| ApiError::internal())?;
    r.headers_mut().insert(header::SET_COOKIE, cookie);
    r.headers_mut()
        .insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    Ok(r)
}

/// Signs a person in. With a one-time password the new one comes in the same request, so nobody has a session before.
pub async fn sign_in(
    s: AppState,
    client: IpAddr,
    headers: &HeaderMap,
    request: Result<model::SignIn, ApiError>,
) -> Result<Response, ApiError> {
    local(&s)?;
    web(&s)?.same_site(headers)?;
    let request = request?;
    detached(async move {
        let model::SignIn {
            name,
            password,
            new_password,
        } = request;
        let (account, outdated) = verify(&s, client, &name, &password).await?;
        let principal = match identity::principal(&s, &name, &account.groups) {
            Ok(p) => p,
            Err(e) => {
                let reason = "no binding for the user or its groups";
                failed(&s, client, Some(&account), reason).await;
                return Err(e);
            }
        };
        let changes = account.must_change;
        let hash = match (changes, new_password) {
            (true, Some(new)) => Some(chosen(&s, &name, &password, &new).await?),
            (true, None) => {
                return Err(error(
                    ErrorCode::PasswordChangeRequired,
                    "this is a one-time password; choose your own",
                ));
            }
            (false, Some(_)) => {
                return Err(error(
                    ErrorCode::BadRequest,
                    "newPassword is only for a one-time password; sign in first and change it then",
                ));
            }
            (false, None) if outdated => Some(local(&s)?.hash(&password).await?),
            (false, None) => None,
        };
        let session = open_session(&s, &account, hash.as_deref(), changes).await?;
        metrics::counter!("local_logins_total", "result" => "success").increment(1);
        let detail = json!({
            "groups": account.groups,
            "local": true,
            "passwordChanged": changes,
            "clientAddress": client.to_string(),
        });
        let event = AuditEvent::new(&principal, "auth.login", None, detail);
        let _ = s.audit.append(&event).await;
        with_session(&s, &session)
    })
    .await
}

/// Changes the own password. Every session of the person ends, and this browser gets a new one.
pub async fn change_password(
    s: AppState,
    caller: Caller,
    request: Result<model::ChangePassword, ApiError>,
) -> Result<Response, ApiError> {
    detached(async move {
        let result = change_password_inner(&s, &caller, request).await;
        refused(&s, &caller, "account.change_password", None, result).await
    })
    .await
}

async fn change_password_inner(
    s: &AppState,
    caller: &Caller,
    request: Result<model::ChangePassword, ApiError>,
) -> Result<Response, ApiError> {
    let name = caller
        .person
        .as_deref()
        .filter(|_| caller.local && caller.method == AuthMethod::Session);
    let name = name.ok_or_else(|| {
        error(
            ErrorCode::SignInRequired,
            "only a person with a local account changes a password, in a browser session",
        )
    })?;
    let model::ChangePassword {
        password,
        new_password,
    } = request?;
    let (account, _) = verify(s, caller.client, name, &password).await?;
    let hash = chosen(s, name, &password, &new_password).await?;
    let session = open_session(s, &account, Some(&hash), true).await?;
    let _ = s
        .audit
        .record(caller, "account.change_password", None, json!({}))
        .await;
    with_session(s, &session)
}

pub async fn create(
    s: AppState,
    caller: Caller,
    request: Result<model::CreatePerson, ApiError>,
) -> Result<model::OneTimePassword, ApiError> {
    detached(async move {
        let name = request.as_ref().ok().map(|r| r.name.clone());
        let result = create_inner(&s, &caller, request).await;
        refused(&s, &caller, "account.create", name.as_deref(), result).await
    })
    .await
}

async fn create_inner(
    s: &AppState,
    caller: &Caller,
    request: Result<model::CreatePerson, ApiError>,
) -> Result<model::OneTimePassword, ApiError> {
    manages(caller)?;
    let local = local(s)?;
    let model::CreatePerson { name, groups } = request?;
    if !owner_name_supported(&name) {
        return Err(error(ErrorCode::BadRequest, NAME_RULE));
    }
    let groups = checked_groups(groups)?;
    may_give(s, caller, &name, &groups)?;
    let password = password::one_time();
    let hash = local.hash(&password).await?;
    let mut tx = change(s).await?;
    let account = new_account(&name, hash, groups);
    if !insert(&mut tx, &account).await.map_err(store_error)? {
        return Err(error(
            ErrorCode::NameTaken,
            "this name belongs to another account, a local one or one of the identity provider",
        ));
    }
    let detail = json!({"owner": name, "groups": account.groups});
    record(s, caller, "account.create", detail).await?;
    commit(tx).await?;
    Ok(model::OneTimePassword {
        name,
        password: Sensitive::new(password),
    })
}

pub async fn reset_password(
    s: AppState,
    caller: Caller,
    name: String,
) -> Result<model::OneTimePassword, ApiError> {
    detached(async move {
        let result = reset_inner(&s, &caller, &name).await;
        refused(&s, &caller, "account.reset_password", Some(&name), result).await
    })
    .await
}

async fn reset_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
) -> Result<model::OneTimePassword, ApiError> {
    manages(caller)?;
    let local = local(s)?;
    let password = password::one_time();
    let hash = local.hash(&password).await?;
    let mut tx = change(s).await?;
    let account = find(&mut tx, name).await?;
    may_give(s, caller, name, &account.groups)?;
    let sessions = put_out(&mut tx, &account).await?;
    let done = accounts::set_password(&mut *tx, account.id, &hash, true).await;
    done.map_err(store_error)?;
    let detail = json!({"owner": name, "sessions": sessions});
    record(s, caller, "account.reset_password", detail).await?;
    commit(tx).await?;
    Ok(model::OneTimePassword {
        name: name.into(),
        password: Sensitive::new(password),
    })
}

pub async fn set_groups(
    s: AppState,
    caller: Caller,
    name: String,
    request: Result<model::ChangeGroups, ApiError>,
) -> Result<(), ApiError> {
    detached(async move {
        let result = set_groups_inner(&s, &caller, &name, request).await;
        refused(&s, &caller, "account.groups", Some(&name), result).await
    })
    .await
}

async fn set_groups_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
    request: Result<model::ChangeGroups, ApiError>,
) -> Result<(), ApiError> {
    manages(caller)?;
    local(s)?;
    let groups = checked_groups(request?.groups)?;
    may_give(s, caller, name, &groups)?;
    let mut tx = change(s).await?;
    let account = find(&mut tx, name).await?;
    may_give(s, caller, name, &account.groups)?;
    keep_an_administrator(s, &mut tx, &account, Some(&groups)).await?;
    let person = lock_local(&mut tx, account.id).await;
    if let Some(person) = person.map_err(store_error)? {
        let done = identity::set_groups(&mut tx, person, &groups).await;
        done.map_err(store_error)?;
    }
    let done = accounts::set_groups(&mut *tx, account.id, &groups).await;
    done.map_err(store_error)?;
    let detail = json!({"owner": name, "groups": groups, "before": account.groups});
    record(s, caller, "account.groups", detail).await?;
    commit(tx).await
}

pub async fn enable(s: AppState, caller: Caller, name: String) -> Result<(), ApiError> {
    detached(async move {
        let result = enable_inner(&s, &caller, &name).await;
        refused(&s, &caller, "account.enable", Some(&name), result).await
    })
    .await
}

async fn enable_inner(s: &AppState, caller: &Caller, name: &str) -> Result<(), ApiError> {
    manages(caller)?;
    local(s)?;
    let mut tx = change(s).await?;
    let account = find(&mut tx, name).await?;
    may_give(s, caller, name, &account.groups)?;
    let done = accounts::set_disabled(&mut *tx, account.id, false).await;
    done.map_err(store_error)?;
    record(s, caller, "account.enable", json!({"owner": name})).await?;
    commit(tx).await
}

/// Disables an account. Its sessions end and its tokens are revoked, with those that the person made for robots.
pub async fn disable(
    s: AppState,
    caller: Caller,
    name: String,
) -> Result<model::EndedAccess, ApiError> {
    detached(async move {
        let result = disable_inner(&s, &caller, &name).await;
        refused(&s, &caller, "account.disable", Some(&name), result).await
    })
    .await
}

async fn disable_inner(
    s: &AppState,
    caller: &Caller,
    name: &str,
) -> Result<model::EndedAccess, ApiError> {
    manages(caller)?;
    local(s)?;
    let mut tx = change(s).await?;
    let account = find(&mut tx, name).await?;
    keep_an_administrator(s, &mut tx, &account, None).await?;
    let sessions = put_out(&mut tx, &account).await?;
    let done = accounts::set_disabled(&mut *tx, account.id, true).await;
    done.map_err(store_error)?;
    commit(tx).await?;
    // The person is out from here on, whatever happens to the rest.
    revoke_tokens(s, caller, "account.disable", name, sessions).await
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_first_password_has_to_be_a_good_one() {
        let file = std::env::temp_dir().join(Uuid::now_v7().to_string());
        let read = |name: &str, text: &str| {
            std::fs::write(&file, text).unwrap();
            FirstAdministrator::read(name, &file)
        };
        let first = read("admin", "three quiet boats\n").unwrap();
        assert_eq!(first.password.expose(), "three quiet boats");
        for (name, text) in [
            ("admin", "short"),
            ("admin", ""),
            ("-admin", "three quiet boats"),
            ("", "three quiet boats"),
        ] {
            let e = read(name, text).map(|_| ()).unwrap_err();
            let e = format!("{e:#}");
            assert!(text.is_empty() || !e.contains(text), "{e}");
        }
        std::fs::remove_file(&file).unwrap();
        assert!(FirstAdministrator::read("admin", &file).is_err());
    }
}
