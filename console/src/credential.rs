//! Credentials for virtual clusters: a signed token for one principal and one cluster, valid for ten minutes. The rules
//! that a virtual API server checks are in docs/design.md, section 19.

use std::collections::HashMap;
use std::net::IpAddr;
use std::path::Path;
use std::sync::Mutex;

use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use chrono::{DateTime, Utc};
use franshub_http::ApiError;
use ring::digest::{SHA256, digest};
use ring::rand::SystemRandom;
use ring::signature::{ECDSA_P256_SHA256_FIXED_SIGNING, EcdsaKeyPair, KeyPair};
use rustls::pki_types::PrivatePkcs8KeyDer;
use rustls::pki_types::pem::{Error as PemError, PemObject};
use serde_json::{Value, json};
use uuid::Uuid;

use crate::access::{Caller, Channel, owner_name_supported};
use crate::error::{ErrorCode, error};

pub const LIFETIME: i64 = 600;
/// A credential is given out again to the same caller while it has this much left. So a client that keeps none asks as
/// often as it likes and still leaves one audit record in five minutes.
const REUSE: i64 = 300;
const MAX_KEPT: usize = 10_000;

/// The signing key, read from its file for every signature, because the operator may replace it.
struct Key {
    pair: EcdsaKeyPair,
    /// The thumbprint after RFC 7638.
    id: String,
    random: SystemRandom,
}

impl Key {
    fn read(path: &Path) -> anyhow::Result<Self> {
        let random = SystemRandom::new();
        // The other errors may repeat a part of the file.
        let der = PrivatePkcs8KeyDer::from_pem_file(path).map_err(|e| match e {
            PemError::Io(e) => anyhow::anyhow!("reading the key file: {e}"),
            _ => anyhow::anyhow!("the file has no PKCS #8 key"),
        })?;
        let algorithm = &ECDSA_P256_SHA256_FIXED_SIGNING;
        let pair = EcdsaKeyPair::from_pkcs8(algorithm, der.secret_pkcs8_der(), &random)
            .map_err(|_| anyhow::anyhow!("the key is not an ECDSA P-256 key"))?;
        let point = pair.public_key().as_ref();
        let coordinate = |part: &[u8]| URL_SAFE_NO_PAD.encode(part);
        let (x, y) = (coordinate(&point[1..33]), coordinate(&point[33..65]));
        let canonical = format!(r#"{{"crv":"P-256","kty":"EC","x":"{x}","y":"{y}"}}"#);
        let id = URL_SAFE_NO_PAD.encode(digest(&SHA256, canonical.as_bytes()));
        Ok(Self { pair, id, random })
    }

    fn sign(&self, claims: &Value) -> anyhow::Result<String> {
        let part = |v: &Value| URL_SAFE_NO_PAD.encode(v.to_string());
        let head = json!({"alg": "ES256", "kid": self.id, "typ": "JWT"});
        let input = format!("{}.{}", part(&head), part(claims));
        let signature = self
            .pair
            .sign(&self.random, input.as_bytes())
            .map_err(|_| anyhow::anyhow!("signing failed"))?;
        Ok(format!("{input}.{}", URL_SAFE_NO_PAD.encode(signature)))
    }
}

#[derive(Clone)]
pub struct Issued {
    pub token: String,
    pub id: Uuid,
    pub expires_at: DateTime<Utc>,
}

/// Everything that the audit record of a credential names.
#[derive(Clone, PartialEq, Eq, Hash)]
struct Holder {
    subject: String,
    cluster: String,
    key: String,
    client: IpAddr,
    token: Option<Uuid>,
    auth: &'static str,
    mcp: bool,
}

#[derive(Default)]
pub struct Issuer {
    kept: Mutex<HashMap<Holder, Issued>>,
}

/// The user name inside the virtual cluster, without its prefix.
pub fn subject(caller: &Caller) -> Result<String, ApiError> {
    match (&caller.robot, &caller.person) {
        (Some(robot), _) => Ok(robot.to_string()),
        (None, Some(name)) if owner_name_supported(name) => Ok(format!("user:{name}")),
        (None, Some(_)) => Err(error(
            ErrorCode::OwnerNameNotSupported,
            "a virtual cluster does not accept this user name: it must start with a letter or digit, use only letters, digits and . _ % + @ -, and have at most 253 characters",
        )),
        (None, None) => Err(error(
            ErrorCode::NoOwner,
            "this token does not act for a person or a robot, so it gets no credential",
        )),
    }
}

/// A credential that is ready to be recorded and given out.
pub struct Draft {
    holder: Holder,
    pub issued: Issued,
    /// Whether it was given out and recorded before.
    pub again: bool,
}

impl Issuer {
    pub fn draft(
        &self,
        path: &Path,
        origin: &str,
        caller: &Caller,
        cluster_uid: &str,
    ) -> anyhow::Result<Draft> {
        let key = Key::read(path)?;
        let subject = subject(caller).map_err(|e| anyhow::anyhow!("{}", e.body().message))?;
        let holder = Holder {
            subject,
            cluster: cluster_uid.into(),
            key: key.id.clone(),
            client: caller.client,
            token: caller.token.as_ref().map(|(id, _)| *id),
            auth: caller.auth_label(),
            mcp: caller.channel == Channel::Mcp,
        };
        let now = Utc::now().timestamp();
        let kept = self.kept.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(issued) = kept.get(&holder)
            && issued.expires_at.timestamp() - now >= REUSE
        {
            let issued = issued.clone();
            return Ok(Draft {
                holder,
                issued,
                again: true,
            });
        }
        drop(kept);
        let id = Uuid::new_v4();
        let end = now + LIFETIME;
        let token = key.sign(&json!({
            "iss": format!("{origin}/credentials"),
            "aud": format!("fastcluster:{cluster_uid}"),
            "sub": holder.subject,
            "groups": ["admins"],
            "iat": now,
            "nbf": now,
            "exp": end,
            "jti": id,
        }))?;
        let expires_at = DateTime::from_timestamp(end, 0).unwrap_or_default();
        Ok(Draft {
            holder,
            issued: Issued {
                token,
                id,
                expires_at,
            },
            again: false,
        })
    }

    /// Keeps a credential whose audit record is written.
    pub fn keep(&self, draft: Draft) -> Issued {
        if !draft.again {
            let mut kept = self.kept.lock().unwrap_or_else(|e| e.into_inner());
            let now = Utc::now().timestamp();
            kept.retain(|_, i| i.expires_at.timestamp() - now >= REUSE);
            if kept.len() < MAX_KEPT {
                kept.insert(draft.holder, draft.issued.clone());
            }
        }
        draft.issued
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_key_id_is_the_thumbprint_of_rfc_7638() {
        let pair = rcgen::KeyPair::generate_for(&rcgen::PKCS_ECDSA_P256_SHA256).unwrap();
        let path = std::env::temp_dir().join(format!("key-{}.pem", Uuid::new_v4()));
        std::fs::write(&path, pair.serialize_pem()).unwrap();
        let key = Key::read(&path).unwrap();
        assert_eq!(key.id.len(), 43);
        assert_eq!(key.id, Key::read(&path).unwrap().id);
        std::fs::write(&path, "no key").unwrap();
        assert!(Key::read(&path).is_err());
        std::fs::remove_file(&path).unwrap();
    }
}
