use axum::http::StatusCode;
use franshub_http::ApiError;
use serde::Serialize;
use utoipa::ToSchema;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, ToSchema)]
#[serde(rename_all = "snake_case")]
pub enum ErrorCode {
    BadRequest,
    ConfirmationMismatch,
    Unauthorized,
    /// The identity provider has not confirmed the person within the last hour.
    SignInAgain,
    Forbidden,
    NoOwner,
    OwnerNotAllowed,
    OwnerNameNotSupported,
    SignInRequired,
    /// The name or the password of a local account is wrong, or the account is disabled.
    WrongPassword,
    /// The password is a one-time password: the sign-in needs a new one too.
    PasswordChangeRequired,
    WeakPassword,
    /// Without an identity provider one local administrator must be able to sign in.
    LastAdministrator,
    /// The person refused the sign-in of a program.
    LoginRefused,
    NotFound,
    MethodNotAllowed,
    Conflict,
    NameTaken,
    AlreadyYours,
    LimitExceeded,
    TokenLimit,
    RobotExists,
    RobotLimit,
    UnknownProfile,
    TeamRequired,
    KubeconfigNotReady,
    ClustersOwned,
    PayloadTooLarge,
    UnsupportedMediaType,
    MisdirectedRequest,
    TooManyRequests,
    SsoDisabled,
    Timeout,
    Busy,
    Unavailable,
    Internal,
}

impl ErrorCode {
    pub fn as_str(self) -> String {
        match serde_json::to_value(self) {
            Ok(serde_json::Value::String(s)) => s,
            _ => "internal".into(),
        }
    }

    pub fn status(self) -> StatusCode {
        use ErrorCode::*;
        match self {
            BadRequest
            | ConfirmationMismatch
            | OwnerNameNotSupported
            | UnknownProfile
            | TeamRequired
            | WeakPassword => StatusCode::BAD_REQUEST,
            Unauthorized | SignInAgain => StatusCode::UNAUTHORIZED,
            Forbidden
            | NoOwner
            | OwnerNotAllowed
            | SignInRequired
            | LoginRefused
            | WrongPassword
            | PasswordChangeRequired => StatusCode::FORBIDDEN,
            NotFound | SsoDisabled => StatusCode::NOT_FOUND,
            MethodNotAllowed => StatusCode::METHOD_NOT_ALLOWED,
            Conflict | NameTaken | AlreadyYours | LimitExceeded | TokenLimit | RobotExists
            | RobotLimit | KubeconfigNotReady | ClustersOwned | LastAdministrator => {
                StatusCode::CONFLICT
            }
            PayloadTooLarge => StatusCode::PAYLOAD_TOO_LARGE,
            UnsupportedMediaType => StatusCode::UNSUPPORTED_MEDIA_TYPE,
            MisdirectedRequest => StatusCode::MISDIRECTED_REQUEST,
            TooManyRequests => StatusCode::TOO_MANY_REQUESTS,
            Timeout | Busy | Unavailable => StatusCode::SERVICE_UNAVAILABLE,
            Internal => StatusCode::INTERNAL_SERVER_ERROR,
        }
    }
}

pub fn error(code: ErrorCode, message: impl Into<String>) -> ApiError {
    ApiError::new(code.status(), &code.as_str(), message)
}

pub fn not_found(what: &str) -> ApiError {
    error(ErrorCode::NotFound, format!("{what} not found"))
}

pub fn forbidden_permission(permission: &str) -> ApiError {
    error(
        ErrorCode::Forbidden,
        format!("requires permission {permission}"),
    )
    .with_details(serde_json::json!({"required": permission}))
}

pub fn unavailable(what: &str) -> ApiError {
    error(ErrorCode::Unavailable, format!("{what} is unavailable"))
}
