// The background thread of a MongoDB first load: one at a time per source, retried until it is
// done, and ended early when the source starts over.
use super::snapshot::{run_snapshot, SnapshotCtx};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

/// The snapshots of this process, by source, each with its `ended` flag. Only the first one of a
/// source works; the others wait for it (the reader may be restarted while a snapshot runs).
static RUNNING: Mutex<Vec<(String, Arc<AtomicBool>)>> = Mutex::new(Vec::new());

pub fn is_running(source_id: &str) -> bool {
    RUNNING.lock().unwrap().iter().any(|(s, _)| s == source_id)
}

/// Ends every snapshot of a source and waits until they are gone, so that none of them can
/// still mark a collection as loaded.
pub fn end(source_id: &str) {
    for (_, ended) in RUNNING.lock().unwrap().iter().filter(|(s, _)| s == source_id) {
        ended.store(true, Ordering::SeqCst);
    }
    while is_running(source_id) {
        std::thread::sleep(Duration::from_millis(100));
    }
}

/// Starts the snapshot in the background. One that still runs is waited for first: it may
/// have been started with fewer collections.
pub(crate) fn spawn(ctx: SnapshotCtx) {
    let (src, ended) = (ctx.src_id.clone(), ctx.ended.clone());
    RUNNING.lock().unwrap().push((src.clone(), ended.clone()));
    let is_first = |ctx: &SnapshotCtx| {
        let running = RUNNING.lock().unwrap();
        running.iter().find(|(s, _)| *s == ctx.src_id).is_some_and(|(_, e)| Arc::ptr_eq(e, &ctx.ended))
    };
    let forget = |ended: &Arc<AtomicBool>| RUNNING.lock().unwrap().retain(|(_, e)| !Arc::ptr_eq(e, ended));
    let res = std::thread::Builder::new().name(format!("snapshot-{src}")).spawn(move || {
        while !is_first(&ctx) && !ctx.has_ended() {
            std::thread::sleep(Duration::from_millis(500));
        }
        supervise(&ctx);
        forget(&ctx.ended);
    });
    if let Err(e) = res {
        log::error!("source {src}: cannot spawn the snapshot thread: {e}");
        forget(&ended);
    }
}

/// Runs the snapshot until it completed, retrying the whole thing (with backoff) on failure or panic.
fn supervise(ctx: &SnapshotCtx) {
    let mut attempt = 0u32;
    while !ctx.has_ended() {
        attempt += 1;
        match std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| run_snapshot(ctx))) {
            Ok(Ok(())) => return,
            Ok(Err(e)) => log::error!("source {}: snapshot failed: {} (attempt {}); retrying", ctx.src_id, e, attempt),
            Err(_) => log::error!("source {}: snapshot panicked (attempt {}); retrying", ctx.src_id, attempt),
        }
        ctx.metrics.record_error(&ctx.tenant_id, &ctx.src_id, "snapshot_failed");
        let until = Instant::now() + Duration::from_secs((2u64 << attempt.min(4)).min(30));
        while Instant::now() < until && !ctx.has_ended() {
            std::thread::sleep(Duration::from_millis(200));
        }
    }
}
