use std::collections::HashMap;
use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::sync::{Arc, Mutex};

use axum::extract::{ConnectInfo, Request, State};
use axum::http::{Extensions, HeaderMap, HeaderValue, Method, header};
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use franshub_http::ApiError;
use ipnet::IpNet;
use tokio::sync::Semaphore;
use tokio::time::Instant;

use crate::app::AppState;
use crate::error::{ErrorCode, error};

const MAX_KEYS: usize = 10_000;

#[derive(Debug)]
pub struct Buckets {
    per_second: f64,
    burst: f64,
    map: Mutex<HashMap<String, (f64, Instant)>>,
}

impl Buckets {
    pub fn new(per_second: f64, burst: u32) -> Self {
        Self {
            per_second: per_second.max(f64::MIN_POSITIVE),
            burst: f64::from(burst.max(1)),
            map: Mutex::new(HashMap::new()),
        }
    }

    pub fn take(&self, key: &str) -> Result<(), u64> {
        let now = Instant::now();
        let mut map = self.map.lock().unwrap_or_else(|e| e.into_inner());
        if map.len() >= MAX_KEYS && !map.contains_key(key) {
            let (burst, rate) = (self.burst, self.per_second);
            map.retain(|_, (t, at)| {
                *t + now.saturating_duration_since(*at).as_secs_f64() * rate < burst
            });
            if map.len() >= MAX_KEYS
                && let Some(k) = map.keys().next().cloned()
            {
                map.remove(&k);
            }
        }
        let b = map.entry(key.to_string()).or_insert((self.burst, now));
        let dt = now.saturating_duration_since(b.1).as_secs_f64();
        *b = ((b.0 + dt * self.per_second).min(self.burst), now);
        if b.0 >= 1.0 {
            b.0 -= 1.0;
            Ok(())
        } else {
            Err(((1.0 - b.0) / self.per_second).ceil().max(1.0) as u64)
        }
    }

    /// Takes back one `take` that was not for a failure.
    pub fn give_back(&self, key: &str) {
        let mut map = self.map.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(b) = map.get_mut(key) {
            b.0 = (b.0 + 1.0).min(self.burst);
        }
    }

    /// Whether `take` would refuse now.
    pub fn exhausted(&self, key: &str) -> bool {
        let map = self.map.lock().unwrap_or_else(|e| e.into_inner());
        map.get(key)
            .is_some_and(|(left, at)| left + at.elapsed().as_secs_f64() * self.per_second < 1.0)
    }
}

pub fn too_many(seconds: u64) -> ApiError {
    error(
        ErrorCode::TooManyRequests,
        format!("too many attempts; try again in {seconds} seconds"),
    )
    .with_header(header::RETRY_AFTER, HeaderValue::from(seconds))
}

#[derive(Clone, Copy, Debug)]
pub struct ClientAddr(pub IpAddr);

/// Whether `ClientAddr` is known to be the address of the client.
#[derive(Clone, Copy, Debug)]
pub struct ClientKnown(pub bool);

impl ClientAddr {
    pub fn of(extensions: &Extensions) -> IpAddr {
        extensions
            .get::<ClientAddr>()
            .map(|c| c.0)
            .unwrap_or(IpAddr::V4(Ipv4Addr::UNSPECIFIED))
    }
}

pub fn client_key(ip: IpAddr) -> String {
    match ip.to_canonical() {
        IpAddr::V4(v4) => v4.to_string(),
        IpAddr::V6(v6) => {
            let s = v6.segments();
            format!("{:x}:{:x}:{:x}:{:x}::/64", s[0], s[1], s[2], s[3])
        }
    }
}

/// A site has many networks of IPv6, so what nobody has signed in for counts for the whole site.
pub fn site_key(ip: IpAddr) -> String {
    match ip.to_canonical() {
        IpAddr::V4(v4) => v4.to_string(),
        IpAddr::V6(v6) => {
            let s = v6.segments();
            format!("{:x}:{:x}:{:x}::/48", s[0], s[1], s[2])
        }
    }
}

/// Whether `client` is the address of the client and not of a proxy that says nothing about it, or that
/// `trustedProxies` does not name.
fn is_client(trusted: &[IpNet], peer: IpAddr, client: IpAddr, headers: &HeaderMap) -> bool {
    let trusts = |ip: IpAddr| trusted.iter().any(|n| n.contains(&ip));
    if trusts(peer.to_canonical()) {
        return !trusts(client);
    }
    !has_forwarded(headers)
}

fn has_forwarded(headers: &HeaderMap) -> bool {
    let forwarded = ["x-forwarded-for", "x-real-ip", "forwarded", "via"];
    forwarded.iter().any(|h| headers.contains_key(*h))
}

/// Whether a proxy that `trustedProxies` does not name seems to have sent the request.
fn unnamed_proxy(trusted: &[IpNet], peer: IpAddr, headers: &HeaderMap) -> bool {
    let peer = peer.to_canonical();
    !trusted.iter().any(|n| n.contains(&peer)) && has_forwarded(headers)
}

pub fn forwarded_client(trusted: &[IpNet], peer: IpAddr, headers: &HeaderMap) -> IpAddr {
    let trusts = |ip: IpAddr| trusted.iter().any(|n| n.contains(&ip));
    let peer = peer.to_canonical();
    if !trusts(peer) {
        return peer;
    }
    let mut hops = Vec::new();
    for v in headers.get_all("x-forwarded-for") {
        let Ok(v) = v.to_str() else { return peer };
        for h in v.split(',') {
            match h.trim().parse::<IpAddr>() {
                Ok(ip) if hops.len() < 32 => hops.push(ip.to_canonical()),
                _ => return peer,
            }
        }
    }
    let mut client = peer;
    for ip in hops.into_iter().rev() {
        client = ip;
        if !trusts(ip) {
            break;
        }
    }
    client
}

pub async fn client_addr(State(s): State<AppState>, mut req: Request, next: Next) -> Response {
    let peer = req
        .extensions()
        .get::<ConnectInfo<SocketAddr>>()
        .map(|c| c.0.ip())
        .unwrap_or(IpAddr::V4(Ipv4Addr::UNSPECIFIED));
    let ip = forwarded_client(&s.cfg.server.trusted_proxies, peer, req.headers());
    let known = is_client(&s.cfg.server.trusted_proxies, peer, ip, req.headers());
    if let Some(local) = &s.local
        && unnamed_proxy(&s.cfg.server.trusted_proxies, peer, req.headers())
    {
        local.note_unnamed_proxy(peer);
    }
    req.extensions_mut().insert(ClientAddr(ip));
    req.extensions_mut().insert(ClientKnown(known));
    req.extensions_mut().insert(franshub_http::ClientAddr {
        ip,
        forwarded: ip != peer.to_canonical(),
        unknown: !known,
    });
    crate::audit::CLIENT.scope(ip, next.run(req)).await
}

pub fn host_allowed(headers: &HeaderMap, uri_authority: Option<&str>, allowed: &[String]) -> bool {
    let mut values = headers.get_all(header::HOST).iter();
    let host = match (values.next(), values.next()) {
        (Some(h), None) => h.to_str().ok(),
        (None, _) => uri_authority,
        _ => None,
    };
    host.is_some_and(|h| allowed.iter().any(|a| a.eq_ignore_ascii_case(h)))
}

pub async fn hosts(State(s): State<AppState>, req: Request, next: Next) -> Response {
    let authority = req.uri().authority().map(|a| a.as_str());
    if !host_allowed(req.headers(), authority, &s.hosts) {
        return error(
            ErrorCode::MisdirectedRequest,
            "this server does not serve that host",
        )
        .into_response();
    }
    next.run(req).await
}

pub async fn concurrency(
    State(permits): State<Arc<Semaphore>>,
    req: Request,
    next: Next,
) -> Response {
    match permits.try_acquire() {
        Ok(_permit) => next.run(req).await,
        Err(_) => error(ErrorCode::Busy, "too many requests at once").into_response(),
    }
}

pub async fn login_limit(State(s): State<AppState>, req: Request, next: Next) -> Response {
    if req.method() == Method::GET && req.uri().path() == "/auth/login" {
        let key = client_key(ClientAddr::of(req.extensions()));
        if let Err(seconds) = s.logins.take(&key) {
            return too_many(seconds).into_response();
        }
    }
    next.run(req).await
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_turn_given_back_counts_again_but_adds_none() {
        let buckets = Buckets::new(0.001, 2);
        buckets.give_back("a");
        buckets.take("a").unwrap();
        buckets.take("a").unwrap();
        assert!(buckets.take("a").is_err());
        buckets.give_back("a");
        buckets.take("a").unwrap();
        for _ in 0..5 {
            buckets.give_back("a");
        }
        buckets.take("a").unwrap();
        buckets.take("a").unwrap();
        assert!(buckets.take("a").is_err());
    }

    #[test]
    fn forwarded_addresses_count_only_behind_trusted_proxies() {
        let trusted: Vec<IpNet> = vec!["198.51.100.0/24".parse().unwrap()];
        let mut h = HeaderMap::new();
        h.insert(
            "x-forwarded-for",
            HeaderValue::from_static("203.0.113.9, 203.0.113.7, 198.51.100.2"),
        );
        let ip = |s: &str| s.parse::<IpAddr>().unwrap();
        assert_eq!(
            forwarded_client(&trusted, ip("198.51.100.1"), &h),
            ip("203.0.113.7")
        );
        assert_eq!(
            forwarded_client(&trusted, ip("203.0.113.1"), &h),
            ip("203.0.113.1")
        );
    }

    #[test]
    fn the_address_of_a_proxy_is_not_taken_for_the_client() {
        let trusted: Vec<IpNet> = vec!["198.51.100.0/24".parse().unwrap()];
        let known = |peer: &str, forwarded: Option<&'static str>| {
            let mut h = HeaderMap::new();
            if let Some(f) = forwarded {
                h.insert("x-forwarded-for", HeaderValue::from_static(f));
            }
            let peer = peer.parse().unwrap();
            is_client(&trusted, peer, forwarded_client(&trusted, peer, &h), &h)
        };
        assert!(known("203.0.113.1", None));
        assert!(known("198.51.100.1", Some("203.0.113.7")));
        assert!(!known("203.0.113.1", Some("203.0.113.7")), "not trusted");
        assert!(!known("198.51.100.1", None), "says nothing");
        assert!(!known("198.51.100.1", Some("x")), "says nonsense");
        let unnamed = |peer: &str, header: Option<&'static str>| {
            let mut h = HeaderMap::new();
            if let Some(name) = header {
                h.insert(name, HeaderValue::from_static("203.0.113.7"));
            }
            unnamed_proxy(&trusted, peer.parse().unwrap(), &h)
        };
        assert!(unnamed("203.0.113.1", Some("x-forwarded-for")));
        assert!(unnamed("203.0.113.1", Some("via")));
        assert!(!unnamed("198.51.100.1", Some("x-forwarded-for")));
        assert!(!unnamed("203.0.113.1", None));
    }

    #[test]
    fn addresses_of_one_network_or_site_count_together() {
        let ip = |s: &str| s.parse::<IpAddr>().unwrap();
        let (a, b, c) = (
            ip("2001:db8:1:2::3"),
            ip("2001:db8:1:2:9::"),
            ip("2001:db8:1:3::"),
        );
        assert_eq!(client_key(a), client_key(b));
        assert_ne!(client_key(a), client_key(c));
        assert_eq!(site_key(a), site_key(c));
        assert_ne!(site_key(a), site_key(ip("2001:db8:2:2::3")));
        assert_eq!(site_key(ip("::ffff:203.0.113.7")), "203.0.113.7");
    }

    #[tokio::test(start_paused = true)]
    async fn buckets_refill() {
        let b = Buckets::new(1.0, 2);
        assert!(b.take("a").is_ok());
        assert!(!b.exhausted("a") && !b.exhausted("b"));
        assert!(b.take("a").is_ok());
        assert!(b.exhausted("a"));
        assert_eq!(b.take("a"), Err(1));
        tokio::time::advance(std::time::Duration::from_secs(2)).await;
        assert!(b.take("a").is_ok());
    }
}
