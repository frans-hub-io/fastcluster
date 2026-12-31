//! The address of a console, in the form in which the console writes it into a kubeconfig.

use std::net::{Ipv4Addr, Ipv6Addr};

use crate::failure::{Result, USAGE, fail};

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Origin {
    text: String,
    loopback: bool,
}

impl Origin {
    /// Only `https`, or `http` to this machine, and nothing behind the host and the port.
    pub fn parse(text: &str) -> Result<Self> {
        let lower = text.trim().to_ascii_lowercase();
        let bad = || {
            fail(
                USAGE,
                "the address of the console looks like https://console.example.com, without a path",
            )
        };
        let (tls, rest) = match (
            lower.strip_prefix("https://"),
            lower.strip_prefix("http://"),
        ) {
            (Some(rest), _) => (true, rest),
            (_, Some(rest)) => (false, rest),
            _ => return bad(),
        };
        let rest = rest.strip_suffix('/').unwrap_or(rest);
        let (host, port) = match rest.strip_prefix('[') {
            Some(v6) => match v6.split_once(']') {
                Some((ip, "")) => (format!("[{ip}]"), None),
                Some((ip, port)) if port.starts_with(':') => (format!("[{ip}]"), Some(&port[1..])),
                _ => return bad(),
            },
            None => match rest.split_once(':') {
                Some((host, port)) => (host.to_string(), Some(port)),
                None => (rest.to_string(), None),
            },
        };
        let v6 = host
            .strip_prefix('[')
            .and_then(|h| h.strip_suffix(']'))
            .map(str::parse::<Ipv6Addr>);
        let host = match v6 {
            Some(Ok(ip)) => format!("[{ip}]"),
            Some(Err(_)) => return bad(),
            None => host,
        };
        let named = !host.is_empty()
            && host.len() <= 253
            && host.split('.').all(|label| {
                !label.is_empty()
                    && label
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
            });
        if !named && !host.starts_with('[') {
            return bad();
        }
        let port = match port {
            None => None,
            Some(p) if p.bytes().all(|b| b.is_ascii_digit()) => match p.parse::<u16>() {
                Ok(p) if p > 0 => Some(p).filter(|p| *p != if tls { 443 } else { 80 }),
                _ => return bad(),
            },
            Some(_) => return bad(),
        };
        let loopback = host == "localhost"
            || host == "[::1]"
            || host.parse::<Ipv4Addr>().is_ok_and(|ip| ip.is_loopback());
        if !tls && !loopback {
            return fail(
                USAGE,
                "the console needs an https address; http works only for a console on this machine",
            );
        }
        if !tls && host == "localhost" {
            return fail(
                USAGE,
                "without https the console needs an address of this machine, such as http://127.0.0.1:8080, because the name localhost can lead elsewhere",
            );
        }
        let scheme = if tls { "https" } else { "http" };
        let port = port.map(|p| format!(":{p}")).unwrap_or_default();
        Ok(Self {
            text: format!("{scheme}://{host}{port}"),
            loopback,
        })
    }

    pub fn as_str(&self) -> &str {
        &self.text
    }

    pub fn loopback(&self) -> bool {
        self.loopback
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_origin_has_one_form() {
        for (text, want) in [
            (
                "https://Console.Example.com/",
                "https://console.example.com",
            ),
            (
                "https://console.example.com:443",
                "https://console.example.com",
            ),
            (
                "https://console.example.com:8443",
                "https://console.example.com:8443",
            ),
            ("https://localhost:8080/", "https://localhost:8080"),
            ("http://127.0.0.1:80", "http://127.0.0.1"),
            ("http://[::1]:8080", "http://[::1]:8080"),
            ("https://[2001:DB8:0::1]", "https://[2001:db8::1]"),
        ] {
            assert_eq!(Origin::parse(text).unwrap().as_str(), want, "{text}");
        }
    }

    #[test]
    fn everything_that_is_no_https_origin_is_refused() {
        for text in [
            "",
            "console.example.com",
            "http://console.example.com",
            "http://127.0.0.1.example.com",
            "http://localhost:8080",
            "http://localhost.example.com",
            "http://198.51.100.1",
            "http://[2001:db8::1]",
            "ftp://localhost",
            "https://",
            "https://a..b",
            "https://user@console.example.com",
            "https://user:word@console.example.com",
            "https://console.example.com/path",
            "https://console.example.com?x",
            "https://console.example.com#x",
            "https://console.example.com:0",
            "https://console.example.com:99999",
            "https://console.example.com:+443",
            "https://console.example.com\\@example.org",
            "https://con sole.example.com",
            "https://console.example.com\r\nx",
            "https://[::1",
            "https://[::1]x",
        ] {
            let e = Origin::parse(text).expect_err(text);
            assert_eq!(e.code, USAGE, "{text}");
        }
    }
}
