// Where a source that a customer typed may lead: not to this installation or the machine it runs
// on. Other private networks are allowed, because databases on the premises are there.
//
// The same rules as in control-plane/app/utils/addresses.py, where they are explained, and in
// platform-go/internal/netguard: change all of them. ALLOWED_INTERNAL_HOSTS opens an address.
use crate::position::SourceError;
use crate::sources::SourceAssignment;
use std::collections::HashMap;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr, ToSocketAddrs};
use std::sync::Mutex;
use std::time::{Duration, Instant};

const REFUSED: &str = "the address belongs to this installation or to the machine it runs on, which is not allowed. The operator can allow it with ALLOWED_INTERNAL_HOSTS";
const NEVER: [&str; 10] = [
    "0.0.0.0/8", "168.63.129.16/32", "100.100.100.200/32", "192.0.0.0/24", "240.0.0.0/4", "fd00:ec2::/32", "fd20:ce::254/128", "64:ff9b:1::/48",
    "2002::/16", "2001::/32",
];

/// Refuses a source inside this installation, whichever reader it gets. Drivers that look names up
/// themselves have only this check. A name that is not found is left to them.
pub fn check(source: &SourceAssignment) -> Result<(), SourceError> {
    if source.tunnel.is_some() || crate::tunnel::is_wanted(source) {
        return Ok(()); // the SSH server connects; the helper checks where that one is
    }
    let mut servers = vec![(source.host.clone(), source.port)];
    if source.connector_type.to_lowercase().starts_with("mongo") {
        servers.extend(source.mongo.extra_hosts.split(',').map(str::trim).filter(|m| !m.is_empty()).map(member));
    }
    for (host, port) in servers {
        if let Err(e @ SourceError::Stop(_)) = resolve(&host, port) {
            return Err(e);
        }
    }
    Ok(())
}

fn member(text: &str) -> (String, u16) {
    match text.rsplit_once(':') {
        Some((host, port)) if port.parse::<u16>().is_ok() => (host.to_string(), port.parse().unwrap()),
        _ => (text.to_string(), 27017),
    }
}

/// The addresses of a source that may be connected to. One bad address refuses them all.
pub fn resolve(host: &str, port: u16) -> Result<Vec<SocketAddr>, SourceError> {
    let env = |name: &str| std::env::var(name).unwrap_or_default();
    let host = host.trim().trim_matches(|c| c == '[' || c == ']').trim_end_matches('.').to_lowercase();
    let refused = || Err(SourceError::Stop(format!("{host}:{port}: {REFUSED}")));
    let open = allowed(&env("ALLOWED_INTERNAL_HOSTS"), &host, port);
    if let Ok(ip) = host.split('%').next().unwrap_or_default().parse::<IpAddr>() {
        return if !open && blocked(ip) { refused() } else { Ok(vec![SocketAddr::new(ip, port)]) };
    }
    let mut name = host.clone();
    if !open && !env("KUBERNETES_SERVICE_HOST").is_empty() {
        if !host.contains('.') || format!("{host}.").contains(".svc.") {
            return refused();
        }
        name.push('.'); // whole names only: the cluster would find "redis.prod" by itself
    }
    let found: Vec<SocketAddr> = (name.as_str(), port).to_socket_addrs().map(Iterator::collect).unwrap_or_default();
    if found.is_empty() {
        return Err(SourceError::Retry(format!("connect: the host name {host} has no address")));
    }
    if !open && found.iter().any(|a| blocked(a.ip())) {
        return refused();
    }
    Ok(found)
}

/// Entries are host or host:port, and also open the names below a host.
fn allowed(entries: &str, host: &str, port: u16) -> bool {
    entries.split(',').map(|e| e.trim().to_lowercase()).any(|entry| {
        let entry = match entry.rsplit_once(':') {
            Some((name, number)) if number.parse::<u16>().is_ok() && (name.starts_with('[') || !name.contains(':')) => {
                if number.parse() != Ok(port) {
                    return false;
                }
                name
            }
            _ => entry.as_str(),
        }
        .trim_matches(|c| c == '[' || c == ']');
        !entry.is_empty() && (host == entry || host.strip_suffix(entry).is_some_and(|before| before.ends_with('.')))
    })
}

fn blocked(ip: IpAddr) -> bool {
    let ip = match ip {
        IpAddr::V6(v6) => match v6.to_ipv4_mapped() {
            Some(v4) => IpAddr::V4(v4),
            None if within("64:ff9b::/96", ip) => IpAddr::V4(Ipv4Addr::from((u128::from(v6) & 0xffff_ffff) as u32)),
            None => ip,
        },
        v4 => v4,
    };
    let (near, private) = match ip {
        IpAddr::V4(a) => (a.is_link_local() || a.is_broadcast(), a.is_private()),
        IpAddr::V6(a) => (within("fe80::/10", ip), a.is_unique_local()),
    };
    near || ip.is_loopback()
        || ip.is_multicast()
        || ip.is_unspecified()
        || NEVER.iter().any(|n| within(n, ip))
        || own_networks().iter().any(|n| within(n, ip))
        || private && own_services().contains(&ip)
}

/// Whether an address is in a network such as 10.1.0.0/16. A text that is not a network has none.
fn within(network: &str, ip: IpAddr) -> bool {
    let Some((base, bits)) = network.trim().split_once('/') else { return false };
    let (Ok(base), Ok(bits)) = (base.parse::<IpAddr>(), bits.parse::<u32>()) else { return false };
    let (a, b, size) = match (base, ip) {
        (IpAddr::V4(a), IpAddr::V4(b)) => (u128::from(u32::from(a)), u128::from(u32::from(b)), 32),
        (IpAddr::V6(a), IpAddr::V6(b)) => (u128::from(a), u128::from(b), 128),
        _ => return false,
    };
    bits <= size && (bits == 0 || (a ^ b) >> (size - bits) == 0)
}

/// Those that only this installation's containers are in, as far as we can see that from inside.
fn own_networks() -> Vec<String> {
    let mut out: Vec<String> = std::env::var("INTERNAL_NETWORKS").unwrap_or_default().split(',').map(str::to_string).collect();
    match std::env::var("KUBERNETES_SERVICE_HOST").ok().and_then(|h| h.parse::<IpAddr>().ok()) {
        // The first address of the range that services get theirs from. kubeadm's range is larger than usual.
        Some(api) => out.push(format!("{api}/{}", if api.is_ipv6() { 108 } else if api == Ipv4Addr::new(10, 96, 0, 1) { 12 } else { 16 })),
        None if !["/.dockerenv", "/run/.containerenv"].iter().any(|f| std::path::Path::new(f).exists()) => return out,
        None => {}
    }
    out.extend(links(&std::fs::read_to_string("/proc/net/route").unwrap_or_default()));
    let v6 = std::fs::read_to_string("/proc/net/if_inet6").unwrap_or_default();
    out.extend(v6.lines().filter_map(|line| {
        let mut part = line.split_whitespace();
        let address = u128::from_str_radix(part.next()?, 16).ok()?;
        Some(format!("{}/{}", Ipv6Addr::from(address), u32::from_str_radix(part.nth(1)?, 16).ok()?))
    }));
    out
}

/// The networks that this container is attached to: routes without a gateway.
fn links(routes: &str) -> Vec<String> {
    let number = |text: &str| u32::from_str_radix(text, 16).ok().map(u32::swap_bytes);
    routes
        .lines()
        .skip(1)
        .filter_map(|line| {
            let part: Vec<&str> = line.split_whitespace().collect();
            let (to, gateway, mask) = (number(part.get(1)?)?, number(part.get(2)?)?, number(part.get(7)?)?);
            (gateway == 0 && mask != 0).then(|| format!("{}/{}", Ipv4Addr::from(to), mask.count_ones()))
        })
        .collect()
}

/// The hosts in our own settings: every *_URL, and what Kubernetes tells about its services.
fn own_services() -> Vec<IpAddr> {
    std::env::vars()
        .filter_map(|(name, value)| match name.as_str() {
            n if n.ends_with("_SERVICE_HOST") => Some(value),
            n if n.ends_with("_URL") => host_of(&value),
            _ => None,
        })
        .flat_map(|host| addresses_of(&host))
        .collect()
}

fn host_of(url: &str) -> Option<String> {
    let place = url.split_once("://")?.1.split(['/', '?', '#']).next()?;
    let place = place.rsplit_once('@').map_or(place, |(_, p)| p);
    let host = match place.strip_prefix('[') {
        Some(v6) => v6.split(']').next()?,
        None => place.split(':').next()?,
    };
    (!host.is_empty()).then(|| host.to_string())
}

/// Remembered for a minute. A name that is not found counts as none.
fn addresses_of(name: &str) -> Vec<IpAddr> {
    static KNOWN: Mutex<Option<HashMap<String, (Instant, Vec<IpAddr>)>>> = Mutex::new(None);
    let mut known = KNOWN.lock().unwrap();
    let known = known.get_or_insert_with(HashMap::new);
    if let Some((_, ips)) = known.get(name).filter(|(at, _)| at.elapsed() < Duration::from_secs(60)) {
        return ips.clone();
    }
    let ips: Vec<IpAddr> = (name, 0).to_socket_addrs().map(|found| found.map(|a| a.ip().to_canonical()).collect()).unwrap_or_default();
    known.insert(name.to_string(), (Instant::now(), ips.clone()));
    ips
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn own_addresses_are_blocked() {
        for ip in [
            "127.0.0.1", "::1", "0.0.0.0", "::ffff:127.0.0.1", "169.254.169.254", "fe80::1", "64:ff9b::a9fe:a9fe", "2002:7f00:1::", "168.63.129.16",
            "100.100.100.200", "fd00:ec2::254", "224.0.0.1", "255.255.255.255",
        ] {
            assert!(blocked(ip.parse().unwrap()), "{ip}");
        }
        for ip in ["192.168.77.5", "172.29.0.9", "fd12::1", "52.216.1.1", "2a00:1450::1"] {
            assert!(!blocked(ip.parse().unwrap()), "{ip}");
        }
    }

    #[test]
    fn entries_open_an_address() {
        let entries = "lake.corp, 127.0.0.1:9000,[::1]:81,fd12::7";
        for (host, port, want) in [
            ("lake.corp", 1, true), ("db.lake.corp", 2, true), ("evil-lake.corp", 1, false), ("127.0.0.1", 9000, true), ("127.0.0.1", 9001, false),
            ("::1", 81, true), ("::1", 82, false), ("fd12::7", 5, true), ("", 1, false),
        ] {
            assert_eq!(allowed(entries, host, port), want, "{host}:{port}");
        }
        assert!(!allowed("", "a", 1) && !allowed(" , ", "a", 1));
    }

    #[test]
    fn networks_and_hosts() {
        assert!(within("10.1.0.0/16", "10.1.9.9".parse().unwrap()) && !within("10.1.0.0/16", "10.2.0.1".parse().unwrap()));
        assert!(!within("", "10.1.9.9".parse().unwrap()) && !within("10.1.0.0/40", "10.1.0.0".parse().unwrap()));
        let routes = "Iface Destination Gateway Flags RefCnt Use Metric Mask\neth0 00000000 0100F40A 0003 0 0 0 00000000 0 0 0\neth0 0000F40A 00000000 0001 0 0 0 0000FFFF 0 0 0\n";
        assert_eq!(links(routes), ["10.244.0.0/16"]);
        assert_eq!(host_of("redis://:p@ss@redis:6379/0").as_deref(), Some("redis"));
        assert_eq!(host_of("http://[fd12::1]:80/x").as_deref(), Some("fd12::1"));
        assert_eq!(member("[::1]:5"), ("[::1]".to_string(), 5));
        assert_eq!(member("db"), ("db".to_string(), 27017));
    }

    #[test]
    fn a_refused_address_waits_for_a_person_and_a_missing_name_does_not() {
        assert!(matches!(resolve("169.254.169.254", 80), Err(SourceError::Stop(e)) if e.contains("ALLOWED_INTERNAL_HOSTS")));
        assert!(matches!(resolve("no-such-host.invalid", 80), Err(SourceError::Retry(_))));
    }
}
