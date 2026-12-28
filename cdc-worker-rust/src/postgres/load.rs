// The first load: reads whole tables from one shared snapshot, in the order of the primary key.
//
// On the first start the snapshot is the one the replication slot exports, which holds exactly
// the changes before the slot's first position. After a restart that snapshot is gone and a new
// one is taken. That is correct, too: a row that is newer than the recorded position is sent
// with that position, and the change that made it newer follows from the log.
use super::catalog::{describe, Types};
use super::client::{Client, Server};
use super::value::from_text;
use crate::first_load::{Page, TableReader};
use crate::pipeline::Row;
use crate::position::{KeyRange, SourceError};
use postgres_protocol::escape::{escape_identifier, escape_literal};
use serde_json::Value;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const ROWS_PER_QUERY: usize = 50_000;
const ROWS_PER_PAGE: usize = 1_000;
const BYTES_PER_PAGE: usize = 8 << 20;
const BEGIN: &str = "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY";

/// Keeps one snapshot open, so that every table is read as of the same moment.
pub struct Snapshots {
    server: Arc<Server>,
    /// the log is read next to the load, so together they must hold every change
    with_log: bool,
    held: Mutex<Option<Held>>,
}

struct Held {
    client: Client,
    name: String,
}

impl Snapshots {
    pub fn new(server: Arc<Server>, with_log: bool) -> Self {
        Self { server, with_log, held: Mutex::new(None) }
    }

    /// Takes over a snapshot another connection exported, before that connection moves on.
    pub fn take_over(&self, name: &str, stop: &Arc<AtomicBool>) -> Result<(), SourceError> {
        let mut client = self.server.connect(stop)?;
        join(&mut client, name)?;
        *self.held.lock().unwrap() = Some(Held { name: export(&mut client)?, client });
        Ok(())
    }

    /// A connection that sees the shared snapshot.
    fn open(&self, stop: &Arc<AtomicBool>) -> Result<Client, SourceError> {
        let mut held = self.held.lock().unwrap();
        if held.as_mut().is_some_and(|h| h.client.run("keep the snapshot", "SELECT 1").is_err()) {
            *held = None;
        }
        let name = match &*held {
            Some(h) => h.name.clone(),
            None => {
                let mut client = self.server.connect(stop)?;
                if self.with_log {
                    wait_for_older_transactions(&mut client, stop)?;
                }
                client.run("take a snapshot", BEGIN)?;
                let name = export(&mut client)?;
                *held = Some(Held { client, name: name.clone() });
                name
            }
        };
        let mut client = self.server.connect(stop)?;
        join(&mut client, &name)?;
        Ok(client)
    }

    fn forget(&self) {
        *self.held.lock().unwrap() = None;
    }
}

fn join(client: &mut Client, snapshot: &str) -> Result<(), SourceError> {
    client.run("use the snapshot", BEGIN)?;
    client.run("use the snapshot", &format!("SET TRANSACTION SNAPSHOT {}", escape_literal(snapshot)))
}

fn export(client: &mut Client) -> Result<String, SourceError> {
    client.value("share the snapshot", "SELECT pg_catalog.pg_export_snapshot()")
}

/// A transaction that changed a table before it was published is not in the log, and not in a
/// snapshot taken before it ends. So a new snapshot is taken after all of these have ended.
fn wait_for_older_transactions(client: &mut Client, stop: &Arc<AtomicBool>) -> Result<(), SourceError> {
    const WHAT: &str = "wait for older transactions";
    let mut number = |edge: &str| -> Result<u64, SourceError> {
        let sql = format!("SELECT pg_catalog.pg_snapshot_{edge}(pg_catalog.pg_current_snapshot())");
        client.value(WHAT, &sql)?.parse().map_err(|_| SourceError::Retry(format!("{WHAT}: the answer is not a number")))
    };
    let newest = number("xmax")?;
    let mut told = Instant::now();
    while number("xmin")? < newest {
        if stop.load(Ordering::SeqCst) {
            return Err(SourceError::Retry("the source is ending".to_string()));
        }
        if told.elapsed() > Duration::from_secs(60) {
            log::warn!("the first load waits for a transaction that has been open for more than a minute (see pg_stat_activity and pg_prepared_xacts)");
            told = Instant::now();
        }
        std::thread::sleep(Duration::from_millis(500));
    }
    Ok(())
}

/// The conditions for a load of a part of a table. PostgreSQL checks that the values fit the column.
fn limits_of(range: &KeyRange, first_key: Option<&str>) -> Result<Vec<String>, SourceError> {
    let mut out = Vec::new();
    for (value, sign) in [(&range.from, ">="), (&range.to, "<=")] {
        let Some(value) = value else { continue };
        let Some(key) = first_key else {
            return Err(SourceError::Stop("only a table with a key can be loaded in part. Load the whole table again".to_string()));
        };
        let text = value.as_str().map_or_else(|| value.to_string(), str::to_string);
        out.push(format!("{key} {sign} {}", escape_literal(&text)));
    }
    Ok(out)
}

pub struct PgTableReader {
    snapshots: Arc<Snapshots>,
    client: Client,
    types: Types,
    stop: Arc<AtomicBool>,
}

impl PgTableReader {
    pub fn open(snapshots: &Arc<Snapshots>, stop: &Arc<AtomicBool>) -> Result<Self, SourceError> {
        Ok(Self { client: snapshots.open(stop)?, snapshots: snapshots.clone(), types: Types::default(), stop: stop.clone() })
    }
}

impl TableReader for PgTableReader {
    fn read(&mut self, schema: &str, table: &str, range: &KeyRange, after: Option<&str>, on_page: &mut dyn FnMut(Page) -> Result<(), SourceError>) -> Result<(), SourceError> {
        let missing = || SourceError::Stop("the table does not exist".to_string());
        let facts = describe(&mut self.client, schema, table)?.ok_or_else(missing)?;
        let from = facts.from_clause(schema, table);
        self.client.run("lock the table", &format!("LOCK TABLE {from} IN ACCESS SHARE MODE"))?;
        // From here on the table cannot be altered. If it was, or was rewritten, since the
        // snapshot was taken, an old snapshot can find it empty without an error.
        if describe(&mut self.snapshots.server.connect(&self.stop)?, schema, table)?.ok_or_else(missing)? != facts {
            self.snapshots.forget();
            return Err(SourceError::Retry("the table was changed since the snapshot was taken".to_string()));
        }
        let shape = self.types.shape(&mut self.client, schema, table, &facts.columns, facts.keys.clone())?;
        let columns: Vec<String> = facts.columns.iter().map(|(name, ..)| escape_identifier(name)).collect();
        let key_places: Vec<usize> = facts.keys.iter().filter_map(|k| facts.columns.iter().position(|(name, ..)| name == k)).collect();
        if key_places.len() != facts.keys.len() {
            return Err(SourceError::Stop("a generated column is part of the primary key, and the log does not hold generated columns".to_string()));
        }
        let keys = key_places.iter().map(|i| columns[*i].clone()).collect::<Vec<_>>().join(", ");
        let in_range = limits_of(range, key_places.first().map(|i| columns[*i].as_str()))?;
        let mut last: Option<Vec<String>> = match after {
            Some(saved) => Some(serde_json::from_str(saved).ok().filter(|k: &Vec<String>| k.len() == key_places.len()).ok_or_else(|| {
                SourceError::Stop("the saved place in the table does not fit its primary key. Reload this source".to_string())
            })?),
            None => None,
        };
        loop {
            let mut sql = format!("SELECT {} FROM {from}", columns.join(", "));
            let mut limits = in_range.clone();
            if let Some(last) = &last {
                let values: Vec<String> = last.iter().map(|v| escape_literal(v)).collect();
                limits.push(format!("({keys}) > ({})", values.join(", ")));
            }
            if !limits.is_empty() {
                sql.push_str(&format!(" WHERE {}", limits.join(" AND ")));
            }
            if !key_places.is_empty() {
                sql.push_str(&format!(" ORDER BY {keys} LIMIT {ROWS_PER_QUERY}"));
            }
            let (mut rows, mut bytes, mut count) = (Vec::new(), 0, 0);
            let mut hand_over = |rows: &mut Vec<Row>, last: &Option<Vec<String>>| {
                on_page(Page { def: &shape.def, rows: std::mem::take(rows), after: last.as_ref().map(|k| Value::from(k.clone()).to_string()) })
            };
            self.client.each("read the table", &sql, &mut |values| {
                let mut row = Row::with_capacity(values.len());
                for (((name, ..), kind), value) in facts.columns.iter().zip(&shape.kinds).zip(&values) {
                    bytes += value.map_or(4, str::len);
                    let value = value.map_or(Ok(Value::Null), |v| from_text(v, *kind)).map_err(|e| SourceError::Stop(format!("column '{name}': {e}")))?;
                    row.insert(name.clone(), value);
                }
                if !key_places.is_empty() {
                    last = Some(key_places.iter().map(|i| values[*i].unwrap_or_default().to_string()).collect());
                }
                rows.push(row);
                count += 1;
                if rows.len() >= ROWS_PER_PAGE || bytes >= BYTES_PER_PAGE {
                    bytes = 0;
                    hand_over(&mut rows, &last)?;
                }
                Ok(())
            })?;
            if !rows.is_empty() {
                hand_over(&mut rows, &last)?;
            }
            if key_places.is_empty() || count < ROWS_PER_QUERY {
                return Ok(());
            }
        }
    }
}
