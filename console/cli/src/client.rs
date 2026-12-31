//! Requests to one console. A token goes to this origin only: no redirect is followed, and nothing but `https` leaves the
//! machine.

use std::sync::Arc;
use std::time::Duration;

use serde_json::Value;
use time::OffsetDateTime;
use time::format_description::well_known::{Rfc2822, Rfc3339};
use ureq::http::{Method, Request, header};
use ureq::tls::{RootCerts, TlsConfig};
use ureq::{Agent, Body};

use crate::failure::{
    FORBIDDEN, Failure, NOT_FOUND, OTHER, REFUSED, Result, SIGN_IN, TRY_LATER, clean, fail,
};
use crate::origin::Origin;
use crate::store::Secret;

const MAX_ANSWER: u64 = 1024 * 1024;

/// Where the token of a request comes from, for the advice in an error.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Source {
    Login,
    Variable(&'static str),
}

#[derive(Clone, Debug)]
pub struct Identity {
    pub token: Secret,
    pub source: Source,
}

pub struct Client {
    agent: Agent,
    pub origin: Origin,
}

#[derive(Debug)]
pub struct Answer {
    pub status: u16,
    pub body: Value,
    pub retry_after: Option<u64>,
    /// The clock of the console.
    pub date: Option<i64>,
}

impl Answer {
    pub fn text(&self, field: &str) -> Option<&str> {
        self.body.get(field)?.as_str()
    }

    fn reason(&self) -> String {
        clean(self.text("message").unwrap_or("no reason given"))
    }

    /// How much of a limit is taken, when the console says so.
    fn used(&self) -> String {
        let detail = |k: &str| self.body.get("details")?.get(k)?.as_str().map(clean);
        match (detail("limit"), detail("used"), detail("max")) {
            (Some(limit), Some(used), Some(max)) => format!(" ({limit}: {used} of {max} used)"),
            _ => String::new(),
        }
    }
}

pub fn unix(text: &str) -> Option<i64> {
    let time = OffsetDateTime::parse(text, &Rfc3339).ok()?;
    Some(time.unix_timestamp())
}

impl Client {
    // The console uses ring too. The other provider needs more tools to build for every platform.
    #[allow(deprecated)]
    pub fn new(origin: Origin) -> Self {
        let tls = TlsConfig::builder()
            .root_certs(RootCerts::PlatformVerifier)
            .unversioned_rustls_crypto_provider(Arc::new(rustls::crypto::ring::default_provider()))
            .build();
        let config = Agent::config_builder()
            .tls_config(tls)
            .https_only(!origin.loopback())
            .max_redirects(0)
            .http_status_as_error(false)
            .timeout_connect(Some(Duration::from_secs(10)))
            .timeout_global(Some(Duration::from_secs(40)))
            .user_agent(concat!("fastcluster/", env!("CARGO_PKG_VERSION")));
        // A proxy would see plain http.
        let config = match origin.loopback() {
            true => config.proxy(None),
            false => config,
        };
        Self {
            agent: config.build().into(),
            origin,
        }
    }

    /// Any answer of the console, also a refusal.
    pub fn send(
        &self,
        method: Method,
        path: &str,
        token: Option<&Secret>,
        body: Option<Value>,
    ) -> Result<Answer> {
        let mut request = Request::builder()
            .method(method.clone())
            .uri(format!("{}{path}", self.origin.as_str()))
            .header(header::ACCEPT, "application/json");
        if let Some(token) = token {
            let mut value = header::HeaderValue::from_str(&format!("Bearer {}", token.expose()))
                .map_err(|_| Failure {
                    code: OTHER,
                    message: "the token has characters that no token has".into(),
                })?;
            value.set_sensitive(true);
            request = request.header(header::AUTHORIZATION, value);
        }
        let bad = |_| Failure {
            code: OTHER,
            message: "the request cannot be written".into(),
        };
        let sent = if method == Method::GET {
            self.agent.run(request.body(()).map_err(bad)?)
        } else {
            let text = body.map(|b| b.to_string()).unwrap_or_default();
            if !text.is_empty() {
                request = request.header(header::CONTENT_TYPE, "application/json");
            }
            self.agent.run(request.body(text).map_err(bad)?)
        };
        sent.map_err(|e| self.unreachable(&e))
            .and_then(|r| self.read(r))
    }

    fn unreachable(&self, e: &ureq::Error) -> Failure {
        Failure {
            code: TRY_LATER,
            message: format!(
                "the console {} cannot be reached: {}. Check the network and the address, then try again",
                self.origin.as_str(),
                clean(&e.to_string())
            ),
        }
    }

    fn read(&self, mut r: ureq::http::Response<Body>) -> Result<Answer> {
        let status = r.status().as_u16();
        if (300..400).contains(&status) {
            return fail(
                OTHER,
                format!(
                    "{} answers with a redirect, which is not followed. Use the address of the console itself",
                    self.origin.as_str()
                ),
            );
        }
        let head = |name| r.headers().get(name).and_then(|v| v.to_str().ok());
        let retry_after = head(header::RETRY_AFTER).and_then(|v| v.trim().parse().ok());
        let date = head(header::DATE)
            .and_then(|v| OffsetDateTime::parse(v, &Rfc2822).ok())
            .map(OffsetDateTime::unix_timestamp);
        let limited = r.body_mut().with_config().limit(MAX_ANSWER);
        let bytes = limited.read_to_vec().map_err(|e| self.unreachable(&e))?;
        let body = match bytes.is_empty() {
            true => Value::Null,
            false => serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        };
        Ok(Answer {
            status,
            body,
            retry_after,
            date,
        })
    }

    /// The answer to a request that has to succeed.
    pub fn call(
        &self,
        method: Method,
        path: &str,
        who: &Identity,
        body: Option<Value>,
    ) -> Result<Answer> {
        let answer = self.send(method, path, Some(&who.token), body)?;
        match answer.status {
            200..300 => Ok(answer),
            _ => Err(self.refusal(&answer, Some(&who.source))),
        }
    }

    pub fn refusal(&self, a: &Answer, source: Option<&Source>) -> Failure {
        let origin = self.origin.as_str();
        let (code, message) = match (a.status, a.text("code"), source) {
            (401, Some("sign_in_again"), _) => (
                SIGN_IN,
                format!(
                    "your organisation has not confirmed your account within the last hour. Sign in at {origin} in a browser, then try again"
                ),
            ),
            (401, _, Some(Source::Variable(name))) => (
                SIGN_IN,
                format!(
                    "the console does not accept the token in {name}: it has expired, was revoked or belongs to another console. Create a new one at {origin}"
                ),
            ),
            (401, _, _) => (
                SIGN_IN,
                format!("your sign-in has ended. Run: fastcluster login --console {origin}"),
            ),
            (403, ..) => (
                FORBIDDEN,
                format!("the console refuses this: {}", a.reason()),
            ),
            (404, Some(_), _) => (NOT_FOUND, format!("{}, or you may not see it", a.reason())),
            (429, ..) => (
                TRY_LATER,
                match a.retry_after {
                    Some(s) => format!("too many requests. Try again in {s} seconds"),
                    None => "too many requests. Try again in a minute".into(),
                },
            ),
            (502..=504, ..) => (
                TRY_LATER,
                format!(
                    "the console cannot answer now ({}). Try again soon",
                    a.reason()
                ),
            ),
            (409, Some("limit_exceeded"), _) => (REFUSED, format!("{}{}", a.reason(), a.used())),
            (409, Some("name_taken" | "already_yours"), _) => (REFUSED, a.reason()),
            (409, Some("kubeconfig_not_ready"), _) => (TRY_LATER, a.reason()),
            (_, Some(_), _) => (OTHER, a.reason()),
            (status, None, _) => (
                OTHER,
                format!("{origin} does not answer like a FastCluster console (status {status})"),
            ),
        };
        Failure { code, message }
    }

    pub fn unexpected(&self) -> Failure {
        Failure {
            code: OTHER,
            message: format!(
                "{} gave an answer that this version of fastcluster does not understand",
                self.origin.as_str()
            ),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn client() -> Client {
        Client::new(Origin::parse("https://console.example.com").unwrap())
    }

    fn refusal(status: u16, body: Value, source: Source) -> Failure {
        let answer = Answer {
            status,
            body,
            retry_after: Some(7),
            date: None,
        };
        client().refusal(&answer, Some(&source))
    }

    #[test]
    fn every_refusal_says_what_to_do_and_has_its_exit_code() {
        let code = |c: &str| json!({"code": c, "message": "the \u{1b}[2Jreason"});
        for (status, body, source, exit, says) in [
            (
                401,
                code("sign_in_again"),
                Source::Login,
                SIGN_IN,
                "in a browser",
            ),
            (
                401,
                code("unauthorized"),
                Source::Login,
                SIGN_IN,
                "fastcluster login --console https://console.example.com",
            ),
            (
                401,
                code("unauthorized"),
                Source::Variable("FC_TOKEN"),
                SIGN_IN,
                "FC_TOKEN",
            ),
            (
                403,
                code("forbidden"),
                Source::Login,
                FORBIDDEN,
                "the [2Jreason",
            ),
            (
                404,
                code("not_found"),
                Source::Login,
                NOT_FOUND,
                "may not see it",
            ),
            (
                404,
                Value::Null,
                Source::Login,
                OTHER,
                "does not answer like",
            ),
            (
                429,
                code("too_many_requests"),
                Source::Login,
                TRY_LATER,
                "in 7 seconds",
            ),
            (
                503,
                code("unavailable"),
                Source::Login,
                TRY_LATER,
                "Try again soon",
            ),
            (502, Value::Null, Source::Login, TRY_LATER, "Try again soon"),
            (409, code("conflict"), Source::Login, OTHER, "reason"),
            (
                409,
                json!({"code": "limit_exceeded", "message": "full", "details": {"limit": "cpu", "max": "4", "used": "3"}}),
                Source::Login,
                REFUSED,
                "full (cpu: 3 of 4 used)",
            ),
            (409, code("name_taken"), Source::Login, REFUSED, "reason"),
            (
                409,
                code("kubeconfig_not_ready"),
                Source::Login,
                TRY_LATER,
                "reason",
            ),
        ] {
            let f = refusal(status, body, source);
            assert_eq!(f.code, exit, "{status}: {}", f.message);
            assert!(f.message.contains(says), "{}", f.message);
            assert!(!f.message.contains('\u{1b}'), "{:?}", f.message);
        }
    }

    #[test]
    fn times_of_the_console_are_read() {
        assert_eq!(unix("1970-01-01T00:01:00Z"), Some(60));
        assert_eq!(unix("1970-01-01T00:01:00.123456Z"), Some(60));
        assert_eq!(unix("soon"), None);
        let date = OffsetDateTime::parse("Thu, 01 Jan 1970 00:01:00 GMT", &Rfc2822);
        assert_eq!(date.unwrap().unix_timestamp(), 60);
    }
}
