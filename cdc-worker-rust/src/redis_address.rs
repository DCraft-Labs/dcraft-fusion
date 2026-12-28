// The Redis address, with TLS. All services take the same one; the names are those of redis-py:
//   rediss://:password@host:6379/0?ssl_ca_certs=/tls/ca.crt&ssl_certfile=/tls/tls.crt&ssl_keyfile=/tls/tls.key
// Without ssl_ca_certs the public authorities are trusted. The certificate must name the host.
use crate::sources::Services;
use redis::{Client, ClientTlsConfig, TlsCertificates};
use std::time::Duration;

const LOOK_EVERY: Duration = Duration::from_secs(10);
/// Failures in a row before people are told. A restart of Redis is shorter.
const TELL_AFTER: u32 = 3;

/// Never holds the address in an error: it has the password in it.
pub fn client(address: &str) -> Result<Client, String> {
    let url = redis::parse_redis_url(address).ok_or("REDIS_URL is not a Redis address (redis:// or rediss://)")?;
    let of = |name: &str| url.query_pairs().find(|(k, v)| k == name && !v.is_empty()).map(|(_, v)| v.into_owned());
    let (ca, cert, key) = (of("ssl_ca_certs"), of("ssl_certfile"), of("ssl_keyfile"));
    if of("ssl_cert_reqs").is_some_and(|v| v != "required") || url.fragment() == Some("insecure") {
        return Err("REDIS_URL asks to accept any certificate, which this worker does not do. Name the authority with ssl_ca_certs".to_string());
    }
    if url.scheme() != "rediss" && url.scheme() != "valkeys" {
        if ca.is_some() || cert.is_some() || key.is_some() {
            return Err("REDIS_URL names certificates but does not start with rediss://, so nothing would be encrypted".to_string());
        }
        return Client::open(address).map_err(|e| format!("REDIS_URL cannot be used: {e}"));
    }
    let client_tls = match (&cert, &key) {
        (Some(cert), Some(key)) => Some(ClientTlsConfig { client_cert: pem("ssl_certfile", cert)?, client_key: pem("ssl_keyfile", key)? }),
        (None, None) => None,
        _ => return Err("REDIS_URL needs both ssl_certfile and ssl_keyfile for a client certificate".to_string()),
    };
    let root_cert = ca.as_deref().map(|path| pem("ssl_ca_certs", path)).transpose()?;
    Client::build_with_tls(address, TlsCertificates { client_tls, root_cert }).map_err(|e| format!("the certificates of REDIS_URL cannot be used: {e}"))
}

fn pem(what: &str, path: &str) -> Result<Vec<u8>, String> {
    let bytes = std::fs::read(path).map_err(|e| format!("{what} of REDIS_URL, {path}: {e}"))?;
    if !bytes.windows(11).any(|w| w == b"-----BEGIN ") {
        return Err(format!("{what} of REDIS_URL, {path}, is not a PEM file"));
    }
    Ok(bytes)
}

fn ping(client: &Client) -> Result<(), String> {
    let mut con = client.get_connection_with_timeout(Duration::from_secs(10)).map_err(|e| e.to_string())?;
    redis::cmd("PING").query::<()>(&mut con).map_err(|e| e.to_string())
}

/// Tells people when Redis cannot be used. The sources hold their changes meanwhile, and would
/// otherwise look as if nothing happened.
pub fn watch(sv: Services) {
    let mut failures = 0;
    loop {
        match ping(&sv.redis_client) {
            Ok(()) => {
                if failures >= TELL_AFTER {
                    log::info!("Redis can be used again");
                    crate::sources::redis_works_again(&sv);
                }
                failures = 0;
            }
            Err(e) => {
                failures += 1;
                if failures == 1 || failures % 30 == 0 {
                    log::error!("Redis cannot be used: {e}");
                }
                if failures >= TELL_AFTER && failures % TELL_AFTER == 0 {
                    crate::sources::redis_fails(&sv, &format!("The capture worker cannot use Redis, so every source waits and nothing is lost: {e}"));
                }
            }
        }
        std::thread::sleep(LOOK_EVERY);
    }
}

#[cfg(test)]
mod tests {
    use super::client;

    #[test]
    fn addresses_that_would_not_protect_are_refused() {
        let secret = "geheim";
        for (address, why) in [
            (format!("redis://:{secret}@h:1/0?ssl_ca_certs=/x"), "rediss"),
            (format!("rediss://:{secret}@h:1/0?ssl_cert_reqs=none"), "any certificate"),
            (format!("rediss://:{secret}@h:1/0#insecure"), "any certificate"),
            (format!("rediss://:{secret}@h:1/0?ssl_ca_certs=/does/not/exist"), "/does/not/exist"),
            (format!("rediss://:{secret}@h:1/0?ssl_certfile=/x"), "both"),
            (format!("http://:{secret}@h:1"), "not a Redis address"),
        ] {
            let error = client(&address).err().expect(&address);
            assert!(error.contains(why) && !error.contains(secret), "{error}");
        }
        assert!(client("redis://:pw@h:1/0").is_ok());
        let _ = rustls::crypto::ring::default_provider().install_default();
        assert!(client("rediss://:pw@h:1/0").is_ok());
    }
}
