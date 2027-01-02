use utoipa::openapi::security::{
    ApiKey, ApiKeyValue, HttpAuthScheme, HttpBuilder, SecurityRequirement, SecurityScheme,
};
use utoipa::{Modify, OpenApi};

use crate::api;

struct Security;

impl Modify for Security {
    fn modify(&self, doc: &mut utoipa::openapi::OpenApi) {
        let c = doc.components.get_or_insert_with(Default::default);
        c.add_security_scheme(
            "bearer",
            SecurityScheme::Http(
                HttpBuilder::new()
                    .scheme(HttpAuthScheme::Bearer)
                    .description(Some(
                        "A console token (fc_...), a static token or an OIDC access token",
                    ))
                    .build(),
            ),
        );
        c.add_security_scheme(
            "session",
            SecurityScheme::ApiKey(ApiKey::Cookie(ApiKeyValue::with_description(
                "__Host-fastcluster_session",
                "Set by POST /api/v1/sign-in or by GET /auth/login. Every request other than GET and HEAD also needs the header X-FransHub-Request: 1",
            ))),
        );
        doc.security = Some(vec![
            SecurityRequirement::new("bearer", Vec::<String>::new()),
            SecurityRequirement::new("session", Vec::<String>::new()),
        ]);
    }
}

#[derive(OpenApi)]
#[openapi(
    info(
        title = "FastCluster console",
        description = "REST API of the FastCluster console. Errors have the shape ErrorBody; any route can also answer 421 misdirected_request, 429 too_many_requests (with Retry-After), 500 internal and 503 busy, timeout or unavailable. Permissions: clusters:read, clusters:create, clusters:update, clusters:delete, clusters:connect, clusters:admin, tokens:read, tokens:write, tokens:admin, audit:read, usage:read, teams:lead. A permission granted in a team counts only there. Sign-in: POST /api/v1/sign-in with a local account, GET /auth/login?return=/path with the identity provider, POST /auth/logout; a failed sign-in returns to /?loginError=code.",
        license(name = "Apache-2.0", identifier = "Apache-2.0")
    ),
    paths(
        api::info,
        api::me,
        api::sign_in_help,
        api::sign_in,
        api::change_password,
        api::profiles,
        api::list_clusters,
        api::create_cluster,
        api::get_cluster,
        api::keep_cluster,
        api::change_owner,
        api::delete_cluster,
        api::cluster_events,
        api::cluster_timeline,
        api::kubeconfig,
        api::issue_credential,
        api::list_tokens,
        api::create_token,
        api::revoke_token,
        api::revoke_tokens,
        api::start_login,
        api::redeem_login,
        api::find_login,
        api::decide_login,
        api::list_robots,
        api::create_robot,
        api::delete_robot,
        api::create_robot_token,
        api::list_people,
        api::create_person,
        api::reset_password,
        api::change_groups,
        api::disable_person,
        api::enable_person,
        api::unlock_person,
        api::blocked_sign_ins,
        api::end_access,
        api::release_name,
        api::list_names,
        api::free_name,
        api::usage_report,
        api::list_teams,
        api::audit_log,
        api::openapi_json,
    ),
    modifiers(&Security)
)]
struct Doc;

pub fn json() -> String {
    let mut s = Doc::openapi().to_pretty_json().unwrap_or_default();
    s.push('\n');
    s
}
