// Stage timers, printed every 2 s when OPLOG_PROFILE=1. They show which stage limits throughput.
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
pub static ADVANCE_NS: AtomicU64 = AtomicU64::new(0); // cursor thread: waiting for / decoding the next oplog batch
pub static PARSE_NS: AtomicU64 = AtomicU64::new(0); // cursor thread: parsing entries
pub static CHAN_BLOCK_NS: AtomicU64 = AtomicU64::new(0); // cursor thread: blocked sending to the router (router too slow)
pub static ROUTER_BLOCK_NS: AtomicU64 = AtomicU64::new(0); // router: blocked sending to a worker (workers too slow)
pub static WORKER_LOOKUP_NS: AtomicU64 = AtomicU64::new(0);
pub static WORKER_JSON_NS: AtomicU64 = AtomicU64::new(0);
pub static WORKER_REDIS_NS: AtomicU64 = AtomicU64::new(0);
pub static EVENTS: AtomicU64 = AtomicU64::new(0);
pub fn on() -> bool {
    static ON: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
    *ON.get_or_init(|| std::env::var("OPLOG_PROFILE").map(|v| v == "1").unwrap_or(false))
}
pub fn add(c: &AtomicU64, t: std::time::Instant) {
    c.fetch_add(t.elapsed().as_nanos() as u64, Relaxed);
}
pub fn report(prev: &mut [u64; 8]) {
    let cur = [
        ADVANCE_NS.load(Relaxed), PARSE_NS.load(Relaxed), CHAN_BLOCK_NS.load(Relaxed), ROUTER_BLOCK_NS.load(Relaxed),
        WORKER_LOOKUP_NS.load(Relaxed), WORKER_JSON_NS.load(Relaxed), WORKER_REDIS_NS.load(Relaxed), EVENTS.load(Relaxed),
    ];
    let d: Vec<f64> = cur.iter().zip(prev.iter()).map(|(a, b)| (*a - *b) as f64).collect();
    if d[7] > 0.0 {
        log::info!(
            "[OPLOG-PROF 2s] events={} | cursor thread: advance={:.2}s parse={:.2}s blocked-on-router={:.2}s | router blocked-on-workers={:.2}s | workers (sum of 8): lookup={:.2}s json={:.2}s redis={:.2}s",
            d[7], d[0] / 1e9, d[1] / 1e9, d[2] / 1e9, d[3] / 1e9, d[4] / 1e9, d[5] / 1e9, d[6] / 1e9
        );
    }
    *prev = cur;
}
