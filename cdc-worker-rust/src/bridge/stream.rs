// Redis side of the bridge: stream names, back-pressure and safe trimming.
use super::StagedTask;
use std::collections::{HashMap, HashSet};
use std::sync::OnceLock;
use std::time::{Duration, Instant};

const DEFAULT_ACTIVE_CONNECTIONS_SET: &str = "fusion:transforms:active_connections";
const DEFAULT_STREAM_PREFIX: &str = "fusion:transforms:stream:";
const DEFAULT_LAKE_ACTIVE_SET: &str = "fusion:sink:active_connections";
const DEFAULT_LAKE_STREAM_PREFIX: &str = "fusion:sink:stream:";
const DEFAULT_CONNECT_ACTIVE_SET: &str = "fusion:connect:active_connections";
const DEFAULT_CONNECT_STREAM_PREFIX: &str = "fusion:connect:stream:";
const DEFAULT_GROUP: &str = "transform-workers";
const CONNECT_GROUP: &str = "connect-writers"; // platform-go/internal/connect/write.go
pub(super) const DEFAULT_STREAM_MAX_BACKLOG: u64 = 5_000;
pub(super) const DEFAULT_STREAM_MAX_REDIS_MEM_PCT: u64 = 60;

pub(super) fn parse_u64_env(val: Option<&str>, default: u64) -> u64 {
    match val.map(|s| s.trim()).filter(|s| !s.is_empty()) {
        Some(s) => s.parse::<u64>().unwrap_or(default),
        None => default,
    }
}

pub(crate) fn stream_max_backlog() -> u64 {
    static V: OnceLock<u64> = OnceLock::new();
    *V.get_or_init(|| parse_u64_env(std::env::var("STREAM_MAX_BACKLOG").ok().as_deref(), DEFAULT_STREAM_MAX_BACKLOG))
}

pub(crate) fn stream_max_redis_mem_pct() -> u64 {
    static V: OnceLock<u64> = OnceLock::new();
    *V.get_or_init(|| parse_u64_env(std::env::var("STREAM_MAX_REDIS_MEM_PCT").ok().as_deref(), DEFAULT_STREAM_MAX_REDIS_MEM_PCT))
}

pub(super) fn parse_redis_memory_info(info: &str) -> (u64, u64) {
    let (mut used, mut max) = (0u64, 0u64);
    for line in info.lines() {
        let line = line.trim();
        if let Some(v) = line.strip_prefix("used_memory:") {
            used = v.trim().parse::<u64>().unwrap_or(0);
        } else if let Some(v) = line.strip_prefix("maxmemory:") {
            max = v.trim().parse::<u64>().unwrap_or(0);
        }
    }
    (used, max)
}

pub(super) fn redis_mem_over_limit(used: u64, max: u64, pct: u64) -> bool {
    pct > 0 && max > 0 && used.saturating_mul(100) > max.saturating_mul(pct)
}

pub(super) fn wait_for_backlog_room(con: &mut redis::Connection, stream_key: &str, max_backlog: u64, max_mem_pct: u64) -> Result<(), String> {
    if max_backlog == 0 && max_mem_pct == 0 {
        return Ok(());
    }
    let mut last_log = Instant::now() - Duration::from_secs(10);
    loop {
        let len: u64 = if max_backlog > 0 {
            redis::cmd("XLEN")
                .arg(stream_key)
                .query(con)
                .map_err(|e| format!("xlen {}: {}", stream_key, e))?
        } else {
            0
        };
        let len_over = max_backlog > 0 && len > max_backlog;
        let (used, max) = if max_mem_pct > 0 {
            let info: String = redis::cmd("INFO")
                .arg("memory")
                .query(con)
                .map_err(|e| format!("info memory: {}", e))?;
            parse_redis_memory_info(&info)
        } else {
            (0, 0)
        };
        let mem_over = redis_mem_over_limit(used, max, max_mem_pct);
        if !len_over && !mem_over {
            return Ok(());
        }
        if last_log.elapsed() >= Duration::from_secs(10) {
            log::warn!(
                "backpressure: stream {} len={} (max={}), redis mem={}/{} bytes (max {}%), throttling",
                stream_key,
                len,
                max_backlog,
                used,
                max,
                max_mem_pct
            );
            last_log = Instant::now();
        }
        std::thread::sleep(Duration::from_millis(50));
    }
}

/// Blocks while a stream these tasks go to holds more than `max` entries, or until `ended` says so. A first load uses
/// it to stay behind the consumer instead of filling Redis.
pub(crate) fn wait_for_length(con: &mut Option<redis::Connection>, client: &redis::Client, tasks: &[StagedTask], max: u64, source_id: &str, ended: &dyn Fn() -> bool) {
    let streams: HashSet<&str> = tasks.iter().map(|t| t.stream_key.as_str()).collect();
    let started = Instant::now();
    let mut logged = false;
    while !ended() {
        if con.is_none() {
            *con = client.get_connection().ok();
        }
        if let Some(c) = con.as_mut() {
            let lengths: redis::RedisResult<Vec<u64>> = streams.iter().map(|s| redis::cmd("XLEN").arg(s).query(c)).collect();
            match lengths {
                Ok(l) if l.iter().all(|n| *n <= max) => return,
                Ok(_) => {}
                Err(_) => *con = None, // reconnect and ask again
            }
        }
        if !logged && started.elapsed() > Duration::from_secs(30) {
            log::warn!("source {source_id}: first load paused: a stream has more than {max} tasks queued, or Redis cannot be reached");
            logged = true;
        }
        std::thread::sleep(Duration::from_millis(50));
    }
}

/// The Redis names one kind of consumer listens to.
#[derive(Debug, PartialEq)]
pub(super) struct Lane {
    /// a connection's stream is this and the connection id; must end with a colon
    pub(super) prefix: String,
    /// the set that lists the connections with messages
    pub(super) active_set: String,
    pub(super) group: String,
}

/// Lake tables are written by the Go sink, PostgreSQL by the transform-worker, everything else by
/// the connect service. Each has its own streams, because they read every connection in their set.
/// platform-go/internal/connect/feed.go (`lane`) has the same rule.
pub(super) struct Lanes {
    lake: Lane,
    postgres: Lane,
    connect: Lane,
}

impl Lanes {
    pub(super) fn new(env: impl Fn(&str) -> Option<String>) -> Self {
        let get = |name: &str, default: &str| env(name).filter(|v| !v.trim().is_empty()).unwrap_or_else(|| default.to_string());
        let postgres = Lane {
            prefix: get("STREAM_PREFIX", DEFAULT_STREAM_PREFIX),
            active_set: get("ACTIVE_SET", DEFAULT_ACTIVE_CONNECTIONS_SET),
            group: get("CDC_E2E_GROUP", DEFAULT_GROUP),
        };
        let prefix = get("LAKE_STREAM_PREFIX", DEFAULT_LAKE_STREAM_PREFIX);
        // Where STREAM_PREFIX already names the sink's streams, the sink reads ACTIVE_SET.
        let active_set = if prefix == postgres.prefix { postgres.active_set.as_str() } else { DEFAULT_LAKE_ACTIVE_SET };
        let lake = Lane { active_set: get("LAKE_ACTIVE_SET", active_set), group: get("LAKE_E2E_GROUP", &postgres.group), prefix };
        let connect = Lane {
            prefix: get("CONNECT_STREAM_PREFIX", DEFAULT_CONNECT_STREAM_PREFIX),
            active_set: get("CONNECT_ACTIVE_SET", DEFAULT_CONNECT_ACTIVE_SET),
            group: CONNECT_GROUP.to_string(),
        };
        Self { lake, postgres, connect }
    }

    fn get() -> &'static Self {
        static V: OnceLock<Lanes> = OnceLock::new();
        V.get_or_init(|| Lanes::new(|name| std::env::var(name).ok()))
    }

    pub(super) fn for_destination(&self, connector_type: &str) -> &Lane {
        match connector_type.to_lowercase().as_str() {
            t if t.contains("iceberg") => &self.lake,
            "postgres" | "postgresql" => &self.postgres,
            _ => &self.connect,
        }
    }

    pub(super) fn of_stream(&self, stream_key: &str) -> &Lane {
        if stream_key.starts_with(&self.lake.prefix) {
            &self.lake
        } else if stream_key.starts_with(&self.connect.prefix) {
            &self.connect
        } else {
            &self.postgres
        }
    }
}

pub(crate) fn stream_key_for(connector_type: &str, connection_id: &str) -> String {
    format!("{}{}", Lanes::get().for_destination(connector_type).prefix, connection_id)
}

/// The set in which the consumer of this stream looks for connections with messages.
pub(crate) fn active_set_of(stream_key: &str) -> &'static str {
    &Lanes::get().of_stream(stream_key).active_set
}

/// The consumer group that reads this stream.
pub(crate) fn group_of(stream_key: &str) -> &'static str {
    &Lanes::get().of_stream(stream_key).group
}

// 2026-08-28: found live -- XADD MAXLEN ~100_000 (both here and the
// Python transform_bridge.py's identical constant) trims by COUNT,
// completely blind to whether the entries being evicted have actually
// been consumed yet. Under a sustained burst, if the consumer (transform-
// worker) stalls even briefly (observed 13-37s stalls live), the stream
// fills past 100K and Redis silently discards the OLDEST -- still
// unacked, still un-applied -- entries forever. Confirmed live: ~75% of
// a 10M-row burst never reached Iceberg, with zero errors logged
// anywhere, because the loss happens entirely inside Redis's own count-
// based trimming, invisible to both producer and consumer. No count-
// based cap can be safe for a queue whose consumer might lag; the write
// side now omits MAXLEN entirely and relies on the maxmemory+noeviction
// ceiling already set on Redis tonight (a full instance means writes
// fail LOUDLY -- caught by flush()'s existing fallback-queue path --
// instead of the previous silent, invisible loss). trim_acked() below
// reclaims memory the safe way: only entries every consumer group has
// actually acknowledged are eligible for removal.

/// Trims a stream down to only entries that are still needed: for every
/// consumer group, anything already acked (no longer in that group's
/// pending-entries list) and already delivered is safe to drop. Unlike
/// MAXLEN, this can never remove an entry a lagging consumer hasn't
/// gotten to yet -- the boundary is derived FROM the groups' own
/// acknowledgment state, not from an arbitrary count. Safe to call
/// periodically; a no-op if there's nothing safely trimmable yet.
pub fn trim_acked(con: &mut redis::Connection, stream_key: &str) {
    let groups: redis::RedisResult<Vec<redis::Value>> =
        redis::cmd("XINFO").arg("GROUPS").arg(stream_key).query(con);
    let groups = match groups {
        Ok(g) if !g.is_empty() => g,
        _ => return, // no groups yet (or stream doesn't exist) -- nothing to safely trim against
    };

    let mut safe_boundary: Option<String> = None;
    for group_val in &groups {
        let fields = match group_val {
            redis::Value::Array(_) | redis::Value::Map(_) => flatten_redis_map(group_val),
            _ => continue,
        };
        let name = match fields.get("name") {
            Some(n) => n.clone(),
            None => continue,
        };
        // Smallest still-pending ID for this group, if any.
        let pending: redis::RedisResult<Vec<redis::Value>> = redis::cmd("XPENDING")
            .arg(stream_key)
            .arg(&name)
            .query(con);
        let boundary_for_group = match pending {
            Ok(p) if !p.is_empty() => {
                // XPENDING summary form: [count, smallest-id, greatest-id, consumers]
                match &p[1] {
                    redis::Value::BulkString(b) => Some(String::from_utf8_lossy(b).to_string()),
                    redis::Value::Nil => fields.get("last-delivered-id").cloned(),
                    _ => fields.get("last-delivered-id").cloned(),
                }
            }
            _ => fields.get("last-delivered-id").cloned(),
        };
        if let Some(b) = boundary_for_group {
            safe_boundary = Some(match safe_boundary {
                None => b,
                Some(current) => min_stream_id(&current, &b),
            });
        } else {
            // A group with no readable delivery position -- be conservative
            // and skip trimming entirely this cycle rather than guess.
            return;
        }
    }

    if let Some(boundary) = safe_boundary {
        let _: redis::RedisResult<i64> = redis::cmd("XTRIM")
            .arg(stream_key)
            .arg("MINID")
            .arg(&boundary)
            .query(con);
    }
}

fn flatten_redis_map(v: &redis::Value) -> HashMap<String, String> {
    let mut out = HashMap::new();
    if let redis::Value::Array(items) = v {
        let mut i = 0;
        while i + 1 < items.len() {
            if let (redis::Value::BulkString(k), val) = (&items[i], &items[i + 1]) {
                let key = String::from_utf8_lossy(k).to_string();
                let val_str = match val {
                    redis::Value::BulkString(b) => String::from_utf8_lossy(b).to_string(),
                    redis::Value::Int(n) => n.to_string(),
                    _ => String::new(),
                };
                out.insert(key, val_str);
            }
            i += 2;
        }
    }
    out
}

fn min_stream_id(a: &str, b: &str) -> String {
    fn parse(id: &str) -> (u64, u64) {
        let mut parts = id.splitn(2, '-');
        let ms: u64 = parts.next().unwrap_or("0").parse().unwrap_or(0);
        let seq: u64 = parts.next().unwrap_or("0").parse().unwrap_or(0);
        (ms, seq)
    }
    if parse(a) <= parse(b) {
        a.to_string()
    } else {
        b.to_string()
    }
}
