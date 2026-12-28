// Initial load (snapshot) for the MongoDB readers. Enabled by the control plane or with MONGO_SNAPSHOT=1.
//
// Every document that exists at start is sent (as INSERT events) through the SAME Redis stream the oplog
// reader feeds, while the oplog reader keeps running:
//
//   1. T0 = newest oplog timestamp, taken BEFORE any data is read; if no oplog checkpoint is saved it is
//      saved as the starting checkpoint, so the oplog reader replays everything from T0 (overlap is
//      idempotent: an event replayed on top of a newer snapshot row can only restate state).
//   2. each collection's _id space is cut into ranges from a $sample of _ids (4 x threads ranges); a pool of
//      MONGO_SNAPSHOT_THREADS threads scans `find({_id:{$gte:lo,$lt:hi}}).sort({_id:1})` as RAW BSON and writes
//      the JSON text straight from the bytes (message::write_event), `events_per_task` events per task. Tasks
//      carry a top-level `"snapshot":true` and go through bridge + flush_batch_strict like CDC tasks, but they
//      never touch the oplog Tracker (no oplog position).
//   3. when every range is sent: one {"type":"snapshot_complete","connection_id":..} entry per target stream,
//      then the SQLite flag (source,'*','__snapshot__') = 'done'. A restart before the flag re-runs the whole
//      snapshot (idempotent); after it, nothing re-runs.
//
// RETRIES: any Mongo/Redis/control-plane error retries with backoff; a failed range resumes after the last
// _id of the last task that Redis accepted. Nothing is ever skipped.
// BACK-PRESSURE: before every XADD the stream length is checked; above MONGO_SNAPSHOT_MAX_STREAM_TASKS the
// thread waits (the consumer is behind) instead of reading ahead.
//
// ORDERING (consumer side): a CDC event for an _id may reach the stream before the older snapshot row does,
// so a `"snapshot":true` row must never win over one.
use super::documents::Documents;
use super::ids::IdVal;
use super::json::{Doc, IdKey};
use super::loading::{report_of, Loading, Progress, Work};
use super::ranges::{plan_ranges, range_filter};
use super::snapshot_tuning::SnapTuning;
use super::shape::{keyed_by_id, KnownShapes, NewShapes, SchemaBook};
use super::views::Views;
use crate::bridge::{wait_for_length, StagedTask, TimesGone, TransformBridge};
use crate::checkpoint::LocalCheckpointManager;
use crate::load_progress::{LoadReporter, LoadStatus};
use crate::message::{format2, write_event, Control, EventParts, Pos, Stamp};
use crate::metrics::Metrics;
use crate::mongo_login::MongoLogin;
use crate::pace::Pace;
use crate::position::{KeyRange, SourceError, SourceState};
use mongodb::bson::raw::RawDocumentBuf;
use mongodb::bson::Bson;
use mongodb::sync::Client;
use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const FLAG_SCHEMA: &str = "*";
const FLAG_TABLE: &str = "__snapshot__";
const FLAG_DONE: &str = "done";

/// Whether something is left to load. Format 1 keeps one flag per source. Format 2 keeps one
/// per connection and collection, so a collection that is added later is loaded too.
pub fn is_pending(bridge: &TransformBridge, state: &SourceState, db: &str, collections: &[String]) -> Result<bool, String> {
    let flag_done = state.checkpoint.get(state.source_id, FLAG_SCHEMA, FLAG_TABLE).as_deref() == Some(FLAG_DONE);
    if !format2() || collections.is_empty() {
        return Ok(!flag_done);
    }
    is_copy_pending(bridge, state, db, collections, flag_done)
}

pub(crate) fn is_copy_pending(bridge: &TransformBridge, state: &SourceState, db: &str, collections: &[String], flag_done: bool) -> Result<bool, String> {
    let mut missing = Vec::new();
    let mut any_done = false;
    for coll in collections {
        for (_, connection) in bridge.route_streams(state.source_id, db, coll)? {
            if state.load_done(&connection, db, coll) {
                any_done = true;
            } else {
                missing.push((connection, coll));
            }
        }
    }
    let again = missing.iter().any(|(connection, coll)| state.is_loaded_again(connection, db, coll));
    if flag_done && !any_done && !again {
        // Loaded while format 1 was in use, which kept only the one flag.
        for (connection, coll) in &missing {
            state.save_load_done(connection, db, coll);
        }
        state.checkpoint.remove(state.source_id, FLAG_SCHEMA, FLAG_TABLE);
        return Ok(false);
    }
    Ok(!missing.is_empty())
}

pub(crate) struct SnapshotCtx {
    pub src_id: String,
    pub tenant_id: String,
    pub db: String,
    pub login: Arc<MongoLogin>,
    /// collections to load; empty = every non-system collection of the database
    pub collections: Vec<String>,
    pub bridge: Arc<TransformBridge>,
    pub redis_client: redis::Client,
    pub checkpoint: Arc<LocalCheckpointManager>,
    pub metrics: Arc<Metrics>,
    pub events_per_task: usize,
    /// taken before the first document is read
    pub pos: Pos,
    /// `TransformBridge::times_gone`, taken before `pos`
    pub gone_before: TimesGone,
    /// asks the reader of the same source how far it has come
    pub safe_pos: Arc<dyn Fn() -> Pos + Send + Sync>,
    /// format 2 only
    pub book: Option<Arc<SchemaBook>>,
    pub reporter: LoadReporter,
    /// why the load cannot go on; the reader of the source then ends with it
    pub failed: Arc<Mutex<Option<SourceError>>>,
    /// set by `end`: nothing of this load counts any more
    pub ended: Arc<AtomicBool>,
    pub pace: Pace,
}

impl SnapshotCtx {
    pub(super) fn has_ended(&self) -> bool {
        self.ended.load(Ordering::SeqCst)
    }

    fn rest(&self, time: Duration) {
        let until = Instant::now() + time;
        while !self.has_ended() && Instant::now() < until {
            std::thread::sleep(until.saturating_duration_since(Instant::now()).min(Duration::from_millis(100)));
        }
    }

    pub(super) fn state(&self) -> SourceState<'_> {
        SourceState { checkpoint: &self.checkpoint, source_id: &self.src_id }
    }

    fn is_pending(&self) -> Result<bool, String> {
        is_pending(&self.bridge, &self.state(), &self.db, &self.collections)
    }

    /// Whether this load is for the connection. In format 1 it is for all of them.
    fn loads(&self, connection: &str, coll: &str) -> bool {
        self.book.is_none() || (!self.state().load_done(connection, &self.db, coll) && !self.lost(connection, coll))
    }

    /// The part of a collection to read. One scan serves all connections, so it is a part only
    /// when each of them needs the same one.
    fn keys_to_load(&self, connections: &[String], coll: &str) -> KeyRange {
        let mut parts = connections.iter().map(|c| self.state().keys_to_load(c, &self.db, coll));
        let first = parts.next().unwrap_or_default();
        if parts.all(|p| p == first) { first } else { KeyRange::default() }
    }

    fn stamp(&self, schema_id: i64) -> Stamp {
        let epoch = self.book.as_ref().map_or(0, |b| b.epoch());
        Stamp { schema_id, epoch, safe_pos: (self.safe_pos)(), snapshot: true }
    }
}

pub(super) fn run_snapshot(ctx: &SnapshotCtx) -> Result<(), String> {
    if !ctx.is_pending()? {
        return Ok(());
    }
    let tun = SnapTuning::from_env();
    let started = Instant::now();
    let client = ctx.login.client().map_err(|e| format!("client: {e}"))?;
    let database = client.database(&ctx.db);

    let mut colls: Vec<String> = if ctx.collections.is_empty() {
        let all = database.list_collection_names().run().map_err(|e| format!("list collections: {e}"))?;
        all.into_iter().filter(|c| !c.starts_with("system.")).collect()
    } else {
        ctx.collections.clone()
    };
    colls.sort();

    // targets (streams) per collection; a collection with no route has nothing to load
    let mut targets: Vec<(String, String)> = Vec::new();
    let mut begin: Vec<StagedTask> = Vec::new();
    let mut work: Vec<Work> = Vec::new();
    let mut loading: Vec<Loading> = Vec::new();
    let mut paused = false;
    for c in &colls {
        let streams = ctx.bridge.route_streams(&ctx.src_id, &ctx.db, c)?; // lookup failure -> supervisor retries
        if streams.is_empty() {
            log::warn!("source {}: snapshot: no transform route for {}.{}; nothing is loaded for it", ctx.src_id, ctx.db, c);
            continue;
        }
        if format2() && streams.iter().all(|(_, connection)| ctx.state().load_done(connection, &ctx.db, c)) {
            continue;
        }
        let streams: Vec<_> = streams.into_iter().filter(|(_, connection)| ctx.loads(connection, c)).collect();
        if streams.is_empty() {
            paused = true;
            continue;
        }
        let connections: Vec<String> = streams.iter().map(|(_, connection)| connection.clone()).collect();
        let range = ctx.keys_to_load(&connections, c);
        let routes = ctx.bridge.routes(&ctx.src_id, &ctx.db, c)?;
        begin.extend(routes.iter().filter(|r| connections.contains(&r.connection_id)).filter_map(|r| {
            let reload = ctx.begins(&r.connection_id, c, &range);
            r.control_task(Control::SnapshotBegin { reload }, &ctx.stamp(0), ctx.pos[0] as i64 * 1000)
        }));
        for s in streams {
            if !targets.contains(&s) {
                targets.push(s);
            }
        }
        let (estimated, ranges) = plan_ranges(&database, c, &range, tun.threads, tun.min_split_docs)?;
        let (sent, connections) = (Arc::new(AtomicU64::new(0)), Arc::new(connections));
        loading.push(Loading { coll: c.clone(), connections: connections.clone(), estimated, sent: sent.clone() });
        log::info!("source {}: snapshot: {}.{} split into {} range(s)", ctx.src_id, ctx.db, c, ranges.len());
        for spec in ranges {
            work.push(Work { coll: c.clone(), connections: connections.clone(), spec, sent: sent.clone() });
        }
    }
    if targets.is_empty() && paused {
        log::info!("source {}: snapshot: its connections were paused before it began; a new one loads them", ctx.src_id);
        return Ok(());
    }
    if targets.is_empty() {
        // nothing routed (yet): must not be recorded as "done"
        return Err("no collection has a transform route (control plane has none yet?)".to_string());
    }
    send_with_retry(ctx, &mut None, &begin, "begin");
    log::info!("source {}: snapshot: started: {} work item(s), {} thread(s), {} stream(s)", ctx.src_id, work.len(), tun.threads, targets.len());

    let progress = Arc::new(Progress { docs: AtomicU64::new(0), ranges_done: AtomicUsize::new(0), finished: AtomicBool::new(false) });
    let loading = Arc::new(loading);
    let reporter = {
        let (progress, src, db, loading, reports) = (progress.clone(), ctx.src_id.clone(), ctx.db.clone(), loading.clone(), ctx.reporter.clone());
        std::thread::spawn(move || {
            let (mut last, mut last_t) = (0u64, Instant::now());
            let mut ticks = 0u32;
            while !progress.finished.load(Ordering::Relaxed) {
                std::thread::sleep(Duration::from_millis(250));
                ticks += 1;
                if ticks % 20 == 0 {
                    let n = progress.docs.load(Ordering::Relaxed);
                    let rate = (n - last) as f64 / last_t.elapsed().as_secs_f64().max(0.001);
                    log::info!("source {}: snapshot: {} docs sent ({:.0}/s), {} range(s) done", src, n, rate, progress.ranges_done.load(Ordering::Relaxed));
                    reports.send(&report_of(&db, &loading, LoadStatus::Running), "");
                    last = n;
                    last_t = Instant::now();
                }
            }
        })
    };

    let next = AtomicUsize::new(0);
    let failed = AtomicBool::new(false);
    std::thread::scope(|s| {
        for t in 0..tun.threads {
            let (work, next, progress, client, tun, failed) = (&work, &next, &progress, &client, &tun, &failed);
            std::thread::Builder::new()
                .name(format!("snap-{}-{}", ctx.src_id, t))
                .spawn_scoped(s, move || {
                    let mut con: Option<redis::Connection> = None;
                    let mut batch = Batch::default();
                    loop {
                        let i = next.fetch_add(1, Ordering::SeqCst);
                        if i >= work.len() || ctx.has_ended() {
                            return;
                        }
                        let w = &work[i];
                        let r = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| scan_range(ctx, client, tun, w, &mut con, &mut batch, progress)));
                        if r.is_err() {
                            failed.store(true, Ordering::SeqCst); // never mark done after a panic
                            return;
                        }
                        progress.ranges_done.fetch_add(1, Ordering::Relaxed);
                    }
                })
                .expect("spawn snapshot thread");
        }
    });
    progress.finished.store(true, Ordering::Relaxed);
    let _ = reporter.join();
    if ctx.has_ended() {
        log::info!("source {}: snapshot ended early: the source starts over", ctx.src_id);
        return Ok(());
    }
    if failed.load(Ordering::SeqCst) {
        let error = "a snapshot thread panicked";
        ctx.reporter.send(&report_of(&ctx.db, &loading, LoadStatus::Failed), error);
        return Err(error.to_string());
    }

    // Whoever was paused meanwhile gets no marker and is not recorded: a new load begins when it returns.
    let kept: Vec<Loading> = loading.iter().filter_map(|l| l.kept(ctx)).collect();
    let all_kept = kept.iter().map(|l| l.connections.len()).sum::<usize>() == loading.iter().map(|l| l.connections.len()).sum::<usize>();
    targets.retain(|(_, connection)| !format2() || !loading.iter().any(|l| l.connections.contains(connection) && ctx.lost(connection, &l.coll)));
    if targets.is_empty() {
        log::info!("source {}: snapshot ended early: its connections were paused", ctx.src_id);
        return Ok(());
    }

    // completion marker per stream, then the durable flag
    let mut con: Option<redis::Connection> = None;
    let marker: Vec<StagedTask> = targets
        .iter()
        .map(|(stream, conn_id)| {
            if format2() {
                return StagedTask::for_connection(conn_id, stream, Control::SnapshotComplete, &ctx.stamp(0), ctx.pos[0] as i64 * 1000);
            }
            StagedTask {
                stream_key: stream.clone(),
                task_json: serde_json::json!({"type": "snapshot_complete", "connection_id": conn_id}).to_string(),
                connection_id: conn_id.clone(),
            }
        })
        .collect();
    send_with_retry(ctx, &mut con, &marker, "marker");
    if format2() {
        for l in &kept {
            for (_, connection) in ctx.bridge.route_streams(&ctx.src_id, &ctx.db, &l.coll)? {
                if l.connections.contains(&connection) {
                    ctx.state().save_load_done(&connection, &ctx.db, &l.coll);
                    if ctx.lost(&connection, &l.coll) {
                        ctx.state().forget_load(&connection, &format!("{}.{}", ctx.db, l.coll)); // paused at this very moment
                    }
                }
            }
        }
    }
    if !format2() || (ctx.collections.is_empty() && all_kept) {
        ctx.checkpoint.set(&ctx.src_id, FLAG_SCHEMA, FLAG_TABLE, FLAG_DONE);
    }
    ctx.metrics.set_snapshot_done(&ctx.tenant_id, &ctx.src_id, true);
    let n = progress.docs.load(Ordering::Relaxed);
    let secs = started.elapsed().as_secs_f64();
    log::info!("source {}: snapshot COMPLETE: {} docs in {:.1}s ({:.0}/s); marker sent to {} stream(s)", ctx.src_id, n, secs, n as f64 / secs.max(0.001), marker.len());
    ctx.reporter.send_surely(&report_of(&ctx.db, &kept, LoadStatus::Completed), || ctx.has_ended());
    Ok(())
}

/// Waits (backoff) until Redis accepted `tasks`; never gives up.
fn send_with_retry(ctx: &SnapshotCtx, con: &mut Option<redis::Connection>, tasks: &[StagedTask], what: &str) {
    ctx.bridge.store(con, &ctx.redis_client, tasks, |attempt, e| {
        if attempt == 1 || attempt % 20 == 0 {
            log::error!("source {}: snapshot {} hand-off to redis failed ({}); retrying (attempt {})", ctx.src_id, what, e, attempt);
        }
        ctx.metrics.record_error(&ctx.tenant_id, &ctx.src_id, "snapshot_redis_retry");
    });
}

/// The events of the next task, and what they say about the collection's fields.
#[derive(Default)]
struct Batch {
    views: Views,
    events: usize,
    last: Option<IdVal>,
    new_shapes: NewShapes,
    known: HashMap<String, KnownShapes>, // per collection
    asked: Option<Instant>,              // when the source was asked for these documents
}

impl Batch {
    /// Starts the next task, with the connections as they are now.
    fn begin(&mut self, ctx: &SnapshotCtx, coll: &str) -> Result<(), String> {
        let routes = ctx.bridge.routes(&ctx.src_id, &ctx.db, coll)?;
        let mut routes = if ctx.book.is_some() { keyed_by_id(&routes) } else { routes.to_vec() };
        routes.retain(|r| ctx.loads(&r.connection_id, coll));
        self.views = Views::new(routes);
        self.events = 0;
        self.last = None;
        self.new_shapes = NewShapes::default();
        self.asked = Some(Instant::now());
        Ok(())
    }
}

/// Scans one range and sends it; returns only when the whole range reached Redis.
fn scan_range(ctx: &SnapshotCtx, client: &Client, tun: &SnapTuning, w: &Work, con: &mut Option<redis::Connection>, batch: &mut Batch, progress: &Progress) {
    let coll = client.database(&ctx.db).collection::<RawDocumentBuf>(&w.coll);
    // last _id of the last task Redis accepted: a retry resumes right after it (Stray ranges restart whole)
    let mut resume: Option<Bson> = None;
    let mut attempt = 0u32;
    loop {
        match scan_once(ctx, client, &coll, tun, w, &mut resume, con, batch, progress) {
            Ok(()) => return,
            Err(_) if ctx.has_ended() => return,
            Err(_) if ctx.lost_of(w) == w.connections.len() => return, // nobody is left who wants it
            Err(e) => {
                attempt += 1;
                if attempt == 1 || attempt % 10 == 0 {
                    log::error!("source {}: snapshot range of {}.{} failed ({}); retrying from the last sent _id (attempt {})", ctx.src_id, ctx.db, w.coll, e, attempt);
                }
                ctx.metrics.record_error(&ctx.tenant_id, &ctx.src_id, "snapshot_retry");
                std::thread::sleep(Duration::from_millis((200 * attempt as u64).min(5_000)));
            }
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn scan_once(
    ctx: &SnapshotCtx,
    client: &Client,
    coll: &mongodb::sync::Collection<RawDocumentBuf>,
    tun: &SnapTuning,
    w: &Work,
    resume: &mut Option<Bson>,
    con: &mut Option<redis::Connection>,
    batch: &mut Batch,
    progress: &Progress,
) -> Result<(), String> {
    let filter = range_filter(&w.spec, resume.as_ref());
    let mut cur = Documents::find(client, coll, filter, tun.batch_size, ctx.login.reads_secondaries()).map_err(|e| format!("find: {e}"))?;
    batch.begin(ctx, &w.coll)?;
    while cur.advance().map_err(|e| format!("cursor: {e}"))? {
        let d = cur.current();
        let id = match d.get("_id").ok().flatten().and_then(IdVal::from_raw) {
            Some(i) => i,
            None if ctx.book.is_some() => return Err("a document has an _id of a type that cannot be used as a key".to_string()),
            None => {
                // cannot be keyed: report loudly (never silent)
                log::error!("source {}: snapshot: document in {}.{} has an unsupported _id type; NOT sent", ctx.src_id, ctx.db, w.coll);
                ctx.metrics.record_error(&ctx.tenant_id, &ctx.src_id, "snapshot_unsupported_id");
                continue;
            }
        };
        if ctx.book.is_some() {
            batch.new_shapes.observe(batch.known.get(&w.coll), d)?;
        }
        batch.views.add(usize::MAX, |_, choice, out| {
            let event = EventParts { op: "INSERT", pk: &IdKey(&id), before: None, after: Some(&Doc(d, choice)), pos: ctx.pos, ts: ctx.pos[0] as i64 * 1000 };
            write_event(out, ctx.book.is_some(), &event);
        });
        batch.events += 1;
        batch.last = Some(id);
        if batch.events >= ctx.events_per_task {
            flush_group(ctx, tun, w, con, batch, resume, progress)?;
        }
    }
    if batch.events > 0 {
        flush_group(ctx, tun, w, con, batch, resume, progress)?;
    }
    Ok(())
}

/// Turns the buffered events into one snapshot task, waits for room, hands it to Redis, then
/// records the resume point and clears the batch.
fn flush_group(
    ctx: &SnapshotCtx,
    tun: &SnapTuning,
    w: &Work,
    con: &mut Option<redis::Connection>,
    batch: &mut Batch,
    resume: &mut Option<Bson>,
    progress: &Progress,
) -> Result<(), String> {
    let took = batch.asked.map(|t| t.elapsed()).unwrap_or_default();
    let lost = ctx.lost_of(w);
    let tasks = build_tasks(ctx, &w.coll, con, batch)?;
    if tasks.is_empty() {
        return Err(format!("no transform route for {}.{} any more", ctx.db, w.coll));
    }
    if ctx.has_ended() {
        return Err("the source starts over".to_string());
    }
    // Nobody empties the stream of a paused connection, so the others must not wait for it.
    wait_for_length(con, &ctx.redis_client, &tasks, tun.max_stream_tasks, &ctx.src_id, &|| ctx.has_ended() || ctx.lost_of(w) > lost);
    if ctx.lost_of(w) > lost {
        return Err("a connection was paused during its first load".to_string());
    }
    send_with_retry(ctx, con, &tasks, "task");
    if let Some(l) = &batch.last {
        *resume = Some(l.to_bson());
    }
    progress.docs.fetch_add(batch.events as u64, Ordering::Relaxed);
    w.sent.fetch_add(batch.events as u64, Ordering::Relaxed);
    ctx.metrics.record_snapshot_docs(&ctx.tenant_id, &ctx.src_id, batch.events as u64);
    ctx.rest(ctx.pace.after(took));
    batch.begin(ctx, &w.coll)
}

fn build_tasks(ctx: &SnapshotCtx, coll: &str, con: &mut Option<redis::Connection>, batch: &mut Batch) -> Result<Vec<StagedTask>, String> {
    let routes = &batch.views.routes;
    let Some(book) = &ctx.book else {
        let stamp = Stamp { snapshot: true, ..Stamp::default() };
        return Ok(batch.views.messages().map(|(route, events)| route.rows_tasks(&stamp, events)).collect::<Result<Vec<_>, _>>()?.concat());
    };
    let known = batch.known.entry(coll.to_string()).or_default();
    let covered = book.cover(known, &batch.new_shapes, &ctx.db, coll, routes, ctx.pos, (ctx.safe_pos)(), |announcements| {
        send_with_retry(ctx, con, announcements, "schema change");
    });
    covered.map_err(|e| {
        let text = e.to_string();
        if matches!(e, SourceError::Stop(_)) {
            *ctx.failed.lock().unwrap() = Some(e);
            ctx.ended.store(true, Ordering::SeqCst);
        }
        text
    })?;
    Ok(batch.views.messages().map(|(route, events)| route.rows_tasks(&ctx.stamp(known.schema_id(&route.connection_id)), events)).collect::<Result<Vec<_>, _>>()?.concat())
}
