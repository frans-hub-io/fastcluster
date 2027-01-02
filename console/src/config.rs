use std::collections::{BTreeMap, BTreeSet};
use std::net::SocketAddr;
use std::path::PathBuf;

use anyhow::{Context, bail};
use chrono::TimeDelta;
use ipnet::IpNet;
use serde::Deserialize;
use url::Url;

use crate::crd::KUBERNETES_VERSIONS;
use crate::model::{
    Budget, Egress, Routing, Sensitive, StorageClass, SupportContact, VolumePolicy,
};
use crate::quantity::parse_milli;

pub const ENV_CONFIG: &str = "FASTCLUSTER_CONSOLE_CONFIG";
pub const ENV_PREFIX: &str = "FASTCLUSTER_CONSOLE_";
pub const ENV_DATABASE_URL: &str = "FASTCLUSTER_CONSOLE_DATABASE_URL";
pub const ENV_DATABASE_URL_FILE: &str = "FASTCLUSTER_CONSOLE_DATABASE_URL_FILE";
pub const DEFAULT_CONFIG_PATH: &str = "/etc/fastcluster-console/config.yaml";

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Config {
    pub server: Server,
    #[serde(default)]
    pub database: Database,
    pub access: Access,
    #[serde(default)]
    pub sign_in: SignIn,
    #[serde(default)]
    pub credentials: Credentials,
    #[serde(default)]
    pub applications: Applications,
    #[serde(default)]
    pub tokens: Tokens,
    #[serde(default)]
    pub audit: Audit,
    #[serde(default)]
    pub log: Log,
    #[serde(default)]
    #[serde(deserialize_with = "notifications")]
    pub notifications: Notifications,
    /// How long an hour of a lifetime lasts. Less than 60 only to rehearse the end of clusters; the operator has the same.
    #[serde(default = "full_hour")]
    pub lifetime_hour_minutes: u32,
    pub profiles: Vec<Profile>,
    pub limits: Limits,
    /// Shows administrators what the nodes can allocate. Needs the right to list nodes.
    #[serde(default = "yes")]
    pub host_capacity: bool,
    #[serde(default)]
    pub support: Support,
}

/// Who helps the users. Shown to everybody who opens the console, also before the sign-in.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Support {
    pub text: Option<String>,
    pub url: Option<String>,
}

impl Support {
    /// An empty value is a missing one, as the chart writes it.
    pub fn contact(&self) -> SupportContact {
        let set = |v: &Option<String>| v.clone().filter(|v| !v.is_empty());
        SupportContact {
            text: set(&self.text),
            url: set(&self.url),
        }
    }

    fn validate(&self) -> anyhow::Result<()> {
        let contact = self.contact();
        if let Some(text) = contact.text
            && (text.chars().count() > 200 || text.chars().any(char::is_control))
        {
            bail!("support.text: one line of at most 200 characters");
        }
        if let Some(url) = contact.url {
            let u = Url::parse(&url).ok().filter(|u| {
                let web =
                    u.scheme() == "https" && u.username().is_empty() && u.password().is_none();
                (web || u.scheme() == "mailto") && url.len() <= 500
            });
            if u.is_none() {
                bail!("support.url: an https or a mailto address, without credentials");
            }
        }
        Ok(())
    }
}

fn full_hour() -> u32 {
    60
}
fn yes() -> bool {
    true
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Server {
    #[serde(default = "listen")]
    pub listen: SocketAddr,
    #[serde(default = "ops_listen")]
    pub ops_listen: SocketAddr,
    pub public_url: Url,
    #[serde(default)]
    pub allowed_hosts: Vec<String>,
    #[serde(default)]
    pub allowed_origins: Vec<String>,
    #[serde(default)]
    pub trusted_proxies: Vec<IpNet>,
    pub tls: Option<Tls>,
    #[serde(default = "request_timeout")]
    pub request_timeout_seconds: u64,
    #[serde(default = "max_concurrent")]
    pub max_concurrent_requests: usize,
    #[serde(default = "failures")]
    pub auth_failures_per_minute: u32,
}

fn listen() -> SocketAddr {
    SocketAddr::from(([0, 0, 0, 0], 8080))
}
fn ops_listen() -> SocketAddr {
    SocketAddr::from(([0, 0, 0, 0], 9090))
}
fn request_timeout() -> u64 {
    30
}
fn max_concurrent() -> usize {
    256
}
fn failures() -> u32 {
    30
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Tls {
    pub cert_file: PathBuf,
    pub key_file: PathBuf,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Database {
    pub url_file: Option<PathBuf>,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Access {
    pub file: PathBuf,
    pub static_tokens_file: Option<PathBuf>,
}

/// How people sign in, next to the identity provider, which the environment describes.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct SignIn {
    /// Accounts with a password that the console keeps.
    pub local: Option<LocalAccounts>,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct LocalAccounts {
    /// The account that exists from the start.
    pub first_administrator: Option<FirstAdministrator>,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct FirstAdministrator {
    pub name: String,
    /// The file with the one-time password.
    pub password_file: PathBuf,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Credentials {
    /// The key of the operator that signs credentials for virtual clusters.
    pub key_file: Option<PathBuf>,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Applications {
    /// The domain of application addresses that the operator has. Without it the console shows no address.
    pub domain: Option<String>,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields, default)]
pub struct Tokens {
    pub max_days: u32,
}

impl Default for Tokens {
    fn default() -> Self {
        Self { max_days: 90 }
    }
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields, default)]
pub struct Audit {
    pub retention_days: u32,
}

impl Default for Audit {
    fn default() -> Self {
        Self {
            retention_days: 180,
        }
    }
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields, default)]
pub struct Log {
    pub format: String,
}

impl Default for Log {
    fn default() -> Self {
        Self {
            format: "json".into(),
        }
    }
}

/// An address in the wrong place must not get into an error, so none of the text does.
fn notifications<'de, D: serde::Deserializer<'de>>(d: D) -> Result<Notifications, D::Error> {
    let value = serde_yaml_ng::Value::deserialize(d)?;
    serde_yaml_ng::from_value(value).map_err(|_| {
        serde::de::Error::custom(
            "notifications: takes `webhook` with `url`, `secretFile` and, if needed, `caFile`",
        )
    })
}

fn sensitive<'de, D: serde::Deserializer<'de>>(d: D) -> Result<Sensitive, D::Error> {
    String::deserialize(d).map(Sensitive::new)
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Notifications {
    pub webhook: Option<Webhook>,
}

/// Where the console says that a cluster ends soon or has ended.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Webhook {
    /// May hold a secret, so no error shows it.
    #[serde(deserialize_with = "sensitive")]
    pub url: Sensitive,
    /// The key of the signature. Read again for every message.
    pub secret_file: PathBuf,
    /// Further certificate authorities as PEM.
    pub ca_file: Option<PathBuf>,
}

impl Webhook {
    pub fn address(&self) -> anyhow::Result<Url> {
        let Ok(u) = Url::parse(self.url.expose()) else {
            bail!("notifications.webhook.url: is not an address");
        };
        let loopback = matches!(u.host_str(), Some("localhost" | "127.0.0.1" | "[::1]"));
        if !(u.scheme() == "https" || (u.scheme() == "http" && loopback)) {
            bail!("notifications.webhook.url: must be https (http only for localhost)");
        }
        if !u.username().is_empty() || u.password().is_some() {
            bail!("notifications.webhook.url: must not have credentials");
        }
        Ok(u)
    }
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Profile {
    pub name: String,
    #[serde(default)]
    pub description: String,
    pub budget: Budget,
    pub max_age: String,
    #[serde(default)]
    pub idle_timeout: Option<String>,
    #[serde(default = "versions")]
    pub versions: Vec<String>,
    #[serde(default = "pod_security")]
    pub pod_security: String,
    #[serde(default)]
    pub storage_classes: Vec<StorageClass>,
    #[serde(default)]
    pub volumes: VolumePolicy,
    /// Has no default: the administrator decides about the internet for every profile.
    pub egress: Egress,
    #[serde(default)]
    pub routing: Routing,
}

fn versions() -> Vec<String> {
    KUBERNETES_VERSIONS.iter().map(|v| v.to_string()).collect()
}
fn pod_security() -> String {
    "baseline".into()
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Limits {
    pub clusters_per_owner: u32,
    pub total_per_owner: TotalLimits,
    #[serde(default)]
    pub clusters_per_team: u32,
    #[serde(default)]
    pub total_per_team: TotalLimits,
    #[serde(default)]
    pub teams: BTreeMap<String, TeamLimit>,
    /// How many names of deleted clusters one person, team or robot keeps before it gets no further name.
    #[serde(default = "reserved_names")]
    pub reserved_names_per_owner: u32,
    /// Refuses a cluster without a team, for everybody.
    #[serde(default)]
    pub require_team: bool,
}

fn reserved_names() -> u32 {
    200
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct TeamLimit {
    pub clusters: u32,
    pub cpu: String,
    pub memory: String,
    pub storage: String,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct TotalLimits {
    pub cpu: String,
    pub memory: String,
    pub storage: String,
}

impl Default for TotalLimits {
    fn default() -> Self {
        let none = || "0".to_string();
        Self {
            cpu: none(),
            memory: none(),
            storage: none(),
        }
    }
}

pub fn ttl_seconds(ttl: &str) -> Option<i64> {
    let (number, unit) = ttl.split_at_checked(ttl.len().checked_sub(1)?)?;
    let unit = match unit {
        "h" => 3600,
        "d" => 86_400,
        _ => return None,
    };
    if number.is_empty()
        || number.len() > 6
        || number.starts_with('0')
        || !number.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    Some(number.parse::<i64>().ok()? * unit)
}

pub fn dns_label(s: &str) -> bool {
    let b = s.as_bytes();
    let edge = |c: u8| c.is_ascii_lowercase() || c.is_ascii_digit();
    !b.is_empty()
        && b.len() <= 63
        && b.iter().all(|&c| edge(c) || c == b'-')
        && edge(b[0])
        && edge(b[b.len() - 1])
}

fn dns_subdomain(s: &str) -> bool {
    s.len() <= 253 && s.split('.').all(dns_label)
}

/// Ranges that no profile opens, as in the validation of the resource.
pub const NEVER_OPENED: [&str; 9] = [
    "0.0.0.0/8",
    "127.0.0.0/8",
    "169.254.0.0/16",
    "224.0.0.0/4",
    "240.0.0.0/4",
    "::/128",
    "::1/128",
    "fe80::/10",
    "ff00::/8",
];

/// The rules of the resource, so that a mistake shows at start and not when somebody creates a cluster.
fn check_egress(egress: &Egress, at: &str) -> anyhow::Result<()> {
    if egress.allow.len() > 32 {
        bail!("{at}: egress.allow has at most 32 entries");
    }
    for range in &egress.allow {
        let at = format!("{at}: egress.allow `{}`", range.cidr);
        let net = range.cidr.parse::<IpNet>().ok().filter(|net| {
            let mapped = matches!(net, IpNet::V6(v6) if v6.network().to_ipv4_mapped().is_some());
            !mapped && net.trunc().to_string() == range.cidr
        });
        let Some(net) = net else {
            bail!("{at}: is not a network address in canonical form, such as 198.51.100.0/24");
        };
        for closed in NEVER_OPENED {
            let closed: IpNet = closed.parse()?;
            if closed.contains(&net) || net.contains(&closed) {
                bail!(
                    "{at}: unspecified, loopback, link-local, multicast and reserved addresses are never opened"
                );
            }
        }
        if range.ports.len() > 8 {
            bail!("{at}: at most 8 ports");
        }
        for p in &range.ports {
            if p.port == 0 || p.end_port.is_some_and(|end| end < p.port) {
                bail!("{at}: port is 1 to 65535, and endPort is not below it");
            }
        }
    }
    Ok(())
}

fn positive(raw: &str, what: &str) -> anyhow::Result<()> {
    match parse_milli(raw) {
        Some(v) if v > 0 => Ok(()),
        _ => bail!("{what}: `{raw}` is not a positive quantity"),
    }
}

fn not_negative(raw: &str, what: &str) -> anyhow::Result<()> {
    match parse_milli(raw) {
        Some(v) if v >= 0 => Ok(()),
        _ => bail!("{what}: `{raw}` is not a quantity"),
    }
}

impl Config {
    pub fn load(env: &dyn Fn(&str) -> Option<String>) -> anyhow::Result<Self> {
        let path = env(ENV_CONFIG)
            .filter(|v| !v.is_empty())
            .unwrap_or_else(|| DEFAULT_CONFIG_PATH.into());
        let text = std::fs::read_to_string(&path).with_context(|| format!("reading {path}"))?;
        let c: Config =
            serde_yaml_ng::from_str(&text).with_context(|| format!("parsing {path}"))?;
        c.validate().with_context(|| path.clone())?;
        Ok(c)
    }

    /// How long an hour of a lifetime lasts.
    pub fn lifetime_hour(&self) -> TimeDelta {
        TimeDelta::minutes(i64::from(self.lifetime_hour_minutes))
    }

    pub fn validate(&self) -> anyhow::Result<()> {
        let u = &self.server.public_url;
        // Not localhost: the program does not send a token to a name without https.
        let loopback = matches!(u.host_str(), Some("127.0.0.1" | "[::1]"));
        if !(u.scheme() == "https" || (u.scheme() == "http" && loopback)) {
            bail!("server.publicUrl: must be https (http only for 127.0.0.1 and [::1])");
        }
        if u.path() != "/" || u.query().is_some() || !u.username().is_empty() {
            bail!("server.publicUrl: must be an origin without path, query or credentials");
        }
        if let Some(domain) = &self.applications.domain {
            if !dns_subdomain(domain) {
                bail!("applications.domain: is not a domain");
            }
            let host = u.host_str().unwrap_or_default().trim_end_matches('.');
            if format!(".{host}").ends_with(&format!(".{domain}")) {
                bail!(
                    "server.publicUrl: must not be inside applications.domain, because a cluster could have the same address"
                );
            }
        }
        if self.server.request_timeout_seconds == 0 || self.server.max_concurrent_requests == 0 {
            bail!("server: the request timeout and concurrency limit must be positive");
        }
        if !(1..=365).contains(&self.tokens.max_days) {
            bail!("tokens.maxDays: 1 to 365");
        }
        if self.audit.retention_days == 0 {
            bail!("audit.retentionDays: at least 1");
        }
        if let Some(w) = &self.notifications.webhook {
            w.address()?;
        }
        self.support.validate()?;
        if !(1..=60).contains(&self.lifetime_hour_minutes) {
            bail!("lifetimeHourMinutes: 1 to 60");
        }
        if self.profiles.is_empty() {
            bail!("profiles: at least one is needed");
        }
        let mut names = BTreeSet::new();
        for p in &self.profiles {
            let at = format!("profile `{}`", p.name);
            if !dns_label(&p.name) || !names.insert(p.name.as_str()) {
                bail!("{at}: names are unique DNS labels");
            }
            let b = &p.budget;
            positive(&b.cpu, &at)?;
            positive(&b.memory, &at)?;
            match parse_milli(&b.storage) {
                Some(0) => {}
                Some(v) if v > 0 => {
                    if p.storage_classes.is_empty() {
                        bail!(
                            "{at}: the budget has storage but storageClasses is empty, so no volume could be created; name a class or set storage to 0"
                        );
                    }
                }
                _ => bail!("{at}: `{}` is not a quantity", b.storage),
            }
            if p.volumes != VolumePolicy::Delete {
                bail!(
                    "{at}: `volumes: Retain` is not possible: kept volumes count against no limit. Leave volumes out, and let an administrator create such a cluster with kubectl"
                );
            }
            let mut classes = BTreeSet::new();
            if p.storage_classes.len() > 20
                || p.storage_classes.iter().filter(|c| c.default).count() > 1
                || !p
                    .storage_classes
                    .iter()
                    .all(|c| dns_subdomain(&c.name) && classes.insert(c.name.as_str()))
            {
                bail!(
                    "{at}: storageClasses has at most 20 different StorageClass names, one of them the default"
                );
            }
            positive(&b.ephemeral_storage, &at)?;
            if !(1..=10_000).contains(&b.pods) {
                bail!("{at}: pods must be 1 to 10000");
            }
            if let Some(d) = &p.idle_timeout
                && ttl_seconds(d)
                    .zip(ttl_seconds(&p.max_age))
                    .is_none_or(|(d, m)| d > m)
            {
                bail!("{at}: idleTimeout is hours or days, at most maxAge");
            }
            if ttl_seconds(&p.max_age).is_none() {
                bail!("{at}: maxAge is hours or days, such as 8h or 30d");
            }
            if p.versions.is_empty()
                || p.versions
                    .iter()
                    .any(|v| !KUBERNETES_VERSIONS.contains(&v.as_str()))
            {
                bail!(
                    "{at}: versions must be from {}",
                    KUBERNETES_VERSIONS.join(", ")
                );
            }
            if !matches!(p.pod_security.as_str(), "baseline" | "restricted") {
                bail!("{at}: podSecurity is baseline or restricted");
            }
            check_egress(&p.egress, &at)?;
        }
        let t = &self.limits.total_per_owner;
        positive(&t.cpu, "limits.totalPerOwner.cpu")?;
        positive(&t.memory, "limits.totalPerOwner.memory")?;
        positive(&t.storage, "limits.totalPerOwner.storage")?;
        let t = &self.limits.total_per_team;
        not_negative(&t.cpu, "limits.totalPerTeam.cpu")?;
        not_negative(&t.memory, "limits.totalPerTeam.memory")?;
        not_negative(&t.storage, "limits.totalPerTeam.storage")?;
        if self.limits.reserved_names_per_owner == 0 {
            bail!("limits.reservedNamesPerOwner: at least 1");
        }
        for (team, l) in &self.limits.teams {
            let at = format!("limits.teams.{team}");
            if !dns_label(team) {
                bail!("{at}: a team name is a DNS label");
            }
            for v in [&l.cpu, &l.memory, &l.storage] {
                not_negative(v, &at)?;
            }
        }
        Ok(())
    }

    /// Teams come from the access bindings, so they can be checked only together with them.
    pub fn validate_teams(&self, teams: &BTreeSet<String>) -> anyhow::Result<()> {
        if self.limits.require_team && teams.is_empty() {
            bail!(
                "limits.requireTeam: no access binding names a team, so nobody could create a cluster"
            );
        }
        for team in teams {
            if !dns_label(team) {
                bail!(
                    "access: the team `{team}` is not a DNS label, so no cluster can belong to it"
                );
            }
            if self.limits.clusters_per_team == 0 && !self.limits.teams.contains_key(team) {
                bail!("limits: set clustersPerTeam and totalPerTeam, or teams.{team}");
            }
        }
        Ok(())
    }

    pub fn origin(&self) -> String {
        self.server.public_url.origin().ascii_serialization()
    }

    pub fn allowed_origins(&self) -> Vec<String> {
        let mut v = vec![self.origin()];
        v.extend(self.server.allowed_origins.iter().cloned());
        v
    }

    pub fn database_url(&self, env: &dyn Fn(&str) -> Option<String>) -> anyhow::Result<Sensitive> {
        if let Some(v) = env(ENV_DATABASE_URL).filter(|v| !v.is_empty()) {
            return Ok(Sensitive::new(v));
        }
        let file = env(ENV_DATABASE_URL_FILE)
            .map(PathBuf::from)
            .or_else(|| self.database.url_file.clone())
            .with_context(|| format!("set {ENV_DATABASE_URL} or database.urlFile"))?;
        let text = std::fs::read_to_string(&file)
            .with_context(|| format!("reading {}", file.display()))?;
        Ok(Sensitive::new(text.trim().to_string()))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn profile(storage: &str, rest: &str) -> anyhow::Result<()> {
        let yaml = format!(
            "{{server: {{publicUrl: 'https://a.example'}}, access: {{file: x}}, limits: {{clustersPerOwner: 1, totalPerOwner: {{cpu: '1', memory: 1Gi, storage: 1Gi}}}}, profiles: [{{name: p, maxAge: 1d, budget: {{cpu: '1', memory: 1Gi, storage: '{storage}', pods: 1}}, egress: {{internet: true}}, {rest}}}]}}"
        );
        serde_yaml_ng::from_str::<Config>(&yaml)?.validate()
    }

    #[test]
    fn a_profile_with_storage_needs_a_class() {
        let e = profile("1Gi", "").unwrap_err().to_string();
        assert!(e.contains("storageClasses is empty"), "{e}");
        assert!(profile("1Gi", "storageClasses: []").is_err());
        profile("0", "").unwrap();
        profile(
            "1Gi",
            "storageClasses: [{name: fast.ssd}, {name: slow, default: true}]",
        )
        .unwrap();
        for bad in [
            "storageClasses: [{name: a}, {name: a}]",
            "storageClasses: [{name: a, default: true}, {name: b, default: true}]",
            "storageClasses: [{name: 'A b'}]",
            "volumes: Keep, storageClasses: [{name: a}]",
        ] {
            assert!(profile("1Gi", bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn the_public_url_is_one_that_the_program_accepts() {
        let check = |url: &str| {
            let text = format!(
                "{{server: {{publicUrl: '{url}'}}, access: {{file: x}}, limits: {{clustersPerOwner: 1, totalPerOwner: {{cpu: '1', memory: 1Gi, storage: 1Gi}}}}, profiles: []}}"
            );
            let config: Config = serde_yaml_ng::from_str(&text).unwrap();
            config.validate().unwrap_err().to_string()
        };
        for url in [
            "https://a.example",
            "http://127.0.0.1:8080",
            "http://[::1]:8080",
        ] {
            assert!(!check(url).contains("publicUrl"), "{url}");
        }
        for url in [
            "http://localhost:8080",
            "http://a.example",
            "https://a.example/b",
        ] {
            assert!(check(url).contains("publicUrl"), "{url}");
        }
    }

    #[test]
    fn the_idle_timeout_is_not_above_the_age() {
        profile("0", "idleTimeout: 24h").unwrap();
        for bad in [
            "idleTimeout: 25h",
            "idleTimeout: 1w",
            "maxTtl: 1d",
            "defaultTtl: 1d",
        ] {
            assert!(profile("0", bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn the_support_contact_is_one_line_and_a_safe_address() {
        let contact = |text: &str, url: &str| {
            let support = Support {
                text: Some(text.into()),
                url: Some(url.into()),
            };
            support.validate().map(|()| support.contact())
        };
        for url in [
            "https://help.example.com/fastcluster",
            "mailto:platform@example.com",
        ] {
            let c = contact("Ask the platform team", url).unwrap();
            assert_eq!(c.url.as_deref(), Some(url));
        }
        let none = contact("", "").unwrap();
        assert!(none.text.is_none() && none.url.is_none());
        for url in [
            "http://help.example.com",
            "javascript:alert(1)",
            "https://a:b@help.example.com",
            "help.example.com",
        ] {
            assert!(contact("a", url).is_err(), "{url}");
        }
        assert!(contact("two\nlines", "").is_err());
        assert!(contact(&"a".repeat(201), "").is_err());
    }

    #[test]
    fn a_webhook_is_encrypted_and_its_address_has_no_credentials() {
        let check = |webhook: &str| {
            let yaml = format!(
                "{{server: {{publicUrl: 'https://a.example'}}, access: {{file: x}}, limits: {{clustersPerOwner: 1, totalPerOwner: {{cpu: '1', memory: 1Gi, storage: 1Gi}}}}, profiles: [{{name: p, maxAge: 1d, budget: {{cpu: '1', memory: 1Gi, storage: '0', pods: 1}}, egress: {{internet: true}}}}], notifications: {{webhook: {webhook}}}}}"
            );
            serde_yaml_ng::from_str::<Config>(&yaml)?.validate()
        };
        check("{url: 'https://hooks.example.com/a?b=c', secretFile: x}").unwrap();
        check("{url: 'http://127.0.0.1:8080', secretFile: x}").unwrap();
        for bad in [
            "{url: 'http://hooks.example.com', secretFile: x}",
            "{url: 'ftp://hooks.example.com', secretFile: x}",
            "{url: 'https://a:b@hooks.example.com', secretFile: x}",
            "{url: 'https://hooks.example.com'}",
            "{url: 'https://hooks.example.com', secretFile: x, secret: y}",
            "{secretFile: x}",
        ] {
            assert!(check(bad).is_err(), "{bad}");
        }
        for bad in [
            "{url: 'https//hooks.example.com/PRIVATE', secretFile: x}",
            "{url: 'https://hooks.example.com:PRIVATE/', secretFile: x}",
            "{url: 'PRIVATE://hooks.example.com', secretFile: x}",
            "{url: ['PRIVATE'], secretFile: x}",
            "{url: {PRIVATE: x}, secretFile: x}",
            "{url: x, secretFile: [PRIVATE]}",
            "{PRIVATE: x}",
            "'https://hooks.example.com/PRIVATE'",
            "['https://hooks.example.com/PRIVATE']",
        ] {
            let e = format!("{:?}", check(bad).unwrap_err());
            assert!(
                e.contains("notifications") && !e.to_lowercase().contains("private"),
                "{e}"
            );
        }
    }

    #[test]
    fn a_profile_deletes_its_volumes_and_cannot_keep_them() {
        let p: Profile = serde_yaml_ng::from_str(
            "{name: p, maxAge: 1d, budget: {cpu: '1', memory: 1Gi, storage: '0', pods: 1}, egress: {internet: false}}",
        )
        .unwrap();
        assert_eq!(p.volumes, VolumePolicy::Delete);
        profile("0", "volumes: Delete").unwrap();
        let e = profile("0", "volumes: Retain").unwrap_err().to_string();
        assert!(e.contains("`volumes: Retain` is not possible"), "{e}");
    }

    #[test]
    fn a_profile_says_what_its_pods_may_reach() {
        let check = |rest: &str| {
            let yaml = format!(
                "{{server: {{publicUrl: 'https://a.example'}}, access: {{file: x}}, limits: {{clustersPerOwner: 1, totalPerOwner: {{cpu: '1', memory: 1Gi, storage: 1Gi}}}}, profiles: [{{name: p, maxAge: 1d, budget: {{cpu: '1', memory: 1Gi, storage: '0', pods: 1}}{rest}}}]}}"
            );
            serde_yaml_ng::from_str::<Config>(&yaml)?.validate()
        };
        for (missing, field) in [
            ("", "egress"),
            (", routing: {gateway: Shared}", "egress"),
            (", egress: {}", "internet"),
            (", egress: {allow: [{cidr: 198.51.100.0/24}]}", "internet"),
        ] {
            let e = format!("{:#}", check(missing).unwrap_err());
            assert!(e.contains(&format!("missing field `{field}`")), "{e}");
        }
        for bad in ["null", "~", "'true'", "1"] {
            assert!(
                check(&format!(", egress: {{internet: {bad}}}")).is_err(),
                "{bad}"
            );
        }
        for good in [
            "",
            ", routing: {}",
            ", routing: {gateway: None}",
            ", routing: {gateway: Shared}",
        ] {
            check(&format!(", egress: {{internet: false}}{good}")).unwrap();
        }
        for bad in ["{gateway: shared}", "{gateway: ''}", "{domain: x}"] {
            let rest = format!(", egress: {{internet: false}}, routing: {bad}");
            assert!(check(&rest).is_err(), "{bad}");
        }
        let allow = |list: &str| check(&format!(", egress: {{internet: false, allow: [{list}]}}"));
        for good in [
            "{cidr: 198.51.100.0/24}",
            "{cidr: 203.0.113.7/32, ports: [{protocol: TCP, port: 5432}, {protocol: UDP, port: 8000, endPort: 8099}]}",
            "{cidr: '2001:db8::/32'}",
        ] {
            allow(good).unwrap();
        }
        for bad in [
            "{cidr: 198.51.100.1/24}",
            "{cidr: 198.51.100.0}",
            "{cidr: 198.51.100.0/024}",
            "{cidr: '2001:DB8::/32'}",
            "{cidr: '2001:db8:0::/48'}",
            "{cidr: '::ffff:198.51.100.0/120'}",
            "{cidr: '::ffff:c633:6400/120'}",
            "{cidr: example.com}",
            "{cidr: 0.0.0.0/0}",
            "{cidr: '::/0'}",
            "{cidr: 127.0.0.1/32}",
            "{cidr: 169.254.169.254/32}",
            "{cidr: 'fe80::/64'}",
            "{cidr: 224.0.0.0/3}",
            "{cidr: 198.51.100.0/24, ports: [{port: 443}]}",
            "{cidr: 198.51.100.0/24, ports: [{protocol: tcp, port: 443}]}",
            "{cidr: 198.51.100.0/24, ports: [{protocol: SCTP, port: 443}]}",
            "{cidr: 198.51.100.0/24, ports: [{protocol: TCP, port: 0}]}",
            "{cidr: 198.51.100.0/24, ports: [{protocol: TCP, port: 65536}]}",
            "{cidr: 198.51.100.0/24, ports: [{protocol: TCP, port: 2, endPort: 1}]}",
            "{cidr: 198.51.100.0/24, note: x}",
            "{ports: []}",
        ] {
            assert!(allow(bad).is_err(), "{bad}");
        }
        let many = |n: usize, one: &str| vec![one; n].join(", ");
        allow(&many(32, "{cidr: 198.51.100.0/24}")).unwrap();
        assert!(allow(&many(33, "{cidr: 198.51.100.0/24}")).is_err());
        let ports = |n| {
            let ports = many(n, "{protocol: TCP, port: 1}");
            allow(&format!("{{cidr: 198.51.100.0/24, ports: [{ports}]}}"))
        };
        ports(8).unwrap();
        assert!(ports(9).is_err());
    }

    #[test]
    fn a_required_team_has_to_exist() {
        let mut c: Config = serde_yaml_ng::from_str(
            "{server: {publicUrl: 'https://a.example'}, access: {file: x}, profiles: [], limits: {clustersPerOwner: 1, clustersPerTeam: 1, totalPerOwner: {cpu: '1', memory: 1Gi, storage: 1Gi}}}",
        )
        .unwrap();
        assert!(!c.limits.require_team);
        c.validate_teams(&BTreeSet::new()).unwrap();
        c.limits.require_team = true;
        assert!(c.validate_teams(&BTreeSet::new()).is_err());
        c.validate_teams(&BTreeSet::from(["payments".into()]))
            .unwrap();
    }

    #[test]
    fn the_console_is_not_below_the_domain_of_applications() {
        let check = |host: &str, domain: &str| {
            let c: Config = serde_yaml_ng::from_str(&format!(
                "{{server: {{publicUrl: 'https://{host}'}}, access: {{file: x}}, applications: {{domain: '{domain}'}}, limits: {{clustersPerOwner: 1, totalPerOwner: {{cpu: '1', memory: 1Gi, storage: 1Gi}}}}, profiles: [{{name: p, maxAge: 1d, budget: {{cpu: '1', memory: 1Gi, storage: '0', pods: 1}}, egress: {{internet: true}}}}]}}"
            ))
            .unwrap();
            c.validate().map_err(|e| e.to_string())
        };
        for good in ["console.example.com", "myapps.example.com"] {
            check(good, "apps.example.com").unwrap();
        }
        for bad in [
            "apps.example.com",
            "console.apps.example.com",
            "console.apps.example.com.",
            "a.b.apps.example.com:8443",
        ] {
            let e = check(bad, "apps.example.com").unwrap_err();
            assert!(e.contains("must not be inside applications.domain"), "{e}");
        }
        for bad in ["", "Apps.example.com", "*.example.com", "a..b"] {
            let e = check("console.example.com", bad).unwrap_err();
            assert!(e.contains("is not a domain"), "{e}");
        }
    }
}
