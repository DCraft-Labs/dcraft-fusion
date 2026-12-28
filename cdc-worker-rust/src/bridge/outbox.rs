// An outbox table read as events: every inserted row goes to the destination table that its routing
// column names, with the fields of its payload as columns. Updates, deletes and truncates are not
// sent, so the application may mark or remove rows as it likes. Rows keep their order in each table.
use super::route::StagedTask;
use crate::control_plane::ControlPlane;
use crate::message::{Envelope, EnvelopeFields, Pos, Stamp};
use crate::position::SourceError;
use crate::schema::{Column, ColumnType, SchemaRegistry};
use serde::Deserialize;
use serde_json::value::RawValue;
use std::collections::{BTreeMap, HashMap};
use std::sync::{Arc, Mutex};
use std::time::Duration;

/// As the control plane sends it with a route.
#[derive(Clone, Debug, Deserialize)]
pub struct OutboxSettings {
    pub route_column: String,
    pub payload_column: String,
    /// changes when somebody saves the settings again
    #[serde(default)]
    pub version: String,
}

/// What was learned about one outbox table of one connection. It outlives the cached routes.
#[derive(Default)]
pub(crate) struct OutboxState {
    /// routing value -> destination table
    tables: HashMap<String, String>,
    /// no further tables are made, so unknown values are not asked about
    full: bool,
    /// destination table -> its columns so far
    routed: HashMap<String, Vec<Column>>,
    /// schema_id of the outbox table -> its columns
    sources: HashMap<i64, Arc<Vec<Column>>>,
}

pub(crate) struct Outbox {
    pub settings: OutboxSettings,
    pub connection_id: String,
    pub source_schema: String,
    pub source_table: String,
    pub dest_schema: String,
    /// where rows go that have no table of their own
    pub dest_table: String,
    pub api: ControlPlane,
    pub registry: Arc<SchemaRegistry>,
    pub state: Arc<Mutex<OutboxState>>,
}

type Fields = BTreeMap<String, Box<RawValue>>;

#[derive(Deserialize)]
struct Event {
    op: String,
    pk: Box<RawValue>,
    pos: Box<RawValue>,
    ts: i64,
    #[serde(default)]
    after: Option<Fields>,
}

#[derive(Deserialize)]
struct Answer {
    table: String,
    full: bool,
}

/// The rows of one destination table that one message carries.
struct Group {
    table: String,
    columns: Vec<Column>,
    events: Vec<u8>,
    pos: Pos,
}

impl Outbox {
    /// The messages for these events of the outbox table: one per destination table. Waits while
    /// the control plane cannot answer.
    pub(crate) fn tasks(&self, stamp: &Stamp, events: &[u8], keys: &[String], stream_key: &str) -> Result<Vec<StagedTask>, String> {
        let list = [&b"["[..], events, &b"]"[..]].concat();
        let events: Vec<Event> = serde_json::from_slice(&list).map_err(|e| format!("outbox {}: an event cannot be read: {e}", self.source_table))?;
        let mut state = self.state.lock().unwrap();
        let source = self.source_columns(&mut state, stamp.schema_id)?;
        let mut groups: Vec<Group> = Vec::new();
        for event in events {
            let Some(mut row) = event.after.filter(|_| event.op == "INSERT") else { continue };
            let value = row.get(&self.settings.route_column).map(|v| text_of(v)).unwrap_or_default();
            let table = self.table_of(&mut state, &value)?;
            let at = match groups.iter().position(|g| g.table == table) {
                Some(at) => at,
                None => {
                    let columns = match state.routed.get(&table) {
                        Some(known) => known.clone(),
                        None => answered("read the columns of an event table", || Ok(self.registry.latest(&self.connection_id, &self.source_schema, &self.registered_as(&table))?))?,
                    };
                    let pos = serde_json::from_str(event.pos.get()).unwrap_or_default();
                    groups.push(Group { table, columns, events: Vec::new(), pos });
                    groups.len() - 1
                }
            };
            let group = &mut groups[at];
            flatten(&mut row, &self.settings.payload_column, &source);
            for (name, value) in &row {
                if group.columns.iter().all(|c| &c.name != name) {
                    let known = source.iter().find(|c| &c.name == name).cloned();
                    if let Some(column) = known.or_else(|| kind_of(value).map(|kind| Column::new(name, kind, true))) {
                        group.columns.push(column);
                    }
                }
            }
            write(&mut group.events, &event.pk, &event.pos, event.ts, &row)?;
        }
        let mut tasks = Vec::with_capacity(groups.len());
        for group in groups {
            let schema_id = self.register(&group, keys, stamp.epoch)?;
            let envelope = Envelope::new(&EnvelopeFields {
                connection_id: &self.connection_id,
                source_schema: &self.source_schema,
                source_table: &self.source_table,
                dest_schema: &self.dest_schema,
                dest_table: &group.table,
                primary_keys: keys,
                transform_steps: &[],
            });
            // Never marked as rows of a first load: a load empties what it does not bring again, and
            // events that the application has removed from its outbox must stay.
            let stamp = Stamp { schema_id, snapshot: false, ..*stamp };
            let task_json = envelope.rows(&stamp, &group.events)?;
            tasks.push(StagedTask { stream_key: stream_key.to_string(), task_json, connection_id: self.connection_id.clone() });
            state.routed.insert(group.table, group.columns);
        }
        Ok(tasks)
    }

    /// Each destination table has a column list of its own, under the outbox table's name and its own.
    fn registered_as(&self, table: &str) -> String {
        format!("{}:{table}", self.source_table)
    }

    fn register(&self, group: &Group, keys: &[String], epoch: u64) -> Result<i64, String> {
        let name = self.registered_as(&group.table);
        answered(&format!("register the columns of {}", group.table), || {
            self.registry.register(&self.connection_id, &self.source_schema, &name, &group.columns, keys, epoch, group.pos)
        })
    }

    fn source_columns(&self, state: &mut OutboxState, schema_id: i64) -> Result<Arc<Vec<Column>>, String> {
        if let Some(found) = state.sources.get(&schema_id) {
            return Ok(found.clone());
        }
        let columns = Arc::new(if schema_id > 0 {
            answered("read the columns of the outbox table", || Ok(self.registry.columns_of(schema_id)?))?
        } else {
            Vec::new()
        });
        state.sources.insert(schema_id, columns.clone());
        Ok(columns)
    }

    fn table_of(&self, state: &mut OutboxState, value: &str) -> Result<String, String> {
        if let Some(table) = state.tables.get(value) {
            return Ok(table.clone());
        }
        if value.is_empty() || state.full {
            return Ok(self.dest_table.clone());
        }
        let body = serde_json::json!({
            "connection_id": self.connection_id,
            "source_schema": self.source_schema,
            "source_table": self.source_table,
            "value": value,
        });
        let answer: Answer = answered("ask for the table of an event", || Ok(self.api.post("/outbox-tables", &body)?))?;
        state.full = answer.full;
        if !answer.full {
            state.tables.insert(value.to_string(), answer.table.clone());
        }
        Ok(answer.table)
    }
}

/// Repeats while the answer may still come. An error is a reason to stop the source.
fn answered<T>(what: &str, mut call: impl FnMut() -> Result<T, SourceError>) -> Result<T, String> {
    let mut attempt = 0u64;
    loop {
        match call() {
            Ok(found) => return Ok(found),
            Err(SourceError::Retry(e)) => {
                attempt += 1;
                if attempt == 1 || attempt % 20 == 0 {
                    log::error!("cannot {what} ({e}); holding the changes (attempt {attempt})");
                }
                std::thread::sleep(Duration::from_millis((250 * attempt).min(5_000)));
            }
            Err(e) => return Err(e.to_string()),
        }
    }
}

/// A routing value as text: the string itself, or the JSON of anything else. Empty for null.
fn text_of(value: &RawValue) -> String {
    let raw = value.get();
    let text = match raw.as_bytes().first() {
        Some(b'"') => serde_json::from_str(raw).unwrap_or_default(),
        Some(b'n') => String::new(),
        _ => raw.to_string(),
    };
    text.chars().take(500).collect()
}

/// Puts the fields of the payload beside the other columns, as their JSON text stands. A field with
/// the name of a column of the table gets "payload_" in front. A payload that is no object stays.
fn flatten(row: &mut Fields, payload: &str, source: &[Column]) {
    let Some(value) = row.get(payload) else { return };
    let raw = value.get();
    let fields: Option<Fields> = match raw.as_bytes().first() {
        Some(b'{') => serde_json::from_str(raw).ok(),
        // JSON that a text column holds
        Some(b'"') => serde_json::from_str::<String>(raw).ok().and_then(|text| serde_json::from_str(&text).ok()),
        _ => None,
    };
    let Some(fields) = fields else { return };
    row.remove(payload);
    for (name, value) in fields {
        let taken = row.contains_key(&name) || source.iter().any(|c| c.name == name && c.name != payload);
        row.insert(if taken { format!("payload_{name}") } else { name }, value);
    }
}

/// None for null: it says nothing about the type.
fn kind_of(value: &RawValue) -> Option<ColumnType> {
    let raw = value.get();
    Some(match raw.as_bytes().first()? {
        b'n' => return None,
        b't' | b'f' => ColumnType::Boolean,
        b'{' => ColumnType::Struct,
        b'[' => ColumnType::List,
        b'"' => ColumnType::String,
        _ if raw.contains(['.', 'e', 'E']) => ColumnType::Double,
        _ if raw.parse::<i64>().is_ok() => ColumnType::Long,
        // larger than any number column takes without losing digits
        _ => ColumnType::String,
    })
}

fn write(out: &mut Vec<u8>, pk: &RawValue, pos: &RawValue, ts: i64, row: &Fields) -> Result<(), String> {
    if !out.is_empty() {
        out.push(b',');
    }
    out.extend_from_slice(format!("{{\"op\":\"INSERT\",\"pk\":{},\"pos\":{},\"ts\":{ts},\"after\":", pk.get(), pos.get()).as_bytes());
    serde_json::to_writer(&mut *out, row).map_err(|e| format!("an event cannot be written: {e}"))?;
    out.push(b'}');
    Ok(())
}
