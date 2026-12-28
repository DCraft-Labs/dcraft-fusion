// The way from a source reader into Redis. Resolves (source, schema, table) to its connections
// through the control plane (cached), builds one task per connection and adds it to
// the stream that the consumer of that connection reads (see Lanes in stream.rs).
//
// Messages are built in message.rs. This file only knows where they go.
mod outbox;
mod route;
mod stream;
#[cfg(test)]
mod outbox_tests;
#[cfg(test)]
mod tests;

pub(crate) use route::{Route, StagedTask};
pub(crate) use stream::{active_set_of, group_of, trim_acked, wait_for_length};

use crate::checkpoint::LocalCheckpointManager;
use crate::control_plane::{path_part, ControlPlane};
use crate::envelope::CDCEvent;
use crate::fallback::FallbackQueue;
use crate::message::{format2, write_event, EventParts, Stamp, WriteJson};
use crate::position::SourceState;
use crate::schema::SchemaRegistry;
use outbox::{Outbox, OutboxState};
use redis::Commands;
use route::TransformRoute;
use std::collections::{HashMap, HashSet};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use std::time::{Duration, Instant};
use stream::{stream_max_backlog, stream_max_redis_mem_pct, wait_for_backlog_room};

/// How often each (connection, "schema.table") of a source has lost its route.
pub(crate) type TimesGone = HashMap<(String, String), u64>;

const ROUTE_CACHE_TTL: Duration = Duration::from_secs(60);

pub(crate) type Routes = Arc<Vec<Route>>;
type TableKey = (String, String, String); // source, schema, table

pub struct TransformBridge {
    api: ControlPlane,
    route_cache: Mutex<HashMap<TableKey, (Instant, Routes)>>,
    active_marked: Mutex<HashMap<String, Instant>>,
    checkpoint: Option<Arc<LocalCheckpointManager>>,
    /// (source, connection, "schema.table") that lost its route, until a RouteWatch has seen it
    gone: Mutex<HashSet<(String, String, String)>>,
    /// how often each of them lost its route, for loads that run beside the reader
    times_gone: Mutex<HashMap<(String, String, String), u64>>,
    pending: Mutex<Vec<StagedTask>>,
    // A live binlog is mostly one table's events back to back, so the last answer is kept
    // outside the map: no hashing and no key strings per event.
    last: Mutex<Option<(TableKey, Instant, Routes)>>,
    /// column lists of the event tables of outboxes
    registry: Arc<SchemaRegistry>,
    outboxes: Mutex<HashMap<(String, TableKey, String), Arc<Mutex<OutboxState>>>>,
    /// false while no table of this worker is read as events: then nothing below is looked at
    any_events: AtomicBool,
    as_events: RwLock<HashSet<TableKey>>,
}

impl TransformBridge {
    pub fn new(api: ControlPlane, checkpoint: Option<Arc<LocalCheckpointManager>>) -> Self {
        Self {
            registry: Arc::new(SchemaRegistry::new(api.clone())),
            outboxes: Mutex::new(HashMap::new()),
            any_events: AtomicBool::new(false),
            as_events: RwLock::default(),
            api,
            route_cache: Mutex::new(HashMap::new()),
            active_marked: Mutex::new(HashMap::new()),
            checkpoint,
            gone: Mutex::new(HashSet::new()),
            times_gone: Mutex::new(HashMap::new()),
            pending: Mutex::new(Vec::new()),
            last: Mutex::new(None),
        }
    }

    /// The connections that want this table. Empty means "none configured". A lookup that
    /// failed is an error and is not cached: the caller must hold its events and ask again.
    pub(crate) fn routes(&self, source_id: &str, schema: &str, table: &str) -> Result<Routes, String> {
        let now = Instant::now();
        if let Some(((s, sc, t), expires, routes)) = self.last.lock().unwrap().as_ref() {
            if s == source_id && sc == schema && t == table && *expires > now {
                return Ok(routes.clone());
            }
        }
        let key = (source_id.to_string(), schema.to_string(), table.to_string());
        let cached = self.route_cache.lock().unwrap().get(&key).filter(|(expires, _)| *expires > now).cloned();
        let (expires, routes) = match cached {
            Some(c) => c,
            None => {
                let fetched = self.fetch_routes(source_id, schema, table)?;
                let entry = (now + ROUTE_CACHE_TTL, Arc::new(fetched.iter().map(|r| self.route(r, &key)).collect::<Result<Vec<_>, _>>()?));
                self.note_gone(&key, &entry.1);
                self.route_cache.lock().unwrap().insert(key.clone(), entry.clone());
                entry
            }
        };
        *self.last.lock().unwrap() = Some((key, expires, routes.clone()));
        Ok(routes)
    }

    fn route(&self, found: &TransformRoute, key: &TableKey) -> Result<Route, String> {
        let (source_id, schema, table) = key;
        let mut route = Route::new(found, schema, table)?;
        if let Some(settings) = &found.outbox {
            if !found.transform_steps.is_empty() || route.choice.is_some() {
                return Err(format!("{schema}.{table} is read as events, which takes no transform steps and no choice of columns. Remove them from connection {}", found.connection_id));
            }
            let state_key = (found.connection_id.clone(), (source_id.clone(), schema.clone(), table.clone()), settings.version.clone());
            route.outbox = Some(Arc::new(Outbox {
                settings: settings.clone(),
                connection_id: found.connection_id.clone(),
                source_schema: schema.clone(),
                source_table: table.clone(),
                dest_schema: found.dest_schema.clone(),
                dest_table: found.dest_table.clone(),
                api: self.api.clone(),
                registry: self.registry.clone(),
                state: self.outboxes.lock().unwrap().entry(state_key).or_default().clone(),
            }));
            self.as_events.write().unwrap().insert(key.clone());
            self.any_events.store(true, Ordering::Release);
        }
        Ok(route)
    }

    pub(crate) fn read_as_events(&self, source_id: &str, schema: &str, table: &str) -> bool {
        self.any_events.load(Ordering::Acquire) && self.as_events.read().unwrap().contains(&(source_id.to_string(), schema.to_string(), table.to_string()))
    }

    /// Asks the control plane again before the next message of this source. A source that starts
    /// may do so because a connection's choice of columns changed.
    pub(crate) fn refresh(&self, source_id: &str) {
        let now = Instant::now();
        self.route_cache.lock().unwrap().iter_mut().filter(|((s, ..), _)| s == source_id).for_each(|(_, (expires, _))| *expires = now);
        *self.last.lock().unwrap() = None;
    }

    /// From here on a connection that has no route any more (it was paused, say) misses changes.
    /// Its load is forgotten before the first of them is dropped: it can be back a second later,
    /// and nothing else would tell that something is missing.
    fn note_gone(&self, key: &TableKey, routes: &Routes) {
        let before = self.route_cache.lock().unwrap().get(key).map(|(_, r)| r.clone());
        let Some(before) = before else { return };
        let (source_id, table) = (&key.0, format!("{}.{}", key.1, key.2));
        for old in before.iter().filter(|old| !routes.iter().any(|r| r.connection_id == old.connection_id)) {
            // Counted before it is forgotten: a load that marks itself as done looks at the count afterwards.
            *self.times_gone.lock().unwrap().entry((source_id.clone(), old.connection_id.clone(), table.clone())).or_default() += 1;
            if let Some(checkpoint) = &self.checkpoint {
                SourceState { checkpoint, source_id }.forget_load(&old.connection_id, &table);
            }
            log::warn!("source {source_id}: {table} of connection {} has no route any more; it is loaded again if it returns", old.connection_id);
            self.gone.lock().unwrap().insert((source_id.clone(), old.connection_id.clone(), table.clone()));
        }
    }

    /// How often each (connection, "schema.table") of a source has lost its route so far.
    pub(crate) fn times_gone(&self, source_id: &str) -> TimesGone {
        let gone = self.times_gone.lock().unwrap();
        gone.iter().filter(|((s, ..), _)| s == source_id).map(|((_, c, t), n)| ((c.clone(), t.clone()), *n)).collect()
    }

    /// Whether the connection was paused since `before` was taken, also when it is back.
    pub(crate) fn lost_since(&self, before: &TimesGone, source_id: &str, connection: &str, table: &str) -> bool {
        let copy = (connection.to_string(), table.to_string());
        self.times_gone(source_id).get(&copy) != before.get(&copy)
    }

    /// The (connection, "schema.table") of a source that lost their route since the last call.
    pub(crate) fn take_gone(&self, source_id: &str) -> HashSet<(String, String)> {
        let mut gone = self.gone.lock().unwrap();
        let mine = gone.iter().filter(|(s, ..)| s == source_id).map(|(_, c, t)| (c.clone(), t.clone())).collect();
        gone.retain(|(s, ..)| s != source_id);
        mine
    }

    fn fetch_routes(&self, source_id: &str, schema: &str, table: &str) -> Result<Vec<TransformRoute>, String> {
        // A table can be called ../<other source>/public/orders. Such a name goes beside the path, not into it.
        let odd = [schema, table].iter().any(|name| name.contains('/') || matches!(*name, "." | ".."));
        let (in_schema, in_table) = if odd { ("_".to_string(), "_".to_string()) } else { (path_part(schema), path_part(table)) };
        let path = format!("/workers/{}/transform-route/{}/{in_schema}/{in_table}", path_part(self.api.worker_id()), path_part(source_id));
        // Format 2 messages carry no settings, so this worker does not need to see passwords. It also
        // leaves columns out; a worker that does not say so gets no route for such a table.
        let mut query = if format2() { vec![("include_settings", "false"), ("leaves_columns_out", "true"), ("routes_events", "true")] } else { vec![] };
        if odd {
            query.extend([("schema", schema), ("table", table)]);
        }
        Ok(self.api.get(&path, &query)?.unwrap_or_default())
    }

    /// Every connection stream this bridge has routed to, for the periodic trim.
    pub fn known_stream_keys(&self) -> Vec<String> {
        let cache = self.route_cache.lock().unwrap();
        let keys: HashSet<&str> = cache.values().flat_map(|(_, routes)| routes.iter().map(|r| r.stream_key.as_str())).collect();
        keys.into_iter().map(str::to_string).collect()
    }

    /// Format 1: stages one task per connection for one event. Returns how many were staged.
    /// While the control plane cannot be reached the event is held, not dropped.
    pub fn publish_event(&self, event: &CDCEvent) -> usize {
        let mut attempt = 0u64;
        let routes = loop {
            match self.routes(&event.source_id, &event.schema_name, &event.table_name) {
                Ok(r) => break r,
                Err(e) => {
                    attempt += 1;
                    if attempt == 1 || attempt % 20 == 0 {
                        log::error!("source {}: cannot look up the route of {}.{} ({e}); holding events (attempt {attempt})", event.source_id, event.schema_name, event.table_name);
                    }
                    std::thread::sleep(Duration::from_millis((250 * attempt).min(5_000)));
                }
            }
        };
        if routes.is_empty() {
            return 0;
        }
        let parts = EventParts {
            op: event.op_upper(),
            pk: &event.pk_values,
            before: event.before.as_ref().map(|v| v as &dyn WriteJson),
            after: event.after.as_ref().map(|v| v as &dyn WriteJson),
            pos: [0; 3],
            ts: event.ts_ms,
        };
        let mut rendered = Vec::with_capacity(512);
        write_event(&mut rendered, false, &parts);
        let mut pending = self.pending.lock().unwrap();
        for route in routes.iter() {
            match route.rows_task(&Stamp::default(), &rendered) {
                Ok(task) => pending.push(task),
                Err(e) => log::error!("source {}: {e}", event.source_id),
            }
        }
        routes.len()
    }

    pub fn pending_count(&self) -> usize {
        self.pending.lock().unwrap().len()
    }

    /// Sends every staged task in one round trip. The caller moves its checkpoint only after this returns.
    pub fn flush(&self, con: &mut redis::Connection, fallback: &FallbackQueue) {
        let batch: Vec<StagedTask> = std::mem::take(&mut *self.pending.lock().unwrap());
        self.flush_batch(con, fallback, batch);
    }

    /// Tasks for events of one table that the caller already rendered. Each entry of `groups`
    /// becomes one task per connection and holds events joined with commas.
    pub(crate) fn build_tasks(
        &self,
        source_id: &str,
        schema: &str,
        table: &str,
        groups: &[Vec<u8>],
        stamp: impl Fn(&Route) -> Stamp,
    ) -> Result<Vec<StagedTask>, String> {
        let routes = self.routes(source_id, schema, table)?;
        let mut out = Vec::with_capacity(groups.len() * routes.len());
        for g in groups {
            for route in routes.iter() {
                out.push(route.rows_task(&stamp(route), g)?);
            }
        }
        Ok(out)
    }

    /// (stream key, connection id) of every connection of a table.
    pub(crate) fn route_streams(&self, source_id: &str, schema: &str, table: &str) -> Result<Vec<(String, String)>, String> {
        Ok(self.routes(source_id, schema, table)?.iter().map(|r| (r.stream_key.clone(), r.connection_id.clone())).collect())
    }

    /// Format 1 only: keeps tasks in SQLite while Redis is unreachable.
    pub(crate) fn enqueue_fallback_batch(&self, fallback: &FallbackQueue, batch: &[StagedTask]) {
        for item in batch {
            fallback.enqueue_bridge_task(&item.stream_key, &item.task_json);
        }
    }

    /// Adds the tasks and returns (stream key, stream id) for each. Any failure is an error, so
    /// the caller retries and nothing is dropped or parked elsewhere. Creates the consumer group
    /// first, so unread tasks are visible before the first consumer starts.
    pub(crate) fn flush_batch_strict(&self, con: &mut redis::Connection, batch: &[StagedTask]) -> Result<Vec<(String, String)>, String> {
        if batch.is_empty() {
            return Ok(Vec::new());
        }
        let mut seen: HashSet<&str> = HashSet::new();
        for item in batch {
            if seen.insert(item.stream_key.as_str()) {
                let r: redis::RedisResult<String> = redis::cmd("XGROUP").arg("CREATE").arg(&item.stream_key).arg(group_of(&item.stream_key)).arg("0").arg("MKSTREAM").query(con);
                if let Err(e) = r {
                    if !e.to_string().contains("BUSYGROUP") {
                        return Err(format!("xgroup create {}: {}", item.stream_key, e));
                    }
                }
                wait_for_backlog_room(con, &item.stream_key, stream_max_backlog(), stream_max_redis_mem_pct())?;
            }
        }
        self.add(con, batch)
    }

    /// Adds the tasks without waiting for room. Only for messages that are small and rare.
    pub(crate) fn add(&self, con: &mut redis::Connection, batch: &[StagedTask]) -> Result<Vec<(String, String)>, String> {
        if batch.is_empty() {
            return Ok(Vec::new());
        }
        let vals: Vec<redis::Value> = xadd_pipeline(batch).query(con).map_err(|e| format!("xadd pipeline: {e}"))?;
        let mut out = Vec::with_capacity(batch.len());
        for (item, v) in batch.iter().zip(vals) {
            match v {
                redis::Value::BulkString(b) => out.push((item.stream_key.clone(), String::from_utf8_lossy(&b).to_string())),
                redis::Value::SimpleString(s) => out.push((item.stream_key.clone(), s)),
                other => return Err(format!("unexpected XADD reply: {:?}", other)),
            }
        }
        for item in batch {
            self.mark_active(con, item);
        }
        Ok(out)
    }

    /// Repeats `flush_batch_strict` until Redis has stored the tasks. While it waits the caller
    /// reads nothing more, so the source keeps the changes. `failed` hears of every failure.
    pub(crate) fn store(
        &self,
        con: &mut Option<redis::Connection>,
        client: &redis::Client,
        tasks: &[StagedTask],
        mut failed: impl FnMut(u32, &str),
    ) -> Vec<(String, String)> {
        let mut attempt = 0u32;
        loop {
            if con.is_none() {
                match client.get_connection() {
                    Ok(c) => *con = Some(c),
                    Err(e) => {
                        attempt += 1;
                        failed(attempt, &e.to_string());
                        std::thread::sleep(Duration::from_millis((100 * attempt as u64).min(3_000)));
                        continue;
                    }
                }
            }
            let r = con.as_mut().map_or_else(|| Err("no redis connection".to_string()), |c| self.flush_batch_strict(c, tasks));
            match r {
                Ok(ids) => return ids,
                Err(e) => {
                    *con = None;
                    attempt += 1;
                    failed(attempt, &e);
                    std::thread::sleep(Duration::from_millis((100 * attempt as u64).min(3_000)));
                }
            }
        }
    }

    pub(crate) fn flush_batch(&self, con: &mut redis::Connection, fallback: &FallbackQueue, batch: Vec<StagedTask>) {
        if batch.is_empty() {
            return;
        }
        let results: redis::RedisResult<Vec<redis::Value>> = xadd_pipeline(&batch).query(con);
        match results {
            Ok(vals) => {
                for (item, val) in batch.iter().zip(vals.iter()) {
                    if matches!(val, redis::Value::Nil) {
                        fallback.enqueue_bridge_task(&item.stream_key, &item.task_json);
                    } else {
                        self.mark_active(con, item);
                    }
                }
            }
            Err(e) => {
                log::warn!("transform bridge: pipeline execute failed for {} task(s), falling back individually: {}", batch.len(), e);
                self.enqueue_fallback_batch(fallback, &batch);
            }
        }
    }

    /// Tells the consumers that this connection has work, at most once per cache lifetime.
    fn mark_active(&self, con: &mut redis::Connection, task: &StagedTask) {
        let now = Instant::now();
        let mut marked = self.active_marked.lock().unwrap();
        if marked.get(&task.connection_id).is_none_or(|due| *due <= now) {
            let _: redis::RedisResult<i64> = con.sadd(active_set_of(&task.stream_key), &task.connection_id);
            marked.insert(task.connection_id.clone(), now + ROUTE_CACHE_TTL);
        }
    }
}

/// No MAXLEN: trimming by count drops entries nobody has read yet (see stream.rs).
fn xadd_pipeline(batch: &[StagedTask]) -> redis::Pipeline {
    let mut pipe = redis::pipe();
    for item in batch {
        pipe.cmd("XADD").arg(&item.stream_key).arg("*").arg("task").arg(&item.task_json);
    }
    pipe
}
