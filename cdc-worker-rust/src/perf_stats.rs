// Lightweight, tool-independent profiling: perf/flamegraph aren't
// available in this environment (macOS host, minimal container), so
// measure wall-clock time spent in each phase of the hot loop directly
// with atomics instead of guessing where the remaining per-event cost is.
use std::sync::atomic::{AtomicU64, Ordering};

pub static DECODE_NS: AtomicU64 = AtomicU64::new(0);
pub static CALLBACK_NS: AtomicU64 = AtomicU64::new(0);
pub static ROUTING_NS: AtomicU64 = AtomicU64::new(0);
pub static BRIDGE_NS: AtomicU64 = AtomicU64::new(0);
pub static METRICS_NS: AtomicU64 = AtomicU64::new(0);
pub static FLUSH_NS: AtomicU64 = AtomicU64::new(0);
pub static REDIS_FLUSH_NS: AtomicU64 = AtomicU64::new(0);
pub static CHECKPOINT_NS: AtomicU64 = AtomicU64::new(0);
pub static EVENT_COUNT: AtomicU64 = AtomicU64::new(0);

pub fn add(counter: &AtomicU64, dur: std::time::Duration) {
    counter.fetch_add(dur.as_nanos() as u64, Ordering::Relaxed);
}

pub fn maybe_report() {
    let n = EVENT_COUNT.fetch_add(1, Ordering::Relaxed) + 1;
    if n % 50_000 == 0 {
        let decode = DECODE_NS.load(Ordering::Relaxed) as f64 / 1000.0;
        let callback = CALLBACK_NS.load(Ordering::Relaxed) as f64 / 1000.0;
        let routing = ROUTING_NS.load(Ordering::Relaxed) as f64 / 1000.0;
        let bridge = BRIDGE_NS.load(Ordering::Relaxed) as f64 / 1000.0;
        let metrics = METRICS_NS.load(Ordering::Relaxed) as f64 / 1000.0;
        let flush = FLUSH_NS.load(Ordering::Relaxed) as f64 / 1000.0;
        let redis_flush = REDIS_FLUSH_NS.load(Ordering::Relaxed) as f64 / 1000.0;
        let checkpoint = CHECKPOINT_NS.load(Ordering::Relaxed) as f64 / 1000.0;
        log::info!(
            "[PERF n={}] avg per-event us: decode={:.2} callback_total={:.2} (routing={:.2} bridge={:.2} metrics={:.2} flush={:.2} [redis_io={:.2} checkpoint={:.2}])",
            n,
            decode / n as f64,
            callback / n as f64,
            routing / n as f64,
            bridge / n as f64,
            metrics / n as f64,
            flush / n as f64,
            redis_flush / n as f64,
            checkpoint / n as f64,
        );
    }
}
