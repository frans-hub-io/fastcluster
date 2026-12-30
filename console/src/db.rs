use std::str::FromStr;
use std::time::Duration;

use chrono::{DateTime, Utc};
use sqlx::postgres::{PgConnectOptions, PgPoolOptions};
use sqlx::{PgPool, Postgres, Row, Transaction};
use uuid::Uuid;

use crate::model::Sensitive;

const SCHEMA_LOCK: i64 = 0x6661_7374_636c_7501;
const CREATE_LOCK: i64 = 0x6661_7374_636c_7502;

const SCHEMA: &[&str] = &[
    "create table if not exists console_token_grants (token_id uuid primary key, name text not null, owner text not null, groups text[] not null, permissions text[] not null, created_at timestamptz not null default now())",
    "create index if not exists console_token_grants_owner on console_token_grants (owner)",
    "create table if not exists console_cluster_activity (uid text primary key, pods_seen timestamptz not null)",
];

#[derive(Clone, Debug)]
pub struct Grant {
    pub token_id: Uuid,
    pub name: String,
    pub owner: String,
    pub groups: Vec<String>,
    pub permissions: Vec<String>,
}

fn grant(r: &sqlx::postgres::PgRow) -> sqlx::Result<Grant> {
    Ok(Grant {
        token_id: r.try_get("token_id")?,
        name: r.try_get("name")?,
        owner: r.try_get("owner")?,
        groups: r.try_get("groups")?,
        permissions: r.try_get("permissions")?,
    })
}

#[derive(Clone, Debug)]
pub struct Db {
    pool: PgPool,
}

impl Db {
    pub async fn connect(url: &Sensitive) -> anyhow::Result<Self> {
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
        for statement in SCHEMA {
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

    pub async fn insert_grant(&self, g: &Grant) -> sqlx::Result<()> {
        sqlx::query("insert into console_token_grants (token_id, name, owner, groups, permissions) values ($1, $2, $3, $4, $5)")
            .bind(g.token_id)
            .bind(&g.name)
            .bind(&g.owner)
            .bind(&g.groups)
            .bind(&g.permissions)
            .execute(&self.pool)
            .await?;
        Ok(())
    }

    pub async fn grant(&self, token_id: Uuid) -> sqlx::Result<Option<Grant>> {
        sqlx::query("select token_id, name, owner, groups, permissions from console_token_grants where token_id = $1")
            .bind(token_id)
            .fetch_optional(&self.pool)
            .await?
            .as_ref()
            .map(grant)
            .transpose()
    }

    pub async fn grants(&self, owner: Option<&str>) -> sqlx::Result<Vec<Grant>> {
        sqlx::query("select token_id, name, owner, groups, permissions from console_token_grants where $1::text is null or owner = $1 order by token_id desc limit 10000")
            .bind(owner)
            .fetch_all(&self.pool)
            .await?
            .iter()
            .map(grant)
            .collect()
    }

    /// Runs at every request of a signed-in person, because any replica may have stored a token since the last one.
    pub async fn narrow_owner_groups(&self, owner: &str, groups: &[String]) -> sqlx::Result<()> {
        sqlx::query(
            "update console_token_grants set groups = array(select unnest(groups) intersect select unnest($2::text[])) where owner = $1 and not groups <@ $2::text[]",
        )
        .bind(owner)
        .bind(groups)
        .execute(&self.pool)
        .await?;
        Ok(())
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
