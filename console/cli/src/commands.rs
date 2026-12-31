use std::io::{self, IsTerminal, Read, Write};
use std::path::Path;
use std::thread::sleep;
use std::time::{Duration, Instant};

use ring::digest::{SHA256, digest};
use serde_json::{Value, json};
use ureq::http::Method;

use crate::Format;
use crate::client::{Answer, Client, Identity, Source, unix};
use crate::failure::{
    Failure, NOT_FOUND, OTHER, REFUSED, Result, SIGN_IN, TRY_LATER, USAGE, clean, fail,
};
use crate::kubeconfig::{Kubeconfig, default_path};
use crate::origin::Origin;
use crate::store::{self, Content, Credential, Login, Secret, Store};
use crate::view::{self, Cluster};

/// A credential is not given out in its last minute.
const MARGIN: i64 = 60;
const POLL_CLUSTER: Duration = Duration::from_secs(3);
/// A new cluster can be blocked for a moment by what is left of the old one with its name, and a replica of the console can
/// still show the old one. Both pass by themselves within seconds, so only what stays for this long counts.
const MOMENT: Duration = Duration::from_secs(10);
/// How often `create` begins again when the cluster of the name goes, comes, or is blocked for a moment.
const ROUNDS: u32 = 5;
/// The program reads an answer up to a size that this many clusters never reach.
const PAGE: usize = 50;
/// The end of a list from a console that always has one more page.
const PAGES: usize = 200;

fn env(name: &str) -> Option<String> {
    std::env::var(name).ok()
}

fn failure(code: u8, message: impl Into<String>) -> Failure {
    Failure {
        code,
        message: message.into(),
    }
}

fn say(text: &str) {
    eprintln!("{text}");
}

fn print(text: &str) -> Result<()> {
    let mut out = io::stdout().lock();
    let done = out.write_all(text.as_bytes()).and_then(|()| out.flush());
    done.map_err(|e| failure(OTHER, format!("standard output: {e}")))
}

fn cluster_name(name: &str) -> Result<&str> {
    let plain = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-';
    if (1..=63).contains(&name.len()) && name.bytes().all(plain) && !name.starts_with('-') {
        return Ok(name);
    }
    fail(
        USAGE,
        "a cluster name has lowercase letters, digits and dashes",
    )
}

/// The token of the environment. An empty one is an error, because in a pipeline it means that a secret is missing.
fn token_from(env: &dyn Fn(&str) -> Option<String>) -> Result<Option<Identity>> {
    let (name, text) = match (env("FC_TOKEN"), env("FC_TOKEN_FILE")) {
        (Some(_), Some(_)) => return fail(USAGE, "set only one of FC_TOKEN and FC_TOKEN_FILE"),
        (None, None) => return Ok(None),
        (Some(token), None) => ("FC_TOKEN", token),
        (None, Some(path)) => {
            let read = || {
                let mut text = String::new();
                let file = std::fs::File::open(&path)?;
                file.take(64 * 1024).read_to_string(&mut text)?;
                io::Result::Ok(text)
            };
            let text = read().map_err(|e| failure(USAGE, format!("FC_TOKEN_FILE: {path}: {e}")))?;
            ("FC_TOKEN_FILE", text)
        }
    };
    let token = Secret::new(text.trim().to_string());
    if !token.plausible() {
        return fail(USAGE, format!("{name} is set but holds no token"));
    }
    Ok(Some(Identity {
        token,
        source: Source::Variable(name),
    }))
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

/// A kept credential serves only the same token at the same console.
fn key(origin: &Origin, cluster: &str, token: &Secret) -> String {
    let token = hex(digest(&SHA256, token.expose().as_bytes()).as_ref());
    format!("{} {cluster} {token}", origin.as_str())
}

fn forget(content: &mut Content, origin: &Origin, cluster: Option<&str>) {
    let prefix = match cluster {
        Some(cluster) => format!("{} {cluster} ", origin.as_str()),
        None => format!("{} ", origin.as_str()),
    };
    content.credentials.retain(|k, _| !k.starts_with(&prefix));
}

/// The name of this machine, for the page that confirms the sign-in and for the list of tokens.
fn machine() -> Option<String> {
    let name = if cfg!(windows) {
        env("COMPUTERNAME")?
    } else {
        let out = std::process::Command::new("uname")
            .arg("-n")
            .output()
            .ok()?;
        String::from_utf8(out.stdout).ok()?
    };
    let plain = |c: &char| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.');
    let name: String = name.chars().filter(plain).take(40).collect();
    Some(name).filter(|n| !n.is_empty())
}

pub struct Session {
    console: Option<String>,
    store: Option<Store>,
}

impl Session {
    pub fn new(console: Option<String>) -> Self {
        Self {
            console,
            store: Store::of_user(&env),
        }
    }

    fn store(&self) -> Result<&Store> {
        let store = self.store.as_ref();
        store.ok_or_else(|| failure(OTHER, "there is no home directory to store a sign-in in"))
    }

    fn content(&self) -> Content {
        self.store.as_ref().map(Store::read).unwrap_or_default()
    }

    /// The console of the option, of the environment, or of the last sign-in. A token of the environment goes only to
    /// the one in `FC_CONSOLE`, because a kubeconfig can name any other.
    fn origin(&self, token: Option<&Identity>) -> Result<Origin> {
        let variable = env("FC_CONSOLE").filter(|c| !c.trim().is_empty());
        let variable = variable.map(|c| Origin::parse(&c)).transpose()?;
        if let Some(Source::Variable(name)) = token.map(|t| &t.source)
            && variable.is_none()
        {
            return fail(
                USAGE,
                format!(
                    "{name} is set, but FC_CONSOLE is not. Set FC_CONSOLE to the console that the token is from, such as https://console.example.com"
                ),
            );
        }
        if let Some(text) = &self.console {
            let origin = Origin::parse(text)?;
            if token.is_some() && variable.as_ref() != Some(&origin) {
                return fail(
                    USAGE,
                    format!(
                        "the token of the environment is for the console in FC_CONSOLE and is not sent to {}",
                        origin.as_str()
                    ),
                );
            }
            return Ok(origin);
        }
        if let Some(origin) = variable {
            return Ok(origin);
        }
        match self.content().console {
            Some(last) => Origin::parse(&last),
            None => fail(USAGE, "name the console with --console or FC_CONSOLE"),
        }
    }

    fn signed_in(&self) -> Result<(Client, Identity)> {
        let token = token_from(&env)?;
        let origin = self.origin(token.as_ref())?;
        let who = match token {
            Some(who) => who,
            None => match self.content().logins.remove(origin.as_str()) {
                Some(login) if login.token.plausible() => Identity {
                    token: login.token,
                    source: Source::Login,
                },
                _ => {
                    return fail(
                        SIGN_IN,
                        format!(
                            "you are not signed in. Run: fastcluster login --console {}",
                            origin.as_str()
                        ),
                    );
                }
            },
        };
        Ok((Client::new(origin), who))
    }

    fn forget_credentials(&self, origin: &Origin, cluster: &str) {
        let held = self.content();
        let prefix = format!("{} {cluster} ", origin.as_str());
        if let Some(store) = &self.store
            && held.credentials.keys().any(|k| k.starts_with(&prefix))
        {
            let _ = store.update(|c| forget(c, origin, Some(cluster)));
        }
    }

    pub fn login(&self) -> Result<()> {
        let origin = self.origin(None)?;
        let store = self.store()?;
        let old = store.read().logins.remove(origin.as_str());
        let client = Client::new(origin);
        let start = client.send(
            Method::POST,
            "/api/v1/logins",
            None,
            Some(json!({"client": machine()})),
        )?;
        if start.text("code") == Some("sso_disabled") {
            return fail(
                OTHER,
                "this console signs nobody in. Set FC_TOKEN to a token that its administrator gave you",
            );
        }
        if start.status != 201 {
            return Err(client.refusal(&start, None));
        }
        let secret = start.text("secret").map(|s| Secret::new(s.into()));
        let secret = secret.filter(Secret::plausible);
        let code = start.text("userCode").filter(|c| {
            (4..=16).contains(&c.len()) && c.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
        });
        let number = |k: &str| start.body.get(k).and_then(Value::as_u64);
        let (Some(secret), Some(code), Some(lasts), Some(interval)) = (
            secret,
            code,
            number("expiresInSeconds"),
            number("intervalSeconds"),
        ) else {
            return Err(client.unexpected());
        };
        let lasts = lasts.min(3600);
        say(&format!(
            "Open {}/login in a browser and enter this code:\n\n    {code}\n\nIt works for {} minutes. Waiting for you to confirm it ...",
            client.origin.as_str(),
            lasts.div_ceil(60)
        ));
        let login = wait_for_login(
            &client,
            &secret,
            Duration::from_secs(lasts),
            Duration::from_secs(interval.clamp(1, 30)),
        )?;
        let (token, id) = (login.token.clone(), login.id.clone());
        let (name, end) = (login.name.clone(), login.expires_at.clone());
        let stored = store.update(|c| {
            forget(c, &client.origin, None);
            c.console = Some(client.origin.as_str().into());
            c.logins.insert(client.origin.as_str().into(), login);
        });
        if let Err(e) = stored {
            let _ = revoke(&client, &token, &id);
            return fail(
                OTHER,
                format!(
                    "the sign-in cannot be stored in {}: {e}",
                    store.file().display()
                ),
            );
        }
        if let Some(old) = old.filter(|o| o.id != id && o.token.plausible()) {
            let _ = revoke(&client, &old.token, &old.id);
        }
        say(&format!(
            "Signed in to {} as {} until {}.",
            client.origin.as_str(),
            clean(&name),
            clean(&end)
        ));
        if env("FC_TOKEN").or_else(|| env("FC_TOKEN_FILE")).is_some() {
            say("FC_TOKEN or FC_TOKEN_FILE is set and is used in place of this sign-in.");
        }
        Ok(())
    }

    pub fn logout(&self) -> Result<()> {
        let origin = self.origin(None)?;
        let store = self.store()?;
        let mut login = None;
        let done = store.update(|c| {
            login = c.logins.remove(origin.as_str());
            forget(c, &origin, None);
            if c.console.as_deref() == Some(origin.as_str()) {
                c.console = c.logins.keys().next().cloned();
            }
        });
        done.map_err(|e| failure(OTHER, format!("{}: {e}", store.file().display())))?;
        let Some(login) = login.filter(|l| l.token.plausible()) else {
            say(&format!("You were not signed in to {}.", origin.as_str()));
            return Ok(());
        };
        let client = Client::new(origin);
        revoke(&client, &login.token, &login.id).map_err(|e| Failure {
            code: e.code,
            message: format!(
                "the sign-in is deleted here, but the console did not end it: {}. It ends by itself at {}, or when you revoke it on the page Tokens",
                e.message,
                clean(&login.expires_at)
            ),
        })?;
        say(&format!("Signed out of {}.", client.origin.as_str()));
        Ok(())
    }

    pub fn kubeconfig(
        &self,
        cluster: &str,
        output: Option<&Path>,
        wait: Option<u64>,
    ) -> Result<()> {
        let cluster = cluster_name(cluster)?;
        let (client, who) = self.signed_in()?;
        if let Some(end) = wait.map(deadline).transpose()? {
            wait_until_ready(&client, &who, cluster, None, end)?;
        }
        let path = format!("/api/v1/clusters/{cluster}/kubeconfig");
        let answer = client.send(Method::GET, &path, Some(&who.token), None)?;
        if !(200..300).contains(&answer.status) {
            let mut e = client.refusal(&answer, Some(&who.source));
            if answer.text("code") == Some("kubeconfig_not_ready") {
                e.message = format!(
                    "{cluster} is not ready yet. Run: fastcluster kubeconfig {cluster} --wait"
                );
            }
            return Err(e);
        }
        let text = answer
            .text("kubeconfig")
            .ok_or_else(|| client.unexpected())?;
        let file = Kubeconfig::new(text, client.origin.as_str(), cluster)?;
        // A credential for an earlier cluster of the same name does not work for this one.
        self.forget_credentials(&client.origin, cluster);
        match output {
            Some(path) if path == Path::new("-") => print(file.text()),
            Some(path) => {
                file.write(path)?;
                say(&format!("Wrote {}.", path.display()));
                Ok(())
            }
            None => {
                let path = default_path(&env).ok_or_else(|| {
                    failure(
                        OTHER,
                        "there is no home directory; name a file with --output",
                    )
                })?;
                file.merge(&path)?;
                say(&format!(
                    "kubectl uses the cluster {cluster} now (context {} in {}).",
                    file.context,
                    path.display()
                ));
                Ok(())
            }
        }
    }

    /// Runs for every command of kubectl: nothing on standard output but the credential, and never a question.
    pub fn credential(&self, cluster: &str) -> Result<()> {
        let cluster = cluster_name(cluster)?;
        let (client, who) = self.signed_in()?;
        let key = key(&client.origin, cluster, &who.token);
        if let Some(c) = self.content().credential(&key) {
            return print_credential(c);
        }
        let _turn = self.store.as_ref().and_then(Store::turn);
        if let Some(c) = self.content().credential(&key) {
            return print_credential(c);
        }
        let path = format!("/api/v1/clusters/{cluster}/credential");
        let answer = client.call(Method::POST, &path, &who, None)?;
        let new = received(&answer, store::now()).ok_or_else(|| client.unexpected())?;
        let kept = match &self.store {
            Some(store) => store.update(|c| {
                c.credentials.insert(key, new.clone());
            }),
            None => Ok(()),
        };
        if let Err(e) = kept {
            say(&format!(
                "fastcluster: the credential is not kept for the next command: {e}"
            ));
        }
        if let Some(end) = answer
            .body
            .get("clusterEnds")
            .and_then(|e| end_of(e, "at", "reason"))
        {
            say(&format!("fastcluster: the cluster {cluster} {end}"));
        }
        print_credential(&new)
    }

    pub fn keep(&self, cluster: &str) -> Result<()> {
        let cluster = cluster_name(cluster)?;
        let (client, who) = self.signed_in()?;
        let path = format!("/api/v1/clusters/{cluster}/keep");
        let answer = client.call(Method::POST, &path, &who, None)?;
        say(&format!(
            "The console has recorded that {cluster} is still in use."
        ));
        if let Some(end) = end_of(&answer.body, "expiresAt", "expiryReason") {
            say(&format!("It {end}"));
        }
        Ok(())
    }

    pub fn list(&self, format: Format) -> Result<()> {
        let (client, who) = self.signed_in()?;
        let (mut items, mut after) = (Vec::<Cluster>::new(), String::new());
        let mut pages = 0;
        let (stale_since, now) = loop {
            pages += 1;
            if pages > PAGES {
                return fail(
                    OTHER,
                    format!(
                        "the console lists more than {} clusters, and the program stops there. Look at them in the console",
                        PAGE * PAGES
                    ),
                );
            }
            let path = format!("/api/v1/clusters?limit={PAGE}&after={after}");
            let answer = client.call(Method::GET, &path, &who, None)?;
            let page = answer.body["items"].as_array();
            let page = page.ok_or_else(|| client.unexpected())?;
            for c in page {
                items.push(Cluster::read(c).ok_or_else(|| client.unexpected())?);
            }
            match answer.text("next") {
                Some(next) if cluster_name(next).is_ok() && next > after.as_str() => {
                    after = next.into();
                }
                Some(_) => return Err(client.unexpected()),
                None => {
                    let stale = answer.text("staleSince").map(clean);
                    break (stale, answer.date.unwrap_or_else(store::now));
                }
            }
        };
        if let Some(since) = &stale_since {
            say(&format!(
                "The console has lost sight of the clusters. This is how they were at {since}."
            ));
        }
        if format == Format::Json {
            return print_json(&view::List { items, stale_since });
        }
        if items.is_empty() {
            say("There are no clusters that you may see.");
            return Ok(());
        }
        print(&view::table(&items, now))
    }

    pub fn get(&self, cluster: &str, format: Format) -> Result<()> {
        let cluster = cluster_name(cluster)?;
        let (client, who) = self.signed_in()?;
        let found = look(&client, &who, cluster)?;
        match format {
            Format::Json => print_json(&found),
            Format::Text => print(&view::text(&found, end_of_cluster(&found).as_deref())),
        }
    }

    pub fn create(
        &self,
        cluster: &str,
        profile: Option<String>,
        team: Option<String>,
        reuse: bool,
        wait: bool,
        timeout: u64,
    ) -> Result<()> {
        let cluster = cluster_name(cluster)?;
        let end = deadline(timeout)?;
        let (client, who) = self.signed_in()?;
        let profile = match profile {
            Some(profile) => profile,
            None => only_profile(&client, &who)?,
        };
        let mut body = json!({"name": cluster, "profile": profile});
        if let Some(team) = &team {
            body["team"] = json!(team);
        }
        let (mut found, mut is_new, mut stuck) = (None, false, None);
        for round in 0..ROUNDS {
            if round > 0 {
                sleep(POLL_CLUSTER);
            }
            let answer = client.send(
                Method::POST,
                "/api/v1/clusters",
                Some(&who.token),
                Some(body.clone()),
            )?;
            let yours = answer.text("code") == Some("already_yours");
            let deleting = answer.body["details"]["deleting"] == true;
            stuck = None;
            match answer.status {
                200..300 => {
                    found = Some(Cluster::read(&answer.body).unwrap_or_default());
                    is_new = true;
                    break;
                }
                409 if yours && deleting && !(reuse || wait) => {
                    return fail(
                        TRY_LATER,
                        format!(
                            "your old cluster {cluster} is still being deleted. Try again when it is gone, or add --reuse or --wait"
                        ),
                    );
                }
                409 if yours && deleting => {
                    say(&format!(
                        "Your old cluster {cluster} is still being deleted. Waiting until it is gone ..."
                    ));
                    wait_until_gone(&client, &who, cluster, end, |c| !c.deleting)?;
                }
                409 if yours && reuse => match look(&client, &who, cluster) {
                    // It has gone since, or this is an old picture of it.
                    Err(e) if e.code == NOT_FOUND => {}
                    Ok(c) if c.deleting => {}
                    Err(e) => return Err(e),
                    Ok(c) => {
                        if let Some(what) = c.differs(&profile, team.as_deref()) {
                            return fail(
                                REFUSED,
                                format!(
                                    "{cluster} exists, but {}. Choose another name, or delete it first",
                                    clean(&what)
                                ),
                            );
                        }
                        if let Some(why) = c.stuck() {
                            stuck = Some(format!("{cluster} exists, but {why}"));
                            continue;
                        }
                        if c.ends_soon(answer.date.unwrap_or_else(store::now)) {
                            let first = match c.idle() {
                                true => format!("fastcluster keep {cluster}, or "),
                                false => String::new(),
                            };
                            return fail(
                                REFUSED,
                                format!(
                                    "{cluster} exists, but it {} That is too soon to use it again. First run: {first}fastcluster delete {cluster} --wait",
                                    end_of_cluster(&c).unwrap_or_else(|| "ends.".into())
                                ),
                            );
                        }
                        found = Some(c);
                        break;
                    }
                },
                409 if yours => {
                    return fail(
                        REFUSED,
                        format!("you already have the cluster {cluster}. Add --reuse to take it"),
                    );
                }
                400 if answer.text("code") == Some("team_required") => {
                    return Err(choose_team(&client, &who));
                }
                _ => return Err(client.refusal(&answer, Some(&who.source))),
            }
        }
        if let Some(why) = stuck {
            return fail(REFUSED, why);
        }
        let Some(found) = found else {
            return fail(
                TRY_LATER,
                format!("{cluster} is being deleted or created by somebody else. Try again soon"),
            );
        };
        // A credential for an earlier cluster of the same name does not work for this one.
        self.forget_credentials(&client.origin, cluster);
        let what = match is_new {
            true => "is created",
            false => "exists and is used again",
        };
        let mut ready = found.ready();
        if wait && !ready {
            say(&format!("{cluster} {what}. Waiting until it is ready ..."));
            wait_until_ready(&client, &who, cluster, found.created(), end)?;
            say(&format!("{cluster} is ready."));
            ready = true;
        } else {
            say(&format!("{cluster} {what}."));
        }
        if let Some(end) = end_of_cluster(&found).filter(|_| !is_new) {
            say(&format!("It {end}"));
        }
        let flag = if ready { "" } else { " --wait" };
        say(&format!(
            "Connect with: fastcluster kubeconfig {cluster}{flag}"
        ));
        Ok(())
    }

    pub fn delete(&self, cluster: &str, yes: bool, wait: Option<u64>) -> Result<()> {
        let cluster = cluster_name(cluster)?;
        let end = wait.map(deadline).transpose()?;
        let (client, who) = self.signed_in()?;
        if !yes {
            confirm(cluster)?;
        }
        // The deletion does not depend on this look. Without it a new cluster of the name could pass for the old one.
        let old = end.and_then(|_| look(&client, &who, cluster).ok());
        let path = format!("/api/v1/clusters/{cluster}");
        client.call(Method::DELETE, &path, &who, None)?;
        self.forget_credentials(&client.origin, cluster);
        say(&format!("{cluster} is being deleted."));
        if let Some(end) = end {
            let old = old.and_then(|c| c.created());
            wait_until_gone(&client, &who, cluster, end, |c| {
                old.is_some() && c.created() > old
            })?;
            say(&format!("{cluster} is gone."));
        }
        Ok(())
    }
}

fn confirm(cluster: &str) -> Result<()> {
    if !io::stdin().is_terminal() {
        return fail(
            USAGE,
            format!("this deletes {cluster} with its data. Repeat the command with --yes"),
        );
    }
    eprint!("This deletes {cluster} with its volumes and all data. Type its name to go on: ");
    let mut typed = String::new();
    let read = io::stdin().read_line(&mut typed);
    if read.is_ok() && typed.trim() == cluster {
        return Ok(());
    }
    fail(OTHER, "the name is not the same; nothing is deleted")
}

fn revoke(client: &Client, token: &Secret, id: &str) -> Result<()> {
    let plain = |b: u8| b.is_ascii_alphanumeric() || b == b'-';
    if id.is_empty() || !id.bytes().all(plain) {
        return Err(client.unexpected());
    }
    let path = format!("/api/v1/tokens/{id}");
    let answer = client.send(Method::DELETE, &path, Some(token), None)?;
    match (answer.status, answer.text("code")) {
        // It had ended before.
        (200..300, _) | (401, Some("unauthorized")) => Ok(()),
        _ => Err(client.refusal(&answer, Some(&Source::Login))),
    }
}

/// Asks until the person has decided. The network may fail in between.
fn wait_for_login(
    client: &Client,
    secret: &Secret,
    lasts: Duration,
    interval: Duration,
) -> Result<Login> {
    let end = Instant::now() + lasts;
    let mut pause = interval;
    while Instant::now() < end {
        sleep(pause);
        pause = interval;
        let body = json!({"secret": secret.expose()});
        let a = match client.send(Method::POST, "/api/v1/logins/token", None, Some(body)) {
            Ok(a) => a,
            Err(e) if e.code == TRY_LATER => continue,
            Err(e) => return Err(e),
        };
        match a.status {
            202 => {}
            200 => return login_of(&a).ok_or_else(|| client.unexpected()),
            429 | 502..=504 => {
                pause =
                    Duration::from_secs(a.retry_after.unwrap_or(0).clamp(interval.as_secs(), 60));
            }
            404 if a.text("code").is_some() => {
                return fail(SIGN_IN, "the code has expired. Run fastcluster login again");
            }
            403 if a.text("code") == Some("login_refused") => {
                return fail(SIGN_IN, "the sign-in was refused in the browser");
            }
            401 if a.text("code") == Some("sign_in_again") => {
                return fail(
                    SIGN_IN,
                    format!(
                        "your organisation has not confirmed your account within the last hour. Sign in at {} in a browser, then run fastcluster login again",
                        client.origin.as_str()
                    ),
                );
            }
            401 => {
                return fail(
                    SIGN_IN,
                    "your access changed while you signed in. Run fastcluster login again",
                );
            }
            _ => return Err(client.refusal(&a, None)),
        }
    }
    fail(
        SIGN_IN,
        "nobody confirmed the code in time. Run fastcluster login again",
    )
}

fn login_of(a: &Answer) -> Option<Login> {
    let info = a.body.get("info")?;
    let field = |k: &str| Some(info.get(k)?.as_str()?.to_string());
    let token = Secret::new(a.text("token")?.into());
    Some(Login {
        token: Some(token).filter(Secret::plausible)?,
        id: field("id")?,
        name: field("owner")?,
        expires_at: field("expiresAt")?,
    })
}

/// The end by the clock of this machine, which may differ from the clock of the console.
fn received(a: &Answer, now: i64) -> Option<Credential> {
    let token = Secret::new(a.text("token")?.into());
    let expires_at = a.text("expiresAt")?;
    let left = unix(expires_at)? - a.date.unwrap_or(now);
    Some(Credential {
        token: Some(token).filter(Secret::plausible)?,
        expires_at: expires_at.into(),
        until: now + left - MARGIN,
    })
}

/// When a cluster is deleted and what helps, on one line.
fn end_of(v: &Value, at: &str, reason: &str) -> Option<String> {
    let at = v.get(at)?.as_str()?;
    unix(at)?;
    let what = match v.get(reason)?.as_str()? {
        "Idle" => "unless somebody uses or keeps it before",
        "MaxAge" => "because of its age; nothing moves that end, so copy what you need",
        _ => return None,
    };
    Some(format!("is deleted at {} {what}.", clean(at)))
}

fn print_credential(c: &Credential) -> Result<()> {
    let answer = json!({
        "apiVersion": crate::EXEC_API,
        "kind": "ExecCredential",
        "status": {"token": c.token.expose(), "expirationTimestamp": c.expires_at},
    });
    print(&format!("{answer}\n"))
}

fn print_json<T: serde::Serialize>(value: &T) -> Result<()> {
    let text = serde_json::to_string_pretty(value);
    print(&format!(
        "{}\n",
        text.map_err(|e| failure(OTHER, e.to_string()))?
    ))
}

fn deadline(seconds: u64) -> Result<Instant> {
    let end = Instant::now().checked_add(Duration::from_secs(seconds));
    end.ok_or_else(|| failure(USAGE, "--timeout is too long"))
}

fn look(client: &Client, who: &Identity, cluster: &str) -> Result<Cluster> {
    let path = format!("/api/v1/clusters/{cluster}");
    let answer = client.call(Method::GET, &path, who, None)?;
    Cluster::read(&answer.body).ok_or_else(|| client.unexpected())
}

fn end_of_cluster(c: &Cluster) -> Option<String> {
    let end = json!({"at": c.expires_at, "reason": c.expiry_reason});
    end_of(&end, "at", "reason")
}

fn choose_team(client: &Client, who: &Identity) -> Failure {
    let answer = client.call(Method::GET, "/api/v1/teams", who, None);
    let teams = answer.map(|a| a.body["items"].as_array().cloned().unwrap_or_default());
    let teams = teams.unwrap_or_default();
    let open = teams.iter().filter(|t| t["create"] == true);
    let names: Vec<&str> = open.filter_map(|t| t["name"].as_str()).collect();
    let text = match names[..] {
        [] => "this console wants a team for every cluster, and it names none where you may create one".into(),
        _ => format!("choose a team with --team: {}", clean(&names.join(", "))),
    };
    failure(USAGE, text)
}

fn only_profile(client: &Client, who: &Identity) -> Result<String> {
    let answer = client.call(Method::GET, "/api/v1/profiles", who, None)?;
    let items = answer.body["items"].as_array().cloned().unwrap_or_default();
    let names: Vec<&str> = items.iter().filter_map(|p| p["name"].as_str()).collect();
    match names[..] {
        [only] => Ok(only.into()),
        _ => fail(
            USAGE,
            format!(
                "choose a profile with --profile: {}",
                clean(&names.join(", "))
            ),
        ),
    }
}

/// `created` is the time of the cluster that is meant. A replica of the console can show an older one of the name for a
/// moment.
fn wait_until_ready(
    client: &Client,
    who: &Identity,
    cluster: &str,
    created: Option<i64>,
    end: Instant,
) -> Result<()> {
    let mut last = String::from("no state yet");
    let (mut blocked, mut deleting) = (None, None);
    let lasts =
        |since: &mut Option<Instant>| since.get_or_insert_with(Instant::now).elapsed() >= MOMENT;
    loop {
        match look(client, who, cluster) {
            Ok(c) if created.is_some() && c.created() < created => {}
            Ok(c) if c.deleting => {
                if lasts(&mut deleting) {
                    return fail(NOT_FOUND, format!("{cluster} is being deleted"));
                }
            }
            Ok(c) if c.ready() => return Ok(()),
            Ok(c) => {
                let state = c.why();
                if state != last {
                    say(&format!("  {state}"));
                    last = state;
                }
                if !c.blocked() {
                    blocked = None;
                } else if lasts(&mut blocked) {
                    return fail(
                        REFUSED,
                        format!(
                            "{cluster} cannot start: {last}. When that is solved it starts by itself. To give up, run: fastcluster delete {cluster}"
                        ),
                    );
                }
            }
            Err(e) if e.code == TRY_LATER => {}
            Err(e) => return Err(e),
        }
        if Instant::now() >= end {
            return fail(TRY_LATER, format!("{cluster} is not ready yet: {last}"));
        }
        sleep(POLL_CLUSTER);
    }
}

/// `another` tells a new cluster of the name from the one that goes.
fn wait_until_gone(
    client: &Client,
    who: &Identity,
    cluster: &str,
    end: Instant,
    another: impl Fn(&Cluster) -> bool,
) -> Result<()> {
    loop {
        match look(client, who, cluster) {
            Ok(c) if another(&c) => return Ok(()),
            Err(e) if e.code == NOT_FOUND => return Ok(()),
            Ok(_) => {}
            Err(e) if e.code == TRY_LATER => {}
            Err(e) => {
                return fail(
                    e.code,
                    format!(
                        "{cluster} is being deleted, but the program cannot see when it is gone: {}",
                        e.message
                    ),
                );
            }
        }
        if Instant::now() >= end {
            return fail(TRY_LATER, format!("{cluster} is still being deleted"));
        }
        sleep(POLL_CLUSTER);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn vars(list: &[(&str, &str)]) -> impl Fn(&str) -> Option<String> {
        let list: Vec<(String, String)> = list
            .iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect();
        move |k| list.iter().find(|(n, _)| n == k).map(|(_, v)| v.clone())
    }

    #[test]
    fn a_missing_secret_of_a_pipeline_is_an_error_and_not_another_identity() {
        assert!(token_from(&vars(&[])).unwrap().is_none());
        let who = token_from(&vars(&[("FC_TOKEN", " fc_abcdefgh\n")])).unwrap();
        assert_eq!(who.unwrap().token.expose(), "fc_abcdefgh");
        for bad in [
            &[("FC_TOKEN", "")][..],
            &[("FC_TOKEN", "fc_abc defgh")],
            &[("FC_TOKEN", "fc_abc\r\nX-Other: 1")],
            &[("FC_TOKEN_FILE", "")],
            &[("FC_TOKEN_FILE", "/no/such/file")],
            &[("FC_TOKEN", "fc_abcdefgh"), ("FC_TOKEN_FILE", "/x")],
        ] {
            let e = token_from(&vars(bad)).unwrap_err();
            assert_eq!(e.code, USAGE, "{bad:?}");
            assert!(!e.message.contains("fc_abc"), "{}", e.message);
        }
    }

    #[test]
    fn a_kept_credential_belongs_to_one_token_cluster_and_console() {
        let one = |origin: &str, cluster: &str, token: &str| {
            let origin = Origin::parse(origin).unwrap();
            key(&origin, cluster, &Secret::new(token.into()))
        };
        let a = one("https://a.example.com", "demo", "fc_1");
        assert!(!a.contains("fc_1"));
        for other in [
            one("https://b.example.com", "demo", "fc_1"),
            one("https://a.example.com", "demo2", "fc_1"),
            one("https://a.example.com", "demo", "fc_2"),
        ] {
            assert_ne!(a, other);
        }
    }

    #[test]
    fn the_end_follows_the_clock_of_the_console() {
        let answer = |date| Answer {
            status: 200,
            body: json!({"token": "aaaa.bbbb.cccc", "expiresAt": "1970-01-01T01:10:00Z"}),
            retry_after: None,
            date,
        };
        let end = |date, now| received(&answer(date), now).unwrap().until;
        assert_eq!(end(Some(3600), 3600), 4200 - MARGIN);
        assert_eq!(end(Some(3600), 0), 600 - MARGIN, "a clock that is behind");
        assert_eq!(end(None, 3600), 4200 - MARGIN);
        assert!(
            received(
                &Answer {
                    body: json!({"token": "a b c d e f g"}),
                    ..answer(None)
                },
                0
            )
            .is_none()
        );
    }

    #[test]
    fn the_end_of_a_cluster_is_one_line_without_foreign_text() {
        let line =
            |at: &str, reason: &str| end_of(&json!({"at": at, "reason": reason}), "at", "reason");
        let end = "2026-01-02T03:04:05Z";
        let age = line(end, "MaxAge").unwrap();
        assert!(age.contains(end) && age.contains("nothing moves"), "{age}");
        assert!(line(end, "Idle").unwrap().contains("keeps it"));
        assert_eq!(line(end, "Other"), None);
        assert_eq!(line("soon\nfake: line", "Idle"), None);
        assert_eq!(end_of(&Value::Null, "at", "reason"), None);
    }

    #[test]
    fn a_name_cannot_change_the_path() {
        for bad in [
            "",
            "-x",
            "a/b",
            "..",
            "a?b",
            "A",
            "a%2fb",
            "a b",
            &"a".repeat(64),
        ] {
            assert!(cluster_name(bad).is_err(), "{bad}");
        }
        assert!(cluster_name("demo-1").is_ok());
    }
}
