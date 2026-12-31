mod client;
mod commands;
mod failure;
mod kubeconfig;
mod origin;
mod store;

use std::path::PathBuf;
use std::process::ExitCode;

use clap::{Parser, Subcommand};

/// The API of the exec plugins of kubectl. The console writes the same into its kubeconfig.
pub const EXEC_API: &str = "client.authentication.k8s.io/v1";

/// The commit of a release. `FASTCLUSTER_COMMIT` sets it at build time.
const COMMIT: &str = match option_env!("FASTCLUSTER_COMMIT") {
    Some(commit) => commit,
    None => "unknown",
};

const HELP: &str = "\
Environment:
  FC_TOKEN       a token of a person or a robot, in place of `fastcluster login`
  FC_TOKEN_FILE  a file with that token
  FC_CONSOLE     the console, when --console is missing. Needed with FC_TOKEN and
                 FC_TOKEN_FILE: the token goes to no other console

Exit codes: 1 failed, 2 wrong usage, 3 sign in, 4 not allowed, 5 not found, 6 try again later";

/// Virtual Kubernetes clusters of FastCluster: sign in, connect kubectl, create, keep and delete.
#[derive(Parser)]
#[command(name = "fastcluster", version, after_help = HELP)]
struct Cli {
    /// The console, such as https://console.example.com. Without it the one where you signed in last
    #[arg(long, global = true, value_name = "ORIGIN")]
    console: Option<String>,
    #[command(subcommand)]
    command: Command,
}

#[derive(Subcommand)]
enum Command {
    /// Sign in: shows a code that you confirm in a browser. Lasts 12 hours
    Login,
    /// End the sign-in and delete what is stored for it
    Logout,
    /// Add a cluster to the kubeconfig of kubectl and select it
    Kubeconfig {
        cluster: String,
        /// Write a file of its own instead; - is standard output
        #[arg(long, short, value_name = "FILE")]
        output: Option<PathBuf>,
    },
    /// Print a credential for a cluster; kubectl runs this
    Credential { cluster: String },
    /// Record that a cluster is still in use
    Keep { cluster: String },
    /// Create a cluster
    Create {
        cluster: String,
        /// Needed when there are several
        #[arg(long)]
        profile: Option<String>,
        /// The team that the cluster belongs to
        #[arg(long)]
        team: Option<String>,
        /// Wait until the cluster is ready
        #[arg(long)]
        wait: bool,
        /// How many seconds --wait lasts at most
        #[arg(long, value_name = "SECONDS", default_value_t = 600, requires = "wait")]
        timeout: u64,
    },
    /// Delete a cluster with its volumes and all data
    Delete {
        cluster: String,
        /// Do not ask for the name again
        #[arg(long)]
        yes: bool,
    },
    /// Print the version and the commit that it was built from
    Version,
}

fn main() -> ExitCode {
    let cli = Cli::parse();
    let session = commands::Session::new(cli.console);
    let done = match cli.command {
        Command::Login => session.login(),
        Command::Logout => session.logout(),
        Command::Kubeconfig { cluster, output } => session.kubeconfig(&cluster, output.as_deref()),
        Command::Credential { cluster } => session.credential(&cluster),
        Command::Keep { cluster } => session.keep(&cluster),
        Command::Create {
            cluster,
            profile,
            team,
            wait,
            timeout,
        } => session.create(&cluster, profile, team, wait.then_some(timeout)),
        Command::Delete { cluster, yes } => session.delete(&cluster, yes),
        Command::Version => {
            println!(
                "fastcluster {} (commit {COMMIT})",
                env!("CARGO_PKG_VERSION")
            );
            Ok(())
        }
    };
    match done {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("fastcluster: {}", e.message);
            ExitCode::from(e.code)
        }
    }
}
