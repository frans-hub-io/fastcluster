use std::collections::BTreeMap;

use crate::crd::{Owner, OwnerKind};
use chrono::{DateTime, Utc};
use franshub_http::ApiError;
use serde::{Deserialize, Serialize};
use utoipa::{IntoParams, ToSchema};
use uuid::Uuid;

use crate::db::RobotName;
use crate::error::{ErrorCode, error};
use crate::lifetime::ExpiryReason;

#[derive(Serialize, ToSchema)]
pub struct ErrorBody {
    pub code: ErrorCode,
    pub message: String,
    #[schema(value_type = Option<Object>)]
    pub details: Option<serde_json::Value>,
}

#[derive(Clone, Debug, Serialize, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Budget {
    pub cpu: String,
    pub memory: String,
    pub storage: String,
    #[serde(default = "default_ephemeral")]
    pub ephemeral_storage: String,
    pub pods: i32,
}

/// What happens to the volumes and the database of a cluster when it is deleted or expires.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize, ToSchema)]
pub enum VolumePolicy {
    #[default]
    Delete,
    Retain,
}

impl VolumePolicy {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Delete => "Delete",
            Self::Retain => "Retain",
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct StorageClass {
    pub name: String,
    #[serde(default)]
    pub default: bool,
}

/// What the Pods of a cluster may reach outside it: with internet every public address, and the ranges of allow in any case.
#[derive(Clone, Debug, Serialize, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct Egress {
    pub internet: bool,
    #[serde(default)]
    #[schema(required = true)]
    pub allow: Vec<EgressRange>,
}

/// Without ports every port is open.
#[derive(Clone, Debug, Serialize, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct EgressRange {
    pub cidr: String,
    #[serde(default)]
    #[schema(required = true)]
    pub ports: Vec<EgressPort>,
}

/// One port, or all from port to endPort.
#[derive(Clone, Debug, Serialize, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct EgressPort {
    pub protocol: Protocol,
    pub port: u16,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub end_port: Option<u16>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize, ToSchema)]
#[serde(rename_all = "UPPERCASE")]
pub enum Protocol {
    Tcp,
    Udp,
}

/// Shared gives applications an address on the Gateway that all clusters share.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize, ToSchema)]
pub enum RoutingGateway {
    #[default]
    None,
    Shared,
}

impl RoutingGateway {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::None => "None",
            Self::Shared => "Shared",
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct Routing {
    #[serde(default)]
    pub gateway: RoutingGateway,
}

fn default_ephemeral() -> String {
    "20Gi".into()
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Usage {
    pub cpu: Option<String>,
    pub memory: Option<String>,
    pub ephemeral_storage: Option<String>,
    pub storage: Option<String>,
    pub pods: Option<String>,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Condition {
    pub r#type: String,
    pub status: String,
    pub reason: String,
    pub message: String,
    pub last_transition_time: Option<String>,
}

/// The host names of routes that the Gateway has accepted, at most 20, how many there are, and the domain that they are
/// directly below. Without a domain in the configuration of the console there are no host names.
#[derive(Debug, Serialize, ToSchema)]
pub struct Applications {
    pub hostnames: Vec<String>,
    pub count: i32,
    pub domain: Option<String>,
}

/// A field that the host refuses now, on how many objects of the kind, and what to do about it.
#[derive(Debug, Serialize, ToSchema)]
pub struct RefusedField {
    pub kind: String,
    pub field: String,
    pub count: i32,
    pub advice: String,
}

/// From good to bad. Ok can still have notes that need nothing. Deleting is a cluster that goes away.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Serialize, ToSchema)]
pub enum HealthState {
    Ok,
    Starting,
    Updating,
    Attention,
    Broken,
    Deleting,
}

/// Who can do something about a note.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub enum WhoActs {
    You,
    Administrator,
    Nobody,
}

/// One thing that is not as it should be, in fixed words. condition is the type of the condition behind it, whose message
/// has the details; null for refused fields.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct HealthNote {
    pub state: HealthState,
    pub condition: Option<String>,
    pub summary: String,
    pub advice: String,
    pub who: WhoActs,
    pub since: Option<DateTime<Utc>>,
}

/// What the conditions and the refused fields mean. state is that of the worst note, which comes first.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct Health {
    pub state: HealthState,
    pub notes: Vec<HealthNote>,
}

/// owner lists the kinds of owner that the caller may give the cluster to.
#[derive(Debug, Serialize, ToSchema)]
pub struct Actions {
    pub keep: bool,
    pub delete: bool,
    pub kubeconfig: bool,
    pub owner: Vec<OwnerKind>,
}

/// The owner of a cluster. A team is always the team of the cluster, so its name is needed only for a cluster that has no
/// team yet; a robot is one of the robots of that team.
#[derive(Clone, Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct OwnerRef {
    pub kind: OwnerKind,
    pub name: Option<String>,
}

impl OwnerRef {
    pub fn resolve(self, team: Option<&str>) -> Result<Owner, ApiError> {
        if self.kind != OwnerKind::User && team.is_none() {
            return Err(error(
                ErrorCode::TeamRequired,
                "the cluster has no team: name one, and give it to a robot only after that",
            ));
        }
        match (self.kind, self.name) {
            (OwnerKind::Team, Some(name)) if team != Some(name.as_str()) => Err(error(
                ErrorCode::BadRequest,
                "a cluster can belong only to its own team, and that never changes",
            )),
            (OwnerKind::Team, _) => Ok(Owner::team(team.unwrap_or_default())),
            (kind, Some(name)) => Ok(Owner { kind, name }),
            (_, None) => Err(error(
                ErrorCode::BadRequest,
                "the name of the owner is missing",
            )),
        }
    }
}

/// expiresAt is when the cluster is deleted, and expiryReason why; expiring says that the host has announced it. For Idle a
/// credential or keeping the cluster moves the end, at most to its maxAge. lastActivity is when somebody last did one of the
/// two. applications is null when the cluster gives applications no address.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Cluster {
    pub name: String,
    pub owner: String,
    pub owner_kind: OwnerKind,
    pub team: Option<String>,
    pub own: bool,
    pub profile: Option<String>,
    pub kubernetes_version: Option<String>,
    pub budget: Budget,
    pub used: Option<Usage>,
    pub pod_security: Option<String>,
    pub phase: Option<String>,
    pub deleting: bool,
    pub endpoint: Option<String>,
    pub created_at: Option<DateTime<Utc>>,
    pub expires_at: Option<DateTime<Utc>>,
    pub expiry_reason: Option<ExpiryReason>,
    pub expiring: bool,
    pub max_age: Option<String>,
    pub idle_timeout: Option<String>,
    pub last_activity: Option<DateTime<Utc>>,
    pub volumes: VolumePolicy,
    /// What the cluster itself has, whatever its profile says now. Null when the console cannot read it.
    pub egress: Option<Egress>,
    /// Whether the operator has put egress into force for every Pod. If not, the condition EgressApplied has the reason.
    pub egress_applied: bool,
    pub applications: Option<Applications>,
    pub refused: Vec<RefusedField>,
    pub health: Health,
    pub conditions: Vec<Condition>,
    pub actions: Actions,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct ClusterList {
    pub items: Vec<Cluster>,
    pub next: Option<String>,
    /// Set while the console cannot follow the clusters: the answer shows them as they were at this time.
    pub stale_since: Option<DateTime<Utc>>,
}

#[derive(Debug, Default, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct ListQuery {
    pub limit: Option<u32>,
    pub after: Option<String>,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct CreateCluster {
    pub name: String,
    pub profile: String,
    pub kubernetes_version: Option<String>,
    pub owner: Option<OwnerRef>,
    pub team: Option<String>,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Event {
    pub r#type: String,
    pub reason: String,
    pub message: String,
    pub count: i32,
    pub last_seen: Option<String>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct EventList {
    pub items: Vec<Event>,
}

/// What happened. The first ones come from the audit log of the console, Event from the host.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub enum TimelineKind {
    Created,
    Kept,
    OwnerChanged,
    CredentialIssued,
    DeletionRequested,
    /// The control plane has its present version since then.
    ControlPlaneCurrent,
    Event,
    /// Something else that the audit log has about the cluster. Only with audit:read.
    Other,
}

/// at is the last time, firstAt the first one of count equal ones in the same day. you says that the caller did it. by is
/// the name of whoever did it, only with audit:read. toKind and toName are the new owner; toName is a team, or with
/// audit:read any owner. warning, reason and message belong to Event; the message is untrusted text. reason of Other is
/// the action.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct TimelineEntry {
    pub kind: TimelineKind,
    pub at: DateTime<Utc>,
    pub first_at: Option<DateTime<Utc>>,
    pub count: i64,
    pub you: bool,
    pub by: Option<String>,
    pub to_kind: Option<OwnerKind>,
    pub to_name: Option<String>,
    pub warning: bool,
    pub reason: Option<String>,
    pub message: Option<String>,
}

/// more says that older entries are left out. eventsMissing says that the host did not give its events.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Timeline {
    pub items: Vec<TimelineEntry>,
    pub more: bool,
    pub events_missing: bool,
}

#[derive(Clone)]
pub struct Sensitive(String);

impl Sensitive {
    pub fn new(value: String) -> Self {
        Self(value)
    }

    pub fn expose(&self) -> &str {
        &self.0
    }
}

impl std::fmt::Debug for Sensitive {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("[redacted]")
    }
}

impl Serialize for Sensitive {
    fn serialize<S: serde::Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&self.0)
    }
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Kubeconfig {
    pub kubeconfig: String,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Credential {
    #[schema(value_type = String)]
    pub token: Sensitive,
    pub expires_at: DateTime<Utc>,
    /// Set when the cluster itself is deleted soon.
    pub cluster_ends: Option<ClusterEnd>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct ClusterEnd {
    pub at: DateTime<Utc>,
    pub reason: ExpiryReason,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Profile {
    pub name: String,
    pub description: String,
    pub budget: Budget,
    /// The greatest age of a cluster.
    pub max_age: String,
    /// A cluster that nobody uses for so long is deleted earlier.
    pub idle_timeout: Option<String>,
    pub versions: Vec<String>,
    pub pod_security: String,
    pub storage_classes: Vec<StorageClass>,
    pub volumes: VolumePolicy,
    pub egress: Egress,
    pub routing: Routing,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct Totals {
    pub clusters: u32,
    pub cpu: String,
    pub memory: String,
    pub storage: String,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct ProfileList {
    pub items: Vec<Profile>,
    /// A cluster without a team is refused.
    pub require_team: bool,
    pub limits: Totals,
    pub used: Totals,
    pub remaining: Totals,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct Features {
    /// Sign-in with the identity provider.
    pub oidc: bool,
    /// Sign-in with accounts that the console keeps.
    pub local: bool,
    pub mcp: bool,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct PermissionChoice {
    pub name: String,
    pub description: String,
    pub default: bool,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct TokenSettings {
    pub prefix: String,
    pub max_days: u32,
    pub default_days: u32,
    pub permissions: Vec<PermissionChoice>,
}

/// Who helps the users of this installation. Both can be missing. url is an https or a mailto address.
#[derive(Clone, Debug, Default, Serialize, ToSchema)]
pub struct SupportContact {
    pub text: Option<String>,
    pub url: Option<String>,
}

/// The name and the groups that the identity provider gave for a person whom no binding fits. groupCount is how many
/// groups there were, because groups is bounded.
#[derive(Clone, Debug, Serialize, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct RefusedSignIn {
    pub name: String,
    pub groups: Vec<String>,
    pub group_count: usize,
}

/// What the page before the sign-in shows.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct SignInHelp {
    pub support: SupportContact,
    /// The ways to sign in.
    pub local: bool,
    pub oidc: bool,
    /// The last sign-in of this browser, when it was refused a few minutes ago because no binding fits.
    pub refused: Option<RefusedSignIn>,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Info {
    pub version: String,
    pub features: Features,
    pub kubernetes_versions: Vec<String>,
    pub mcp_url: String,
    /// How many minutes an hour of a lifetime lasts. Below 60 the administrator rehearses the end of clusters, and they are
    /// deleted long before the time that people chose.
    pub lifetime_hour_minutes: u32,
    pub tokens: TokenSettings,
    pub support: SupportContact,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub enum AuthKind {
    Session,
    Bearer,
    StaticToken,
    ManagedToken,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub enum CallerKind {
    User,
    Token,
    ApiToken,
}

/// The shape every FransHub console answers with. A scope is a team. A binding of every scope appears under each known
/// team, because it covers no other one, so `allScopes` is always empty.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct MePermissions {
    pub global: Vec<String>,
    pub scopes: BTreeMap<String, Vec<String>>,
    pub all_scopes: Vec<String>,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Me {
    pub kind: CallerKind,
    pub name: String,
    pub auth_method: AuthKind,
    pub owner: Option<String>,
    pub robot: Option<RobotRef>,
    pub owner_supported: bool,
    /// The person has an account of the console, with a password that they can change here.
    pub local_account: bool,
    pub roles: Vec<String>,
    pub permissions: MePermissions,
    /// The groups that the identity provider gave, or those of the local account. Empty for every kind of token.
    pub groups: Vec<String>,
    /// The roles that count everywhere.
    pub global_roles: Vec<String>,
    /// The roles in each team, for a person. A token has only permissions there.
    pub team_roles: BTreeMap<String, Vec<String>>,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct CreateToken {
    pub name: String,
    pub permissions: Vec<String>,
    pub expires_in_days: Option<u32>,
    pub description: Option<String>,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct StartLogin {
    /// The name of the machine, for the person who confirms.
    pub client: Option<String>,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct StartedLogin {
    /// Only for the program: it gets the token for it.
    #[schema(value_type = String)]
    pub secret: Sensitive,
    /// What the person enters on the page /login.
    #[schema(value_type = String)]
    pub user_code: Sensitive,
    pub expires_in_seconds: u32,
    /// How often the program should ask for the token.
    pub interval_seconds: u32,
}

#[derive(Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct RedeemLogin {
    pub secret: String,
}

#[derive(Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct LoginCode {
    pub code: String,
}

#[derive(Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DecideLogin {
    pub code: String,
    /// False refuses it.
    pub confirm: bool,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct PendingLogin {
    /// What the program says about itself. Nobody has checked it.
    pub client: Option<String>,
    pub address: String,
    /// Whether the program and the browser have the same address, for IPv6 the same /64. Missing when the console sees
    /// only the address of a proxy.
    pub same_address: Option<bool>,
    pub started_at: DateTime<Utc>,
    pub expires_at: DateTime<Utc>,
    pub permissions: Vec<String>,
    pub token_hours: u32,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum TokenState {
    Active,
    Expired,
    Revoked,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Token {
    pub id: Uuid,
    pub name: String,
    pub owner: String,
    /// The person who created it. A robot has tokens of several people.
    pub created_by: String,
    pub permissions: Vec<String>,
    pub description: Option<String>,
    pub created_at: DateTime<Utc>,
    pub expires_at: DateTime<Utc>,
    pub last_used_at: Option<DateTime<Utc>>,
    pub revoked_at: Option<DateTime<Utc>>,
    pub status: TokenState,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct CreatedToken {
    #[schema(value_type = String)]
    pub token: Sensitive,
    pub info: Token,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct RobotRef {
    pub team: String,
    pub name: String,
}

impl From<RobotName> for RobotRef {
    fn from(RobotName { team, name }: RobotName) -> Self {
        Self { team, name }
    }
}

/// clusters are the names of those that the robot owns. known is false when no access binding names the team any more;
/// its tokens do not work then. grantable is what the caller can put into a new token of the robot.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Robot {
    pub team: String,
    pub name: String,
    pub description: Option<String>,
    pub created_by: String,
    pub created_at: DateTime<Utc>,
    pub known: bool,
    pub grantable: Vec<String>,
    pub clusters: Vec<String>,
    pub tokens: Vec<Token>,
}

/// teams are those in which the caller manages robots; permissions is what a token of a robot can carry.
#[derive(Debug, Serialize, ToSchema)]
pub struct RobotList {
    pub items: Vec<Robot>,
    pub teams: Vec<String>,
    pub permissions: Vec<PermissionChoice>,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct CreateRobot {
    pub team: String,
    pub name: String,
    pub description: Option<String>,
}

/// The account that the console keeps for a person.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct LocalAccount {
    pub groups: Vec<String>,
    /// Whether a binding fits. Without one the person cannot sign in.
    pub access: bool,
    pub disabled: bool,
    /// The password is a one-time password, which the person has not changed yet.
    pub must_change_password: bool,
    /// When the one-time password stops working. Null when it does not, or when the person has their own password.
    pub password_until: Option<DateTime<Utc>>,
    pub created_at: DateTime<Utc>,
    pub last_sign_in_at: Option<DateTime<Utc>>,
    /// Failed attempts have blocked the sign-in. Empty when they have not.
    pub blocked: Vec<SignInBlock>,
}

/// A lock after failed attempts. Each browser in which the person has signed in before has its own; all others share one.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct SignInBlock {
    /// It is for a browser in which the person has signed in before.
    pub known_browser: bool,
    /// 1: for 5 minutes, 2: for 30 minutes, 3: until somebody unlocks the account.
    pub step: u8,
    pub since: DateTime<Utc>,
    /// The address of the last attempt that counted.
    pub client_address: String,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct BlockedPerson {
    pub name: String,
    pub blocked: Vec<SignInBlock>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct BlockedPeople {
    pub items: Vec<BlockedPerson>,
}

#[derive(Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct SignIn {
    pub name: String,
    pub password: String,
    /// The password to use from now on. Needed with a one-time password, and refused with any other.
    pub new_password: Option<String>,
}

#[derive(Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ChangePassword {
    /// The present password.
    pub password: String,
    pub new_password: String,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct CreatePerson {
    pub name: String,
    #[serde(default)]
    pub groups: Vec<String>,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct ChangeGroups {
    pub groups: Vec<String>,
}

/// Shown once. The person chooses another one at the first sign-in.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct OneTimePassword {
    pub name: String,
    #[schema(value_type = String)]
    pub password: Sensitive,
    /// The password does not work after this.
    pub valid_until: DateTime<Utc>,
}

/// What the console knows about a person: live browser sessions, active tokens, active tokens of robots that they created,
/// the clusters they own.
#[derive(Debug, Default, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Person {
    pub name: String,
    pub sessions: u64,
    pub tokens: u64,
    pub robot_tokens: u64,
    pub clusters: u64,
    /// Whether an account holds the name, one of the identity provider or a local one.
    pub account: bool,
    /// The local account. Without it the account is one of the identity provider.
    pub local: Option<LocalAccount>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct PersonList {
    pub items: Vec<Person>,
    /// The groups that the access bindings name. Empty without local accounts.
    pub groups: Vec<String>,
}

/// The name of a deleted cluster and its last owner, who can still use it. Without an owner the account was released.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct ReservedName {
    pub name: String,
    pub owner: Option<String>,
    pub owner_kind: Option<OwnerKind>,
    pub team: Option<String>,
    /// From this time on everybody can use the name.
    pub free_at: DateTime<Utc>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct ReservedNameList {
    pub items: Vec<ReservedName>,
}

/// tokens counts those of the person; robotTokens are those that the person created for robots.
#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct EndedAccess {
    pub sessions: u64,
    pub tokens: u64,
    pub robot_tokens: Vec<RevokedRobotToken>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct RevokedRobotToken {
    pub id: Uuid,
    pub name: String,
    pub robot: RobotRef,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct TokenList {
    pub items: Vec<Token>,
}

#[derive(Debug, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct OwnerQuery {
    pub owner: String,
    /// `User` or `Robot`. Without it, `robot:<team>/<name>` is the robot when the caller may manage it.
    pub kind: Option<OwnerKind>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct RevokedTokens {
    pub revoked: usize,
}

#[derive(Debug, Default, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct AuditQuery {
    pub action: Option<String>,
    pub principal: Option<String>,
    pub cluster: Option<String>,
    pub since: Option<DateTime<Utc>>,
    pub until: Option<DateTime<Utc>>,
    pub before: Option<i64>,
    pub limit: Option<u32>,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct AuditRecord {
    pub id: i64,
    pub at: DateTime<Utc>,
    pub principal: String,
    pub principal_kind: Option<String>,
    pub roles: String,
    pub cluster: Option<String>,
    pub action: String,
    #[schema(value_type = Object)]
    pub detail: serde_json::Value,
}

#[derive(Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct AuditList {
    pub items: Vec<AuditRecord>,
    pub next_before: Option<i64>,
}

#[derive(
    Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, Serialize, Deserialize, ToSchema,
)]
#[serde(rename_all = "lowercase")]
pub enum LimitKind {
    Owner,
    Team,
}

impl LimitKind {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Owner => "owner",
            Self::Team => "team",
        }
    }
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct Resources {
    pub cpu: String,
    pub memory: String,
    pub storage: String,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum OriginKind {
    Default,
    Configuration,
}

/// Where a limit comes from: the default of the configuration, or its entry for this team.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct LimitOrigin {
    pub kind: OriginKind,
}

/// The resource that a share is about.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum LimitedResource {
    Clusters,
    Cpu,
    Memory,
    Storage,
}

/// share is the highest share of the limit that is granted, in percent; it passes 100 when the limit was lowered.
/// shareOf is the resource with that share, null when nothing is granted.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Quota {
    pub limit: Totals,
    pub origin: LimitOrigin,
    pub granted: Totals,
    pub used: Resources,
    pub remaining: Totals,
    pub share: f64,
    pub share_of: Option<LimitedResource>,
}

/// idleSince is when a Pod was last seen in a cluster that has none now. open says whether the caller may read the
/// cluster itself. share is the highest used share of the budget.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct ClusterUsage {
    pub name: String,
    pub owner: String,
    pub owner_kind: OwnerKind,
    pub team: Option<String>,
    pub state: String,
    pub expires_at: Option<DateTime<Utc>>,
    pub idle_since: Option<DateTime<Utc>>,
    pub granted: Resources,
    pub used: Resources,
    pub share: f64,
    pub share_of: Option<LimitedResource>,
    pub open: bool,
    pub profile: Option<String>,
    /// The state only; the notes are with the cluster.
    pub health: HealthState,
    pub expiring: bool,
}

/// What one person takes of the quota of a team; share is of the limit of the team.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct Member {
    pub name: String,
    pub granted: Totals,
    pub used: Resources,
    pub share: f64,
    pub share_of: Option<LimitedResource>,
}

/// known is false for a team that is written on a cluster but named by no access binding.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct SubjectUsage {
    pub kind: LimitKind,
    pub name: String,
    pub known: bool,
    pub quota: Quota,
}

/// Allocatable resources of the nodes that take ordinary Pods. Other workloads of the host share them.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct HostCapacity {
    pub nodes: u32,
    pub cpu: String,
    pub memory: String,
}

/// used is the sum of the limits of running Pods and of requested storage, not a measurement.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct UsageReport {
    pub scope: String,
    pub quota: Option<Quota>,
    pub granted: Totals,
    pub used: Resources,
    pub clusters: Vec<ClusterUsage>,
    pub members: Option<Vec<Member>>,
    pub subjects: Option<Vec<SubjectUsage>>,
    pub host: Option<HostCapacity>,
    /// As in ClusterList.
    pub stale_since: Option<DateTime<Utc>>,
}

#[derive(Debug, Default, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct UsageQuery {
    pub scope: Option<String>,
}

/// create, usage and lead say what the caller may do in the team: create clusters, see the members, lead it.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct Team {
    pub name: String,
    pub known: bool,
    pub create: bool,
    pub usage: bool,
    pub lead: bool,
    pub quota: Quota,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct TeamList {
    pub items: Vec<Team>,
}

pub fn bounded(text: &str, max: usize) -> String {
    let mut out = String::with_capacity(text.len().min(max));
    for c in text.chars() {
        let c = if c.is_control() { ' ' } else { c };
        if out.len() + c.len_utf8() > max {
            break;
        }
        out.push(c);
    }
    out
}
