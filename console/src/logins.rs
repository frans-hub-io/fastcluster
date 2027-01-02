//! Sign-in of a program without a browser. The program gets two values: a secret that only it knows, and a code that it
//! shows. A person enters the code in a browser session, and the program exchanges the secret for a token of that person,
//! once. The database has the hashes of both.

use std::net::IpAddr;

use axum::http::{HeaderMap, header};
use chrono::{DateTime, Duration, Utc};
use franshub_auth::AuthMethod;
use franshub_http::ApiError;
use franshub_oidc::session::{digest, looks_like_secret, random_secret};
use ring::rand::{SecureRandom, SystemRandom};
use serde_json::json;
use sqlx::Row;
use uuid::Uuid;

use crate::access::{self, Caller, TOKENS_WRITE};
use crate::app::AppState;
use crate::db::Db;
use crate::error::{ErrorCode, error, unavailable};
use crate::guard::{client_key, site_key, too_many};
use crate::model::{self, Sensitive};
use crate::service::{detached, refused_with};
use crate::tokens::{self, Holder, store_error};

/// How long a code can be confirmed and the token fetched.
const LASTS_SECONDS: u32 = 600;
/// How often the program asks.
const INTERVAL_SECONDS: u32 = 3;
const TOKEN_HOURS: i64 = 12;
const MAX_PENDING: i64 = 10_000;
/// Consonants, so that a code is no word and has no letter that looks like a digit.
const LETTERS: &[u8; 20] = b"BCDFGHJKLMNPQRSTVWXZ";
const CODE_LETTERS: usize = 8;

pub const SCHEMA: &[&str] = &[
    "create table if not exists console_logins (id uuid primary key, secret text not null unique, code text not null unique, client text, address text not null, created_at timestamptz not null default now(), expires_at timestamptz not null, person_id uuid references console_people (id) on delete cascade, epoch bigint, refused boolean not null default false)",
];

/// What the program said and where it is.
struct Started {
    id: Uuid,
    client: Option<String>,
    address: String,
    created_at: DateTime<Utc>,
    expires_at: DateTime<Utc>,
}

fn started(r: &sqlx::postgres::PgRow) -> sqlx::Result<Started> {
    Ok(Started {
        id: r.try_get("id")?,
        client: r.try_get("client")?,
        address: r.try_get("address")?,
        created_at: r.try_get("created_at")?,
        expires_at: r.try_get("expires_at")?,
    })
}

enum State {
    Pending,
    Refused,
    Confirmed(Confirmed),
}

/// The person who confirmed a sign-in, with their epoch at that moment.
struct Confirmed {
    id: Uuid,
    person: Uuid,
    epoch: i64,
    client: Option<String>,
}

impl Db {
    pub async fn purge_logins(&self) -> sqlx::Result<()> {
        sqlx::query("delete from console_logins where expires_at <= now()")
            .execute(self.pool())
            .await?;
        Ok(())
    }

    /// False when another sign-in has the code at the moment.
    async fn insert_login(
        &self,
        secret: &str,
        code: &str,
        client: Option<&str>,
        address: IpAddr,
    ) -> sqlx::Result<bool> {
        let done = sqlx::query("insert into console_logins (id, secret, code, client, address, expires_at) values ($1, $2, $3, $4, $5, now() + make_interval(secs => $6)) on conflict do nothing")
            .bind(Uuid::now_v7())
            .bind(digest(secret))
            .bind(digest(code))
            .bind(client)
            .bind(address.to_canonical().to_string())
            .bind(f64::from(LASTS_SECONDS))
            .execute(self.pool())
            .await?;
        Ok(done.rows_affected() == 1)
    }

    async fn pending_logins(&self) -> sqlx::Result<i64> {
        sqlx::query_scalar("select count(*) from console_logins")
            .fetch_one(self.pool())
            .await
    }

    async fn login_by_code(&self, code: &str) -> sqlx::Result<Option<Started>> {
        let row = sqlx::query("select id, client, address, created_at, expires_at from console_logins where code = $1 and person_id is null and not refused and expires_at > now()")
        .bind(digest(code))
        .fetch_optional(self.pool())
        .await?;
        row.as_ref().map(started).transpose()
    }

    /// Decides once: afterwards the code finds nothing.
    async fn decide_login(&self, code: &str, by: Option<(Uuid, i64)>) -> sqlx::Result<bool> {
        let done = sqlx::query("update console_logins set person_id = $2, epoch = $3, refused = $2 is null where code = $1 and person_id is null and not refused and expires_at > now()")
            .bind(digest(code))
            .bind(by.map(|(person, _)| person))
            .bind(by.map(|(_, epoch)| epoch))
            .execute(self.pool())
            .await?;
        Ok(done.rows_affected() == 1)
    }

    async fn login_state(&self, secret: &str) -> sqlx::Result<Option<State>> {
        let row = sqlx::query("select id, person_id, epoch, client, refused from console_logins where secret = $1 and expires_at > now()")
            .bind(digest(secret))
            .fetch_optional(self.pool())
            .await?;
        row.map(|r| {
            Ok(match r.try_get("person_id")? {
                _ if r.try_get("refused")? => State::Refused,
                None => State::Pending,
                Some(person) => State::Confirmed(Confirmed {
                    id: r.try_get("id")?,
                    person,
                    epoch: r.try_get("epoch")?,
                    client: r.try_get("client")?,
                }),
            })
        })
        .transpose()
    }

    /// Takes a confirmed sign-in away. True for one request only.
    async fn take_login(&self, id: Uuid) -> sqlx::Result<bool> {
        let done = sqlx::query("delete from console_logins where id = $1 and expires_at > now()")
            .bind(id)
            .execute(self.pool())
            .await?;
        Ok(done.rows_affected() == 1)
    }
}

fn new_code() -> Result<String, ApiError> {
    let random = SystemRandom::new();
    let mut code = String::new();
    while code.len() < CODE_LETTERS {
        let mut bytes = [0; 16];
        random.fill(&mut bytes).map_err(|_| ApiError::internal())?;
        // 240 is a multiple of 20, so every letter is as likely as the others.
        let letters = bytes.iter().filter(|b| **b < 240);
        code.extend(letters.map(|b| char::from(LETTERS[usize::from(b % 20)])));
    }
    code.truncate(CODE_LETTERS);
    Ok(code)
}

/// What a person types: in any case, with or without the dash.
fn normal(code: &str) -> Option<String> {
    let code: String = code
        .chars()
        .filter(|c| !matches!(c, '-' | ' '))
        .map(|c| c.to_ascii_uppercase())
        .take(CODE_LETTERS + 1)
        .collect();
    (code.len() == CODE_LETTERS && code.bytes().all(|b| LETTERS.contains(&b))).then_some(code)
}

fn unknown_code() -> ApiError {
    error(
        ErrorCode::NotFound,
        "no sign-in waits for this code: it has a typing error, is older than ten minutes or was used",
    )
}

/// A program sends no `Origin`. A page of another site must not use up what the address of its visitor may do.
pub fn no_page(headers: &HeaderMap) -> Result<(), ApiError> {
    match headers.contains_key(header::ORIGIN) {
        true => Err(error(ErrorCode::Forbidden, "this is not for a browser")),
        false => Ok(()),
    }
}

/// Starts a sign-in for a program that nobody knows yet.
pub async fn start(
    s: &AppState,
    address: IpAddr,
    request: Result<model::StartLogin, ApiError>,
) -> Result<model::StartedLogin, ApiError> {
    if s.platform.sessions().is_none() {
        return Err(error(
            ErrorCode::SsoDisabled,
            "no sign-in in a browser is configured",
        ));
    }
    s.login_starts.take(&site_key(address)).map_err(too_many)?;
    let client = request?.client;
    let plain = |c: char| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.');
    if client
        .as_ref()
        .is_some_and(|c| c.is_empty() || c.len() > 40 || !c.chars().all(plain))
    {
        return Err(error(
            ErrorCode::BadRequest,
            "client must be 1 to 40 letters, digits or - _ .",
        ));
    }
    s.db.purge_logins().await.map_err(store_error)?;
    if s.db.pending_logins().await.map_err(store_error)? >= MAX_PENDING {
        metrics::counter!("fastcluster_console_logins_full_total").increment(1);
        // The log gets a part of them.
        if s.login_starts.take("full").is_ok() {
            tracing::warn!(
                waiting = MAX_PENDING,
                "a sign-in of a program is refused, because too many wait for a code"
            );
        }
        return Err(error(ErrorCode::Busy, "too many sign-ins wait for a code"));
    }
    let secret = random_secret();
    for _ in 0..3 {
        let code = new_code()?;
        let done =
            s.db.insert_login(&secret, &code, client.as_deref(), address);
        if done.await.map_err(store_error)? {
            let (a, b) = code.split_at(CODE_LETTERS / 2);
            return Ok(model::StartedLogin {
                secret: Sensitive::new(secret),
                user_code: Sensitive::new(format!("{a}-{b}")),
                expires_in_seconds: LASTS_SECONDS,
                interval_seconds: INTERVAL_SECONDS,
            });
        }
    }
    Err(ApiError::internal())
}

/// The token for the secret, once, or `None` while nobody has decided.
pub async fn redeem(
    s: AppState,
    address: IpAddr,
    request: Result<model::RedeemLogin, ApiError>,
) -> Result<Option<model::CreatedToken>, ApiError> {
    detached(async move {
        let key = client_key(address);
        s.login_polls.take(&key).map_err(too_many)?;
        let secret = request?.secret;
        let state = match looks_like_secret(&secret) {
            true => s.db.login_state(&secret).await.map_err(store_error)?,
            false => None,
        };
        let gone = || error(ErrorCode::NotFound, "this sign-in has ended; start again");
        let login = match state {
            Some(State::Pending) => return Ok(None),
            Some(State::Refused) => {
                return Err(error(
                    ErrorCode::LoginRefused,
                    "the sign-in was refused in the browser",
                ));
            }
            Some(State::Confirmed(login)) => login,
            None => {
                s.failures.take(&key).map_err(too_many)?;
                return Err(gone());
            }
        };
        // First the person: when the identity provider does not answer now, the program can ask again.
        let caller = access::of_login(&s, login.person, login.epoch, address).await?;
        if !s.db.take_login(login.id).await.map_err(store_error)? {
            return Err(gone());
        }
        let mut recorded = None;
        let result = issue(&s, &caller, login.client, &mut recorded).await;
        tokens::not_created(&s, &caller, None, recorded, result)
            .await
            .map(Some)
    })
    .await
}

async fn issue(
    s: &AppState,
    caller: &Caller,
    client: Option<String>,
    recorded: &mut Option<Uuid>,
) -> Result<model::CreatedToken, ApiError> {
    let permissions = permissions(caller)?;
    let owner = caller.person.as_deref();
    let owner = owner.ok_or_else(ApiError::unauthorized)?;
    let request = model::CreateToken {
        name: match client {
            Some(client) => format!("fastcluster on {client}"),
            None => "fastcluster".into(),
        },
        permissions,
        expires_in_days: None,
        description: Some("From fastcluster login".into()),
    };
    let lasts = Some(Duration::hours(TOKEN_HOURS));
    tokens::issue(s, caller, Holder::Person(owner), request, lasts, recorded).await
}

/// What the program may do afterwards: everything with clusters that the person may do.
fn permissions(caller: &Caller) -> Result<Vec<String>, ApiError> {
    caller.require_anywhere(TOKENS_WRITE)?;
    let held = access::ROBOT_PERMISSIONS.iter();
    let held: Vec<String> = held
        .filter(|p| caller.anywhere(p))
        .map(|p| p.to_string())
        .collect();
    if held.is_empty() {
        caller.require_anywhere(access::CLUSTERS_READ)?;
    }
    Ok(held)
}

/// Only a person at a browser confirms. A token, also one of the identity provider, could otherwise make itself another.
/// Every look at a code counts, so that nobody finds the code of somebody else by trying.
fn at_browser(s: &AppState, caller: &Caller) -> Result<(Uuid, i64), ApiError> {
    let person = caller
        .person_id
        .filter(|_| caller.method == AuthMethod::Session);
    let person = person.ok_or_else(|| {
        error(
            ErrorCode::SignInRequired,
            "a sign-in can only be confirmed in a browser session",
        )
    })?;
    s.login_guesses
        .take(&person.to_string())
        .map_err(too_many)?;
    Ok((person, caller.epoch))
}

async fn denied<T>(
    s: &AppState,
    caller: &Caller,
    recorded: Option<Uuid>,
    result: Result<T, ApiError>,
) -> Result<T, ApiError> {
    if matches!(&result, Err(e) if e.body().code == ErrorCode::TooManyRequests.as_str()) {
        return result;
    }
    let more = recorded.map_or(json!({}), |id| json!({"id": id}));
    refused_with(s, caller, "login.confirm", None, more, result).await
}

/// What waits for this code, for the page that asks the person.
pub async fn find(
    s: &AppState,
    caller: &Caller,
    known: bool,
    request: Result<model::LoginCode, ApiError>,
) -> Result<model::PendingLogin, ApiError> {
    let result = async {
        at_browser(s, caller)?;
        let code = normal(&request?.code).ok_or_else(unknown_code)?;
        let permissions = permissions(caller)?;
        let found = s.db.login_by_code(&code).await.map_err(store_error)?;
        let found = found.ok_or_else(unknown_code)?;
        let started = found.address.parse().map(client_key);
        Ok(model::PendingLogin {
            same_address: known.then(|| started.is_ok_and(|a| a == client_key(caller.client))),
            client: found.client,
            address: found.address,
            started_at: found.created_at,
            expires_at: found.expires_at,
            permissions,
            token_hours: TOKEN_HOURS as u32,
        })
    }
    .await;
    denied(s, caller, None, result).await
}

pub async fn decide(
    s: AppState,
    caller: Caller,
    request: Result<model::DecideLogin, ApiError>,
) -> Result<(), ApiError> {
    detached(async move {
        let mut recorded = None;
        let result = decide_inner(&s, &caller, request, &mut recorded).await;
        denied(&s, &caller, recorded, result).await
    })
    .await
}

async fn decide_inner(
    s: &AppState,
    caller: &Caller,
    request: Result<model::DecideLogin, ApiError>,
    recorded: &mut Option<Uuid>,
) -> Result<(), ApiError> {
    let person = at_browser(s, caller)?;
    let model::DecideLogin { code, confirm } = request?;
    let code = normal(&code).ok_or_else(unknown_code)?;
    permissions(caller)?;
    let login = s.db.login_by_code(&code).await.map_err(store_error)?;
    let login = login.ok_or_else(unknown_code)?;
    let detail = json!({
        "id": login.id,
        "client": login.client,
        "startedFrom": login.address,
        "startedAt": login.created_at,
    });
    // Nobody gets access without a record. A refusal takes nothing from anybody and does not wait for one.
    if confirm {
        let done = s
            .audit
            .record(caller, "login.confirm", None, detail.clone());
        done.await.map_err(|_| unavailable("the audit log"))?;
        *recorded = Some(login.id);
    }
    let by = confirm.then_some(person);
    if !s.db.decide_login(&code, by).await.map_err(store_error)? {
        return Err(unknown_code());
    }
    if !confirm {
        let _ = s.audit.record(caller, "login.refuse", None, detail).await;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_code_is_read_as_people_type_it() {
        let code = new_code().unwrap();
        assert_eq!(normal(&code).as_deref(), Some(code.as_str()));
        assert_ne!(code, new_code().unwrap());
        assert_eq!(normal(" bcdf-ghjk ").as_deref(), Some("BCDFGHJK"));
        for bad in ["", "BCDF", "BCDFGHJKL", "BCDFGHJA", "BCDFGHJ1", "BCDFGHJé"] {
            assert_eq!(normal(bad), None, "{bad}");
        }
    }
}
