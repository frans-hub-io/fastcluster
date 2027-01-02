//! The token endpoint of the identity provider. The platform signs people in but gives away no refresh token, and only
//! with one can the console ask again whether a person still exists and in which groups they are.

use std::sync::{Arc, RwLock};
use std::time::Duration;

use anyhow::{Context, bail};
use axum::http::header;
use franshub_oidc::settings::is_loopback;
use franshub_oidc::{Oidc, OidcSettings};
use serde_json::{Map, Value};
use url::Url;

use crate::model::Sensitive;

const MAX_ANSWER: usize = 1024 * 1024;
const MAX_REFRESH_TOKEN: usize = 16 * 1024;
const TIMEOUT: Duration = Duration::from_secs(5);

struct Endpoint {
    url: Url,
    basic: bool,
    userinfo: bool,
}

pub struct Provider {
    pub oidc: Arc<Oidc>,
    secret: Sensitive,
    http: reqwest::Client,
    hosts: Vec<String>,
    endpoint: RwLock<Option<Arc<Endpoint>>>,
}

#[derive(Default)]
pub struct Tokens {
    pub id: Option<String>,
    pub access: Option<String>,
    pub refresh: Option<Sensitive>,
}

/// Why there are no tokens.
#[derive(Debug)]
pub enum Failure {
    /// The provider refuses this grant for good, with this code.
    Refused(String),
    /// No answer, or one that says nothing about the person.
    Unavailable(anyhow::Error),
}

impl From<anyhow::Error> for Failure {
    fn from(e: anyhow::Error) -> Self {
        Failure::Unavailable(e)
    }
}

fn form_encode(s: &str) -> String {
    url::form_urlencoded::byte_serialize(s.as_bytes()).collect()
}

/// The code of an OAuth error answer.
fn error_code(body: &[u8]) -> Option<String> {
    let v: Value = serde_json::from_slice(body).ok()?;
    let code = v.get("error")?.as_str()?;
    let plain = |b: u8| b.is_ascii_alphanumeric() || b == b'_' || b == b'-';
    (!code.is_empty() && code.len() <= 64 && code.bytes().all(plain)).then(|| code.to_string())
}

/// An error in the settings of the console, or one that passes, says nothing about the person.
fn refused(status: u16, body: &[u8]) -> Option<String> {
    let about_us = [
        "invalid_client",
        "unauthorized_client",
        "unsupported_grant_type",
        "temporarily_unavailable",
        "slow_down",
    ];
    error_code(body)
        .filter(|code| matches!(status, 400 | 401 | 403) && !about_us.contains(&code.as_str()))
}

impl Provider {
    pub fn new(oidc: Arc<Oidc>, secret: Sensitive) -> anyhow::Result<Self> {
        let s = &oidc.settings;
        let mut hosts = s.allowed_hosts.clone();
        hosts.extend(s.issuer_url.host_str().map(str::to_ascii_lowercase));
        franshub_http::install_crypto_provider();
        let mut http = reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .timeout(TIMEOUT);
        if let Some(path) = &s.ca_file {
            let pem = std::fs::read(path).context("reading the OIDC CA file")?;
            for c in reqwest::Certificate::from_pem_bundle(&pem)? {
                http = http.add_root_certificate(c);
            }
        }
        Ok(Self {
            http: http.build()?,
            hosts,
            secret,
            endpoint: RwLock::new(None),
            oidc,
        })
    }

    pub fn settings(&self) -> &OidcSettings {
        &self.oidc.settings
    }

    /// The same rule as for the other addresses of the provider.
    fn allowed(&self, u: &Url) -> bool {
        (u.scheme() == "https" || (u.scheme() == "http" && is_loopback(u)))
            && u.username().is_empty()
            && u.password().is_none()
            && u.host_str()
                .is_some_and(|h| self.hosts.iter().any(|a| a.eq_ignore_ascii_case(h)))
    }

    async fn send(&self, request: reqwest::RequestBuilder) -> anyhow::Result<(u16, Vec<u8>)> {
        let mut answer = request
            .header(header::ACCEPT, "application/json")
            .send()
            .await
            .map_err(reqwest::Error::without_url)?;
        let status = answer.status().as_u16();
        let mut body = Vec::new();
        while let Some(chunk) = answer.chunk().await.map_err(reqwest::Error::without_url)? {
            if body.len() + chunk.len() > MAX_ANSWER {
                bail!("the answer of the identity provider is too large");
            }
            body.extend_from_slice(&chunk);
        }
        Ok((status, body))
    }

    fn known(&self) -> Option<Arc<Endpoint>> {
        let known = self.endpoint.read().unwrap_or_else(|e| e.into_inner());
        known.clone()
    }

    async fn discover(&self) -> anyhow::Result<Value> {
        let issuer = &self.settings().issuer;
        let base = issuer.trim_end_matches('/');
        let url = Url::parse(&format!("{base}/.well-known/openid-configuration"))?;
        let (status, body) = self.send(self.http.get(url)).await?;
        if status != 200 {
            bail!("the discovery endpoint answered {status}");
        }
        let doc: Value =
            serde_json::from_slice(&body).context("the discovery document is not JSON")?;
        if doc["issuer"].as_str() != Some(issuer) {
            bail!("the discovery document names another issuer");
        }
        Ok(doc)
    }

    /// Whether the provider serves its discovery document now. It says nothing about whether a sign-in succeeds.
    pub async fn answers(&self) -> bool {
        self.discover().await.is_ok()
    }

    async fn endpoint(&self) -> anyhow::Result<Arc<Endpoint>> {
        let known = self.known();
        if let Some(e) = known {
            return Ok(e);
        }
        let doc = self.discover().await?;
        let url = Url::parse(doc["token_endpoint"].as_str().unwrap_or_default())
            .context("token_endpoint")?;
        if !self.allowed(&url) {
            bail!("the token endpoint is outside the issuer host and the allowed hosts");
        }
        let basic = match doc["token_endpoint_auth_methods_supported"].as_array() {
            Some(methods) => methods.iter().any(|m| m == "client_secret_basic"),
            None => true,
        };
        let userinfo = doc["userinfo_endpoint"].is_string();
        let found = Arc::new(Endpoint {
            url,
            basic,
            userinfo,
        });
        *self.endpoint.write().unwrap_or_else(|e| e.into_inner()) = Some(found.clone());
        Ok(found)
    }

    async fn tokens(&self, grant: &[(&str, &str)]) -> Result<Tokens, Failure> {
        let endpoint = self.endpoint().await?;
        let mut form = grant.to_vec();
        let mut request = self.http.post(endpoint.url.clone());
        let id = &self.settings().client_id;
        if endpoint.basic {
            let secret = form_encode(self.secret.expose());
            request = request.basic_auth(form_encode(id), Some(secret));
        } else {
            form.push(("client_id", id));
            form.push(("client_secret", self.secret.expose()));
        }
        let (status, body) = self.send(request.form(&form)).await?;
        if status != 200 {
            return Err(match refused(status, &body) {
                Some(code) => Failure::Refused(code),
                None => {
                    // The provider may have moved the endpoint.
                    *self.endpoint.write().unwrap_or_else(|e| e.into_inner()) = None;
                    let code = error_code(&body).unwrap_or_default();
                    anyhow::anyhow!("the token endpoint answered {status} {code}").into()
                }
            });
        }
        let mut v: Map<String, Value> =
            serde_json::from_slice(&body).context("the token response is not a JSON object")?;
        let mut text = |name: &str| match v.remove(name) {
            Some(Value::String(s)) if !s.is_empty() => Some(s),
            _ => None,
        };
        if text("token_type").is_some_and(|t| !t.eq_ignore_ascii_case("bearer")) {
            return Err(anyhow::anyhow!("unexpected token_type").into());
        }
        Ok(Tokens {
            id: text("id_token"),
            access: text("access_token"),
            refresh: text("refresh_token")
                .filter(|t| t.len() <= MAX_REFRESH_TOKEN)
                .map(Sensitive::new),
        })
    }

    pub async fn exchange(&self, code: &str, verifier: &str) -> Result<Tokens, Failure> {
        self.tokens(&[
            ("grant_type", "authorization_code"),
            ("code", code),
            ("redirect_uri", self.settings().redirect_url.as_str()),
            ("code_verifier", verifier),
        ])
        .await
    }

    pub async fn refresh(&self, token: &Sensitive) -> Result<Tokens, Failure> {
        self.tokens(&[
            ("grant_type", "refresh_token"),
            ("refresh_token", token.expose()),
        ])
        .await
    }

    /// What the userinfo endpoint says about this person; `None` when the provider has none.
    pub async fn userinfo(
        &self,
        tokens: &Tokens,
        subject: &str,
    ) -> anyhow::Result<Option<Map<String, Value>>> {
        let Some(access) = &tokens.access else {
            return Ok(None);
        };
        if !self.endpoint().await?.userinfo {
            return Ok(None);
        }
        let provider = self.oidc.provider().context("no discovery yet")?;
        self.oidc
            .userinfo(&provider, access, subject)
            .await
            .map(Some)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_an_answer_about_the_grant_ends_it() {
        for (status, body, want) in [
            (400, r#"{"error":"invalid_grant"}"#, Some("invalid_grant")),
            (401, r#"{"error":"access_denied"}"#, Some("access_denied")),
            (400, r#"{"error":"invalid_client"}"#, None),
            (401, r#"{"error":"unauthorized_client"}"#, None),
            (403, "<html>blocked</html>", None),
            (429, r#"{"error":"slow_down"}"#, None),
            (500, r#"{"error":"invalid_grant"}"#, None),
        ] {
            assert_eq!(refused(status, body.as_bytes()).as_deref(), want, "{body}");
        }
    }
}
