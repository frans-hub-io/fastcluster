//! Accounts with a password that the console keeps by itself. They are an issuer of their own in `console_people`, next to
//! the identity provider. A name belongs to one account of either kind, because clusters are owned by name.

use std::collections::HashMap;
use std::net::IpAddr;
use std::path::Path;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use anyhow::Context;
use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
use axum::response::{IntoResponse, Response};
use chrono::{DateTime, TimeDelta, Utc};
use franshub_access::{AuditEvent, AuditStore, PermSet};
use franshub_auth::AuthMethod;
use franshub_http::ApiError;
use franshub_local::{Account, Attempt, Busy, Counter, Device, Hasher, password};
use franshub_oidc::WebSessions;
use franshub_store_pg::{accounts, ladders};
use serde_json::{Value, json};
use sqlx::{Postgres, Transaction};
use tokio::sync::Semaphore;
use uuid::Uuid;

use crate::access::{
    CLUSTERS_ADMIN, Caller, TEAMS_LEAD, TOKENS_ADMIN, owner_name_supported, team_permissions,
};
use crate::app::AppState;
use crate::audit::Audit;
use crate::db::Db;
use crate::error::{ErrorCode, error, forbidden_permission, not_found, unavailable};
use crate::guard::{client_key, too_many};
use crate::identity::{self, end_sessions, lock_local};
use crate::model::{self, Sensitive};
use crate::people::{bound_groups, revoke_tokens};
use crate::service::{detached, refused};
use crate::tokens::store_error;

/// The issuer of local accounts. One of an identity provider is always a URL.
pub const ISSUER: &str = "local";
/// The group of the first administrator. It counts only for local accounts: from an identity provider it is ignored.
pub const ADMINISTRATORS: &str = "fastcluster-local-administrators";
/// Each hash takes 19 MiB, which the memory limit in the chart includes.
const HASHES_AT_ONCE: usize = 2;
const MAX_WAITING: usize = 32;
/// Sign-ins that are checked or wait for it: of browsers that have signed in to the account before, and as many of others.
const MAX_SIGN_INS: usize = MAX_WAITING / 2;
/// The cookie of a browser that has signed in to an account.
const KNOWN: &str = "known";
const MAX_GROUPS: usize = 50;
const ONE_TIME_DAYS: i64 = 7;

pub const SCHEMA: &[&str] = &[
    // The first administrator is made once, and not again after somebody has deleted the account.
    "create table if not exists console_first_administrator (made boolean primary key default true check (made), at timestamptz not null default now())",
];

pub struct Local {
    hasher: Hasher,
    known: Semaphore,
    strangers: Semaphore,
    proxy_noted: AtomicBool,
}

impl Local {
    pub fn new() -> anyhow::Result<Self> {
        Ok(Self {
            hasher: Hasher::new(HASHES_AT_ONCE, MAX_WAITING)?,
            known: Semaphore::new(MAX_SIGN_INS),
            strangers: Semaphore::new(MAX_SIGN_INS),
            proxy_noted: AtomicBool::new(false),
        })
    }

    /// Says once that a proxy stands before the console which the configuration does not name.
    pub fn note_unnamed_proxy(&self, peer: IpAddr) {
        if !self.proxy_noted.swap(true, Ordering::Relaxed) {
            tracing::warn!(
                peer = %peer,
                "a request has the headers of a proxy, but server.trustedProxies does not name its address; if this is your gateway, name it, so that the limits for sign-ins count each client alone"
            );
        }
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
        "The name or the password is wrong, or sign-in is blocked for now. If this goes on, ask your team lead or administrator.",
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

/// Starts a change of an account: the caller as they are now, and the account.
async fn change_of(
    s: &AppState,
    caller: &Caller,
    name: &str,
) -> Result<(Transaction<'static, Postgres>, Caller, Account), ApiError> {
    let mut tx = change(s).await?;
    let now = caller_now(s, &mut tx, caller).await?;
    let account = find(&mut tx, name).await?;
    Ok((tx, now, account))
}

fn one_time_end() -> DateTime<Utc> {
    Utc::now() + TimeDelta::days(ONE_TIME_DAYS)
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
    let now = Utc::now();
    let can =
        |a: &Account| !a.disabled && !a.password_ended(now) && administrator(s, &a.name, &a.groups);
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

fn within(given: &PermSet, held: &PermSet) -> bool {
    given.iter().all(|p| held.contains(p))
}

/// Nobody gives somebody else rights that they do not have themselves, or takes such an account away. A global permission
/// is no membership of a team, as everywhere in the console. Only somebody with every permission gives all of them.
pub fn may_give(
    s: &AppState,
    caller: &Caller,
    name: &str,
    groups: &[String],
) -> Result<(), ApiError> {
    let policy = s.platform.policy();
    let Some(given) = policy.user_principal(name, groups) else {
        return Ok(());
    };
    let (given, held) = (&given.perms, &caller.principal.perms);
    let mut all = policy.catalog().permissions();
    let everything = all.all(|i| held.global().contains(&i.permission));
    let none = PermSet::new();
    let covered = everything
        || within(given.global(), held.global())
            && within(given.all_scopes(), held.all_scopes())
            && team_permissions(&s.teams, given)
                .iter()
                .all(|(team, perms)| within(perms, caller.teams.get(team).unwrap_or(&none)));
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

/// An administrator as they are now. Call it under the names lock: no account changes until that ends, so somebody who was
/// disabled, signed out or lost rights while the request waited changes nothing any more.
pub async fn caller_now(
    s: &AppState,
    tx: &mut Transaction<'static, Postgres>,
    caller: &Caller,
) -> Result<Caller, ApiError> {
    let caller = present(s, tx, caller).await?;
    manages(&caller)?;
    Ok(caller)
}

async fn present(
    s: &AppState,
    tx: &mut Transaction<'static, Postgres>,
    caller: &Caller,
) -> Result<Caller, ApiError> {
    let mut caller = caller.clone();
    if let Some(id) = caller.person_id {
        let person = identity::present(tx, id).await.map_err(store_error)?;
        let person = person
            .filter(|p| p.epoch == caller.epoch)
            .ok_or_else(ApiError::unauthorized)?;
        let principal = identity::principal(s, &person.name, &person.groups)?;
        caller.teams = team_permissions(&s.teams, &principal.perms);
        caller.principal = principal;
    }
    Ok(caller)
}

/// Only groups that a binding names. Any other one would give its access on the day when a binding names it.
fn checked_groups(s: &AppState, groups: Vec<String>) -> Result<Vec<String>, ApiError> {
    let bad = |why: String| Err(error(ErrorCode::BadRequest, why));
    if groups.len() > MAX_GROUPS {
        return bad(format!("groups: at most {MAX_GROUPS}"));
    }
    let bound = bound_groups(s);
    if !groups.iter().all(|g| bound.contains(g)) {
        return bad("groups: every one has to be a group that an access binding names".into());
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

fn new_account(
    name: &str,
    hash: String,
    groups: Vec<String>,
    until: Option<DateTime<Utc>>,
) -> Account {
    Account {
        id: Uuid::new_v4(),
        name: name.into(),
        password_hash: hash,
        groups,
        must_change: true,
        one_time_until: until,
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
    // The installation may wait for its administrator.
    let account = new_account(&first.name, hash, groups, None);
    if !insert(&mut tx, &account).await? {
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

/// Unblocks the sign-in for whoever can run a command in the container. The password stays.
pub async fn unlock_by_operator(db: &Db, audit: &Audit, name: &str) -> anyhow::Result<()> {
    let mut tx = db.names_lock().await?;
    let account = accounts::by_name(&mut *tx, name).await?;
    let account = account.context("there is no local account with this name")?;
    ladders::unlock(&mut *tx, account.id).await?;
    system_event(audit, "account.unlock", name).await?;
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
    accounts::forget_devices(&mut tx, account.id).await?;
    ladders::unlock(&mut *tx, account.id).await?;
    accounts::set_password(&mut *tx, account.id, &hash, true, Some(one_time_end())).await?;
    system_event(audit, "account.reset_password", name).await?;
    tx.commit().await?;
    Ok(password)
}

/// Records a failed attempt, and the lock that it caused. The answer does not wait for that, because there is more or less to
/// write for different names.
fn failed(
    s: &AppState,
    client: IpAddr,
    account: Option<&Account>,
    reason: &'static str,
    lock: Option<(u8, bool)>,
) {
    metrics::counter!("local_logins_total", "result" => "failed").increment(1);
    let (s, account) = (s.clone(), account.map(|a| (a.id, a.name.clone())));
    tokio::spawn(async move {
        let client = client.to_string();
        // A name that no account has can be a password in the wrong field, so it is not written down.
        let name = account.as_ref().map_or("unknown", |(_, name)| name);
        // Each account has records of its own, so attempts with other names do not hide those.
        let key = account.as_ref();
        let key = key.map_or("password".into(), |(id, _)| format!("account {id}"));
        if s.failure_audit.take(&key).is_ok() {
            let detail = json!({"reason": reason, "local": true, "clientAddress": client});
            let event = AuditEvent::anonymous(name, Some("user"), "auth.login_failed", detail);
            let _ = s.audit.append(&event).await;
        }
        if let (Some((step, known)), Some(_)) = (lock, &account) {
            tracing::warn!(person = %name, step, "failed attempts have blocked a sign-in");
            let detail = json!({"owner": name, "step": step, "knownBrowser": known, "clientAddress": client});
            let event = AuditEvent::anonymous(name, Some("user"), "account.lock", detail);
            let _ = s.audit.append(&event).await;
        }
    });
}

/// The account with this password. Every failure costs the same time and gets the same answer, also the right password of an
/// account whose sign-in is blocked. `session`: an open session of the person changes the password.
///
/// Failed attempts block the sign-in in steps, for each browser that has signed in to the account before alone, and for
/// all others together.
async fn verify(
    s: &AppState,
    client: IpAddr,
    name: &str,
    password: &str,
    device: Option<&Device>,
    session: bool,
) -> Result<(Account, bool), ApiError> {
    let local = local(s)?;
    let client_key = client_key(client);
    let supported = owner_name_supported(name);
    // The cookie gives nothing else: the password is checked as always.
    let device = match device.filter(|_| supported) {
        Some(d) => {
            let known = accounts::knows_device(s.db.pool(), name, d).await;
            known.map_err(store_error)?.then_some(d)
        }
        None => None,
    };
    let known = device.is_some() || session;
    if !known {
        // Counted before the check, so that attempts at the same time do not pass the limit together.
        s.failures.take(&client_key).map_err(too_many)?;
    }
    let places = if known {
        &local.known
    } else {
        &local.strangers
    };
    let _place = places.try_acquire().map_err(|_| {
        if !known {
            s.failures.give_back(&client_key);
        }
        busy(Busy)
    })?;
    let account = match supported {
        true => accounts::by_name(s.db.pool(), name).await,
        false => Ok(None),
    };
    let account = account.map_err(store_error)?;
    let counter = match (&account, device) {
        (None, _) => Counter::Nobody(name),
        (Some(a), Some(d)) => Counter::Browser(a.id, d),
        (Some(a), None) if session => Counter::Sessions(a.id),
        (Some(a), None) => Counter::Everybody(a.id),
    };
    let attempt = ladders::attempt(s.db.pool(), &counter, &client.to_string()).await;
    let attempt = attempt.map_err(store_error)?;
    let hash = account.as_ref().map(|a| a.password_hash.as_str());
    let checked = local.hasher.check(password, hash).await;
    let checked = checked.map_err(not_hashed)?;
    let now = Utc::now();
    let reason = match (&account, attempt) {
        (_, Attempt::Blocked) => "the sign-in is blocked",
        (Some(a), _) if checked.ok && a.disabled => "the account is disabled",
        (Some(a), _) if checked.ok && a.password_ended(now) => {
            "the time of the one-time password is over"
        }
        (Some(a), _) if checked.ok => {
            let cleared = ladders::succeeded(s.db.pool(), &counter).await;
            cleared.map_err(store_error)?;
            if !known {
                s.failures.give_back(&client_key);
            }
            return Ok((a.clone(), checked.outdated));
        }
        _ => "wrong name or password",
    };
    let lock = match attempt {
        Attempt::Counts(Some(step)) => Some((step, known)),
        _ => None,
    };
    failed(s, client, account.as_ref(), reason, lock);
    Err(wrong())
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
    device: &Device,
) -> sqlx::Result<Option<(Uuid, i64)>> {
    let mut tx = s.db.pool().begin().await?;
    let Some(person) = lock_local(&mut tx, account.id).await? else {
        return Ok(None);
    };
    if !accounts::signed_in(&mut *tx, account.id, &account.password_hash).await? {
        return Ok(None);
    }
    if let Some(hash) = new_hash {
        accounts::set_password(&mut *tx, account.id, hash, false, None).await?;
    }
    if ends_others {
        end_sessions(&mut tx, &account.name).await?;
        accounts::forget_devices(&mut tx, account.id).await?;
    }
    accounts::remember_device(&mut tx, account.id, device).await?;
    let epoch: i64 = sqlx::query_scalar("select epoch from console_people where id = $1")
        .bind(person)
        .fetch_one(&mut *tx)
        .await?;
    tx.commit().await?;
    Ok(Some((person, epoch)))
}

/// Ends the sessions of a person with a local account, and makes their browsers strangers again.
async fn put_out(
    tx: &mut Transaction<'static, Postgres>,
    account: &Account,
) -> Result<u64, ApiError> {
    let locked = lock_local(tx, account.id).await;
    locked.map_err(store_error)?;
    let forgotten = accounts::forget_devices(tx, account.id).await;
    forgotten.map_err(store_error)?;
    end_sessions(tx, &account.name).await.map_err(store_error)
}

/// Opens a session for an account whose password was just checked. Everything that ended its access meanwhile wins.
async fn open_session(
    s: &AppState,
    account: &Account,
    new_hash: Option<&str>,
    ends_others: bool,
    device: Option<Device>,
) -> Result<(String, Device), ApiError> {
    // A value that this account does not know was perhaps made elsewhere, so the browser gets a new one.
    let device = match device {
        Some(d) => {
            let known = accounts::knows_device(s.db.pool(), &account.name, &d).await;
            known.map_err(store_error)?.then_some(d)
        }
        None => None,
    };
    let device = device.unwrap_or_else(Device::new);
    let entered = enter(s, account, new_hash, ends_others, &device).await;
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
        Ok(true) => Ok((session, device)),
        done => {
            let _ = sessions.delete(&session).await;
            done.map_err(|e| failed(e.into()))?;
            Err(wrong())
        }
    }
}

fn with_session(s: &AppState, (session, device): &(String, Device)) -> Result<Response, ApiError> {
    let mut r = StatusCode::NO_CONTENT.into_response();
    let web = web(s)?;
    let days = Duration::from_secs(accounts::DEVICE_DAYS as u64 * 24 * 3600);
    for cookie in [
        web.session_cookie(session),
        web.further_cookie(KNOWN, device.value(), days),
    ] {
        let cookie = HeaderValue::from_str(&cookie).map_err(|_| ApiError::internal())?;
        r.headers_mut().append(header::SET_COOKIE, cookie);
    }
    r.headers_mut()
        .insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    Ok(r)
}

/// The browser, when it has signed in before. Whether that was to the same account is not known yet.
fn device(s: &AppState, headers: &HeaderMap) -> Result<Option<Device>, ApiError> {
    let value = web(s)?.further_cookie_value(headers, KNOWN);
    Ok(value.and_then(Device::parse))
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
    let device = device(&s, headers)?;
    detached(async move {
        let model::SignIn {
            name,
            password,
            new_password,
        } = request;
        let checked = verify(&s, client, &name, &password, device.as_ref(), false).await;
        let (account, outdated) = checked?;
        let principal = match identity::principal(&s, &name, &account.groups) {
            Ok(p) => p,
            Err(e) => {
                let reason = "no binding for the user or its groups";
                failed(&s, client, Some(&account), reason, None);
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
        let session = open_session(&s, &account, hash.as_deref(), changes, device).await?;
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
    headers: &HeaderMap,
    request: Result<model::ChangePassword, ApiError>,
) -> Result<Response, ApiError> {
    let device = device(&s, headers);
    detached(async move {
        let result = change_password_inner(&s, &caller, device, request).await;
        refused(&s, &caller, "account.change_password", None, result).await
    })
    .await
}

async fn change_password_inner(
    s: &AppState,
    caller: &Caller,
    device: Result<Option<Device>, ApiError>,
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
    let device = device?;
    let checked = verify(s, caller.client, name, &password, device.as_ref(), true).await;
    let (account, _) = checked?;
    let hash = chosen(s, name, &password, &new_password).await?;
    let session = open_session(s, &account, Some(&hash), true, device).await?;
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
    let groups = checked_groups(s, groups)?;
    may_give(s, caller, &name, &groups)?;
    let password = password::one_time();
    let hash = local.hash(&password).await?;
    let mut tx = change(s).await?;
    may_give(s, &caller_now(s, &mut tx, caller).await?, &name, &groups)?;
    let until = one_time_end();
    let account = new_account(&name, hash, groups, Some(until));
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
        valid_until: until,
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
    let (mut tx, now, account) = change_of(s, caller, name).await?;
    may_give(s, &now, name, &account.groups)?;
    let sessions = put_out(&mut tx, &account).await?;
    let until = one_time_end();
    let done = accounts::set_password(&mut *tx, account.id, &hash, true, Some(until)).await;
    done.map_err(store_error)?;
    let unlocked = ladders::unlock(&mut *tx, account.id).await;
    unlocked.map_err(store_error)?;
    let detail = json!({"owner": name, "sessions": sessions});
    record(s, caller, "account.reset_password", detail).await?;
    commit(tx).await?;
    Ok(model::OneTimePassword {
        name: name.into(),
        password: Sensitive::new(password),
        valid_until: until,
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
    let groups = checked_groups(s, request?.groups)?;
    let (mut tx, now, account) = change_of(s, caller, name).await?;
    may_give(s, &now, name, &groups)?;
    may_give(s, &now, name, &account.groups)?;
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
    let (mut tx, now, account) = change_of(s, caller, name).await?;
    may_give(s, &now, name, &account.groups)?;
    let done = accounts::set_disabled(&mut *tx, account.id, false).await;
    done.map_err(store_error)?;
    record(s, caller, "account.enable", json!({"owner": name})).await?;
    commit(tx).await
}

/// Whether the caller leads every team in which the account has rights, and it has no others. So it is never an
/// administrator.
fn leads(s: &AppState, caller: &Caller, account: &Account) -> bool {
    let policy = s.platform.policy();
    policy
        .user_principal(&account.name, &account.groups)
        .is_some_and(|p| {
            let (perms, teams) = (&p.perms, p.perms.scoped());
            perms.global().is_empty()
                && perms.all_scopes().is_empty()
                && !teams.is_empty()
                && teams.keys().all(|t| caller.in_team(TEAMS_LEAD, t))
        })
}

fn administers(caller: &Caller) -> bool {
    caller.has(TOKENS_ADMIN) && caller.has(CLUSTERS_ADMIN)
}

/// Ends the locks that failed attempts caused and clears the counters. Nothing else changes.
pub async fn unlock(s: AppState, caller: Caller, name: String) -> Result<(), ApiError> {
    detached(async move {
        let result = unlock_inner(&s, &caller, &name).await;
        refused(&s, &caller, "account.unlock", Some(&name), result).await
    })
    .await
}

async fn unlock_inner(s: &AppState, caller: &Caller, name: &str) -> Result<(), ApiError> {
    let a_lead = |c: &Caller| c.teams.keys().any(|t| c.in_team(TEAMS_LEAD, t));
    if !administers(caller) && !a_lead(caller) {
        caller.require(TOKENS_ADMIN)?;
    }
    local(s)?;
    let mut tx = change(s).await?;
    let now = present(s, &mut tx, caller).await?;
    let account = find(&mut tx, name).await;
    if administers(&now) {
        may_give(
            s,
            &now,
            name,
            &account.as_ref().map_err(Clone::clone)?.groups,
        )?;
    } else if now.owns(name) {
        return Err(error(
            ErrorCode::Forbidden,
            "somebody else has to unblock your sign-in",
        ));
    } else if !account.as_ref().is_ok_and(|a| leads(s, &now, a)) {
        // The same as for a name that nobody has: a lead does not learn who else has an account.
        account?;
        return Err(not_found("local account"));
    }
    let account = account?;
    let done = ladders::unlock(&mut *tx, account.id).await;
    done.map_err(store_error)?;
    record(s, caller, "account.unlock", json!({"owner": name})).await?;
    commit(tx).await
}

/// The locks that are on, by account.
pub async fn blocks(s: &AppState) -> Result<HashMap<Uuid, Vec<model::SignInBlock>>, ApiError> {
    let mut all: HashMap<Uuid, Vec<model::SignInBlock>> = HashMap::new();
    for b in ladders::blocks(s.db.pool()).await.map_err(store_error)? {
        all.entry(b.account).or_default().push(model::SignInBlock {
            known_browser: b.known,
            step: b.step,
            since: b.since,
            client_address: b.client,
        });
    }
    Ok(all)
}

/// The people of a team whose sign-in is blocked and whom the caller may unblock.
pub async fn blocked_in_team(
    s: &AppState,
    caller: &Caller,
    team: &str,
) -> Result<model::BlockedPeople, ApiError> {
    let administrator = administers(caller);
    if !s.teams.contains(team) || !(administrator || caller.teams.contains_key(team)) {
        return Err(not_found("team"));
    }
    if !administrator && !caller.in_team(TEAMS_LEAD, team) {
        return Err(forbidden_permission(TEAMS_LEAD));
    }
    let mut items = Vec::new();
    if s.local.is_some() {
        let mut blocks = blocks(s).await?;
        for a in accounts::list(s.db.pool()).await.map_err(store_error)? {
            let Some(blocked) = blocks.remove(&a.id) else {
                continue;
            };
            let policy = s.platform.policy();
            let member = policy
                .user_principal(&a.name, &a.groups)
                .is_some_and(|p| team_permissions(&s.teams, &p.perms).contains_key(team));
            let may = match administrator {
                true => may_give(s, caller, &a.name, &a.groups).is_ok(),
                false => !caller.owns(&a.name) && leads(s, caller, &a),
            };
            if member && may {
                items.push(model::BlockedPerson {
                    name: a.name,
                    blocked,
                });
            }
        }
    }
    Ok(model::BlockedPeople { items })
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
    let (mut tx, now, account) = change_of(s, caller, name).await?;
    may_give(s, &now, name, &account.groups)?;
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
