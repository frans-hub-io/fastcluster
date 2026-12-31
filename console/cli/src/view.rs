//! What `list` and `get` print. The JSON is documented in docs/console.md: fields are added to it, never removed or changed.

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::client::unix;
use crate::failure::plain;

const WIDTH: usize = 80;
/// Where the values of `get` start.
const INDENT: usize = 14;
/// `create --reuse` leaves a cluster alone that ends sooner than this, in seconds. The first command of kubectl moves an
/// end for idleness, so that one needs less.
const LEAST: i64 = 60 * 60;
const LEAST_IDLE: i64 = 5 * 60;
/// The conditions that say something to a user of a cluster, and the status that they have when all is well.
const CONDITIONS: [(&str, &str); 7] = [
    ("Ready", "True"),
    ("NamespaceConflict", "False"),
    ("Expiring", "False"),
    ("SyncPaused", "False"),
    ("HostObjectsHeld", "False"),
    ("EgressApplied", "True"),
    ("RoutingReady", "True"),
];

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Cluster {
    pub name: String,
    pub phase: Option<String>,
    pub deleting: bool,
    pub owner: String,
    pub owner_kind: String,
    pub own: bool,
    pub team: Option<String>,
    pub profile: Option<String>,
    pub endpoint: Option<String>,
    pub applications: Option<Applications>,
    pub created_at: Option<String>,
    pub expires_at: Option<String>,
    pub expiry_reason: Option<String>,
    pub conditions: Vec<Condition>,
}

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default)]
pub struct Applications {
    pub domain: Option<String>,
    pub hostnames: Vec<String>,
    pub count: i64,
}

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Condition {
    pub r#type: String,
    pub status: String,
    pub reason: String,
    pub message: String,
    pub last_transition_time: Option<String>,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub struct List {
    pub items: Vec<Cluster>,
    pub stale_since: Option<String>,
}

fn tidy(v: &mut Value) {
    match v {
        Value::String(s) => *s = plain(s).collect(),
        Value::Array(list) => list.iter_mut().for_each(tidy),
        Value::Object(map) => map.values_mut().for_each(tidy),
        _ => {}
    }
}

impl Cluster {
    /// `None` when this is no cluster.
    pub fn read(body: &Value) -> Option<Self> {
        let mut body = body.clone();
        tidy(&mut body);
        let mut c: Self = serde_json::from_value(body).ok()?;
        c.conditions
            .retain(|c| CONDITIONS.iter().any(|(kind, _)| *kind == c.r#type));
        (!c.name.is_empty()).then_some(c)
    }

    fn condition(&self, kind: &str) -> Option<&Condition> {
        self.conditions.iter().find(|c| c.r#type == kind)
    }

    /// The phase stays `Ready` while a cluster that worked before is down.
    pub fn ready(&self) -> bool {
        let down = self.condition("Ready").is_some_and(|c| c.status == "False");
        !self.deleting && self.phase.as_deref() == Some("Ready") && !down
    }

    pub fn blocked(&self) -> bool {
        self.phase.as_deref() == Some("Blocked")
    }

    /// Why the cluster does not work before somebody does something about it. One that only does not answer can come back.
    pub fn stuck(&self) -> Option<String> {
        let paused = self.condition("SyncPaused");
        if let Some(c) = paused.filter(|c| c.status == "True") {
            let message: String = c.message.chars().take(300).collect();
            return Some(format!(
                "is paused: {message}. An administrator has to look at it; do not delete it before its data is safe"
            ));
        }
        self.blocked().then(|| {
            format!(
                "cannot start: {}. To give it up, run: fastcluster delete {} --wait",
                self.why(),
                self.name
            )
        })
    }

    /// Whether too little time is left to begin something in this cluster. One with a short life needs half of it.
    pub fn ends_soon(&self, now: i64) -> bool {
        let Some(at) = self.expires_at.as_deref().and_then(unix) else {
            return false;
        };
        let least = if self.idle() { LEAST_IDLE } else { LEAST };
        let half = self.created().map_or(least, |from| (at - from) / 2);
        at - now < least.min(half)
    }

    /// Whether use moves the end.
    pub fn idle(&self) -> bool {
        self.expiry_reason.as_deref() == Some("Idle")
    }

    fn state(&self) -> &str {
        match self.phase.as_deref() {
            _ if self.deleting => "Deleting",
            None => "Starting",
            Some("Ready") if !self.ready() => "Not ready",
            Some(phase) => phase,
        }
    }

    /// The state and what the operator says about it.
    pub fn why(&self) -> String {
        let why = self.condition("Ready").map(|c| c.message.as_str());
        let text = format!("{} {}", self.state(), why.unwrap_or_default());
        text.trim().chars().take(300).collect()
    }

    pub fn created(&self) -> Option<i64> {
        unix(self.created_at.as_deref()?)
    }

    /// What keeps `create --reuse` from taking this cluster.
    pub fn differs(&self, profile: &str, team: Option<&str>) -> Option<String> {
        let mut all = Vec::new();
        if !self.own {
            all.push(format!("it belongs to {}", self.owner));
        }
        match self.profile.as_deref() {
            Some(p) if p == profile => {}
            Some(p) => all.push(format!("its profile is {p}, not {profile}")),
            None => all.push(format!(
                "its profile is not known to the console, so it is not {profile}"
            )),
        }
        match (self.team.as_deref(), team) {
            (have, want) if have == want => {}
            // A robot has one team, so it does not need to name it.
            (Some(_), None) if self.owner_kind == "Robot" => {}
            (Some(have), Some(want)) => all.push(format!("its team is {have}, not {want}")),
            (Some(have), None) => all.push(format!("its team is {have}, and --team is missing")),
            (None, want) => all.push(format!("it has no team, not {}", want.unwrap_or_default())),
        }
        (!all.is_empty()).then(|| all.join(", and "))
    }
}

fn short(text: &str, width: usize) -> String {
    if text.chars().count() <= width {
        return text.into();
    }
    let start: String = text.chars().take(width.saturating_sub(1)).collect();
    format!("{start}…")
}

/// How long until then, in one unit.
fn left(at: &str, now: i64) -> Option<String> {
    let seconds = unix(at)? - now;
    Some(match seconds {
        ..60 => "now".into(),
        60..3600 => format!("{}m", seconds / 60),
        3600..86_400 => format!("{}h", seconds / 3600),
        _ => format!("{}d", seconds / 86_400),
    })
}

/// One line for each cluster. Names are always whole: the resource allows 40 characters.
pub fn table(clusters: &[Cluster], now: i64) -> String {
    let head = ["NAME", "STATE", "ENDS IN", "PROFILE", "TEAM"].map(String::from);
    let mut rows = vec![head];
    for c in clusters {
        let ends = c.expires_at.as_deref().and_then(|at| left(at, now));
        rows.push([
            c.name.clone(),
            short(c.state(), 12),
            ends.unwrap_or_else(|| "-".into()),
            c.profile.clone().unwrap_or_else(|| "-".into()),
            c.team.clone().unwrap_or_else(|| "-".into()),
        ]);
    }
    let mut widths = [0; 5];
    for row in &rows {
        for (width, cell) in widths.iter_mut().zip(row) {
            *width = (*width).max(cell.chars().count());
        }
    }
    let gaps = 2 * (widths.len() - 1);
    while widths.iter().sum::<usize>() + gaps > WIDTH {
        let widest = if widths[3] > widths[4] { 3 } else { 4 };
        if widths[widest] <= 4 {
            break;
        }
        widths[widest] -= 1;
    }
    let mut out = String::new();
    for row in rows {
        let cells = row.iter().zip(widths);
        let line: Vec<String> = cells
            .map(|(cell, width)| format!("{:width$}", short(cell, width)))
            .collect();
        out.push_str(line.join("  ").trim_end());
        out.push('\n');
    }
    out
}

/// A label and its text over as many lines as it needs. A word that is longer than a line, such as an address, stays whole.
fn field(out: &mut String, label: &str, text: &str) {
    let room = WIDTH - INDENT;
    let mut line = format!("{label:INDENT$}");
    let mut used = 0;
    for word in text.split_whitespace() {
        let length = word.chars().count();
        if used > 0 && used + 1 + length > room || length > room {
            if !line.trim().is_empty() {
                out.push_str(line.trim_end());
                out.push('\n');
            }
            line = " ".repeat(if length > room { 2 } else { INDENT });
            used = 0;
        }
        if used > 0 {
            line.push(' ');
            used += 1;
        }
        line.push_str(word);
        used += length;
    }
    out.push_str(line.trim_end());
    out.push('\n');
}

pub fn text(c: &Cluster, end: Option<&str>) -> String {
    let mut out = String::new();
    let none = "none";
    field(&mut out, "Name", &c.name);
    field(&mut out, "State", c.state());
    let owner = match (c.own, c.owner_kind.as_str()) {
        (true, "User") => format!("{} (you)", c.owner),
        (_, kind) => format!("{} ({})", c.owner, kind.to_lowercase()),
    };
    field(&mut out, "Owner", &owner);
    field(&mut out, "Team", c.team.as_deref().unwrap_or(none));
    field(&mut out, "Profile", c.profile.as_deref().unwrap_or(none));
    field(
        &mut out,
        "API server",
        c.endpoint.as_deref().unwrap_or("not known yet"),
    );
    match &c.applications {
        None => field(&mut out, "Applications", "get no address in this cluster"),
        Some(a) if a.hostnames.is_empty() => {
            let domain = a.domain.as_deref().map(|d| format!(", the domain is {d}"));
            let text = format!("no address yet{}", domain.unwrap_or_default());
            field(&mut out, "Applications", &text);
        }
        Some(a) => {
            for (i, host) in a.hostnames.iter().enumerate() {
                let label = if i == 0 { "Applications" } else { "" };
                field(&mut out, label, &format!("https://{host}"));
            }
            let more = a.count - a.hostnames.len() as i64;
            if more > 0 {
                field(&mut out, "", &format!("and {more} more"));
            }
        }
    }
    field(&mut out, "End", end.unwrap_or("none"));
    for (kind, good) in CONDITIONS {
        let Some(found) = c.condition(kind).filter(|c| c.status != good) else {
            continue;
        };
        let Condition {
            reason, message, ..
        } = found;
        field(&mut out, "Condition", &format!("{kind} {reason} {message}"));
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn cluster(change: Value) -> Cluster {
        let mut body = json!({
            "name": "demo", "phase": "Ready", "deleting": false, "owner": "ann", "ownerKind": "User", "own": true,
            "team": "pay", "profile": "small", "budget": {"cpu": "1"}, "conditions": [],
        });
        for (k, v) in change.as_object().unwrap() {
            body[k] = v.clone();
        }
        Cluster::read(&body).unwrap()
    }

    #[test]
    fn the_reuse_of_a_cluster_says_what_differs() {
        let c = cluster(json!({}));
        assert_eq!(c.differs("small", Some("pay")), None);
        for (c, profile, team, says) in [
            (&c, "big", Some("pay"), "profile is small, not big"),
            (&c, "small", Some("ship"), "team is pay, not ship"),
            (&c, "small", None, "--team is missing"),
            (
                &cluster(json!({"team": null})),
                "small",
                Some("pay"),
                "no team",
            ),
            (
                &cluster(json!({"profile": null})),
                "small",
                Some("pay"),
                "not known",
            ),
            (
                &cluster(json!({"own": false})),
                "small",
                Some("pay"),
                "belongs to ann",
            ),
        ] {
            let told = c.differs(profile, team).unwrap();
            assert!(told.contains(says), "{told}");
            assert!(!told.contains(", and it"), "only one thing: {told}");
        }
        let both = c.differs("big", Some("ship")).unwrap();
        assert!(both.contains("profile") && both.contains("team"), "{both}");
        let robot = cluster(json!({"ownerKind": "Robot"}));
        assert_eq!(robot.differs("small", None), None);
        assert!(robot.differs("small", Some("ship")).is_some());
    }

    #[test]
    fn a_cluster_is_used_again_only_with_time_left() {
        let c = |reason: &str, created: &str| {
            cluster(
                json!({"createdAt": created, "expiresAt": "1970-01-08T00:00:00Z", "expiryReason": reason}),
            )
        };
        let end = 7 * 86_400;
        let old = "1970-01-01T00:00:00Z";
        for (c, least) in [
            (c("MaxAge", old), 3600),
            (c("Idle", old), 300),
            (c("MaxAge", "1970-01-07T23:47:00Z"), 390),
        ] {
            assert!(!c.ends_soon(end - least), "{least}");
            assert!(c.ends_soon(end - least + 1), "{least}");
            assert!(c.ends_soon(end + 1), "{least}");
        }
        assert!(!cluster(json!({"expiresAt": null})).ends_soon(end));
    }

    #[test]
    fn a_cluster_that_is_down_is_not_ready() {
        assert!(cluster(json!({})).ready());
        let down = json!([{"type": "Ready", "status": "False", "reason": "X", "message": "the API server is away"}]);
        let down = cluster(json!({"conditions": down}));
        assert!(!down.ready());
        assert_eq!(down.why(), "Not ready the API server is away");
        assert!(!cluster(json!({"deleting": true})).ready());
        assert!(!cluster(json!({"phase": null})).ready());
    }

    #[test]
    fn the_output_for_a_person_fits_a_terminal() {
        let long = "word ".repeat(100);
        let wide = json!({
            "name": "n".repeat(40), "phase": "Provisioning", "team": "t".repeat(63), "profile": "p".repeat(63),
            "expiresAt": "1970-01-11T00:00:00Z", "owner": "ann@example.com",
            "applications": {"domain": "apps.example.com", "hostnames": ["web--shop.apps.example.com"], "count": 3},
            "conditions": [{"type": "Ready", "status": "False", "reason": "R", "message": long},
                {"type": "EgressApplied", "status": "True", "reason": "Fine", "message": "m"},
                {"type": "ControlPlaneCurrent", "status": "False", "reason": "Other", "message": "m"}],
        });
        let wide = cluster(wide);
        let one = text(&wide, Some(&format!("it {long}")));
        let all = table(&[wide, cluster(json!({}))], 0);
        for out in [&one, &all] {
            assert!(out.lines().all(|l| l.chars().count() <= 80), "{out}");
        }
        assert!(
            all.contains(&"n".repeat(40)) && all.contains("10d"),
            "{all}"
        );
        assert!(all.lines().nth(2).unwrap().starts_with("demo  "), "{all}");
        assert!(one.contains("https://web--shop.apps.example.com"), "{one}");
        assert!(one.contains("and 2 more"), "{one}");
        assert!(!one.contains("EgressApplied") && !one.contains("Other"));
        let address = format!("https://{}.clusters.example.com", "a".repeat(40));
        let one = text(&cluster(json!({"endpoint": address})), None);
        assert!(one.lines().any(|l| l.trim() == address), "{one}");
        assert!(one.lines().all(|l| l.chars().count() <= 80), "{one}");
    }

    #[test]
    fn the_end_is_shown_in_one_unit() {
        for (at, want) in [
            ("1970-01-01T00:00:59Z", "now"),
            ("1970-01-01T00:59:59Z", "59m"),
            ("1970-01-01T23:00:00Z", "23h"),
            ("1970-01-03T01:00:00Z", "2d"),
        ] {
            assert_eq!(left(at, 0).unwrap(), want);
        }
        assert_eq!(left("1970-01-01T00:00:00Z", 100).unwrap(), "now");
        assert_eq!(left("soon", 0), None);
    }
}
