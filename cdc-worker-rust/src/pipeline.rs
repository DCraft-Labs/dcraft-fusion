// From decoded rows to Redis, for sources that are read in order by one thread (MySQL,
// PostgreSQL, MongoDB change streams). Format 2 only.
//
// Rows are collected per table and connection and sent in batches. The saved position moves
// only after Redis has stored everything before it, and only to places where the source can
// be read again from: the end of a transaction.
mod book;

pub use book::{TableBook, Target};

use crate::bridge::StagedTask;
use crate::columns::ChosenRow;
use crate::heartbeat::Heartbeat;
use crate::log_watch::LogWatch;
use crate::message::{write_event, Control, EventParts, Pos, Rendered, Stamp, WriteJson};
use crate::position::{SourceError, SourceState};
use crate::route_watch::RouteWatch;
use crate::schema::TableDef;
use crate::sources::Services;
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

pub type Row = Map<String, Value>;

/// How long the connections of a table are used before the control plane is asked again.
const TARGETS_TTL: Duration = Duration::from_secs(60);
const MAX_MESSAGE_BYTES: usize = 4 << 20;
const FLUSH_EVENTS: usize = 5_000;
const FLUSH_BYTES: usize = 16 << 20;

pub fn events_per_message() -> usize {
    std::env::var("BRIDGE_EVENTS_PER_TASK").ok().and_then(|v| v.parse().ok()).unwrap_or(500).max(1)
}

/// A row before and after a change. An insert has no `before`, a delete no `after`.
pub struct Change<'a> {
    pub before: Option<&'a Row>,
    pub after: Option<&'a Row>,
}

/// The key columns of a row, as the `pk` of an event.
pub struct KeyOf<'a>(pub &'a Row, pub &'a [String]);

impl WriteJson for KeyOf<'_> {
    fn write_json(&self, out: &mut Vec<u8>) {
        let key: Row = self.1.iter().map(|k| (k.clone(), self.0.get(k).cloned().unwrap_or(Value::Null))).collect();
        let _ = serde_json::to_writer(out, &key);
    }
}

/// A row as the `after` of an event.
pub struct RowJson<'a>(pub &'a Row);

impl WriteJson for RowJson<'_> {
    fn write_json(&self, out: &mut Vec<u8>) {
        let _ = serde_json::to_writer(out, self.0);
    }
}

struct OpenTable {
    def: Arc<TableDef>,
    targets: Vec<Target>,
    looked_up: Instant,
    /// rendered events per target, joined with commas
    buffers: Vec<Vec<u8>>,
    events: usize,
    counts: [u64; 3], // inserts, updates, deletes since the last flush
    last_ts: i64,
}

/// A place the source can be read again from.
struct Boundary {
    resume: String,
    pos: Pos,
    ts: i64,
}

pub struct Pipeline<'a> {
    sv: &'a Services,
    state: SourceState<'a>,
    tenant_id: &'a str,
    book: Arc<TableBook>,
    con: Option<redis::Connection>,
    tables: HashMap<(String, String), OpenTable>,
    ready: Vec<StagedTask>,
    pending_events: usize,
    pending_bytes: usize,
    boundary: Option<Boundary>,
    /// everything up to here is in Redis; the first load puts it in its messages too
    safe_pos: Arc<Mutex<Pos>>,
    last_ts: i64,
    last_flush: Instant,
    flush_interval: Duration,
    per_message: usize,
    heartbeat: Heartbeat,
    log_watch: LogWatch,
    /// when the server last said that it has nothing more
    up_to_date: Option<i64>,
    /// everything until then is stored
    read_until: i64,
    watch: RouteWatch,
}

impl<'a> Pipeline<'a> {
    /// `safe_pos` starts at the position the source is read from.
    pub fn new(
        sv: &'a Services,
        source_id: &'a str,
        tenant_id: &'a str,
        book: Arc<TableBook>,
        safe_pos: Arc<Mutex<Pos>>,
        tables: Vec<(String, String)>,
        watch: RouteWatch,
    ) -> Self {
        Self {
            sv,
            state: SourceState { checkpoint: &sv.checkpoint, source_id },
            tenant_id,
            book,
            con: None,
            tables: HashMap::new(),
            ready: Vec::new(),
            pending_events: 0,
            pending_bytes: 0,
            boundary: None,
            safe_pos,
            last_ts: 0,
            last_flush: Instant::now(),
            flush_interval: Duration::from_secs_f64(sv.cfg.transform_bridge_flush_interval_s),
            per_message: events_per_message(),
            heartbeat: Heartbeat::new(sv, source_id, tables),
            log_watch: LogWatch::new(&sv.api, source_id),
            up_to_date: None,
            read_until: 0,
            watch,
        }
    }

    /// Adds one row change. Returns how many item numbers it used: a changed key becomes a
    /// DELETE of the old key and an INSERT of the new one, which take two.
    pub fn row(&mut self, def: &Arc<TableDef>, change: Change, pos: Pos, ts: i64) -> Result<u64, SourceError> {
        self.open(def, pos, ts)?;
        let per_message = self.per_message;
        let table = self.tables.get_mut(&(def.schema.clone(), def.table.clone())).expect("the table was just opened");
        table.last_ts = ts;
        self.last_ts = ts;
        if table.targets.is_empty() {
            return Ok(1);
        }
        let (op, row, count) = match (change.before, change.after) {
            (None, Some(row)) => ("INSERT", row, 0),
            (Some(_), Some(row)) => ("UPDATE", row, 1),
            (Some(row), None) => ("DELETE", row, 2),
            (None, None) => return Err(SourceError::Stop(format!("a change of {}.{} holds no row", def.schema, def.table))),
        };
        table.counts[count] += 1;
        let mut all = Vec::new();
        if change.after.is_some() && table.targets.iter().any(|t| t.route.choice.is_none()) {
            RowJson(row).write_json(&mut all);
        }
        let mut items = 1;
        for (target, buffer) in table.targets.iter().zip(&mut table.buffers) {
            let was = buffer.len();
            let (all, chosen) = (Rendered(&all), target.route.choice.as_deref().map(|c| ChosenRow(row, c)));
            let after: &dyn WriteJson = chosen.as_ref().map_or(&all, |c| c);
            let old = change.before.filter(|old| op == "UPDATE" && target.keys.iter().any(|k| old.get(k) != row.get(k)));
            let mut push = |op: &str, key: &Row, after: Option<&dyn WriteJson>, pos: Pos| {
                if !buffer.is_empty() {
                    buffer.push(b',');
                }
                write_event(buffer, true, &EventParts { op, pk: &KeyOf(key, &target.keys), before: None, after, pos, ts });
            };
            match old {
                Some(old) => {
                    push("DELETE", old, None, pos);
                    push("INSERT", row, Some(after), [pos[0], pos[1], pos[2] + 1]);
                    items = 2;
                }
                None => push(op, row, change.after.map(|_| after), pos),
            }
            self.pending_bytes += buffer.len() - was;
        }
        table.events += 1;
        self.pending_events += 1;
        if table.events >= per_message || table.buffers.iter().any(|b| b.len() >= MAX_MESSAGE_BYTES) {
            self.close(&def.schema, &def.table)?;
        }
        if self.pending_events >= FLUSH_EVENTS || self.pending_bytes >= FLUSH_BYTES {
            self.flush()?;
        }
        Ok(items)
    }

    /// The table was emptied at the source.
    pub fn truncate(&mut self, def: &Arc<TableDef>, pos: Pos, ts: i64) -> Result<(), SourceError> {
        self.open(def, pos, ts)?;
        self.close_all()?; // the message says that everything up to `pos` was sent before it
        let table = &self.tables[&(def.schema.clone(), def.table.clone())];
        for t in &table.targets {
            let stamp = Stamp { schema_id: t.schema_id, epoch: self.book.epoch(), safe_pos: pos, snapshot: false };
            self.ready.extend(t.route.control_task(Control::Truncate, &stamp, ts));
        }
        Ok(())
    }

    /// Everything up to `pos` has been given to this pipeline, and `resume` is where the source
    /// continues from.
    pub fn boundary(&mut self, resume: String, pos: Pos, ts: i64) -> Result<(), SourceError> {
        self.boundary = Some(Boundary { resume, pos, ts });
        self.flush_if_due()
    }

    /// Call often, also when nothing arrives. True means that the source has to start again,
    /// because a connection needs a first load.
    pub fn tick(&mut self) -> Result<bool, SourceError> {
        self.flush_if_due()?;
        let safe_pos = *self.safe_pos.lock().unwrap();
        self.log_watch.read_until(self.read_until);
        self.heartbeat.send_if_due(&Stamp { epoch: self.book.epoch(), safe_pos, ..Stamp::default() }, self.last_ts);
        Ok(self.watch.restart_needed(&self.sv.bridge, &self.state))
    }

    fn flush_if_due(&mut self) -> Result<(), SourceError> {
        if self.last_flush.elapsed() < self.flush_interval {
            return Ok(());
        }
        self.flush()
    }

    /// Call when the server says that there is nothing more to read.
    pub fn is_up_to_date(&mut self) {
        self.up_to_date = Some(crate::envelope::now_ms());
    }

    /// Hands everything to Redis, however long that takes, then saves the position.
    pub fn flush(&mut self) -> Result<(), SourceError> {
        self.last_flush = Instant::now();
        self.close_all()?;
        let tasks = std::mem::take(&mut self.ready);
        if !tasks.is_empty() {
            self.book.store(&mut self.con, &tasks);
        }
        self.pending_events = 0;
        self.pending_bytes = 0;
        for ((schema, table), t) in &mut self.tables {
            let [c, u, d] = std::mem::take(&mut t.counts);
            self.sv.metrics.record_batch(self.tenant_id, self.state.source_id, schema, table, &[("c", c), ("u", u), ("d", d)], t.last_ts);
        }
        if let Some(b) = self.boundary.take() {
            self.state.save_position(&b.resume);
            *self.safe_pos.lock().unwrap() = b.pos;
            self.last_ts = self.last_ts.max(b.ts);
            self.read_until = self.read_until.max(b.ts);
            self.sv.metrics.update_checkpoint_age(self.tenant_id, self.state.source_id, crate::envelope::now_ms() as f64 / 1000.0);
        }
        self.read_until = self.read_until.max(self.up_to_date.take().unwrap_or(0));
        Ok(())
    }

    /// Makes sure the table's connections and its schema_id are known and current.
    fn open(&mut self, def: &Arc<TableDef>, pos: Pos, ts: i64) -> Result<(), SourceError> {
        let key = (def.schema.clone(), def.table.clone());
        if let Some(t) = self.tables.get(&key) {
            if t.looked_up.elapsed() < TARGETS_TTL && (Arc::ptr_eq(&t.def, def) || t.def == *def) {
                return Ok(());
            }
            self.close(&def.schema, &def.table)?;
        }
        let safe_pos = *self.safe_pos.lock().unwrap();
        // The announcement of a new schema_id must not overtake rows that are still waiting here.
        let sent_before = std::mem::take(&mut self.ready);
        if !sent_before.is_empty() {
            self.book.store(&mut self.con, &sent_before);
        }
        let targets = self.book.targets(&mut self.con, def, pos, safe_pos, ts)?;
        if targets.is_empty() {
            log::warn!("source {}: no connection copies {}.{}; its changes are not sent", self.state.source_id, def.schema, def.table);
        }
        self.heartbeat.add_table(&def.schema, &def.table);
        let old = self.tables.remove(&key);
        let table = OpenTable {
            def: def.clone(),
            buffers: vec![Vec::new(); targets.len()],
            targets,
            looked_up: Instant::now(),
            events: 0,
            counts: old.as_ref().map_or([0; 3], |t| t.counts),
            last_ts: old.map_or(0, |t| t.last_ts),
        };
        self.tables.insert(key, table);
        Ok(())
    }

    fn close_all(&mut self) -> Result<(), SourceError> {
        let open: Vec<_> = self.tables.iter().filter(|(_, t)| t.events > 0).map(|(k, _)| k.clone()).collect();
        for (schema, table) in open {
            self.close(&schema, &table)?;
        }
        Ok(())
    }

    /// Turns the waiting rows of a table into messages.
    fn close(&mut self, schema: &str, table: &str) -> Result<(), SourceError> {
        let safe_pos = *self.safe_pos.lock().unwrap();
        let Some(t) = self.tables.get_mut(&(schema.to_string(), table.to_string())).filter(|t| t.events > 0) else {
            return Ok(());
        };
        for (target, buffer) in t.targets.iter().zip(&mut t.buffers) {
            let stamp = Stamp { schema_id: target.schema_id, epoch: self.book.epoch(), safe_pos, snapshot: false };
            self.ready.extend(target.route.rows_tasks(&stamp, buffer).map_err(SourceError::Stop)?);
            buffer.clear();
        }
        t.events = 0;
        Ok(())
    }
}
