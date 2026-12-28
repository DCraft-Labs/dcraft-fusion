// Worker threads of the oplog reader: look up updated documents, render events, hand them to
// Redis. Entries of one `_id` always reach the same worker, so their order is kept.
use super::entry::{position, unpack, Chunk, Entry, OP_INSERT, OP_UPDATE};
use super::ids::IdVal;
use super::json::{self, Doc, IdKey};
use super::prof;
use super::shape::{keyed_by_id, KnownShapes, NewShapes, SchemaBook};
use super::views::Views;
use super::tracker::{parse_stream_id, StreamId, Tracker};
use crate::bridge::{StagedTask, TransformBridge};
use crate::fallback::FallbackQueue;
use crate::message::{write_event, EventParts, Rendered, Stamp};
use crate::metrics::Metrics;
use crate::mongo_login::MongoLogin;
use crate::position::SourceError;
use mongodb::bson::raw::RawDocument;
use mongodb::bson::{doc, Bson, RawDocumentBuf};
use mongodb::options::ReadPreference;
use mongodb::sync::{Collection, Database};
use rustc_hash::FxHashMap;
use std::cell::RefCell;
use std::collections::{HashMap, HashSet};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::Receiver;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

pub(super) struct WorkerCtx {
    pub(super) src_id: String,
    pub(super) tenant_id: String,
    pub(super) db: String,
    pub(super) login: Arc<MongoLogin>,
    pub(super) stop: Arc<AtomicBool>,
    pub(super) bridge: Arc<TransformBridge>,
    pub(super) fallback: Arc<FallbackQueue>,
    pub(super) redis_client: redis::Client,
    pub(super) metrics: Arc<Metrics>,
    pub(super) tracker: Arc<Tracker>,
    pub(super) events_per_task: usize,
    pub(super) e2e: bool,
    /// stream keys this worker wrote to (polled for consumer acks in end-to-end mode)
    pub(super) streams: Arc<Mutex<HashSet<String>>>,
    /// format 2 only: the column lists; None sends format 1
    pub(super) book: Option<Arc<SchemaBook>>,
    /// set when a worker cannot go on; the reader then ends the source
    pub(super) failed: Arc<Mutex<Option<SourceError>>>,
}

/// Per-collection state while one chunk is processed.
struct CollState {
    coll: Arc<str>,
    ids: Vec<Bson>,
    /// `_id` -> the first of its entries in `texts`, one for each view
    looked: FxHashMap<IdVal, usize>,
    /// (start, end) in the arena of a looked-up document as JSON
    texts: Vec<(usize, usize)>,
    views: Views,
    counts: [u64; 3],
    new_shapes: NewShapes,
}

struct Worker {
    part: usize,
    ctx: Arc<WorkerCtx>,
    database: Database,
    con: RefCell<Option<redis::Connection>>,
    raw_colls: HashMap<String, Collection<RawDocumentBuf>>,
    known: HashMap<Arc<str>, KnownShapes>,
    arena: Vec<u8>,
}

pub(super) fn worker_loop(part: usize, rx: Receiver<Chunk>, ctx: Arc<WorkerCtx>) {
    let client = loop {
        match ctx.login.client() {
            Ok(c) => break c,
            Err(e) => {
                log::error!("source {}: oplog worker {} mongo client failed: {}", ctx.src_id, part, e);
                std::thread::sleep(Duration::from_secs(2));
            }
        }
    };
    let database = client.database(&ctx.db);
    let mut w = Worker { part, ctx, database, con: RefCell::new(None), raw_colls: HashMap::new(), known: HashMap::new(), arena: Vec::with_capacity(4 << 20) };
    for chunk in rx {
        if let Err(e) = w.process(&chunk.entries) {
            // The chunk stays in flight in the tracker, so the checkpoint cannot pass it.
            log::error!("source {}: oplog worker {}: {}", w.ctx.src_id, part, e);
            *w.ctx.failed.lock().unwrap() = Some(e);
            return;
        }
    }
}

impl Worker {
    /// The place of a collection in `states`. Its connections are looked up once for a chunk, so
    /// what is written for one choice of columns is not sent to a connection with another.
    fn state_of(&self, states: &mut Vec<CollState>, coll: &Arc<str>) -> usize {
        if let Some(i) = states.iter().position(|s| Arc::ptr_eq(&s.coll, coll) || s.coll == *coll) {
            return i;
        }
        let ctx = &self.ctx;
        let routes = self.until_done(coll, || ctx.bridge.routes(&ctx.src_id, &ctx.db, coll).map_err(SourceError::Retry)).expect("only Stop is given back");
        let routes = if ctx.book.is_some() { keyed_by_id(&routes) } else { routes.to_vec() };
        states.push(CollState {
            coll: coll.clone(),
            ids: Vec::new(),
            looked: FxHashMap::default(),
            texts: Vec::new(),
            views: Views::new(routes),
            counts: [0; 3],
            new_shapes: NewShapes::default(),
        });
        states.len() - 1
    }

    /// Repeats what the control plane could not answer. Meanwhile the reader waits and the
    /// checkpoint stays: a failed lookup must never be treated as "no connection".
    fn until_done<T>(&self, coll: &str, mut work: impl FnMut() -> Result<T, SourceError>) -> Result<T, SourceError> {
        let mut attempt = 0u32;
        loop {
            match work() {
                Err(SourceError::Retry(e)) => {
                    attempt += 1;
                    if attempt == 1 || attempt % 20 == 0 {
                        log::error!(
                            "source {}: oplog worker {} cannot prepare the messages of {}.{} ({}); holding events and retrying (attempt {})",
                            self.ctx.src_id, self.part, self.ctx.db, coll, e, attempt
                        );
                    }
                    self.ctx.metrics.record_error(&self.ctx.tenant_id, &self.ctx.src_id, "route_lookup_failed");
                    std::thread::sleep(Duration::from_millis((250 * attempt as u64).min(5_000)));
                }
                done => return done,
            }
        }
    }

    fn process(&mut self, entries: &[Entry]) -> Result<(), SourceError> {
        self.arena.clear();
        let mut states: Vec<CollState> = Vec::new();
        let t_lookup = Instant::now();
        // 1. one batched lookup per collection for all updates in the chunk
        for e in entries {
            let i = self.state_of(&mut states, &e.p.coll);
            if e.p.op == OP_UPDATE {
                states[i].ids.push(e.p.id.to_bson());
            }
        }
        for st in states.iter_mut().filter(|s| !s.ids.is_empty()) {
            self.look_up(st).map_err(SourceError::Unreadable)?;
        }
        if prof::on() {
            prof::add(&prof::WORKER_LOOKUP_NS, t_lookup);
        }

        // 2. events as JSON text, straight into task payloads (order within a collection preserved)
        let t_json = Instant::now();
        for e in entries {
            let i = self.state_of(&mut states, &e.p.coll);
            self.render(e, &mut states[i]).map_err(SourceError::Unreadable)?;
        }
        if prof::on() {
            prof::add(&prof::WORKER_JSON_NS, t_json);
            prof::EVENTS.fetch_add(entries.len() as u64, std::sync::atomic::Ordering::Relaxed);
        }

        // 3. tasks -> Redis (one pipeline per collection)
        let t_redis = Instant::now();
        let last_ts_ms = entries.iter().map(|e| unpack(e.ts).time as i64 * 1000).max().unwrap_or(0);
        let first_ts = entries.first().map_or(0, |e| e.ts);
        let mut tails: HashMap<String, StreamId> = HashMap::new();
        for st in states.iter().filter(|s| s.counts != [0; 3]) {
            self.send(st, first_ts, &mut tails)?;
            let c = st.counts;
            self.ctx.metrics.record_batch(&self.ctx.tenant_id, &self.ctx.src_id, &self.ctx.db, &st.coll, &[("c", c[0]), ("u", c[1]), ("d", c[2])], last_ts_ms);
        }
        if prof::on() {
            prof::add(&prof::WORKER_REDIS_NS, t_redis);
        }
        // handed to Redis (legacy: now durable; end-to-end: durable once the consumer acks `tails`)
        self.ctx.tracker.complete(self.part, tails.into_iter().collect());
        Ok(())
    }

    fn look_up(&mut self, st: &mut CollState) -> Result<(), String> {
        let (ctx, part) = (&self.ctx, self.part);
        let c = self.raw_colls.entry(st.coll.to_string()).or_insert_with(|| self.database.collection::<RawDocumentBuf>(&st.coll)).clone();
        let mark = self.arena.len();
        let mut attempt = 0u32;
        loop {
            let mut ok = false;
            match c.find(doc! {"_id": {"$in": &st.ids}}).selection_criteria(ReadPreference::Primary.into()).run() {
                Ok(mut cur) => {
                    ok = true;
                    loop {
                        match cur.advance() {
                            Ok(true) => {
                                let d = cur.current();
                                if let Some(idv) = d.get("_id").ok().flatten().and_then(IdVal::from_raw) {
                                    if ctx.book.is_some() {
                                        st.new_shapes.observe(self.known.get(&st.coll), d)?;
                                    }
                                    st.looked.insert(idv, st.texts.len());
                                    for choice in st.views.choices() {
                                        let start = self.arena.len();
                                        json::write_chosen(&mut self.arena, d, choice);
                                        st.texts.push((start, self.arena.len()));
                                    }
                                }
                            }
                            Ok(false) => break,
                            Err(e) => {
                                log::warn!("source {}: oplog worker {} lookup cursor error: {}", ctx.src_id, part, e);
                                ok = false;
                                break;
                            }
                        }
                    }
                }
                Err(e) => log::warn!("source {}: oplog worker {} lookup failed: {}", ctx.src_id, part, e),
            }
            if ok {
                return Ok(());
            }
            if ctx.stop.load(Ordering::SeqCst) {
                return Err("the source starts again before its updated documents could be read".to_string());
            }
            // Never skip: blocking here back-pressures the reader and the checkpoint
            // cannot advance past this chunk.
            attempt += 1;
            self.arena.truncate(mark);
            st.looked.clear();
            st.texts.clear();
            std::thread::sleep(Duration::from_millis((200 * attempt as u64).min(5_000)));
        }
    }

    fn render(&self, e: &Entry, st: &mut CollState) -> Result<(), String> {
        let v2 = self.ctx.book.is_some();
        let mut parts = EventParts { op: "DELETE", pk: &IdKey(&e.p.id), before: None, after: None, pos: position(e.ts, e.p.item), ts: unpack(e.ts).time as i64 * 1000 };
        let per_task = self.ctx.events_per_task;
        match e.p.op {
            OP_INSERT => {
                let doc = match e.p.after.as_deref().map(RawDocument::from_bytes) {
                    Some(Ok(d)) => d,
                    _ if v2 => return Err(format!("the inserted document of {}.{} cannot be read", self.ctx.db, st.coll)),
                    _ => return Ok(()),
                };
                if v2 {
                    st.new_shapes.observe(self.known.get(&st.coll), doc)?;
                }
                parts.op = "INSERT";
                st.views.add(per_task, |_, choice, out| write_event(out, v2, &EventParts { after: Some(&Doc(doc, choice)), ..parts }));
            }
            OP_UPDATE => {
                // deleted since: the delete event that follows converges the destination
                let Some(&first) = st.looked.get(&e.p.id) else {
                    return Ok(());
                };
                parts.op = "UPDATE";
                let texts = &st.texts[first..];
                st.views.add(per_task, |view, _, out| {
                    let after = Rendered(&self.arena[texts[view].0..texts[view].1]);
                    write_event(out, v2, &EventParts { after: Some(&after), ..parts });
                });
            }
            _ => st.views.add(per_task, |_, _, out| write_event(out, v2, &parts)),
        }
        st.counts[e.p.op as usize] += 1;
        Ok(())
    }

    fn send(&mut self, st: &CollState, first_ts: u64, tails: &mut HashMap<String, StreamId>) -> Result<(), SourceError> {
        let mut known = self.known.remove(&st.coll).unwrap_or_default();
        let tasks = self.until_done(&st.coll, || self.build(st, first_ts, &mut known))?;
        self.known.insert(st.coll.clone(), known);
        let ctx = self.ctx.clone();
        // No task although there is a connection: an outbox table of which only rows were changed or removed.
        if tasks.is_empty() && st.views.routes.is_empty() {
            log::warn!(
                "source {}: no transform route configured for {}.{}: events dropped (control plane answered 404/empty)",
                ctx.src_id, ctx.db, st.coll
            );
            ctx.metrics.record_error(&ctx.tenant_id, &ctx.src_id, "no_route_events_dropped");
        } else if ctx.e2e || ctx.book.is_some() {
            // Never fall back to SQLite and never drop: MongoDB's oplog keeps everything meanwhile.
            let ids = self.store(&tasks);
            if ctx.e2e {
                for (key, id) in ids {
                    if let Some(sid) = parse_stream_id(&id) {
                        ctx.streams.lock().unwrap().insert(key.clone());
                        let e = tails.entry(key).or_insert((0, 0));
                        *e = sid.max(*e);
                    }
                }
            }
        } else {
            let mut con = self.con.borrow_mut();
            if con.is_none() {
                *con = ctx.redis_client.get_connection().ok();
            }
            match con.as_mut() {
                Some(c) => ctx.bridge.flush_batch(c, &ctx.fallback, tasks),
                None => {
                    log::warn!("source {}: oplog worker {} has no redis connection, queueing {} task(s) in fallback", ctx.src_id, self.part, tasks.len());
                    ctx.bridge.enqueue_fallback_batch(&ctx.fallback, &tasks);
                }
            }
        }
        Ok(())
    }

    fn build(&self, st: &CollState, first_ts: u64, known: &mut KnownShapes) -> Result<Vec<StagedTask>, SourceError> {
        let ctx = &self.ctx;
        let Some(book) = ctx.book.as_ref() else {
            return Ok(st.views.messages().map(|(route, events)| route.rows_tasks(&Stamp::default(), events)).collect::<Result<Vec<_>, _>>()?.concat());
        };
        let safe_pos = ctx.tracker.safe_pos();
        book.cover(known, &st.new_shapes, &ctx.db, &st.coll, &st.views.routes, position(first_ts, 0), safe_pos, |announcements| {
            self.store(announcements);
        })?;
        let stamp = |schema_id| Stamp { schema_id, epoch: book.epoch(), safe_pos, snapshot: false };
        Ok(st.views.messages().map(|(route, events)| route.rows_tasks(&stamp(known.schema_id(&route.connection_id)), events)).collect::<Result<Vec<_>, _>>()?.concat())
    }

    fn store(&self, tasks: &[StagedTask]) -> Vec<(String, String)> {
        let (ctx, part) = (&self.ctx, self.part);
        ctx.bridge.store(&mut self.con.borrow_mut(), &ctx.redis_client, tasks, |attempt, e| {
            if attempt == 1 || attempt % 20 == 0 {
                log::error!("source {}: oplog worker {} redis hand-off failed ({}); retrying (attempt {})", ctx.src_id, part, e, attempt);
            }
            ctx.metrics.record_error(&ctx.tenant_id, &ctx.src_id, "redis_handoff_retry");
        })
    }
}
