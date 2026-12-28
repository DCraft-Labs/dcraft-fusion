// MongoDB CDC reader that tails the replica set's oplog (local.oplog.rs)
// directly instead of using a change stream. Enabled with
// MONGO_CDC_MODE=oplog; the change-stream connector (mongo_connector.rs)
// stays the default.
//
// WHY: a change stream is built server-side by a single-threaded pipeline per
// cursor (~72us/event, mongod pinned at one core): measured ceiling ~10-14K
// events/s per source, and parallel streams do not scale. Reading the oplog as
// raw BSON costs ~6us/entry (~150K+/s) and the work behind it can be fanned out:
//
//   cursor thread (raw BSON, parse in place) -> router (hash(_id)) -> N workers
//       worker: ONE batched raw `$in` lookup per chunk for updates, JSON text
//               written straight from BSON bytes, batched cdc_transform tasks,
//               own Redis pipeline
//
// SEMANTICS (what differs from the change stream):
//  * insert: full document comes from the oplog entry. delete: `_id` only.
//  * update: the oplog stores a diff, so the full document is fetched with ONE
//    batched `find({_id: {$in: [...]}})` per chunk. This is "updateLookup"
//    semantics (current state at processing time, not point-in-time), which also
//    makes replays idempotent: a replayed update can never roll data back. If the
//    document was deleted meanwhile nothing is emitted for the update (the delete
//    follows in the stream and converges the destination).
//  * `before` images are not available (always null). The bridge already sends
//    `pk` explicitly, so deletes do not depend on them.
//  * multi-document transactions arrive as `applyOps` entries and are expanded.
//  * requires read access to the `local` database.
//
// ORDERING: entries of one `_id` always go to the same worker, in oplog order;
// each worker is single-threaded and its Redis pipeline is FIFO.
//
// DURABILITY: the checkpoint is a WATERMARK (see tracker.rs); a crash can only
// replay events (at-least-once), never skip them. Format "oplog:<secs>:<inc>".
//
// SAFETY NETS: a resume point older than the oldest retained oplog entry is a
// hard error (a silent gap is data loss); a failed transform-route lookup holds
// and retries the events instead of dropping them.
mod ack;
mod documents;
mod entry;
mod ids;
mod json;
mod loading;
mod prof;
mod ranges;
mod reader;
pub(crate) mod shape;
pub(crate) mod snapshot;
pub(crate) mod snapshot_thread;
mod snapshot_tuning;
mod tracker;
mod views;
mod worker;
#[cfg(test)]
mod tests;

use crate::bridge::TransformBridge;
use crate::checkpoint::LocalCheckpointManager;
use crate::load_progress::LoadReporter;
use crate::message::{format2, Control, Stamp};
use crate::metrics::Metrics;
use crate::mongo_connector::SourceConfig;
use crate::log_watch::LogWatch;
use crate::position::{may_start_at_end, no_position_error, SourceError, SourceState};
use crate::route_watch::{forget_lost, RouteWatch};
use crate::sources::Services;
use crate::{envelope::now_ms, heartbeat::Heartbeat};
use entry::{decode_checkpoint, encode_checkpoint, pack, position, unpack, Chunk, Parsed, OP_REPLACED};
use mongodb::sync::Client;
use reader::{edge_oplog_ts, ensure_resume_point_retained, reader_loop};
use shape::{keyed_by_id, SchemaBook};
use std::collections::HashSet;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{sync_channel, SyncSender};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tracker::Tracker;
use worker::{worker_loop, WorkerCtx};

pub struct OplogTuning {
    pub workers: usize,
    pub chunk: usize,
    pub queue: usize,
    pub events_per_task: usize,
    /// CDC_E2E_CHECKPOINT=1: the checkpoint advances only after the CONSUMER acked the tasks (Redis = pure buffer)
    pub e2e: bool,
}

impl OplogTuning {
    pub fn from_env() -> Self {
        let cpus = std::thread::available_parallelism().map(|n| n.get()).unwrap_or(4);
        let env = |k: &str| std::env::var(k).ok().and_then(|v| v.parse::<usize>().ok());
        Self {
            workers: env("MONGO_OPLOG_WORKERS").unwrap_or_else(|| cpus.saturating_sub(2).clamp(2, 8)).max(1),
            chunk: env("MONGO_OPLOG_CHUNK").unwrap_or(512).max(1),
            queue: env("MONGO_OPLOG_QUEUE").unwrap_or(64).max(1),
            // fewer, larger Redis tasks measured better (the consumer merges events arrays anyway)
            events_per_task: env("BRIDGE_EVENTS_PER_TASK").unwrap_or(500).max(1),
            e2e: std::env::var("CDC_E2E_CHECKPOINT").map(|v| v == "1").unwrap_or(false),
        }
    }
}

/// Ends the first load of a source, which runs on beside its reader, and waits until it has.
pub fn end_first_load(source_id: &str) {
    snapshot_thread::end(source_id);
}

pub fn enabled() -> bool {
    std::env::var("MONGO_CDC_MODE").map(|v| v.eq_ignore_ascii_case("oplog")).unwrap_or(false)
}

/// Where to start reading: the saved position (inclusive, so at most the boundary entry is
/// replayed), or `t0` when a first load runs. The position is saved at once, so a crash
/// cannot move it forward.
fn start_position(client: &Client, state: &SourceState, t0: Option<u64>, loads: bool) -> Result<u64, SourceError> {
    let saved = state.position();
    let time_of = |s: &str| decode_checkpoint(s).or_else(|| crate::mongo_change_stream::saved_time(s).map(pack));
    if let Some(ts) = saved.as_deref().and_then(time_of) {
        return Ok(ts);
    }
    let start = match t0 {
        Some(t) => t,
        None if format2() && !loads && !may_start_at_end() => return Err(no_position_error(state.source_id, "MONGO_SNAPSHOT")),
        // Nothing is copied, so the newest entry is not a change that this source has to send.
        None if format2() => edge_oplog_ts(client, -1)? + 1,
        None => edge_oplog_ts(client, -1)?,
    };
    if saved.is_some() {
        log::warn!(
            "source {}: the saved position is not an oplog position (a change-stream token?); starting at {} -- changes between the two are NOT replayed",
            state.source_id, encode_checkpoint(start)
        );
    }
    if t0.is_some() || format2() {
        state.save_position(&encode_checkpoint(start));
    }
    Ok(start)
}

/// Runs the reader + workers until `stop` is set or an error ends them.
pub fn run(source: &SourceConfig, sv: &Services, stop: &Arc<AtomicBool>, reporter: LoadReporter) -> Result<(), SourceError> {
    let tuning = OplogTuning::from_env();
    let state = SourceState { checkpoint: &sv.checkpoint, source_id: &source.source_id };
    let client = source.login.client().map_err(|e| format!("client: {e}"))?;

    // Initial load (MONGO_SNAPSHOT=1): T0 = newest oplog entry, taken BEFORE the snapshot reads any data.
    // The reader replays everything from the start position on top of the snapshot.
    let collections: Vec<String> = source.assigned_tables.iter().filter(|(d, _)| d == &source.database_name).map(|(_, c)| c.clone()).collect();
    let tables: Vec<_> = collections.iter().map(|c| (source.database_name.clone(), c.clone())).collect();
    let routed = if format2() { forget_lost(&sv.bridge, &state, &tables)? } else { HashSet::new() };
    let gone_before = sv.bridge.times_gone(&source.source_id);
    let snapshot_pending = source.loads && snapshot::is_pending(&sv.bridge, &state, &source.database_name, &collections)?;
    let t0 = if snapshot_pending { Some(edge_oplog_ts(&client, -1)?) } else { None };
    let begin = || {
        let start = start_position(&client, &state, t0, source.loads)?;
        ensure_resume_point_retained(&client, start, &source.source_id).map(|()| start)
    };
    let start = begin().or_else(|e| state.give_up_position(e).and_then(|()| begin()))?;
    state.position_found();
    let watch = RouteWatch::new(tables.clone(), source.loads, if snapshot_pending { routed } else { HashSet::new() });
    reporter.send_all(sv, &state, &tables)?;
    log::info!(
        "source {}: oplog reader starting at ts {} with {} workers, chunk {}, {} events/task",
        source.source_id, encode_checkpoint(start), tuning.workers, tuning.chunk, tuning.events_per_task
    );

    let tracker = Arc::new(Tracker::new(tuning.workers, tuning.e2e));
    tracker.last_read.store(start, Ordering::SeqCst);
    let streams: Arc<Mutex<HashSet<String>>> = Arc::new(Mutex::new(HashSet::new()));
    let rewind = Arc::new(AtomicBool::new(false));
    let failed = Arc::new(Mutex::new(None));
    let book = format2().then(|| Arc::new(SchemaBook::new(sv.registry.clone(), state.epoch())));
    let ctx = Arc::new(WorkerCtx {
        src_id: source.source_id.clone(),
        tenant_id: source.tenant_id.clone(),
        db: source.database_name.clone(),
        login: source.login.clone(),
        stop: stop.clone(),
        bridge: sv.bridge.clone(),
        fallback: sv.fallback.clone(),
        redis_client: sv.redis_client.clone(),
        metrics: sv.metrics.clone(),
        tracker: tracker.clone(),
        events_per_task: tuning.events_per_task,
        e2e: tuning.e2e,
        streams: streams.clone(),
        book: book.clone(),
        failed: failed.clone(),
    });

    let mut txs: Vec<SyncSender<Chunk>> = Vec::new();
    let mut handles = Vec::new();
    for p in 0..tuning.workers {
        let (tx, rx) = sync_channel::<Chunk>(tuning.queue);
        txs.push(tx);
        let ctx = ctx.clone();
        handles.push(
            std::thread::Builder::new()
                .name(format!("oplog-worker-{}-{}", source.source_id, p))
                .spawn(move || worker_loop(p, rx, ctx))
                .map_err(|e| format!("spawn worker: {e}"))?,
        );
    }

    let ended = Arc::new(AtomicBool::new(false));
    let checkpointer = Checkpointer {
        src_id: source.source_id.clone(),
        tenant_id: source.tenant_id.clone(),
        checkpoint: sv.checkpoint.clone(),
        metrics: sv.metrics.clone(),
        tracker: tracker.clone(),
        heartbeat: book.as_ref().map(|b| (b.epoch(), Heartbeat::new(sv, &source.source_id, tables))),
        watch: book.is_some().then(|| (watch, sv.bridge.clone(), stop.clone())),
        log_watch: LogWatch::new(&sv.api, &source.source_id),
        last: start,
    };
    let cp_handle = {
        let ended = ended.clone();
        std::thread::spawn(move || checkpointer.run(&ended))
    };

    let poller = tuning.e2e.then(|| {
        let (src_id, rc, st, tr, rw, sp) = (source.source_id.clone(), sv.redis_client.clone(), streams.clone(), tracker.clone(), rewind.clone(), ended.clone());
        log::info!("source {}: end-to-end checkpointing ON: the checkpoint follows consumer acks; Redis is a pure buffer", source.source_id);
        std::thread::spawn(move || ack::ack_poller(src_id, rc, st, tr, rw, sp))
    });
    if let Some(t0) = t0 {
        snapshot_thread::spawn(snapshot::SnapshotCtx {
            src_id: source.source_id.clone(),
            tenant_id: source.tenant_id.clone(),
            db: source.database_name.clone(),
            login: source.login.clone(),
            collections,
            bridge: sv.bridge.clone(),
            redis_client: sv.redis_client.clone(),
            checkpoint: sv.checkpoint.clone(),
            metrics: sv.metrics.clone(),
            events_per_task: tuning.events_per_task,
            pos: position(t0, 0),
            gone_before,
            safe_pos: {
                let tracker = tracker.clone();
                Arc::new(move || tracker.safe_pos())
            },
            book: book.clone(),
            reporter,
            failed: failed.clone(),
            ended: Arc::default(),
            pace: source.pace,
        });
    }
    // Asked for now, so that the routes say before the first entry which collections are read as events.
    for (db, coll) in source.assigned_tables.iter() {
        let _ = sv.bridge.routes(&source.source_id, db, coll);
    }
    let result = reader_loop(source, &client, start, &txs, &tracker, &tuning, stop, &rewind, &failed, &|ts, p| emptied(source, sv, ts, p),
        &|coll| sv.bridge.read_as_events(&source.source_id, &source.database_name, coll));

    drop(txs); // workers finish their queued chunks, then exit
    for h in handles {
        let _ = h.join();
    }
    ended.store(true, Ordering::Relaxed);
    let _ = cp_handle.join();
    if let Some(h) = poller {
        let _ = h.join();
    }
    result
}

/// Tells the connections of a collection that it was dropped, renamed or replaced.
fn emptied(source: &SourceConfig, sv: &Services, ts: u64, p: &Parsed) -> Result<(), SourceError> {
    let (id, db) = (source.source_id.as_str(), source.database_name.as_str());
    log::warn!("source {id}: {db}.{} was dropped, renamed or replaced", p.coll);
    let state = SourceState { checkpoint: &sv.checkpoint, source_id: id };
    if p.op == OP_REPLACED {
        crate::mongo_change_stream::replaced(&state, source.loads, db, &p.coll)?;
    }
    let stamp = Stamp { epoch: state.epoch(), safe_pos: position(ts, 0), ..Stamp::default() };
    let routes = keyed_by_id(&sv.bridge.routes(id, db, &p.coll)?);
    let tasks: Vec<_> = routes.iter().filter_map(|r| r.control_task(Control::Truncate, &stamp, unpack(ts).time as i64 * 1000)).collect();
    sv.bridge.store(&mut None, &sv.redis_client, &tasks, |attempt, e| {
        if attempt == 1 || attempt % 20 == 0 {
            log::error!("source {id}: Redis did not take a message ({e}); trying again (attempt {attempt})");
        }
    });
    Ok(())
}

/// Saves the watermark twice a second, and tells quiet connections how far the source has come.
struct Checkpointer {
    src_id: String,
    tenant_id: String,
    checkpoint: Arc<LocalCheckpointManager>,
    metrics: Arc<Metrics>,
    tracker: Arc<Tracker>,
    /// format 2 only: the epoch and the heartbeat sender
    heartbeat: Option<(u64, Heartbeat)>,
    /// format 2 only: starts the source again, through its stop flag, when a connection needs a first load
    watch: Option<(RouteWatch, Arc<TransformBridge>, Arc<AtomicBool>)>,
    log_watch: LogWatch,
    last: u64,
}

impl Checkpointer {
    fn run(mut self, ended: &AtomicBool) {
        let (mut prev, mut ticks) = ([0u64; 8], 0u32);
        while !ended.load(Ordering::Relaxed) {
            std::thread::sleep(Duration::from_millis(500));
            ticks += 1;
            if prof::on() && ticks % 4 == 0 {
                prof::report(&mut prev);
            }
            self.save();
            if let Some((watch, bridge, stop)) = self.watch.as_mut() {
                let state = SourceState { checkpoint: &self.checkpoint, source_id: &self.src_id };
                if watch.restart_needed(bridge, &state) {
                    log::info!("source {}: a connection needs a first load, starting again", self.src_id);
                    stop.store(true, Ordering::SeqCst);
                }
            }
            if let Some((epoch, heartbeat)) = self.heartbeat.as_mut() {
                let safe_pos = self.tracker.safe_pos();
                self.log_watch.read_until(safe_pos[0] as i64 * 1000);
                heartbeat.send_if_due(&Stamp { epoch: *epoch, safe_pos, ..Stamp::default() }, safe_pos[0] as i64 * 1000);
            }
        }
        self.save();
    }

    fn save(&mut self) {
        let wm = self.tracker.watermark();
        if wm > self.last {
            self.checkpoint.set(&self.src_id, "*", "*", &encode_checkpoint(wm));
            self.last = wm;
            self.metrics.update_checkpoint_age(&self.tenant_id, &self.src_id, now_ms() as f64 / 1000.0);
        }
    }
}
