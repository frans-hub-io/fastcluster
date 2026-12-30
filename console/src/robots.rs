use chrono::Utc;
use franshub_auth::stored_precision;
use franshub_http::ApiError;
use serde_json::json;
use uuid::Uuid;

use crate::access::{CLUSTERS_ADMIN, Caller, TEAMS_LEAD};
use crate::app::AppState;
use crate::config::dns_label;
use crate::crd::{Owner, VirtualCluster};
use crate::db::{Robot, RobotName};
use crate::error::{ErrorCode, error, forbidden_permission, not_found};
use crate::model;
use crate::service::{detached, name_of, refused};
use crate::tokens::{self, Holder, store_error};

const MAX_PER_TEAM: usize = 50;

pub fn manages(caller: &Caller, team: &str) -> bool {
    caller.in_team(TEAMS_LEAD, team) || caller.has(CLUSTERS_ADMIN)
}

pub fn manages_any(caller: &Caller) -> bool {
    caller.teams.keys().any(|t| manages(caller, t)) || caller.has(CLUSTERS_ADMIN)
}

/// A team in which the caller has no rights answers like one that does not exist.
fn require_manager(caller: &Caller, team: &str) -> Result<(), ApiError> {
    if manages(caller, team) {
        Ok(())
    } else if caller.teams.contains_key(team) {
        Err(forbidden_permission(TEAMS_LEAD))
    } else {
        Err(not_found("team"))
    }
}

fn require_sign_in(caller: &Caller) -> Result<(), ApiError> {
    if caller.signed_in() {
        return Ok(());
    }
    Err(error(
        ErrorCode::SignInRequired,
        "robots and their tokens can only be created by a signed-in person",
    ))
}

fn owns(robot: &RobotName, vc: &VirtualCluster) -> bool {
    vc.spec.team.as_ref() == Some(&robot.team) && vc.spec.owner == Owner::robot(&robot.name)
}

async fn found(s: &AppState, caller: &Caller, name: &RobotName) -> Result<Robot, ApiError> {
    require_manager(caller, &name.team)?;
    let robot = s.db.robot(name).await.map_err(store_error)?;
    robot.ok_or_else(|| not_found("robot"))
}

/// The robots that the caller manages; nothing for everybody else.
pub async fn list(s: &AppState, caller: &Caller) -> Result<model::RobotList, ApiError> {
    let mut robots = s.db.robots().await.map_err(store_error)?;
    robots.retain(|r| manages(caller, &r.name.team));
    let ids: Vec<Uuid> = robots.iter().map(|r| r.id).collect();
    let tokens = s.db.robot_tokens(&ids).await.map_err(store_error)?;
    let clusters = s.clusters.cached_list()?;
    Ok(model::RobotList {
        items: robots
            .into_iter()
            .map(|r| {
                let mut names: Vec<String> = clusters
                    .iter()
                    .filter(|vc| owns(&r.name, vc))
                    .map(|vc| name_of(vc).to_string())
                    .collect();
                names.sort();
                model::Robot {
                    known: s.teams.contains(&r.name.team),
                    grantable: tokens::grantable(caller, &r.name.team),
                    clusters: names,
                    tokens: tokens
                        .iter()
                        .filter(|(g, _)| g.robot_id == Some(r.id))
                        .map(|(g, t)| tokens::info(g, t))
                        .collect(),
                    team: r.name.team,
                    name: r.name.name,
                    description: r.description,
                    created_by: r.created_by,
                    created_at: r.created_at,
                }
            })
            .collect(),
        teams: s
            .teams
            .iter()
            .filter(|t| manages(caller, t))
            .cloned()
            .collect(),
        permissions: tokens::robot_choices(s),
    })
}

pub async fn create(
    s: AppState,
    caller: Caller,
    request: Result<model::CreateRobot, ApiError>,
) -> Result<model::Robot, ApiError> {
    detached(async move {
        let target = request
            .as_ref()
            .ok()
            .map(|r| format!("{}/{}", r.team, r.name));
        let result = create_inner(&s, &caller, request).await;
        refused(&s, &caller, "robot.create", target.as_deref(), result).await
    })
    .await
}

async fn create_inner(
    s: &AppState,
    caller: &Caller,
    request: Result<model::CreateRobot, ApiError>,
) -> Result<model::Robot, ApiError> {
    require_sign_in(caller)?;
    let req = request?;
    require_manager(caller, &req.team)?;
    if !s.teams.contains(&req.team) {
        return Err(not_found("team"));
    }
    if !dns_label(&req.name) {
        return Err(error(
            ErrorCode::BadRequest,
            "the name must have 1 to 63 lowercase letters, digits or dashes and start and end with a letter or digit",
        ));
    }
    let description = tokens::description(req.description)?;
    let all = s.db.robots().await.map_err(store_error)?;
    if all.iter().filter(|r| r.name.team == req.team).count() >= MAX_PER_TEAM {
        return Err(error(
            ErrorCode::RobotLimit,
            format!("a team can have {MAX_PER_TEAM} robots; delete one first"),
        ));
    }
    let clusters = s.clusters.cached_list()?;
    let robot = Robot {
        epoch: 0,
        id: Uuid::now_v7(),
        name: RobotName {
            team: req.team,
            name: req.name,
        },
        description,
        created_by: caller.principal.name.clone(),
        created_at: stored_precision(Utc::now()),
    };
    if !s.db.insert_robot(&robot).await.map_err(store_error)? {
        return Err(error(
            ErrorCode::RobotExists,
            "the team already has a robot with this name",
        ));
    }
    let detail = json!({"id": robot.id, "team": robot.name.team, "name": robot.name.name});
    let _ = s.audit.record(caller, "robot.create", None, detail).await;
    let clusters = clusters.iter().filter(|vc| owns(&robot.name, vc));
    Ok(model::Robot {
        grantable: tokens::grantable(caller, &robot.name.team),
        clusters: clusters.map(|vc| name_of(vc).to_string()).collect(),
        team: robot.name.team,
        name: robot.name.name,
        description: robot.description,
        created_by: robot.created_by,
        created_at: robot.created_at,
        known: true,
        tokens: Vec::new(),
    })
}

/// Its tokens end at the next request on every replica. Its clusters stay, with the team.
pub async fn delete(s: AppState, caller: Caller, name: RobotName) -> Result<(), ApiError> {
    detached(async move {
        let target = name.to_string();
        let result = delete_inner(&s, &caller, &name).await;
        refused(&s, &caller, "robot.delete", Some(&target), result).await
    })
    .await
}

async fn delete_inner(s: &AppState, caller: &Caller, name: &RobotName) -> Result<(), ApiError> {
    let robot = found(s, caller, name).await?;
    let held = s.db.active_robot_tokens(robot.id).await;
    let held = held.map_err(store_error)?;
    if !s.db.delete_robot(robot.id).await.map_err(store_error)? {
        return Err(not_found("robot"));
    }
    // They have no grant any more and are refused already; this is for the count of active tokens.
    let _ = tokens::revoke_active(s, &held).await;
    let ids: Vec<Uuid> = held.iter().map(|(g, _)| g.token_id).collect();
    let detail = json!({"id": robot.id, "team": name.team, "name": name.name, "tokenIds": ids});
    let _ = s.audit.record(caller, "robot.delete", None, detail).await;
    Ok(())
}

pub async fn create_token(
    s: AppState,
    caller: Caller,
    name: RobotName,
    request: Result<model::CreateToken, ApiError>,
) -> Result<model::CreatedToken, ApiError> {
    detached(async move {
        let mut recorded = None;
        let result = async {
            require_sign_in(&caller)?;
            let robot = found(&s, &caller, &name).await?;
            tokens::issue(
                &s,
                &caller,
                Holder::Robot(&robot),
                request?,
                None,
                &mut recorded,
            )
            .await
        }
        .await;
        tokens::not_created(&s, &caller, Some(&name.to_string()), recorded, result).await
    })
    .await
}
