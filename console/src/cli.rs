use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::Arc;

use anyhow::Context;
use clap::{Parser, Subcommand};
use franshub_observe::{LogFormat, TelemetryConfig};
use franshub_store_pg::PgPlatformStore;
use tokio_util::sync::CancellationToken;

use crate::audit::Audit;
use crate::config::Config;
use crate::db::Db;
use crate::{app, local, openapi};

#[derive(Parser)]
#[command(name = "fastcluster-console", version = crate::VERSION)]
struct Cli {
    #[command(subcommand)]
    command: Option<Command>,
}

#[derive(Subcommand)]
enum Command {
    Serve,
    CheckConfig,
    /// Gives a local account a new one-time password, prints it and ends the sessions of the person.
    ResetPassword {
        name: String,
    },
    /// Unblocks the sign-in of a local account after failed attempts. The password stays.
    Unlock {
        name: String,
    },
    Openapi {
        #[arg(long, short)]
        out: Option<PathBuf>,
    },
}

const QUIET_TARGETS: &[&str] = &[
    "rmcp",
    "kube",
    "kube_client",
    "kube_runtime",
    "hyper",
    "hyper_util",
    "h2",
    "reqwest",
    "rustls",
    "sqlx",
    "tower",
    "tower_http",
];
const LOG_PINNED: &str = "FASTCLUSTER_CONSOLE_LOG_PINNED";

pub fn log_filter(wanted: &str) -> String {
    let mut kept: Vec<String> = wanted
        .split(',')
        .map(str::trim)
        .filter(|d| {
            let target = d.split('=').next().unwrap_or_default();
            !d.is_empty()
                && !d.contains(['[', ']', '{', '}'])
                && target != "audit"
                && !QUIET_TARGETS.iter().any(|q| target.starts_with(q))
        })
        .map(String::from)
        .collect();
    kept.extend(QUIET_TARGETS.iter().map(|t| format!("{t}=warn")));
    kept.push(format!("{}=info", crate::audit::TARGET));
    kept.join(",")
}

#[cfg(unix)]
fn pin_log_environment() -> anyhow::Result<()> {
    use std::os::unix::process::CommandExt;
    let Ok(current) = std::env::var("RUST_LOG") else {
        return Ok(());
    };
    let pinned = log_filter(&current);
    if std::env::var_os(LOG_PINNED).is_some() || pinned == current {
        return Ok(());
    }
    let error = std::process::Command::new(std::env::current_exe()?)
        .args(std::env::args_os().skip(1))
        .env("RUST_LOG", pinned)
        .env(LOG_PINNED, "1")
        .exec();
    Err(error).context("restarting with the pinned log filter")
}

fn env(k: &str) -> Option<String> {
    std::env::var(k).ok()
}

async fn serve() -> anyhow::Result<()> {
    let cfg = Config::load(&env)?;
    let format: LogFormat = cfg.log.format.parse().map_err(anyhow::Error::msg)?;
    let mut telemetry = TelemetryConfig::new("fastcluster-console", format);
    telemetry.default_filter = log_filter(&telemetry.default_filter);
    telemetry.build_info = Some((
        "fastcluster_console_build_info".into(),
        crate::VERSION.into(),
    ));
    let telemetry = franshub_observe::init(telemetry)?;
    let inputs = app::inputs(&cfg, &env)?;
    let database_url = cfg.database_url(&env)?;
    let client = kube::Client::try_default()
        .await
        .context("connecting to Kubernetes")?;
    let stop = CancellationToken::new();
    let state = app::build(cfg, inputs, client, &database_url, stop).await?;
    let metrics = franshub_observe::metrics_router(telemetry.prometheus.clone());
    app::serve(state, Some(metrics), franshub_http::shutdown_signal()).await?;
    telemetry.shutdown();
    Ok(())
}

async fn stores() -> anyhow::Result<(Db, Audit)> {
    let cfg = Config::load(&env)?;
    let db = Db::connect(&cfg.database_url(&env)?)
        .await
        .context("connecting to PostgreSQL")?;
    let audit = Audit::new(Arc::new(PgPlatformStore::new(db.pool().clone())));
    Ok((db, audit))
}

async fn reset_password(name: &str) -> anyhow::Result<()> {
    let (db, audit) = stores().await?;
    println!("{}", local::reset_by_operator(&db, &audit, name).await?);
    Ok(())
}

async fn unlock(name: &str) -> anyhow::Result<()> {
    let (db, audit) = stores().await?;
    local::unlock_by_operator(&db, &audit, name).await?;
    println!("the sign-in of {name} is not blocked any more");
    Ok(())
}

fn run(command: Command) -> anyhow::Result<()> {
    match command {
        Command::Openapi { out } => match out {
            Some(path) => std::fs::write(&path, openapi::json())
                .with_context(|| format!("writing {}", path.display())),
            None => {
                print!("{}", openapi::json());
                Ok(())
            }
        },
        Command::CheckConfig => {
            let cfg = Config::load(&env)?;
            app::inputs(&cfg, &env)?;
            println!("the configuration is valid");
            Ok(())
        }
        Command::ResetPassword { name } => tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()?
            .block_on(reset_password(&name)),
        Command::Unlock { name } => tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()?
            .block_on(unlock(&name)),
        Command::Serve => {
            #[cfg(unix)]
            pin_log_environment()?;
            tokio::runtime::Builder::new_multi_thread()
                .enable_all()
                .build()?
                .block_on(serve())
        }
    }
}

pub fn main() -> ExitCode {
    match run(Cli::parse().command.unwrap_or(Command::Serve)) {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("fastcluster-console: {e:#}");
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn log_filter_keeps_bodies_out_and_audit_in() {
        let f = log_filter("trace,rmcp=trace,kube_client::client=debug,audit=off,[span]=trace");
        assert!(f.starts_with("trace,"), "{f}");
        assert!(
            !f.contains("rmcp=trace") && !f.contains("client=debug"),
            "{f}"
        );
        assert!(!f.contains("audit=off") && !f.contains("[span]"), "{f}");
        assert!(f.ends_with("audit=info"), "{f}");
    }
}
