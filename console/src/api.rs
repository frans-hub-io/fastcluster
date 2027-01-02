use axum::Router;
use axum::extract::rejection::QueryRejection;
use axum::extract::{Extension, Path, Query, State};
use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use franshub_auth::AuthMethod;
use franshub_http::{ApiError, ApiJson, ApiResult};

use crate::access::{self, Caller, owner_name_supported};
use crate::app::AppState;
use crate::db::RobotName;
use crate::error::{ErrorCode, error};
use crate::guard::{ClientAddr, ClientKnown};
use crate::model::*;
use crate::{local, logins, names, people, robots, service, signin, timeline, tokens, usage};

type Body<T> = Result<ApiJson<T>, ApiError>;

fn body<T>(b: Body<T>) -> Result<T, ApiError> {
    b.map(|ApiJson(v)| v)
}

fn query<T>(q: Result<Query<T>, QueryRejection>) -> Result<T, ApiError> {
    q.map(|Query(v)| v)
        .map_err(|_| error(ErrorCode::BadRequest, "invalid query parameters"))
}

fn no_store<T: serde::Serialize>(status: StatusCode, v: T) -> Response {
    let mut r = (status, ApiJson(v)).into_response();
    r.headers_mut()
        .insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    r
}

#[utoipa::path(get, path = "/api/v1/info", tag = "meta",
    description = "Version, features and token settings. tokens.permissions lists what the caller may put into a token, which is never a right over other people; default marks the preselected ones.",
    responses((status = 200, body = Info), (status = 401, body = ErrorBody)))]
pub async fn info(State(s): State<AppState>, caller: Caller) -> ApiJson<Info> {
    ApiJson(Info {
        version: crate::VERSION.into(),
        features: Features {
            oidc: s.platform.oidc().is_some(),
            local: s.local.is_some(),
            mcp: true,
        },
        kubernetes_versions: crate::crd::KUBERNETES_VERSIONS
            .iter()
            .map(|v| v.to_string())
            .collect(),
        mcp_url: format!("{}{}", s.cfg.origin(), crate::mcp::ROUTE),
        lifetime_hour_minutes: s.cfg.lifetime_hour_minutes,
        tokens: TokenSettings {
            prefix: tokens::PREFIX.into(),
            max_days: s.cfg.tokens.max_days,
            default_days: tokens::default_days(&s),
            permissions: tokens::choices(&s, &caller),
        },
        support: s.cfg.support.contact(),
    })
}

#[utoipa::path(get, path = "/api/v1/sign-in-help", tag = "meta",
    description = "The ways to sign in, who helps, and what the identity provider said about this browser when its last sign-in was refused because no binding fits. It needs no credentials, and answers about nobody else.",
    security(()),
    responses((status = 200, body = SignInHelp)))]
pub async fn sign_in_help(State(s): State<AppState>, headers: HeaderMap) -> Response {
    no_store(
        StatusCode::OK,
        SignInHelp {
            support: s.cfg.support.contact(),
            local: s.local.is_some(),
            oidc: s.platform.oidc().is_some(),
            refused: signin::refused(&s, &headers),
        },
    )
}

#[utoipa::path(post, path = "/api/v1/sign-in", tag = "meta",
    description = "Signs a person with a local account in and sets the session cookie. A one-time password is answered with password_change_required; send it again together with newPassword. It needs the header X-FransHub-Request: 1. Every refusal has the same answer: a wrong name or password, a disabled account, and a sign-in that failed attempts have blocked. 404 when local accounts are not configured.",
    security(()),
    request_body = SignIn,
    responses(
        (status = 204, description = "Signed in"),
        (status = 400, description = "weak_password: 12 to 256 characters, no common password, not the name", body = ErrorBody),
        (status = 403, description = "wrong_password, password_change_required, forbidden", body = ErrorBody),
        (status = 404, body = ErrorBody),
        (status = 429, body = ErrorBody),
        (status = 503, body = ErrorBody),
    ))]
pub async fn sign_in(
    State(s): State<AppState>,
    client: Extension<ClientAddr>,
    headers: HeaderMap,
    b: Body<SignIn>,
) -> ApiResult<Response> {
    local::sign_in(s, client.0.0, &headers, body(b)).await
}

#[utoipa::path(post, path = "/api/v1/password", tag = "meta",
    description = "Changes the password of the caller's local account. All their browser sessions end, and this browser gets a new one. Tokens stay. Only in a browser session.",
    request_body = ChangePassword,
    responses(
        (status = 204, description = "Changed"),
        (status = 400, description = "weak_password", body = ErrorBody),
        (status = 401, body = ErrorBody),
        (status = 403, description = "wrong_password, sign_in_required", body = ErrorBody),
        (status = 429, body = ErrorBody),
        (status = 503, body = ErrorBody),
    ))]
pub async fn change_password(
    State(s): State<AppState>,
    caller: Caller,
    headers: HeaderMap,
    b: Body<ChangePassword>,
) -> ApiResult<Response> {
    local::change_password(s, caller, &headers, body(b)).await
}

#[utoipa::path(get, path = "/api/v1/me", tag = "meta",
    description = "The caller. owner is the name that goes into spec.owner.name of clusters the caller creates; it is null for static tokens, which own nothing, and for a robot, which robot names instead. ownerSupported is false when the cluster resource rejects the name.",
    responses((status = 200, body = Me), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody)))]
pub async fn me(State(s): State<AppState>, caller: Caller) -> ApiJson<Me> {
    let roles = access::roles(s.platform.policy(), &s.teams, &caller);
    ApiJson(Me {
        kind: match caller.method {
            AuthMethod::Session | AuthMethod::Bearer => CallerKind::User,
            AuthMethod::StaticToken => CallerKind::Token,
            AuthMethod::ManagedToken => CallerKind::ApiToken,
        },
        name: caller.principal.name.clone(),
        auth_method: match caller.method {
            AuthMethod::Session => AuthKind::Session,
            AuthMethod::Bearer => AuthKind::Bearer,
            AuthMethod::StaticToken => AuthKind::StaticToken,
            AuthMethod::ManagedToken => AuthKind::ManagedToken,
        },
        owner_supported: caller.robot.is_some()
            || caller.person.as_deref().is_some_and(owner_name_supported),
        owner: caller.person.clone(),
        local_account: caller.local,
        robot: caller.robot.clone().map(RobotRef::from),
        roles: caller.principal.roles.clone(),
        permissions: MePermissions {
            global: access::global_permissions(s.platform.policy(), &caller.principal)
                .iter()
                .map(|p| p.as_str().to_string())
                .collect(),
            scopes: caller
                .teams
                .iter()
                .map(|(team, perms)| {
                    let names = perms.iter().map(|p| p.as_str().to_string()).collect();
                    (team.clone(), names)
                })
                .collect(),
            all_scopes: Vec::new(),
        },
        groups: caller.principal.groups.clone(),
        global_roles: roles.global,
        team_roles: roles.teams,
    })
}

#[utoipa::path(get, path = "/api/v1/profiles", tag = "clusters",
    description = "Profiles, the limits per owner, and what the caller uses and has left; for a robot the limits of its team. Needs clusters:read.",
    responses((status = 200, body = ProfileList), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn profiles(
    State(s): State<AppState>,
    caller: Caller,
) -> ApiResult<ApiJson<ProfileList>> {
    service::profiles(&s, &caller).map(ApiJson)
}

#[utoipa::path(get, path = "/api/v1/clusters", tag = "clusters",
    description = "Clusters the caller may see, ordered by name. staleSince is set when the console has lost sight of the clusters for more than a minute. limit is 1 to 500, default 100; after is the next value of the previous page. Needs clusters:read.",
    params(ListQuery),
    responses((status = 200, body = ClusterList), (status = 400, body = ErrorBody), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn list_clusters(
    State(s): State<AppState>,
    caller: Caller,
    q: Result<Query<ListQuery>, QueryRejection>,
) -> ApiResult<ApiJson<ClusterList>> {
    service::list(&s, &caller, &query(q)?).map(ApiJson)
}

#[utoipa::path(post, path = "/api/v1/clusters", tag = "clusters",
    description = "Creates a cluster from a profile. The caller becomes the owner. owner can name the team instead ({\"kind\": \"Team\"}), whose members can then all use the cluster; any other owner is accepted only from a signed-in administrator. team needs clusters:create in that team, and the cluster then counts against the team and, when a person owns it, against that person; the configuration can require a team. A cluster of a robot is always in its team. Needs clusters:create.",
    request_body = CreateCluster,
    responses(
        (status = 201, body = Cluster),
        (status = 400, description = "bad_request, unknown_profile, team_required, owner_name_not_supported", body = ErrorBody),
        (status = 401, body = ErrorBody),
        (status = 403, description = "forbidden, owner_not_allowed, no_owner", body = ErrorBody),
        (status = 404, description = "not_found: the team or the robot", body = ErrorBody),
        (status = 409, description = "name_taken, already_yours (you have a cluster with this name, for example from a request that timed out), limit_exceeded (details.limit, details.max, details.used, details.of: owner:<name> or team:<name>)", body = ErrorBody),
        (status = 413, body = ErrorBody),
        (status = 415, body = ErrorBody),
        (status = 503, description = "busy, unavailable, timeout", body = ErrorBody),
    ))]
pub async fn create_cluster(
    State(s): State<AppState>,
    caller: Caller,
    b: Body<CreateCluster>,
) -> ApiResult<Response> {
    let c = service::create(s, caller, body(b)).await?;
    Ok((StatusCode::CREATED, ApiJson(c)).into_response())
}

#[utoipa::path(get, path = "/api/v1/clusters/{name}", tag = "clusters",
    description = "One cluster. A cluster of another owner answers like a missing one. Needs clusters:read.",
    params(("name" = String, Path)),
    responses((status = 200, body = Cluster), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody)))]
pub async fn get_cluster(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<ApiJson<Cluster>> {
    service::get(&s, &caller, &name).await.map(ApiJson)
}

#[utoipa::path(post, path = "/api/v1/clusters/{name}/keep", tag = "clusters",
    description = "Records that the cluster is still in use, at most once in five minutes. That moves expiresAt when expiryReason is Idle, at most to maxAge of the cluster, and nothing else moves it. For a cluster of somebody else it fails when it cannot be audited. Needs clusters:update.",
    params(("name" = String, Path)),
    responses(
        (status = 200, body = Cluster),
        (status = 401, body = ErrorBody),
        (status = 403, body = ErrorBody),
        (status = 404, body = ErrorBody),
        (status = 409, description = "conflict: the cluster is being deleted", body = ErrorBody),
        (status = 503, body = ErrorBody),
    ))]
pub async fn keep_cluster(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<ApiJson<Cluster>> {
    service::keep(s, caller, name).await.map(ApiJson)
}

#[utoipa::path(delete, path = "/api/v1/clusters/{name}", tag = "clusters",
    description = "Starts deletion. volumes of the cluster says whether its volumes and database are deleted for good (Delete) or kept (Retain), which keeps the name taken. For a cluster of somebody else it fails when it cannot be audited. Needs clusters:delete.",
    params(("name" = String, Path)),
    responses((status = 202, description = "Deletion started"), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 409, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn delete_cluster(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<StatusCode> {
    service::delete(s, caller, name, None).await?;
    Ok(StatusCode::ACCEPTED)
}

#[utoipa::path(put, path = "/api/v1/clusters/{name}/owner", tag = "clusters",
    description = "Gives the cluster to another owner. A cluster without a team can be given to one by name and then stays in it for good; otherwise the team never changes. The owner can hand it over to its team, or to one of theirs when it has none, where they may create clusters; a lead can give it to the team or one of its robots; a signed-in administrator also to any person. It must fit the limits of a person or team that it did not count against before. actions.owner of the cluster lists the kinds the caller may choose. It is audited before it happens and fails when that is not possible. Needs clusters:update.",
    params(("name" = String, Path)),
    request_body = OwnerRef,
    responses(
        (status = 200, body = Cluster),
        (status = 400, description = "bad_request, team_required (the cluster has no team and none is named), owner_name_not_supported", body = ErrorBody),
        (status = 401, body = ErrorBody),
        (status = 403, description = "forbidden, owner_not_allowed", body = ErrorBody),
        (status = 404, description = "not_found: the cluster, the team or the robot", body = ErrorBody),
        (status = 409, description = "limit_exceeded, conflict", body = ErrorBody),
        (status = 503, body = ErrorBody),
    ))]
pub async fn change_owner(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
    b: Body<OwnerRef>,
) -> ApiResult<ApiJson<Cluster>> {
    service::change_owner(s, caller, name, body(b))
        .await
        .map(ApiJson)
}

#[utoipa::path(get, path = "/api/v1/clusters/{name}/events", tag = "clusters",
    description = "Up to 100 events of the cluster, newest first. Messages are untrusted text. Needs clusters:read.",
    params(("name" = String, Path)),
    responses((status = 200, body = EventList), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody)))]
pub async fn cluster_events(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<ApiJson<EventList>> {
    service::events(&s, &caller, &name).await.map(ApiJson)
}

#[utoipa::path(get, path = "/api/v1/clusters/{name}/timeline", tag = "clusters",
    description = "What has happened to the cluster since its creation, newest first, from the audit log and the events that the host still has. Credentials and keeping are one entry for each day and principal. Without audit:read you see your own credentials only, other people have no name, and a new owner has one only when it is a team. Messages are untrusted text. Needs clusters:read.",
    params(("name" = String, Path)),
    responses((status = 200, body = Timeline), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn cluster_timeline(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<ApiJson<Timeline>> {
    timeline::of(&s, &caller, &name).await.map(ApiJson)
}

#[utoipa::path(get, path = "/api/v1/clusters/{name}/kubeconfig", tag = "clusters",
    description = "The kubeconfig of your own cluster, or of one that your team or one of its robots owns. It holds no secret: it has the address and the certificate authority of the cluster, and kubectl runs `fastcluster credential` to connect. Needs clusters:connect.",
    params(("name" = String, Path)),
    responses(
        (status = 200, body = Kubeconfig),
        (status = 401, body = ErrorBody),
        (status = 403, body = ErrorBody),
        (status = 404, body = ErrorBody),
        (status = 409, description = "kubeconfig_not_ready", body = ErrorBody),
        (status = 503, body = ErrorBody),
    ))]
pub async fn kubeconfig(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<ApiJson<Kubeconfig>> {
    service::kubeconfig(&s, &caller, &name).await.map(ApiJson)
}

#[utoipa::path(post, path = "/api/v1/clusters/{name}/credential", tag = "clusters",
    description = "A bearer token for the API server of the cluster, valid for ten minutes, for a person or a robot that may connect. A request soon after another can get the same token again; it has at least five minutes left. clusterEnds is set when the cluster itself is deleted soon. Issuing a credential counts as activity and is audited, and fails when that is not possible. At most 30 new ones per minute, principal and cluster. The answer is not cacheable. Needs clusters:connect.",
    params(("name" = String, Path)),
    responses(
        (status = 200, body = Credential),
        (status = 400, description = "owner_name_not_supported", body = ErrorBody),
        (status = 401, description = "unauthorized, sign_in_again", body = ErrorBody),
        (status = 403, description = "forbidden, no_owner", body = ErrorBody),
        (status = 404, body = ErrorBody),
        (status = 409, description = "conflict: the cluster is being deleted", body = ErrorBody),
        (status = 429, body = ErrorBody),
        (status = 503, body = ErrorBody),
    ))]
pub async fn issue_credential(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<Response> {
    let c = service::credential(s, caller, name).await?;
    Ok(no_store(StatusCode::OK, c))
}

#[utoipa::path(get, path = "/api/v1/tokens", tag = "tokens",
    description = "Your tokens; those of everybody with tokens:admin. Tokens of robots are listed with the robots. Needs tokens:read.",
    responses((status = 200, body = TokenList), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody)))]
pub async fn list_tokens(
    State(s): State<AppState>,
    caller: Caller,
) -> ApiResult<ApiJson<TokenList>> {
    tokens::list(&s, &caller).await.map(ApiJson)
}

#[utoipa::path(post, path = "/api/v1/tokens", tag = "tokens",
    description = "Creates a token that acts for you with a subset of your permissions. It cannot carry clusters:admin, tokens:admin, audit:read, usage:read or teams:lead. Only for a signed-in person. The value is returned once. Needs tokens:write.",
    request_body = CreateToken,
    responses(
        (status = 201, body = CreatedToken),
        (status = 400, body = ErrorBody),
        (status = 401, body = ErrorBody),
        (status = 403, description = "forbidden, sign_in_required", body = ErrorBody),
        (status = 409, description = "token_limit", body = ErrorBody),
    ))]
pub async fn create_token(
    State(s): State<AppState>,
    caller: Caller,
    b: Body<CreateToken>,
) -> ApiResult<Response> {
    let t = tokens::create(s, caller, body(b)).await?;
    Ok(no_store(StatusCode::CREATED, t))
}

#[utoipa::path(delete, path = "/api/v1/tokens/{id}", tag = "tokens",
    description = "Revokes a token: your own with tokens:write, that of a robot as a lead of its team or an administrator, or any with tokens:admin. A token can always revoke itself.",
    params(("id" = String, Path)),
    responses((status = 204, description = "Revoked"), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody)))]
pub async fn revoke_token(
    State(s): State<AppState>,
    caller: Caller,
    Path(id): Path<String>,
) -> ApiResult<StatusCode> {
    tokens::revoke(s, caller, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(delete, path = "/api/v1/tokens", tag = "tokens",
    description = "Revokes every active token of one person or robot: your own with tokens:write, those of a robot that you manage, or any with tokens:admin.",
    params(OwnerQuery),
    responses((status = 200, body = RevokedTokens), (status = 400, body = ErrorBody), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn revoke_tokens(
    State(s): State<AppState>,
    caller: Caller,
    q: Result<Query<OwnerQuery>, QueryRejection>,
) -> ApiResult<ApiJson<RevokedTokens>> {
    tokens::revoke_all(s, caller, query(q)).await.map(ApiJson)
}

#[utoipa::path(post, path = "/api/v1/logins", tag = "logins", security(()),
    description = "Starts the sign-in of a program without a browser. The program shows userCode, a signed-in person enters it on the page /login within ten minutes, and the program asks for the token with secret. Without authentication, limited for each address, and not for a page in a browser: a request with Origin is refused.",
    request_body = StartLogin,
    responses((status = 201, body = StartedLogin), (status = 400, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, description = "sso_disabled", body = ErrorBody), (status = 429, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn start_login(
    State(s): State<AppState>,
    Extension(ClientAddr(address)): Extension<ClientAddr>,
    headers: HeaderMap,
    b: Body<StartLogin>,
) -> ApiResult<Response> {
    logins::no_page(&headers)?;
    let started = logins::start(&s, address, body(b)).await?;
    Ok(no_store(StatusCode::CREATED, started))
}

#[utoipa::path(post, path = "/api/v1/logins/token", tag = "logins", security(()),
    description = "The token for a confirmed sign-in, once. It acts for the person who confirmed it, has their permissions for clusters, lasts 12 hours and is on their page Tokens. The secret is the authentication.",
    request_body = RedeemLogin,
    responses(
        (status = 200, body = CreatedToken),
        (status = 202, description = "Nobody has decided yet"),
        (status = 400, body = ErrorBody),
        (status = 401, description = "unauthorized, sign_in_again: the access of the person ended meanwhile", body = ErrorBody),
        (status = 403, description = "login_refused, forbidden", body = ErrorBody),
        (status = 404, description = "not_found: unknown, over or used", body = ErrorBody),
        (status = 409, description = "token_limit", body = ErrorBody),
        (status = 429, body = ErrorBody),
        (status = 503, body = ErrorBody),
    ))]
pub async fn redeem_login(
    State(s): State<AppState>,
    Extension(ClientAddr(address)): Extension<ClientAddr>,
    headers: HeaderMap,
    b: Body<RedeemLogin>,
) -> ApiResult<Response> {
    logins::no_page(&headers)?;
    Ok(match logins::redeem(s, address, body(b)).await? {
        Some(token) => no_store(StatusCode::OK, token),
        None => StatusCode::ACCEPTED.into_response(),
    })
}

#[utoipa::path(post, path = "/api/v1/logins/find", tag = "logins",
    description = "Which sign-in waits for a code. POST, because a code does not belong into an address. Only in a browser session, 20 codes in ten minutes together with decisions. Needs tokens:write.",
    request_body = LoginCode,
    responses((status = 200, body = PendingLogin), (status = 401, body = ErrorBody), (status = 403, description = "forbidden, sign_in_required", body = ErrorBody), (status = 404, description = "not_found: unknown, over or used", body = ErrorBody), (status = 429, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn find_login(
    State(s): State<AppState>,
    Extension(ClientKnown(known)): Extension<ClientKnown>,
    caller: Caller,
    b: Body<LoginCode>,
) -> ApiResult<Response> {
    let found = logins::find(&s, &caller, known, body(b)).await?;
    Ok(no_store(StatusCode::OK, found))
}

#[utoipa::path(post, path = "/api/v1/logins/decide", tag = "logins",
    description = "Confirms or refuses the sign-in that waits for a code. It works once. Only in a browser session. Needs tokens:write.",
    request_body = DecideLogin,
    responses((status = 204, description = "Decided"), (status = 401, body = ErrorBody), (status = 403, description = "forbidden, sign_in_required", body = ErrorBody), (status = 404, description = "not_found: unknown, over or used", body = ErrorBody), (status = 429, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn decide_login(
    State(s): State<AppState>,
    caller: Caller,
    b: Body<DecideLogin>,
) -> ApiResult<StatusCode> {
    logins::decide(s, caller, body(b)).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(get, path = "/api/v1/robots", tag = "robots",
    description = "The robots of the teams that the caller leads, or of every team for an administrator, with their tokens and clusters. Empty for everybody else.",
    responses((status = 200, body = RobotList), (status = 401, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn list_robots(
    State(s): State<AppState>,
    caller: Caller,
) -> ApiResult<ApiJson<RobotList>> {
    robots::list(&s, &caller).await.map(ApiJson)
}

#[utoipa::path(post, path = "/api/v1/robots", tag = "robots",
    description = "Creates a robot: a principal of a team that is not a person. Its name is unique in the team. Only for a signed-in lead of the team or administrator.",
    request_body = CreateRobot,
    responses(
        (status = 201, body = Robot),
        (status = 400, body = ErrorBody),
        (status = 401, body = ErrorBody),
        (status = 403, description = "forbidden, sign_in_required", body = ErrorBody),
        (status = 404, description = "not_found: the team", body = ErrorBody),
        (status = 409, description = "robot_exists, robot_limit", body = ErrorBody),
    ))]
pub async fn create_robot(
    State(s): State<AppState>,
    caller: Caller,
    b: Body<CreateRobot>,
) -> ApiResult<Response> {
    let r = robots::create(s, caller, body(b)).await?;
    Ok((StatusCode::CREATED, ApiJson(r)).into_response())
}

#[utoipa::path(delete, path = "/api/v1/robots/{team}/{name}", tag = "robots",
    description = "Deletes a robot. Its tokens end at the next request. Its clusters stay: the members of the team can use them, a lead can give them to another owner, and a new robot of the same name owns them again. For a lead of the team or an administrator.",
    params(("team" = String, Path), ("name" = String, Path)),
    responses((status = 204, description = "Deleted"), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody)))]
pub async fn delete_robot(
    State(s): State<AppState>,
    caller: Caller,
    Path((team, name)): Path<(String, String)>,
) -> ApiResult<StatusCode> {
    robots::delete(s, caller, RobotName { team, name }).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(post, path = "/api/v1/robots/{team}/{name}/tokens", tag = "robots",
    description = "Creates a token that acts for the robot. It works only in the team of the robot and only on clusters that the robot owns. It can carry clusters:read, clusters:create, clusters:update, clusters:delete and clusters:connect. The value is returned once. Only for a signed-in lead of the team or administrator.",
    params(("team" = String, Path), ("name" = String, Path)),
    request_body = CreateToken,
    responses(
        (status = 201, body = CreatedToken),
        (status = 400, body = ErrorBody),
        (status = 401, body = ErrorBody),
        (status = 403, description = "forbidden, sign_in_required", body = ErrorBody),
        (status = 404, body = ErrorBody),
        (status = 409, description = "token_limit", body = ErrorBody),
    ))]
pub async fn create_robot_token(
    State(s): State<AppState>,
    caller: Caller,
    Path((team, name)): Path<(String, String)>,
    b: Body<CreateToken>,
) -> ApiResult<Response> {
    let t = robots::create_token(s, caller, RobotName { team, name }, body(b)).await?;
    Ok(no_store(StatusCode::CREATED, t))
}

#[utoipa::path(get, path = "/api/v1/people", tag = "people",
    description = "Everybody who has signed in, has an active token or owns a cluster. account says whether an account holds the name, and local describes it when it is a local one. Needs tokens:admin and clusters:admin.",
    responses((status = 200, body = PersonList), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn list_people(
    State(s): State<AppState>,
    caller: Caller,
) -> ApiResult<ApiJson<PersonList>> {
    people::list(&s, &caller).await.map(ApiJson)
}

#[utoipa::path(delete, path = "/api/v1/people/{name}/access", tag = "people",
    description = "Ends the browser sessions of a person, revokes their active tokens and refuses bearer tokens that the identity provider issued before. A credential for a virtual cluster that exists already ends within ten minutes. Whether they can sign in again is up to the identity provider; disable a local account instead. Active tokens that they created for robots are revoked too and are listed in the answer; the robots stay, and so do their clusters. Needs tokens:admin.",
    params(("name" = String, Path)),
    responses((status = 200, body = EndedAccess), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn end_access(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<ApiJson<EndedAccess>> {
    people::end_access(s, caller, name).await.map(ApiJson)
}

#[utoipa::path(delete, path = "/api/v1/people/{name}/account", tag = "people",
    description = "Releases a user name. An account keeps its name, and another one with the same name is refused. A local account is deleted, and the active tokens that the person created for robots are revoked. After this the next one can have it; the sessions and tokens of the earlier one are gone. Refused while the person owns clusters. Needs tokens:admin and clusters:admin.",
    params(("name" = String, Path)),
    responses((status = 204, description = "Released"), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 409, description = "clusters_owned, last_administrator", body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn release_name(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<StatusCode> {
    people::release(s, caller, name).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(post, path = "/api/v1/people", tag = "people",
    description = "Adds a person with a local account. The answer has a one-time password, once. The name must be free among all accounts. The account cannot get permissions that the caller does not have. Needs tokens:admin and clusters:admin. 404 when local accounts are not configured.",
    request_body = CreatePerson,
    responses((status = 201, body = OneTimePassword), (status = 400, body = ErrorBody), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 409, description = "name_taken", body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn create_person(
    State(s): State<AppState>,
    caller: Caller,
    b: Body<CreatePerson>,
) -> ApiResult<Response> {
    let p = local::create(s, caller, body(b)).await?;
    Ok(no_store(StatusCode::CREATED, p))
}

#[utoipa::path(post, path = "/api/v1/people/{name}/password", tag = "people",
    description = "Gives a local account a new one-time password, which the answer has once, and ends the browser sessions of the person. Tokens stay. Needs tokens:admin and clusters:admin.",
    params(("name" = String, Path)),
    responses((status = 200, body = OneTimePassword), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn reset_password(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<Response> {
    let p = local::reset_password(s, caller, name).await?;
    Ok(no_store(StatusCode::OK, p))
}

#[utoipa::path(put, path = "/api/v1/people/{name}/groups", tag = "people",
    description = "Changes the groups of a local account, at once for its sessions. Tokens keep no group that the person has lost. Needs tokens:admin and clusters:admin.",
    params(("name" = String, Path)),
    request_body = ChangeGroups,
    responses((status = 204, description = "Changed"), (status = 400, body = ErrorBody), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 409, description = "last_administrator", body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn change_groups(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
    b: Body<ChangeGroups>,
) -> ApiResult<StatusCode> {
    local::set_groups(s, caller, name, body(b)).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(post, path = "/api/v1/people/{name}/disable", tag = "people",
    description = "Disables a local account: the person cannot sign in, their browser sessions end, and their active tokens are revoked with those that they created for robots. The clusters stay. Needs tokens:admin and clusters:admin.",
    params(("name" = String, Path)),
    responses((status = 200, body = EndedAccess), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 409, description = "last_administrator", body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn disable_person(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<ApiJson<EndedAccess>> {
    local::disable(s, caller, name).await.map(ApiJson)
}

#[utoipa::path(post, path = "/api/v1/people/{name}/enable", tag = "people",
    description = "Enables a local account again, with the password that it had. Revoked tokens stay revoked. Needs tokens:admin and clusters:admin.",
    params(("name" = String, Path)),
    responses((status = 204, description = "Enabled"), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn enable_person(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<StatusCode> {
    local::enable(s, caller, name).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(post, path = "/api/v1/people/{name}/unlock", tag = "people",
    description = "Unblocks the sign-in of a local account after failed attempts, for all browsers. The password, the groups and a disabled account stay as they are. Needs tokens:admin and clusters:admin, or teams:lead in every team in which the person has rights, when they have no others. A lead cannot unblock themselves and gets 404 for everybody else.",
    params(("name" = String, Path)),
    responses((status = 204, description = "Unblocked"), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn unlock_person(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<StatusCode> {
    local::unlock(s, caller, name).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(get, path = "/api/v1/teams/{team}/blocked-sign-ins", tag = "people",
    description = "The people of the team whose sign-in is blocked after failed attempts and whom the caller may unblock. Needs teams:lead in the team, or tokens:admin and clusters:admin.",
    params(("team" = String, Path)),
    responses((status = 200, body = BlockedPeople), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn blocked_sign_ins(
    State(s): State<AppState>,
    caller: Caller,
    Path(team): Path<String>,
) -> ApiResult<ApiJson<BlockedPeople>> {
    local::blocked_in_team(&s, &caller, &team)
        .await
        .map(ApiJson)
}

#[utoipa::path(get, path = "/api/v1/names", tag = "names",
    description = "The names of deleted clusters that are still reserved for their last owner, the newest first. Needs clusters:admin.",
    responses((status = 200, body = ReservedNameList), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn list_names(
    State(s): State<AppState>,
    caller: Caller,
) -> ApiResult<ApiJson<ReservedNameList>> {
    names::list(&s, &caller).await.map(ApiJson)
}

#[utoipa::path(delete, path = "/api/v1/names/{name}", tag = "names",
    description = "Frees the reserved name of a deleted cluster, so that everybody can use it at once. Visitors of its old applications can then arrive at those of the next cluster. It is audited and fails when that is not possible. Needs clusters:admin.",
    params(("name" = String, Path)),
    responses((status = 204, description = "Free"), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, description = "The name is not reserved", body = ErrorBody), (status = 409, description = "conflict: a cluster with this name exists", body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn free_name(
    State(s): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> ApiResult<StatusCode> {
    names::free(s, caller, name).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(get, path = "/api/v1/usage", tag = "usage",
    description = "Limit, granted and used. Used is the sum of the limits of running Pods and of requested storage, not a measurement. scope is me (default; for a robot its team), owner:<name>, team:<name> or all. Everybody sees me; a member sees the totals of a team, and with usage:read in the team also its members and clusters; everything else needs usage:read granted globally. A scope the caller may not see answers 404.",
    params(UsageQuery),
    responses((status = 200, body = UsageReport), (status = 400, body = ErrorBody), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 404, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn usage_report(
    State(s): State<AppState>,
    caller: Caller,
    q: Result<Query<UsageQuery>, QueryRejection>,
) -> ApiResult<ApiJson<UsageReport>> {
    usage::report(&s, &caller, query(q)?.scope.as_deref())
        .await
        .map(ApiJson)
}

#[utoipa::path(get, path = "/api/v1/teams", tag = "usage",
    description = "The teams of the caller with their quota. An administrator gets every team, also those that only a cluster names (known is false).",
    responses((status = 200, body = TeamList), (status = 401, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn list_teams(State(s): State<AppState>, caller: Caller) -> ApiResult<ApiJson<TeamList>> {
    usage::teams(&s, &caller).map(ApiJson)
}

#[utoipa::path(get, path = "/api/v1/audit", tag = "audit",
    description = "Audit events, newest first. action is exact or a prefix ending in *; limit is 1 to 200, default 50; before is nextBefore of the previous page. Needs audit:read.",
    params(AuditQuery),
    responses((status = 200, body = AuditList), (status = 400, body = ErrorBody), (status = 401, body = ErrorBody), (status = 403, body = ErrorBody), (status = 503, body = ErrorBody)))]
pub async fn audit_log(
    State(s): State<AppState>,
    caller: Caller,
    q: Result<Query<AuditQuery>, QueryRejection>,
) -> ApiResult<ApiJson<AuditList>> {
    service::audit_log(&s, &caller, query(q)?)
        .await
        .map(ApiJson)
}

#[utoipa::path(get, path = "/api/openapi.json", tag = "meta",
    description = "This document.",
    responses((status = 200, description = "OpenAPI 3.1"), (status = 401, body = ErrorBody)))]
pub async fn openapi_json(_caller: Caller) -> Response {
    (
        [(header::CONTENT_TYPE, "application/json")],
        crate::openapi::json(),
    )
        .into_response()
}

pub fn router() -> Router<AppState> {
    Router::new()
        .route("/api/v1/info", get(info))
        .route("/api/v1/me", get(me))
        .route("/api/v1/sign-in-help", get(sign_in_help))
        .route("/api/v1/sign-in", post(sign_in))
        .route("/api/v1/password", post(change_password))
        .route("/api/v1/profiles", get(profiles))
        .route("/api/v1/clusters", get(list_clusters).post(create_cluster))
        .route(
            "/api/v1/clusters/{name}",
            get(get_cluster).delete(delete_cluster),
        )
        .route("/api/v1/clusters/{name}/keep", post(keep_cluster))
        .route("/api/v1/clusters/{name}/owner", put(change_owner))
        .route("/api/v1/clusters/{name}/events", get(cluster_events))
        .route("/api/v1/clusters/{name}/timeline", get(cluster_timeline))
        .route("/api/v1/clusters/{name}/kubeconfig", get(kubeconfig))
        .route("/api/v1/clusters/{name}/credential", post(issue_credential))
        .route(
            "/api/v1/tokens",
            get(list_tokens).post(create_token).delete(revoke_tokens),
        )
        .route("/api/v1/tokens/{id}", delete(revoke_token))
        .route("/api/v1/logins", post(start_login))
        .route("/api/v1/logins/token", post(redeem_login))
        .route("/api/v1/logins/find", post(find_login))
        .route("/api/v1/logins/decide", post(decide_login))
        .route("/api/v1/robots", get(list_robots).post(create_robot))
        .route("/api/v1/robots/{team}/{name}", delete(delete_robot))
        .route(
            "/api/v1/robots/{team}/{name}/tokens",
            post(create_robot_token),
        )
        .route("/api/v1/people", get(list_people).post(create_person))
        .route("/api/v1/people/{name}/password", post(reset_password))
        .route("/api/v1/people/{name}/groups", put(change_groups))
        .route("/api/v1/people/{name}/disable", post(disable_person))
        .route("/api/v1/people/{name}/enable", post(enable_person))
        .route("/api/v1/people/{name}/unlock", post(unlock_person))
        .route(
            "/api/v1/teams/{team}/blocked-sign-ins",
            get(blocked_sign_ins),
        )
        .route("/api/v1/people/{name}/access", delete(end_access))
        .route("/api/v1/people/{name}/account", delete(release_name))
        .route("/api/v1/names", get(list_names))
        .route("/api/v1/names/{name}", delete(free_name))
        .route("/api/v1/usage", get(usage_report))
        .route("/api/v1/teams", get(list_teams))
        .route("/api/v1/audit", get(audit_log))
        .route("/api/openapi.json", get(openapi_json))
}
