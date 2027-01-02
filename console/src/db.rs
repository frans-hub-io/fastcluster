use std::str::FromStr;
use std::time::Duration;

use chrono::{DateTime, Utc};
use franshub_auth::ApiToken;
use sqlx::postgres::{PgConnectOptions, PgPoolOptions};
use sqlx::{PgExecutor, PgPool, Postgres, Row, Transaction};
use uuid::Uuid;

use crate::model::Sensitive;

const SCHEMA_LOCK: i64 = 0x6661_7374_636c_7501;
pub const CREATE_LOCK: i64 = 0x6661_7374_636c_7502;
const NAMES_LOCK: i64 = 0x6661_7374_636c_7504;

const SCHEMA: &[&str] = &[
    "create table if not exists console_token_grants (token_id uuid primary key, name text not null, owner text not null, groups text[] not null, permissions text[] not null, created_at timestamptz not null default now())",
    "create index if not exists console_token_grants_owner on console_token_grants (owner)",
    "create table if not exists console_cluster_activity (uid text primary key, pods_seen timestamptz not null)",
    "create table if not exists console_robots (id uuid primary key, team text not null, name text not null, description text, created_by text not null, created_at timestamptz not null default now(), unique (team, name))",
    "alter table console_robots add column if not exists epoch bigint not null default 0",
    "alter table console_token_grants add column if not exists robot_id uuid references console_robots (id) on delete cascade",
    "create index if not exists console_token_grants_robot on console_token_grants (robot_id)",
];

macro_rules! grants {
    ($rest:literal) => {
        concat!("select g.token_id, g.name, g.owner, g.groups, g.permissions, r.team as robot_team, r.name as robot_name, g.robot_id, g.person_id from console_token_grants g left join console_robots r on r.id = g.robot_id where ", $rest)
    };
}

/// A token that works at this moment.
macro_rules! active {
    () => {
        "(not t.revoked and t.revoked_at is null and t.expires_at > now())"
    };
}

/// Grants with the rows of their tokens.
macro_rules! tokens {
    ($($rest:tt)*) => {
        concat!("select g.token_id, g.name, g.owner, g.groups, g.permissions, r.team as robot_team, r.name as robot_name, g.robot_id, g.person_id, t.sha256, t.role, t.scopes, t.global, t.description, t.created_by, t.created_at, t.expires_at, t.last_used_at, t.revoked_at, t.revoked, t.parent_id from console_token_grants g join platform_api_tokens t on t.id = g.token_id left join console_robots r on r.id = g.robot_id where ", $($rest)*)
    };
}

/// A robot is unique by its name in its team.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RobotName {
    pub team: String,
    pub name: String,
}

impl RobotName {
    /// Reads what `Display` writes.
    pub fn parse(text: &str) -> Option<Self> {
        let (team, name) = text.strip_prefix("robot:")?.rsplit_once('/')?;
        Some(Self {
            team: team.into(),
            name: name.into(),
        })
    }
}

/// The colon and the slash keep it apart from the names that can own a cluster as a person.
impl std::fmt::Display for RobotName {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "robot:{}/{}", self.team, self.name)
    }
}

/// The id keeps the tokens of a deleted robot apart from a new one with the same name.
#[derive(Clone, Debug)]
pub struct Robot {
    pub id: Uuid,
    pub name: RobotName,
    pub description: Option<String>,
    pub created_by: String,
    pub created_at: DateTime<Utc>,
    /// Counts how often all its tokens were revoked together.
    pub epoch: i64,
}

fn robot(r: &sqlx::postgres::PgRow) -> sqlx::Result<Robot> {
    Ok(Robot {
        id: r.try_get("id")?,
        name: RobotName {
            team: r.try_get("team")?,
            name: r.try_get("name")?,
        },
        description: r.try_get("description")?,
        created_by: r.try_get("created_by")?,
        created_at: r.try_get("created_at")?,
        epoch: r.try_get("epoch")?,
    })
}

/// The owner is a person, or the display name of the robot when there is one.
#[derive(Clone, Debug)]
pub struct Grant {
    pub token_id: Uuid,
    pub name: String,
    pub owner: String,
    pub groups: Vec<String>,
    pub permissions: Vec<String>,
    pub robot_id: Option<Uuid>,
    pub robot: Option<RobotName>,
    /// The account of the owner; `None` for a robot.
    pub person_id: Option<Uuid>,
}

fn grant(r: &sqlx::postgres::PgRow) -> sqlx::Result<Grant> {
    let team: Option<String> = r.try_get("robot_team")?;
    let name: Option<String> = r.try_get("robot_name")?;
    Ok(Grant {
        token_id: r.try_get("token_id")?,
        name: r.try_get("name")?,
        owner: r.try_get("owner")?,
        groups: r.try_get("groups")?,
        permissions: r.try_get("permissions")?,
        robot_id: r.try_get("robot_id")?,
        robot: team.zip(name).map(|(team, name)| RobotName { team, name }),
        person_id: r.try_get("person_id")?,
    })
}

fn token(r: &sqlx::postgres::PgRow) -> sqlx::Result<(Grant, ApiToken)> {
    let grant = grant(r)?;
    let token = ApiToken {
        id: grant.token_id,
        name: grant.token_id.to_string(),
        sha256: r.try_get("sha256")?,
        role: r.try_get("role")?,
        scopes: r.try_get("scopes")?,
        global: r.try_get("global")?,
        description: r.try_get("description")?,
        created_by: r.try_get("created_by")?,
        created_at: r.try_get("created_at")?,
        expires_at: r.try_get("expires_at")?,
        last_used_at: r.try_get("last_used_at")?,
        revoked_at: r.try_get("revoked_at")?,
        revoked: r.try_get("revoked")?,
        parent_id: r.try_get("parent_id")?,
    };
    Ok((grant, token))
}

/// A text that is no URL counts as one that names it, because the driver has the better message.
fn names_sslmode(text: &str) -> bool {
    url::Url::parse(text).map_or(true, |u| {
        u.query_pairs()
            .any(|(k, v)| k == "sslmode" && !v.is_empty())
    })
}

/// The query of `Db::active_tokens`, also for a transaction.
pub async fn held_tokens(
    db: impl PgExecutor<'_>,
    person: Option<&str>,
) -> sqlx::Result<Vec<(Grant, ApiToken)>> {
    sqlx::query(tokens!(active!(), " and ($1::text is null or case when g.robot_id is null then g.owner else t.created_by end = $1) order by g.token_id desc"))
        .bind(person)
        .fetch_all(db)
        .await?
        .iter()
        .map(token)
        .collect()
}

#[derive(Clone, Debug)]
pub struct Db {
    pool: PgPool,
}

impl Db {
    pub async fn connect(url: &Sensitive) -> anyhow::Result<Self> {
        // The administrator decides about TLS, not the default of the driver.
        if !names_sslmode(url.expose()) {
            anyhow::bail!(
                "the database URL does not name sslmode: end it with ?sslmode=verify-full, or with ?sslmode=disable for a connection without TLS"
            );
        }
        let options = PgConnectOptions::from_str(url.expose())
            .map_err(|_| anyhow::anyhow!("the database URL is not a PostgreSQL URL"))?;
        let pool = PgPoolOptions::new()
            .max_connections(10)
            .acquire_timeout(Duration::from_secs(10))
            .connect_with(options)
            .await?;
        franshub_store_pg::migrate(&pool).await?;
        let mut tx = pool.begin().await?;
        sqlx::query("select pg_advisory_xact_lock($1)")
            .bind(SCHEMA_LOCK)
            .execute(&mut *tx)
            .await?;
        for statement in SCHEMA
            .iter()
            .chain(crate::identity::SCHEMA)
            .chain(crate::logins::SCHEMA)
            .chain(crate::local::SCHEMA)
            .chain(crate::notices::SCHEMA)
            .chain(crate::names::SCHEMA)
        {
            sqlx::query(*statement).execute(&mut *tx).await?;
        }
        tx.commit().await?;
        Ok(Self { pool })
    }

    pub fn pool(&self) -> &PgPool {
        &self.pool
    }

    pub async fn ping(&self) -> bool {
        let q = sqlx::query("select 1").execute(&self.pool);
        matches!(
            tokio::time::timeout(Duration::from_secs(2), q).await,
            Ok(Ok(_))
        )
    }

    pub async fn creation_lock(&self) -> sqlx::Result<Transaction<'static, Postgres>> {
        self.locked(CREATE_LOCK).await
    }

    /// The same lock, or `None` when somebody has it.
    pub async fn try_creation_lock(&self) -> sqlx::Result<Option<Transaction<'static, Postgres>>> {
        let mut tx = self.pool.begin().await?;
        let alone: bool = sqlx::query_scalar("select pg_try_advisory_xact_lock($1)")
            .bind(CREATE_LOCK)
            .fetch_one(&mut *tx)
            .await?;
        Ok(alone.then_some(tx))
    }

    /// Whoever gives a name to an account has this lock, so that it goes to one account.
    pub async fn names_lock(&self) -> sqlx::Result<Transaction<'static, Postgres>> {
        self.locked(NAMES_LOCK).await
    }

    async fn locked(&self, key: i64) -> sqlx::Result<Transaction<'static, Postgres>> {
        let mut tx = self.pool.begin().await?;
        sqlx::query("set local lock_timeout = '15s'")
            .execute(&mut *tx)
            .await?;
        sqlx::query("select pg_advisory_xact_lock($1)")
            .bind(key)
            .execute(&mut *tx)
            .await?;
        Ok(tx)
    }

    /// Gives a token its rights. False when the access of its creator has ended, or all tokens of the owner were revoked,
    /// since the request read them. The locks have the order of every other change: the person, the robot, the grant.
    pub async fn insert_grant(
        &self,
        g: &Grant,
        (creator, epoch): (Uuid, i64),
        robot: Option<&Robot>,
    ) -> sqlx::Result<bool> {
        let mut tx = self.pool.begin().await?;
        let now: Option<i64> =
            sqlx::query_scalar("select epoch from console_people where id = $1 for share")
                .bind(creator)
                .fetch_optional(&mut *tx)
                .await?;
        if now != Some(epoch) {
            return Ok(false);
        }
        if let Some(robot) = robot {
            let now: Option<i64> =
                sqlx::query_scalar("select epoch from console_robots where id = $1 for share")
                    .bind(robot.id)
                    .fetch_optional(&mut *tx)
                    .await?;
            // A robot that is gone fails below, with its own answer.
            if now.is_some_and(|now| now != robot.epoch) {
                return Ok(false);
            }
        }
        sqlx::query("insert into console_token_grants (token_id, name, owner, groups, permissions, robot_id, person_id) values ($1, $2, $3, $4, $5, $6, $7)")
            .bind(g.token_id)
            .bind(&g.name)
            .bind(&g.owner)
            .bind(&g.groups)
            .bind(&g.permissions)
            .bind(g.robot_id)
            .bind(g.person_id)
            .execute(&mut *tx)
            .await?;
        tx.commit().await?;
        Ok(true)
    }

    pub async fn grant(&self, token_id: Uuid) -> sqlx::Result<Option<Grant>> {
        sqlx::query(grants!("g.token_id = $1"))
            .bind(token_id)
            .fetch_optional(&self.pool)
            .await?
            .as_ref()
            .map(grant)
            .transpose()
    }

    /// The grant of a token that works at this moment. The platform remembers a token for some seconds, so another replica
    /// may have revoked it.
    pub async fn live_grant(&self, token_id: Uuid) -> sqlx::Result<Option<Grant>> {
        sqlx::query(tokens!("g.token_id = $1 and ", active!()))
            .bind(token_id)
            .fetch_optional(&self.pool)
            .await?
            .as_ref()
            .map(grant)
            .transpose()
    }

    /// The tokens of one person or of all people: every active one, and those that have ended among the newest 10 000.
    pub async fn tokens(&self, owner: Option<&str>) -> sqlx::Result<Vec<(Grant, ApiToken)>> {
        sqlx::query(tokens!("g.robot_id is null and ($1::text is null or g.owner = $1) and (", active!(), " or g.token_id in (select n.token_id from console_token_grants n where n.robot_id is null and ($1::text is null or n.owner = $1) order by n.token_id desc limit 10000)) order by g.token_id desc"))
            .bind(owner)
            .fetch_all(&self.pool)
            .await?
            .iter()
            .map(token)
            .collect()
    }

    /// The tokens of robots, like those of people.
    pub async fn robot_tokens(&self, robots: &[Uuid]) -> sqlx::Result<Vec<(Grant, ApiToken)>> {
        sqlx::query(tokens!("g.robot_id = any($1) and (", active!(), " or g.token_id in (select n.token_id from console_token_grants n where n.robot_id = any($1) order by n.token_id desc limit 10000)) order by g.token_id desc"))
            .bind(robots)
            .fetch_all(&self.pool)
            .await?
            .iter()
            .map(token)
            .collect()
    }

    /// Every active token that a person holds, or everybody: their own ones, and those of robots that they created.
    pub async fn active_tokens(
        &self,
        person: Option<&str>,
    ) -> sqlx::Result<Vec<(Grant, ApiToken)>> {
        held_tokens(&self.pool, person).await
    }

    /// Every active token of a robot, whoever created it.
    pub async fn active_robot_tokens(&self, robot: Uuid) -> sqlx::Result<Vec<(Grant, ApiToken)>> {
        sqlx::query(tokens!(
            active!(),
            " and g.robot_id = $1 order by g.token_id desc"
        ))
        .bind(robot)
        .fetch_all(&self.pool)
        .await?
        .iter()
        .map(token)
        .collect()
    }

    pub async fn robots(&self) -> sqlx::Result<Vec<Robot>> {
        sqlx::query("select id, team, name, description, created_by, created_at, epoch from console_robots order by team, name")
            .fetch_all(&self.pool)
            .await?
            .iter()
            .map(robot)
            .collect()
    }

    pub async fn robot(&self, name: &RobotName) -> sqlx::Result<Option<Robot>> {
        sqlx::query("select id, team, name, description, created_by, created_at, epoch from console_robots where team = $1 and name = $2")
            .bind(&name.team)
            .bind(&name.name)
            .fetch_optional(&self.pool)
            .await?
            .as_ref()
            .map(robot)
            .transpose()
    }

    /// False when the team has a robot of that name.
    pub async fn insert_robot(&self, r: &Robot) -> sqlx::Result<bool> {
        let done = sqlx::query("insert into console_robots (id, team, name, description, created_by, created_at) values ($1, $2, $3, $4, $5, $6) on conflict (team, name) do nothing")
            .bind(r.id)
            .bind(&r.name.team)
            .bind(&r.name.name)
            .bind(&r.description)
            .bind(&r.created_by)
            .bind(r.created_at)
            .execute(&self.pool)
            .await?;
        Ok(done.rows_affected() == 1)
    }

    /// Its grants go with it, and no token works without a grant.
    pub async fn delete_robot(&self, id: Uuid) -> sqlx::Result<bool> {
        let done = sqlx::query("delete from console_robots where id = $1")
            .bind(id)
            .execute(&self.pool)
            .await?;
        Ok(done.rows_affected() == 1)
    }

    /// The live browser sessions of each person.
    pub async fn sessions(&self) -> sqlx::Result<Vec<(String, i64)>> {
        sqlx::query_as(
            "select name, count(*) from platform_sessions where expires_at > now() group by name",
        )
        .fetch_all(&self.pool)
        .await
    }

    /// Remembers when each cluster last had a Pod. A cluster that never had one counts from its creation.
    pub async fn note_activity(
        &self,
        uids: &[String],
        created: &[DateTime<Utc>],
        busy: &[bool],
        now: DateTime<Utc>,
    ) -> sqlx::Result<()> {
        sqlx::query("insert into console_cluster_activity (uid, pods_seen) select uid, case when busy then $4 else created end from unnest($1::text[], $2::timestamptz[], $3::boolean[]) as c (uid, created, busy) on conflict (uid) do update set pods_seen = greatest(console_cluster_activity.pods_seen, excluded.pods_seen)")
            .bind(uids)
            .bind(created)
            .bind(busy)
            .bind(now)
            .execute(&self.pool)
            .await?;
        sqlx::query("delete from console_cluster_activity where uid <> all($1)")
            .bind(uids)
            .execute(&self.pool)
            .await?;
        Ok(())
    }

    pub async fn activity(&self) -> sqlx::Result<Vec<(String, DateTime<Utc>)>> {
        sqlx::query_as("select uid, pods_seen from console_cluster_activity")
            .fetch_all(&self.pool)
            .await
    }

    pub async fn purge_grants(&self) -> sqlx::Result<u64> {
        Ok(sqlx::query("delete from console_token_grants g where g.created_at < now() - interval '1 day' and not exists (select 1 from platform_api_tokens t where t.id = g.token_id)")
            .execute(&self.pool)
            .await?
            .rows_affected())
    }
}
