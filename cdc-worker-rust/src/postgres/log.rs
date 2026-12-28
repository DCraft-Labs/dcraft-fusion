// Reads the logical replication stream and gives its row changes to the pipeline.
//
// The server keeps its log until this reader confirms a position, and it is confirmed only
// after Redis has stored everything before it. When nothing changes in the copied tables, the
// server still tells how far its log has come; confirming that lets an idle database, or one
// next to a busy one, delete old log.
use super::catalog::{column_ids, primary_key, RawColumn, Shape, Types};
use super::client::{Client, Server};
use super::messages::{decode, millis, Field, LogMessage, Reader, Tuple};
use super::setup::{format_lsn, TableName};
use super::value::from_text;
use crate::control_plane::ControlPlane;
use crate::first_load::FirstLoad;
use crate::message::Pos;
use crate::pipeline::{Change, Pipeline, Row};
use crate::position::{SourceError, SourceState};
use crate::schema::{Column, TableDef};
use serde_json::Value;
use std::collections::{HashMap, HashSet};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const WAIT: Duration = Duration::from_millis(500);
/// How often the position is confirmed when it moved, and when it did not.
const CONFIRM_MOVED: Duration = Duration::from_secs(1);
const CONFIRM_ANYWAY: Duration = Duration::from_secs(10);
/// The server is asked for an answer with every confirmation. It may be busy with a long
/// transaction, so the connection is only given up after a long silence.
const MAX_SILENCE: Duration = Duration::from_secs(600);

struct Transaction {
    commit: u64,
    ts: i64,
    /// position of the current change, and how many rows it has held so far
    change: u64,
    item: u64,
}

pub struct LogReader<'a> {
    source_id: &'a str,
    api: &'a ControlPlane,
    state: SourceState<'a>,
    server: &'a Server,
    pipeline: Pipeline<'a>,
    /// everything before this is in Redis
    stored: Arc<Mutex<Pos>>,
    assigned: HashSet<TableName>,
    /// by table id; None for tables that are not copied
    tables: HashMap<u32, Option<Arc<Shape>>>,
    types: Types,
    /// for questions about tables, opened when needed
    catalog: Option<Client>,
    transaction: Option<Transaction>,
    /// the last place given to the pipeline as a place to continue from
    boundary: u64,
    stop: Arc<AtomicBool>,
}

fn unreadable(at: u64, e: impl std::fmt::Display) -> SourceError {
    SourceError::Unreadable(format!("the log entry at {} cannot be read: {e}", format_lsn(at)))
}

impl<'a> LogReader<'a> {
    #[allow(clippy::too_many_arguments)]
    pub fn new(
        source_id: &'a str,
        api: &'a ControlPlane,
        state: SourceState<'a>,
        server: &'a Server,
        pipeline: Pipeline<'a>,
        stored: Arc<Mutex<Pos>>,
        assigned: HashSet<TableName>,
        start: u64,
        stop: Arc<AtomicBool>,
    ) -> Self {
        Self {
            source_id,
            api,
            state,
            server,
            pipeline,
            stored,
            assigned,
            tables: HashMap::new(),
            types: Types::default(),
            catalog: None,
            transaction: None,
            boundary: start,
            stop,
        }
    }

    /// Reads until `stop` is set, or until the source has to start again (both end with Ok).
    pub fn run(&mut self, mut stream: Client, load: Option<&FirstLoad>) -> Result<(), SourceError> {
        let result = self.read(&mut stream, load);
        // Also after an error: what was read before an unreadable entry still has to arrive.
        self.pipeline.flush()?;
        result?;
        let stored = self.stored.lock().unwrap()[0];
        confirm(&mut stream, stored, false)
    }

    fn read(&mut self, stream: &mut Client, load: Option<&FirstLoad>) -> Result<(), SourceError> {
        let (mut confirmed, mut confirmed_at, mut heard) = (0, Instant::now(), Instant::now());
        while !self.stop.load(Ordering::SeqCst) {
            load.map_or(Ok(()), FirstLoad::check)?;
            if self.pipeline.tick()? {
                log::info!("source {}: a connection needs a first load, starting again", self.source_id);
                break;
            }
            let mut answer_now = false;
            match stream.copy_data(WAIT)? {
                Some(data) => {
                    heard = Instant::now();
                    answer_now = self.entry(&data)?;
                }
                None if heard.elapsed() > MAX_SILENCE => return Err(SourceError::Retry("the server has been silent for too long".to_string())),
                None => {}
            }
            let stored = self.stored.lock().unwrap()[0];
            let since = confirmed_at.elapsed();
            if answer_now || since >= CONFIRM_ANYWAY || (stored > confirmed && since >= CONFIRM_MOVED) {
                confirm(stream, stored, since >= CONFIRM_ANYWAY)?;
                (confirmed, confirmed_at) = (stored, Instant::now());
            }
        }
        Ok(())
    }

    /// One piece of the stream. Returns whether the server wants an answer at once.
    fn entry(&mut self, data: &[u8]) -> Result<bool, SourceError> {
        let mut r = Reader(data);
        let damaged = |e: String| SourceError::Unreadable(format!("the log stream cannot be read: {e}"));
        match r.byte().map_err(damaged)? {
            b'w' => {
                let at = r.u64().map_err(damaged)?;
                r.u64().and_then(|_| r.u64()).map_err(damaged)?; // end of the log, server clock
                self.change(at, r.0)?;
                Ok(false)
            }
            b'k' => {
                let (end, clock) = (r.u64().map_err(damaged)?, r.u64().map_err(damaged)?);
                let answer = r.byte().map_err(damaged)? == 1;
                // Every transaction that ended before this position was already sent.
                if self.transaction.is_none() && end > self.boundary {
                    self.end_at(end, millis(clock as i64))?;
                }
                Ok(answer)
            }
            other => Err(damaged(format!("a message has the unknown type '{}'", other.escape_ascii()))),
        }
    }

    fn end_at(&mut self, end: u64, ts: i64) -> Result<(), SourceError> {
        self.boundary = end;
        self.pipeline.boundary(format_lsn(end), [end, 0, 0], ts)
    }

    fn change(&mut self, at: u64, data: &[u8]) -> Result<(), SourceError> {
        match decode(data).map_err(|e| unreadable(at, e))? {
            LogMessage::Begin { commit, ts } => {
                self.transaction = Some(Transaction { commit, ts, change: 0, item: 0 });
                Ok(())
            }
            LogMessage::Commit { end, ts } => {
                self.transaction = None;
                self.end_at(end, ts)
            }
            LogMessage::Relation { id, schema, table, columns } => self.describe(id, schema, table, &columns),
            LogMessage::Insert { table, new } => {
                let Some(shape) = self.shape(table, at)? else { return Ok(()) };
                let new = to_row(&shape, &new, None).map_err(|e| unreadable(at, e))?;
                self.row(&shape, Change { before: None, after: Some(&new) }, at)
            }
            LogMessage::Update { table, old, new } => {
                let Some(shape) = self.shape(table, at)? else { return Ok(()) };
                let old = to_row(&shape, &whole(&shape, old, at)?, None).map_err(|e| unreadable(at, e))?;
                let new = to_row(&shape, &new, Some(&old)).map_err(|e| unreadable(at, e))?;
                self.row(&shape, Change { before: Some(&old), after: Some(&new) }, at)
            }
            LogMessage::Delete { table, old } => {
                let Some(shape) = self.shape(table, at)? else { return Ok(()) };
                let old = to_row(&shape, &whole(&shape, old, at)?, None).map_err(|e| unreadable(at, e))?;
                self.row(&shape, Change { before: Some(&old), after: None }, at)
            }
            LogMessage::Truncate { tables } => {
                for table in tables {
                    if let Some(shape) = self.shape(table, at)? {
                        let (pos, ts) = self.place(at)?;
                        self.pipeline.truncate(&shape.def, pos, ts)?;
                        self.used(1);
                    }
                }
                Ok(())
            }
            LogMessage::Other => Ok(()),
        }
    }

    /// The position of the next row of the change at `at`, and its time.
    fn place(&mut self, at: u64) -> Result<(Pos, i64), SourceError> {
        let t = self.transaction.as_mut().ok_or_else(|| unreadable(at, "it is not part of a transaction"))?;
        if at > t.change {
            (t.change, t.item) = (at, 0);
        }
        Ok(([t.commit, t.change, t.item], t.ts))
    }

    fn used(&mut self, items: u64) {
        if let Some(t) = &mut self.transaction {
            t.item += items;
        }
    }

    fn row(&mut self, shape: &Shape, change: Change, at: u64) -> Result<(), SourceError> {
        let (pos, ts) = self.place(at)?;
        let items = self.pipeline.row(&shape.def, change, pos, ts)?;
        self.used(items);
        Ok(())
    }

    fn shape(&self, table: u32, at: u64) -> Result<Option<Arc<Shape>>, SourceError> {
        self.tables.get(&table).cloned().ok_or_else(|| unreadable(at, "it changes a table that was not described before"))
    }

    /// The server describes a table before its first change, and again after it was altered.
    fn describe(&mut self, id: u32, schema: String, table: String, columns: &[RawColumn]) -> Result<(), SourceError> {
        if !self.assigned.contains(&(schema.clone(), table.clone())) {
            self.tables.insert(id, None);
            return Ok(());
        }
        let shape = match self.look_up(id, &schema, &table, columns) {
            // The connection may have been closed since the last question.
            Err(SourceError::Retry(_)) => {
                self.catalog = None;
                self.look_up(id, &schema, &table, columns)?
            }
            r => r?,
        };
        let before = self.tables.get(&id).cloned().flatten();
        let is_new = before.as_ref().is_none_or(|old| old.def != shape.def);
        if let Some(old) = before.filter(|_| is_new) {
            self.report_change(&shape, columns, breaks_readers(&old.def, &shape.def));
        }
        if is_new {
            // Without them a renamed column looks like a removed one and a new one, nothing worse.
            let ids = self.catalog.as_mut().map(|c| column_ids(c, &[(shape.def.schema.clone(), shape.def.table.clone())]));
            if let Some(Ok(ids)) = ids {
                self.api.report_columns(self.source_id, ids);
            }
        }
        self.tables.insert(id, Some(Arc::new(shape)));
        Ok(())
    }

    fn look_up(&mut self, id: u32, schema: &str, table: &str, columns: &[RawColumn]) -> Result<Shape, SourceError> {
        let mut catalog = match self.catalog.take() {
            Some(c) => c,
            None => self.server.connect(&self.stop)?,
        };
        let has = |keys: &[String]| keys.iter().all(|k| columns.iter().any(|(name, ..)| name == k));
        // The log does not say which columns are the primary key. The catalog knows the key as
        // it is now; if its names do not fit this entry, the key was renamed afterwards.
        let now = primary_key(&mut catalog, id)?;
        let saved: Option<Vec<String>> = self.state.layout(schema, table).and_then(|s| serde_json::from_str(&s).ok());
        let keys = if (!now.is_empty() || saved.is_none()) && has(&now) {
            if saved.as_ref() != Some(&now) {
                self.state.save_layout(schema, table, &serde_json::json!(now).to_string());
            }
            now
        } else {
            saved.filter(|k| has(k)).ok_or_else(|| {
                SourceError::Unreadable(format!("the primary key of {schema}.{table} was changed, and its older changes in the log cannot be assigned to a key. Reload this source"))
            })?
        };
        let shape = self.types.shape(&mut catalog, schema, table, columns, keys)?;
        self.catalog = Some(catalog);
        Ok(shape)
    }

    /// Lets the control plane show the change to the people who run this source.
    fn report_change(&self, shape: &Shape, columns: &[RawColumn], breaking: bool) {
        let names: Vec<&str> = columns.iter().map(|(name, ..)| name.as_str()).collect();
        log::warn!("source {}: the columns of {}.{} changed", self.source_id, shape.def.schema, shape.def.table);
        let body = serde_json::json!({
            "source_id": self.source_id,
            "schema_name": shape.def.schema,
            "table_name": shape.def.table,
            // The log holds the result of the statement, not the statement.
            "ddl_query": format!("-- the table now has the columns: {}", names.join(", ")),
            "change_type": "ddl_detected",
            "breaking": breaking,
        });
        self.api.post_best_effort("/report-ddl-change", &body);
    }
}

/// Whether a column went away or has another type, or the key is another one.
fn breaks_readers(old: &TableDef, new: &TableDef) -> bool {
    let kept = |c: &Column| new.columns.iter().any(|n| (&n.name, n.kind, n.precision, n.scale) == (&c.name, c.kind, c.precision, c.scale));
    old.keys != new.keys || !old.columns.iter().all(kept)
}

fn whole<'a>(shape: &Shape, old: Option<Tuple<'a>>, at: u64) -> Result<Tuple<'a>, SourceError> {
    old.ok_or_else(|| {
        SourceError::Unreadable(format!(
            "the change of {}.{} at {} does not hold the complete old row. Run ALTER TABLE ... REPLICA IDENTITY FULL again, then reload this source",
            shape.def.schema,
            shape.def.table,
            format_lsn(at)
        ))
    })
}

/// `old` fills in large values that an update did not touch.
fn to_row(shape: &Shape, tuple: &Tuple, old: Option<&Row>) -> Result<Row, String> {
    if tuple.len() != shape.kinds.len() {
        return Err(format!("the row holds {} of {} columns", tuple.len(), shape.kinds.len()));
    }
    let mut row = Row::with_capacity(tuple.len());
    for ((field, kind), column) in tuple.iter().zip(&shape.kinds).zip(&shape.def.columns) {
        let value = match field {
            Field::Null => Value::Null,
            Field::Text(text) => from_text(text, *kind).map_err(|e| format!("column '{}': {e}", column.name))?,
            Field::Unchanged => old.and_then(|o| o.get(&column.name)).cloned().ok_or_else(|| format!("column '{}' has a value that the log leaves out", column.name))?,
        };
        row.insert(column.name.clone(), value);
    }
    Ok(row)
}

/// Tells the server that everything before `stored` is safe, so it may delete that log.
fn confirm(stream: &mut Client, stored: u64, answer: bool) -> Result<(), SourceError> {
    let clock = (crate::envelope::now_ms() - millis(0)) * 1000;
    let mut status = Vec::with_capacity(34);
    status.push(b'r');
    for _ in ["written", "flushed", "applied"] {
        status.extend_from_slice(&stored.to_be_bytes());
    }
    status.extend_from_slice(&clock.to_be_bytes());
    status.push(answer as u8);
    stream.send_copy_data(&status)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::schema::ColumnType;

    fn table(columns: &[(&str, ColumnType)], key: &str) -> TableDef {
        let columns = columns.iter().map(|(name, kind)| Column::new(name, *kind, true)).collect();
        TableDef { schema: "app".to_string(), table: "people".to_string(), columns, keys: vec![key.to_string()] }
    }

    #[test]
    fn knows_which_changes_break_readers() {
        use ColumnType::{Int, Long, String};
        let old = table(&[("id", Int), ("mail", String)], "id");
        assert!(!breaks_readers(&old, &table(&[("id", Int), ("mail", String), ("phone", String)], "id")));
        assert!(breaks_readers(&old, &table(&[("id", Int)], "id")));
        assert!(breaks_readers(&old, &table(&[("id", Int), ("email", String)], "id")));
        assert!(breaks_readers(&old, &table(&[("id", Long), ("mail", String)], "id")));
        assert!(breaks_readers(&old, &table(&[("id", Int), ("mail", String)], "mail")));
    }
}
