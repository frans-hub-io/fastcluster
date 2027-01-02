//! Who a person is: the `sub` of the identity provider, with the name and groups that the provider last gave. Every use of
//! a session or a personal token needs a confirmation by the provider that is at most an hour old. For a person with a
//! local account the account itself is the confirmation.

use std::time::Duration;

use axum::http::{HeaderMap, header};
use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use chrono::{DateTime, Utc};
use franshub_access::{AuditEvent, AuditStore, Principal};
use franshub_auth::ApiToken;
use franshub_http::ApiError;
use franshub_oidc::session::digest;
use serde_json::{Value, json};
use sqlx::{Postgres, Row, Transaction};
use tokio::time::Instant;
use uuid::Uuid;

use crate::app::AppState;
use crate::db::{Db, Grant, held_tokens};
use crate::error::{ErrorCode, error, unavailable};
use crate::local;
use crate::model::Sensitive;
use crate::provider::{Failure, Provider, Tokens};
use crate::tokens;

/// A confirmation is renewed when it is used after this time, so that a short outage of the provider goes unnoticed.
const RENEW_AFTER: f64 = 20.0 * 60.0;
/// The oldest confirmation that counts.
const VALID_FOR: f64 = 60.0 * 60.0;
/// The robot tokens of a person whom the provider refuses go on for this time. The refusal can come from a session that has
/// ended at the provider, and pipelines must not stop for that.
const ROBOTS_GO_ON: &str = "72 hours";
/// How long a request waits for the renewal that another request has started.
const WAIT: Duration = Duration::from_secs(6);
/// The end of an attempt. Others start one after 30 seconds, or 10 seconds after one that has ended.
const ATTEMPT: Duration = Duration::from_secs(20);
const POLL: Duration = Duration::from_millis(200);
/// Clocks of the provider and the console may differ by this much.
const SKEW: i64 = 60;
/// How often a bearer token is looked at: again when it made the account, and when the access of its person ends meanwhile.
const NOTES: usize = 3;
const MAX_SUBJECT: usize = 512;
/// The code of the console for a refresh that brings somebody else.
const ANOTHER_SUBJECT: &str = "another_subject";

pub const SCHEMA: &[&str] = &[
    "create table if not exists console_people (id uuid primary key, issuer text not null, subject text not null, name text not null, groups text[] not null default '{}', confirmed_at timestamptz, refresh_token text, tried_at timestamptz, trying boolean not null default false, unique (issuer, subject), unique (issuer, name))",
    "create table if not exists console_sessions (key text primary key references platform_sessions (key) on delete cascade, person_id uuid not null references console_people (id) on delete cascade)",
    "create index if not exists console_sessions_person on console_sessions (person_id)",
    "create table if not exists console_access_ended (name text primary key, at timestamptz not null)",
    "alter table console_token_grants add column if not exists person_id uuid references console_people (id) on delete cascade",
    "create index if not exists console_token_grants_person on console_token_grants (person_id)",
    "alter table console_people add column if not exists epoch bigint not null default 0",
    // The end of the robot tokens after a refusal. It counts only while confirmed_at is null. Every confirmation clears it.
    "alter table console_people add column if not exists robots_until timestamptz",
];

macro_rules! people {
    ($rest:literal) => {
        concat!("select p.id, p.name, p.groups, p.epoch, p.refresh_token is not null as renewable, extract(epoch from now() - p.confirmed_at)::float8 as age, coalesce(p.tried_at > now() - case when p.trying then interval '30 seconds' else interval '10 seconds' end, false) as tried, p.trying, p.issuer = 'local' as local, coalesce(not a.disabled, false) as enabled from console_people p left join platform_local_accounts a on p.issuer = 'local' and a.name = p.name and a.id::text = p.subject ", $rest)
    };
}

#[derive(Clone, Debug)]
pub struct Person {
    pub id: Uuid,
    pub name: String,
    pub groups: Vec<String>,
    /// Counts the ends of access. A request that was let in with an older one creates no token and confirms nobody.
    pub epoch: i64,
    renewable: bool,
    /// Seconds since the last confirmation.
    age: Option<f64>,
    /// Whether the provider was asked a moment ago, and whether that is still going on.
    tried: bool,
    trying: bool,
    /// A local account, and whether it is there and not disabled.
    pub local: bool,
    enabled: bool,
}

fn person(r: &sqlx::postgres::PgRow) -> sqlx::Result<Person> {
    Ok(Person {
        id: r.try_get("id")?,
        name: r.try_get("name")?,
        groups: r.try_get("groups")?,
        epoch: r.try_get("epoch")?,
        renewable: r.try_get("renewable")?,
        age: r.try_get("age")?,
        tried: r.try_get("tried")?,
        trying: r.try_get("trying")?,
        local: r.try_get("local")?,
        enabled: r.try_get("enabled")?,
    })
}

struct Claimed {
    subject: String,
    name: String,
    token: Sensitive,
}

type Held = Vec<(Grant, ApiToken)>;

/// What a person signs in with, checked by the provider.
pub struct SignedIn<'a> {
    pub issuer: &'a str,
    pub subject: &'a str,
    pub name: &'a str,
    pub groups: &'a [String],
}

/// A token of the person never has a group that the person has lost, not even when they get it back.
async fn narrow(
    tx: &mut Transaction<'static, Postgres>,
    person: Uuid,
    groups: &[String],
) -> sqlx::Result<()> {
    sqlx::query("update console_token_grants set groups = array(select unnest(groups) intersect select unnest($2::text[])) where person_id = $1 and not groups <@ $2::text[]")
        .bind(person)
        .bind(groups)
        .execute(&mut **tx)
        .await?;
    Ok(())
}

/// Bearer tokens that the provider issued before this moment no longer count.
async fn refuse_earlier(tx: &mut Transaction<'static, Postgres>, name: &str) -> sqlx::Result<()> {
    sqlx::query("insert into console_access_ended (name, at) values ($1, now()) on conflict (name) do update set at = now()")
        .bind(name)
        .execute(&mut **tx)
        .await?;
    Ok(())
}

/// Whoever made a token of a robot knows its value. The row of the person is locked, so no other one comes meanwhile.
async fn made_for_robots(
    tx: &mut Transaction<'static, Postgres>,
    name: &str,
) -> sqlx::Result<Held> {
    let mut held = held_tokens(&mut **tx, Some(name)).await?;
    held.retain(|(grant, _)| grant.robot_id.is_some());
    Ok(held)
}

/// The person of a local account. The row is locked, as before every other change of a person.
pub async fn lock_local(
    tx: &mut Transaction<'static, Postgres>,
    account: Uuid,
) -> sqlx::Result<Option<Uuid>> {
    sqlx::query_scalar(
        "select id from console_people where issuer = $1 and subject = $2 for update",
    )
    .bind(local::ISSUER)
    .bind(account.to_string())
    .fetch_optional(&mut **tx)
    .await
}

/// The person as they are for this transaction. `None` when they are gone or their local account is disabled.
pub async fn present(
    tx: &mut Transaction<'static, Postgres>,
    id: Uuid,
) -> sqlx::Result<Option<Person>> {
    let row = sqlx::query(people!("where p.id = $1"))
        .bind(id)
        .fetch_optional(&mut **tx)
        .await?;
    let found = row.as_ref().map(person).transpose()?;
    Ok(found.filter(|p| !p.local || p.enabled))
}

/// Gives a person with a local account other groups. Requests that were let in with the earlier ones create no token.
pub async fn set_groups(
    tx: &mut Transaction<'static, Postgres>,
    person: Uuid,
    groups: &[String],
) -> sqlx::Result<()> {
    sqlx::query("update console_people set groups = $2, epoch = epoch + 1 where id = $1")
        .bind(person)
        .bind(groups)
        .execute(&mut **tx)
        .await?;
    narrow(tx, person, groups).await
}

const END: &str = "update console_people set refresh_token = null, confirmed_at = null, epoch = epoch + 1 where name = $1";

/// Ends the sessions of a person whose row this transaction has locked or locks now.
pub async fn end_sessions(
    tx: &mut Transaction<'static, Postgres>,
    name: &str,
) -> sqlx::Result<u64> {
    // Everything that changes a person locks this row first. The creation of a token holds it too, so afterwards the
    // token is there to be revoked, or it is refused because of the new epoch.
    sqlx::query(END).bind(name).execute(&mut **tx).await?;
    refuse_earlier(tx, name).await?;
    let ended = sqlx::query("delete from platform_sessions where name = $1")
        .bind(name)
        .execute(&mut **tx)
        .await?;
    Ok(ended.rows_affected())
}

impl Db {
    pub async fn person_by_id(&self, id: Uuid) -> sqlx::Result<Option<Person>> {
        let row = sqlx::query(people!("where p.id = $1"))
            .bind(id)
            .fetch_optional(self.pool())
            .await?;
        row.as_ref().map(person).transpose()
    }

    pub async fn person_by_subject(
        &self,
        issuer: &str,
        subject: &str,
    ) -> sqlx::Result<Option<Person>> {
        let row = sqlx::query(people!("where p.issuer = $1 and p.subject = $2"))
            .bind(issuer)
            .bind(subject)
            .fetch_optional(self.pool())
            .await?;
        row.as_ref().map(person).transpose()
    }

    async fn person_of_session(&self, issuers: &[&str], key: &str) -> sqlx::Result<Option<Person>> {
        let row = sqlx::query(people!(
            "join console_sessions s on s.person_id = p.id where p.issuer = any($1) and s.key = $2"
        ))
        .bind(issuers)
        .bind(key)
        .fetch_optional(self.pool())
        .await?;
        row.as_ref().map(person).transpose()
    }

    async fn person_of_token(&self, issuers: &[&str], id: Uuid) -> sqlx::Result<Option<Person>> {
        let row = sqlx::query(people!("where p.issuer = any($1) and p.id = $2"))
            .bind(issuers)
            .bind(id)
            .fetch_optional(self.pool())
            .await?;
        row.as_ref().map(person).transpose()
    }

    /// The first `sub` that comes with a name keeps it. `None` when the name belongs to somebody else, which can be a local
    /// account with other upper and lower case letters. The second value says whether the account took its name just now.
    pub async fn known(&self, who: &SignedIn<'_>) -> sqlx::Result<Option<(Person, bool)>> {
        if let Some(p) = self.person_by_subject(who.issuer, who.subject).await? {
            return Ok(Some((p, false)));
        }
        let mut tx = self.names_lock().await?;
        let first = sqlx::query("insert into console_people (id, issuer, subject, name) select $1, $2, $3, $4 where not exists (select 1 from console_people where issuer = 'local' and lower(name) = lower($4)) on conflict do nothing")
            .bind(Uuid::now_v7())
            .bind(who.issuer)
            .bind(who.subject)
            .bind(who.name)
            .execute(&mut *tx)
            .await?
            .rows_affected()
            == 1;
        tx.commit().await?;
        let person = self.person_by_subject(who.issuer, who.subject).await?;
        Ok(person.map(|p| (p, first)))
    }

    /// Records a sign-in in the browser. `None` when the name was released a moment ago.
    pub async fn sign_in(
        &self,
        person: Uuid,
        groups: &[String],
        refresh: Option<&Sensitive>,
    ) -> sqlx::Result<Option<Person>> {
        let mut tx = self.pool().begin().await?;
        sqlx::query("update console_people set groups = $2, confirmed_at = now(), refresh_token = $3, tried_at = null, trying = false, robots_until = null where id = $1")
            .bind(person)
            .bind(groups)
            .bind(refresh.map(Sensitive::expose))
            .execute(&mut *tx)
            .await?;
        narrow(&mut tx, person, groups).await?;
        tx.commit().await?;
        self.person_by_id(person).await
    }

    pub async fn bind_session(&self, session: &str, person: Uuid) -> sqlx::Result<()> {
        let mut tx = self.pool().begin().await?;
        // The person before the session, in the order of the release of a name.
        sqlx::query("select 1 from console_people where id = $1 for key share")
            .bind(person)
            .execute(&mut *tx)
            .await?;
        sqlx::query("insert into console_sessions (key, person_id) values ($1, $2)")
            .bind(digest(session))
            .bind(person)
            .execute(&mut *tx)
            .await?;
        tx.commit().await
    }

    /// Binds a session to a person whose access has not ended since `epoch`. Otherwise it returns false.
    pub async fn bind_session_at(
        &self,
        session: &str,
        person: Uuid,
        epoch: i64,
    ) -> sqlx::Result<bool> {
        let mut tx = self.pool().begin().await?;
        let now: Option<i64> =
            sqlx::query_scalar("select epoch from console_people where id = $1 for share")
                .bind(person)
                .fetch_optional(&mut *tx)
                .await?;
        if now != Some(epoch) {
            return Ok(false);
        }
        sqlx::query("insert into console_sessions (key, person_id) values ($1, $2)")
            .bind(digest(session))
            .bind(person)
            .execute(&mut *tx)
            .await?;
        tx.commit().await?;
        Ok(true)
    }

    /// Records what a bearer token with a groups claim says, unless something newer is known or the access has ended.
    async fn note_bearer(&self, p: &Person, groups: &[String], iat: i64) -> sqlx::Result<()> {
        let mut tx = self.pool().begin().await?;
        let changed = sqlx::query("update console_people set groups = $2, confirmed_at = greatest(confirmed_at, to_timestamp($3)), robots_until = null where id = $1 and epoch = $4 and (confirmed_at is null or to_timestamp($3) > confirmed_at or (to_timestamp($3) >= date_trunc('second', confirmed_at) and groups <> $2))")
            .bind(p.id)
            .bind(groups)
            .bind(iat as f64)
            .bind(p.epoch)
            .execute(&mut *tx)
            .await?
            .rows_affected();
        if changed > 0 {
            narrow(&mut tx, p.id, groups).await?;
        }
        tx.commit().await
    }

    async fn access_ended(&self, name: &str) -> sqlx::Result<Option<DateTime<Utc>>> {
        sqlx::query_scalar("select at from console_access_ended where name = $1")
            .bind(name)
            .fetch_optional(self.pool())
            .await
    }

    /// The refresh token, for one request at a time on all replicas: many providers accept each only once.
    async fn claim_renewal(&self, id: Uuid) -> sqlx::Result<Option<Claimed>> {
        let row = sqlx::query("update console_people set tried_at = now(), trying = true where id = $1 and refresh_token is not null and (tried_at is null or tried_at <= now() - case when trying then interval '30 seconds' else interval '10 seconds' end) returning subject, name, refresh_token")
            .bind(id)
            .fetch_optional(self.pool())
            .await?;
        row.map(|r| {
            Ok(Claimed {
                subject: r.try_get("subject")?,
                name: r.try_get("name")?,
                token: Sensitive::new(r.try_get("refresh_token")?),
            })
        })
        .transpose()
    }

    /// Stores the end of a renewal, unless the person has signed in or lost their access in the meantime: then the answer
    /// is `None`. After a refusal it has the tokens that the person made for robots, and until when they go on if they end.
    async fn finish_renewal(
        &self,
        id: Uuid,
        Claimed {
            name, token: old, ..
        }: &Claimed,
        end: &End,
    ) -> sqlx::Result<Option<(Held, Option<DateTime<Utc>>)>> {
        let (groups, refresh, ended) = match end {
            End::Confirmed { groups, refresh } => (Some(groups), refresh.as_ref(), false),
            End::Refused(_) => (None, None, true),
            End::Unread { refresh, .. } => (None, refresh.as_ref(), false),
        };
        let mut tx = self.pool().begin().await?;
        let done = sqlx::query("update console_people set trying = false, refresh_token = $3, groups = coalesce($4, groups), epoch = epoch + case when $5 then 1 else 0 end, confirmed_at = case when $5 then null when $4::text[] is null then confirmed_at else now() end, robots_until = case when confirmed_at is null and $4::text[] is null then robots_until end where id = $1 and refresh_token = $2")
            .bind(id)
            .bind(old.expose())
            .bind(refresh.map(Sensitive::expose))
            .bind(groups)
            .bind(ended)
            .execute(&mut *tx)
            .await?
            .rows_affected()
            == 1;
        if let Some(groups) = groups
            && done
        {
            narrow(&mut tx, id, groups).await?;
        }
        let (mut held, mut until) = (Vec::new(), None);
        if ended && done {
            held = made_for_robots(&mut tx, name).await?;
            if !held.is_empty() {
                until = sqlx::query_scalar("update console_people set robots_until = coalesce(robots_until, case when $3 then now() + $2::interval end) where id = $1 returning robots_until")
                    .bind(id)
                    .bind(ROBOTS_GO_ON)
                    .bind(end.is_about_the_person())
                    .fetch_one(&mut *tx)
                    .await?;
            }
            refuse_earlier(&mut tx, name).await?;
        }
        tx.commit().await?;
        Ok(done.then_some((held, until)))
    }

    /// Revokes the robot tokens of one person whose time is over. The row stays locked until the end, so a sign-in comes
    /// before or after it, and other replicas pass it over.
    async fn end_robot_tokens(&self) -> sqlx::Result<Option<(String, Held)>> {
        let mut tx = self.pool().begin().await?;
        let found: Option<(Uuid, String)> = sqlx::query_as("select id, name from console_people where robots_until <= now() and confirmed_at is null limit 1 for update skip locked")
            .fetch_optional(&mut *tx)
            .await?;
        let Some((id, name)) = found else {
            return Ok(None);
        };
        let held = made_for_robots(&mut tx, &name).await?;
        let ids: Vec<Uuid> = held.iter().map(|(grant, _)| grant.token_id).collect();
        sqlx::query("update platform_api_tokens set revoked = true, revoked_at = now() where id = any($1) and revoked_at is null")
            .bind(&ids)
            .execute(&mut *tx)
            .await?;
        sqlx::query("update console_people set robots_until = null where id = $1")
            .bind(id)
            .execute(&mut *tx)
            .await?;
        tx.commit().await?;
        Ok(Some((name, held)))
    }

    /// Ends the sessions of a person and refuses every bearer token of theirs that exists now.
    pub async fn end_sessions(&self, name: &str) -> sqlx::Result<u64> {
        let mut tx = self.pool().begin().await?;
        let known: Option<i32> =
            sqlx::query_scalar("select 1 from console_people where name = $1 limit 1 for update")
                .bind(name)
                .fetch_optional(&mut *tx)
                .await?;
        let ended = end_sessions(&mut tx, name).await?;
        tx.commit().await?;
        // An account that a bearer token made meanwhile did not see the mark yet.
        if known.is_none() {
            sqlx::query(END).bind(name).execute(self.pool()).await?;
        }
        Ok(ended)
    }

    /// From now on no request that is under way creates a token for this person.
    pub async fn stop_new_tokens(&self, person: &str) -> sqlx::Result<()> {
        sqlx::query("update console_people set epoch = epoch + 1 where name = $1")
            .bind(person)
            .execute(self.pool())
            .await?;
        Ok(())
    }

    /// The same for a robot.
    pub async fn stop_new_robot_tokens(&self, robot: Uuid) -> sqlx::Result<()> {
        sqlx::query("update console_robots set epoch = epoch + 1 where id = $1")
            .bind(robot)
            .execute(self.pool())
            .await?;
        Ok(())
    }

    pub async fn people(&self) -> sqlx::Result<Vec<String>> {
        sqlx::query_scalar("select distinct name from console_people")
            .fetch_all(self.pool())
            .await
    }

    /// Forgets who had this name. Their sessions and tokens go with it, their bearer tokens no longer count, and a local
    /// account is deleted.
    pub async fn release_name(&self, name: &str) -> sqlx::Result<bool> {
        let mut tx = self.pool().begin().await?;
        sqlx::query("select 1 from console_people where name = $1 for update")
            .bind(name)
            .execute(&mut *tx)
            .await?;
        refuse_earlier(&mut tx, name).await?;
        // A logout deletes the session and then what hangs on it, so the sessions go before the person here too.
        sqlx::query("delete from platform_sessions where name = $1")
            .bind(name)
            .execute(&mut *tx)
            .await?;
        let released = sqlx::query("delete from console_people where name = $1")
            .bind(name)
            .execute(&mut *tx)
            .await?
            .rows_affected()
            > 0;
        sqlx::query("with counters as (delete from platform_local_ladders where account_id in (select id from platform_local_accounts where name = $1)) delete from platform_local_accounts where name = $1")
            .bind(name)
            .execute(&mut *tx)
            .await?;
        crate::names::forget_person(&mut tx, name).await?;
        tx.commit().await?;
        Ok(released)
    }

    /// Drops refresh tokens that nothing needs any more, and marks that are older than any bearer token that counts.
    pub async fn purge_people(&self) -> sqlx::Result<()> {
        sqlx::query("update console_people p set refresh_token = null where p.refresh_token is not null and (p.confirmed_at is null or p.confirmed_at < now() - interval '1 hour') and not exists (select 1 from console_sessions s join platform_sessions l on l.key = s.key where s.person_id = p.id and l.expires_at > now()) and not exists (select 1 from console_token_grants g join platform_api_tokens t on t.id = g.token_id where g.person_id = p.id and t.revoked_at is null and t.expires_at > now())")
            .execute(self.pool())
            .await?;
        sqlx::query("delete from console_access_ended where at < now() - interval '1 day'")
            .execute(self.pool())
            .await?;
        Ok(())
    }
}

/// How asking the provider again ended.
enum End {
    Confirmed {
        groups: Vec<String>,
        refresh: Option<Sensitive>,
    },
    /// The provider no longer vouches for the person.
    Refused(String),
    /// Nothing was learnt about the person. The refresh token to try next is kept.
    Unread {
        refresh: Option<Sensitive>,
        error: anyhow::Error,
    },
}

impl End {
    /// Whether the provider said that the grant of this person is over. Other codes are about the request or the provider.
    fn is_about_the_person(&self) -> bool {
        matches!(self, End::Refused(code) if ["invalid_grant", ANOTHER_SUBJECT].contains(&code.as_str()))
    }
}

/// The name and the groups, from the ID token and, for what it lacks, from the userinfo endpoint.
pub async fn read(
    provider: &Provider,
    claims: &serde_json::Map<String, Value>,
    tokens: &Tokens,
    subject: &str,
) -> anyhow::Result<(Option<String>, Vec<String>)> {
    let (mut name, mut groups) = provider.oidc.identity(claims);
    if (name.is_none() || groups.is_none())
        && let Some(info) = provider.userinfo(tokens, subject).await?
    {
        let (n, g) = provider.oidc.identity(&info);
        name = name.or(n);
        groups = groups.or(g);
    }
    Ok((name, given(groups.unwrap_or_default())))
}

/// The groups that the identity provider gives, without the one that only local accounts can have.
fn given(mut groups: Vec<String>) -> Vec<String> {
    groups.retain(|g| g != local::ADMINISTRATORS);
    groups
}

fn nonce(token: &str) -> Option<String> {
    let claims = URL_SAFE_NO_PAD.decode(token.split('.').nth(1)?).ok()?;
    let claims: Value = serde_json::from_slice(&claims).ok()?;
    Some(claims.get("nonce")?.as_str()?.to_string())
}

async fn ask(provider: &Provider, claimed: &Claimed) -> End {
    let keep = || Some(Sensitive::new(claimed.token.expose().to_string()));
    let mut tokens = match provider.refresh(&claimed.token).await {
        Ok(tokens) => tokens,
        Err(Failure::Refused(code)) => return End::Refused(code),
        Err(Failure::Unavailable(error)) => {
            return End::Unread {
                refresh: keep(),
                error,
            };
        }
    };
    let refresh = tokens.refresh.take().or_else(keep);
    let subject = claimed.subject.as_str();
    let groups = match &tokens.id {
        Some(id) => {
            let client = &provider.settings().client_id;
            // Some providers repeat the nonce of the sign-in and some leave it out. It protects the way through the
            // browser, and this answer came from the token endpoint itself.
            let nonce = nonce(id);
            match provider
                .oidc
                .validate(id, client, nonce.as_deref(), true)
                .await
            {
                Ok(claims) if claims.get("sub").and_then(Value::as_str) != Some(subject) => {
                    return End::Refused(ANOTHER_SUBJECT.into());
                }
                Ok(claims) => read(provider, &claims, &tokens, subject)
                    .await
                    .map(|(_, groups)| groups),
                Err(e) => Err(anyhow::anyhow!("ID token rejected: {e}")),
            }
        }
        None => match provider.userinfo(&tokens, subject).await {
            Ok(Some(info)) => Ok(given(provider.oidc.identity(&info).1.unwrap_or_default())),
            Ok(None) => {
                return End::Unread {
                    refresh: None,
                    error: anyhow::anyhow!("a refresh gives neither an ID token nor userinfo"),
                };
            }
            Err(e) => Err(e),
        },
    };
    match groups {
        Ok(groups) => End::Confirmed { groups, refresh },
        Err(error) => End::Unread { refresh, error },
    }
}

async fn renew(s: &AppState, provider: &Provider, id: Uuid) -> sqlx::Result<()> {
    let Some(claimed) = s.db.claim_renewal(id).await? else {
        return Ok(());
    };
    let end = tokio::time::timeout(ATTEMPT, ask(provider, &claimed)).await;
    let end = end.unwrap_or_else(|_| End::Unread {
        refresh: Some(Sensitive::new(claimed.token.expose().to_string())),
        error: anyhow::anyhow!("no answer in time"),
    });
    let stored = s.db.finish_renewal(id, &claimed, &end).await?;
    let result = match &end {
        End::Confirmed { .. } => "confirmed",
        End::Refused(_) => "refused",
        End::Unread { .. } => "unavailable",
    };
    metrics::counter!("fastcluster_console_confirmations_total", "result" => result).increment(1);
    match end {
        End::Refused(code) if let Some((held, until)) = stored => {
            let event = AuditEvent::anonymous(
                &claimed.name,
                Some("user"),
                "auth.unconfirmed",
                json!({"reason": code, "robotTokens": tokens::of_robots(&held), "robotTokensUntil": until}),
            );
            let _ = s.audit.append(&event).await;
        }
        End::Unread { error, .. } => {
            tracing::warn!(error = %format!("{error:#}"), "the identity provider did not confirm a person");
        }
        _ => {}
    }
    Ok(())
}

/// Ends the robot tokens of everybody whom the provider refused and who did not come back in time.
pub async fn end_robot_tokens(s: &AppState) -> sqlx::Result<()> {
    while let Some((name, held)) = s.db.end_robot_tokens().await? {
        tokens::forget(s, &held);
        if held.is_empty() {
            continue;
        }
        let detail = json!({"owner": name, "robotTokens": tokens::of_robots(&held)});
        let event = AuditEvent::anonymous(
            "fastcluster-console",
            Some("system"),
            "access.expired",
            detail,
        );
        let _ = s.audit.append(&event).await;
    }
    Ok(())
}

fn store_failed(e: sqlx::Error) -> ApiError {
    tracing::error!(error = %e, "reading a person failed");
    unavailable("authentication")
}

fn sign_in_again() -> ApiError {
    error(
        ErrorCode::SignInAgain,
        "sign in to the console in a browser again: the identity provider has not confirmed this person within the last hour",
    )
}

/// The person as the provider described them at most an hour ago, or with the local account that they have now.
async fn confirm(s: &AppState, mut person: Person) -> Result<Person, ApiError> {
    if person.local {
        return match person.enabled {
            true => Ok(person),
            false => Err(ApiError::unauthorized()),
        };
    }
    let within = |p: &Person, seconds: f64| p.age.is_some_and(|a| a < seconds);
    let provider = s.provider.as_ref().ok_or_else(sign_in_again)?;
    let deadline = Instant::now() + WAIT;
    let mut asked = false;
    let epoch = person.epoch;
    while !within(&person, RENEW_AFTER) {
        let valid = within(&person, VALID_FOR);
        if !person.renewable {
            return if valid {
                Ok(person)
            } else {
                Err(sign_in_again())
            };
        }
        if !person.tried && !asked {
            asked = true;
            // It goes on when the caller leaves, because the old refresh token may be spent already.
            let (state, provider, id) = (s.clone(), provider.clone(), person.id);
            let done = tokio::spawn(async move { renew(&state, &provider, id).await }).await;
            if !matches!(done, Ok(Ok(()))) {
                return Err(unavailable("authentication"));
            }
        } else if valid {
            return Ok(person);
        } else if !person.trying || Instant::now() >= deadline {
            return Err(unavailable("the identity provider"));
        } else {
            tokio::time::sleep(POLL).await;
        }
        let read = s.db.person_by_id(person.id).await.map_err(store_failed)?;
        person = read.ok_or_else(ApiError::unauthorized)?;
        person.epoch = epoch;
    }
    Ok(person)
}

/// Records which account took a name that nobody had.
pub async fn note_account(s: &AppState, who: &SignedIn<'_>, auth: &str) {
    let detail = json!({"sub": who.subject, "auth": auth});
    let event = AuditEvent::anonymous(who.name, Some("user"), "auth.account", detail);
    let _ = s.audit.append(&event).await;
}

fn issuer(s: &AppState) -> Option<&str> {
    s.provider.as_ref().map(|p| p.settings().issuer.as_str())
}

/// Whose people can sign in now.
fn issuers(s: &AppState) -> Result<Vec<&str>, ApiError> {
    let local = s.local.as_ref().map(|_| local::ISSUER);
    let all: Vec<&str> = issuer(s).into_iter().chain(local).collect();
    match all.is_empty() {
        true => Err(sign_in_again()),
        false => Ok(all),
    }
}

pub fn principal(s: &AppState, name: &str, groups: &[String]) -> Result<Principal, ApiError> {
    s.platform
        .policy()
        .user_principal(name, groups)
        .ok_or_else(|| {
            error(
                ErrorCode::Forbidden,
                "no access: no binding applies to the user or its groups",
            )
        })
}

/// The person of a browser session that the platform has accepted.
pub async fn of_session(
    s: &AppState,
    headers: &HeaderMap,
) -> Result<(Person, Principal), ApiError> {
    let id = s.platform.sessions().and_then(|w| w.session_id(headers));
    let key = digest(id.ok_or_else(ApiError::unauthorized)?);
    let found = s.db.person_of_session(&issuers(s)?, &key).await;
    let found = found
        .map_err(store_failed)?
        .ok_or_else(ApiError::unauthorized)?;
    let person = confirm(s, found).await?;
    let principal = principal(s, &person.name, &person.groups)?;
    Ok((person, principal))
}

/// The person behind a personal token.
pub async fn of_token(s: &AppState, person: Option<Uuid>) -> Result<Person, ApiError> {
    let id = person.ok_or_else(ApiError::unauthorized)?;
    let found = s.db.person_of_token(&issuers(s)?, id).await;
    let found = found
        .map_err(store_failed)?
        .ok_or_else(ApiError::unauthorized)?;
    confirm(s, found).await
}

pub fn subject(claims: &serde_json::Map<String, Value>) -> Option<&str> {
    claims
        .get("sub")
        .and_then(Value::as_str)
        .filter(|s| (1..=MAX_SUBJECT).contains(&s.len()) && !s.chars().any(char::is_control))
}

/// The person of a bearer token that the platform has accepted. Its issue is the confirmation, so it counts for an hour,
/// whatever its own end.
pub async fn of_bearer(s: &AppState, headers: &HeaderMap) -> Result<(Person, Principal), ApiError> {
    let issuer = issuer(s).ok_or_else(ApiError::unauthorized)?;
    let provider = s.provider.as_ref().ok_or_else(ApiError::unauthorized)?;
    let audience = provider.settings().api_audience.as_deref();
    let token = headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.split_once(' '))
        .map(|(_, token)| token.trim());
    let (Some(audience), Some(token)) = (audience, token) else {
        return Err(ApiError::unauthorized());
    };
    let claims = provider.oidc.validate(token, audience, None, false).await;
    let claims = claims.map_err(|_| ApiError::unauthorized())?;
    let subject = subject(&claims).ok_or_else(ApiError::unauthorized)?;
    let iat = claims.get("iat").and_then(Value::as_f64);
    let iat = iat.ok_or_else(ApiError::unauthorized)? as i64;
    let now = chrono::Utc::now().timestamp();
    if iat > now + SKEW || now - iat >= VALID_FOR as i64 {
        return Err(ApiError::unauthorized());
    }
    let (name, groups) = provider.oidc.identity(&claims);
    let groups = groups.map(given);
    for _ in 0..NOTES {
        let account = s.db.person_by_subject(issuer, subject).await;
        let account = account.map_err(store_failed)?;
        let name = account.as_ref().map(|p| &p.name).or(name.as_ref());
        // The first name of an account is for good, so it never comes from a token that does not say it.
        let name = name.ok_or_else(|| {
            error(
                ErrorCode::Forbidden,
                "this bearer token has no user name; sign in to the console in a browser once",
            )
        })?;
        let ended = s.db.access_ended(name).await.map_err(store_failed)?;
        if ended.is_some_and(|at| iat <= at.timestamp() + SKEW) {
            return Err(ApiError::unauthorized());
        }
        let Some(mut person) = account else {
            let who = SignedIn {
                issuer,
                subject,
                name,
                groups: &[],
            };
            let known = s.db.known(&who).await.map_err(store_failed)?;
            let (_, first) = known.ok_or_else(|| {
                error(
                    ErrorCode::Forbidden,
                    "this user name belongs to another account",
                )
            })?;
            if first {
                note_account(s, &who, "bearer").await;
            }
            continue;
        };
        match &groups {
            Some(groups) => {
                let noted = s.db.note_bearer(&person, groups, iat.min(now)).await;
                noted.map_err(store_failed)?;
                let read = s.db.person_by_id(person.id).await.map_err(store_failed)?;
                let read = read.ok_or_else(ApiError::unauthorized)?;
                if read.epoch != person.epoch {
                    continue;
                }
                person = read;
            }
            // Without the claim the token gives no groups, and it confirms nothing for other credentials.
            None => person.groups.clear(),
        }
        let principal = principal(s, &person.name, &person.groups)?;
        return Ok((person, principal));
    }
    Err(unavailable("authentication"))
}
