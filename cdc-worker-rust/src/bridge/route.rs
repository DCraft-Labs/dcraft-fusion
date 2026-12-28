// One connection's copy of one table: where its messages go, and their unchanging parts.
use super::outbox::{Outbox, OutboxSettings};
use super::stream::stream_key_for;
use crate::columns::ColumnChoice;
use crate::message::{format2, Control, Envelope, EnvelopeFields, Stamp};
use serde::Deserialize;
use serde_json::{json, Value};
use std::sync::Arc;

/// A route as the control plane sends it.
#[derive(Clone, Debug, Deserialize)]
pub struct TransformRoute {
    pub connection_id: String,
    /// absent from control planes older than event format 2 with lake streams
    #[serde(default)]
    pub dest_connector_type: Option<String>,
    #[serde(default)]
    pub destination: Value,
    pub dest_schema: String,
    pub dest_table: String,
    pub primary_key: String,
    #[serde(default)]
    pub primary_keys: Vec<String>,
    #[serde(default)]
    pub transform_steps: Vec<Value>,
    #[serde(default)]
    pub source: Value,
    #[serde(default)]
    pub column_choice: Option<ColumnChoice>,
    /// the table is read as events (see outbox.rs)
    #[serde(default)]
    pub outbox: Option<OutboxSettings>,
}

#[derive(Clone, Debug)]
pub(crate) struct StagedTask {
    pub(crate) stream_key: String,
    pub(crate) task_json: String,
    pub(crate) connection_id: String,
}

/// The settings of a route do not change between events, so they are rendered once. Rendering
/// them per event was the largest cost above 15K events a second.
#[derive(Clone)]
pub(crate) struct Route {
    pub(crate) connection_id: String,
    pub(crate) stream_key: String,
    /// The key columns chosen for this connection. Empty: use the table's own key.
    pub(crate) primary_keys: Vec<String>,
    /// None: every column is copied under its own name.
    pub(crate) choice: Option<Arc<ColumnChoice>>,
    dest_schema: String,
    dest_table: String,
    source_schema: String,
    source_table: String,
    transform_steps: Vec<Value>,
    body: Body,
    pub(crate) outbox: Option<Arc<Outbox>>,
}

#[derive(Clone, Debug)]
enum Body {
    /// Format 1: everything before and after the events array
    V1 { prefix: String, suffix: String },
    V2(Envelope),
}

impl Route {
    pub(crate) fn new(r: &TransformRoute, source_schema: &str, source_table: &str) -> Result<Self, String> {
        let in_settings = || r.destination.get("connector_type").and_then(Value::as_str);
        let connector_type = r.dest_connector_type.as_deref().or_else(in_settings).ok_or_else(|| {
            format!("the control plane does not say what kind of destination connection {} has; it is older than this worker", r.connection_id)
        })?;
        let mut route = Self {
            connection_id: r.connection_id.clone(),
            stream_key: stream_key_for(connector_type, &r.connection_id),
            primary_keys: r.primary_keys.clone(),
            choice: r.column_choice.clone().filter(|c| !c.is_everything()).map(Arc::new),
            dest_schema: r.dest_schema.clone(),
            dest_table: r.dest_table.clone(),
            source_schema: source_schema.to_string(),
            source_table: source_table.to_string(),
            transform_steps: r.transform_steps.clone(),
            body: Body::V1 { prefix: String::new(), suffix: String::new() },
            outbox: None,
        };
        route.body = if format2() { Body::V2(route.envelope(&r.primary_keys)) } else { v1_body(r, connector_type, source_schema) };
        Ok(route)
    }

    /// The format 2 envelope with these key columns.
    fn envelope(&self, keys: &[String]) -> Envelope {
        Envelope::new(&EnvelopeFields {
            connection_id: &self.connection_id,
            source_schema: &self.source_schema,
            source_table: &self.source_table,
            dest_schema: &self.dest_schema,
            dest_table: &self.dest_table,
            primary_keys: keys,
            transform_steps: &self.transform_steps,
        })
    }

    /// The same route, keyed by `keys` in place of the configured columns.
    pub(crate) fn with_keys(&self, keys: &[String]) -> Self {
        Self { primary_keys: keys.to_vec(), body: Body::V2(self.envelope(keys)), ..self.clone() }
    }

    /// The messages for these rows: one, or one per event table of an outbox.
    pub(crate) fn rows_tasks(&self, stamp: &Stamp, events: &[u8]) -> Result<Vec<StagedTask>, String> {
        match &self.outbox {
            Some(outbox) => outbox.tasks(stamp, events, &self.primary_keys, &self.stream_key),
            None => Ok(vec![self.rows_task(stamp, events)?]),
        }
    }

    /// One task. `events` holds rendered events joined with commas, without brackets.
    pub(super) fn rows_task(&self, stamp: &Stamp, events: &[u8]) -> Result<StagedTask, String> {
        let task_json = match &self.body {
            Body::V2(envelope) => envelope.rows(stamp, events)?,
            Body::V1 { prefix, suffix } => {
                const SNAPSHOT: &str = "\"snapshot\":true,";
                let mut buf = Vec::with_capacity(prefix.len() + events.len() + suffix.len() + SNAPSHOT.len() + 2);
                buf.push(b'{');
                if stamp.snapshot {
                    buf.extend_from_slice(SNAPSHOT.as_bytes());
                }
                buf.extend_from_slice(prefix.as_bytes());
                buf.push(b'[');
                buf.extend_from_slice(events);
                buf.push(b']');
                buf.extend_from_slice(suffix.as_bytes());
                String::from_utf8(buf).map_err(|e| format!("task payload is not valid UTF-8: {e}"))?
            }
        };
        Ok(self.task(task_json))
    }

    /// A format 2 message without rows.
    /// An outbox sends none: the event tables are never emptied or loaded anew with their source.
    pub(crate) fn control_task(&self, kind: Control, stamp: &Stamp, ts: i64) -> Option<StagedTask> {
        if self.outbox.is_some() {
            return None;
        }
        match &self.body {
            Body::V2(envelope) => Some(self.task(envelope.control(kind, stamp, ts))),
            Body::V1 { .. } => None,
        }
    }

    fn task(&self, task_json: String) -> StagedTask {
        StagedTask { stream_key: self.stream_key.clone(), task_json, connection_id: self.connection_id.clone() }
    }
}

impl StagedTask {
    /// A format 2 message for a whole connection, such as a heartbeat.
    pub(crate) fn for_connection(connection_id: &str, stream_key: &str, kind: Control, stamp: &Stamp, ts: i64) -> Self {
        Self {
            stream_key: stream_key.to_string(),
            task_json: Envelope::for_connection(connection_id).control(kind, stamp, ts),
            connection_id: connection_id.to_string(),
        }
    }
}

/// Format 1, split where the events go. `prefix` leaves out the opening brace.
fn v1_body(route: &TransformRoute, connector_type: &str, source_schema: &str) -> Body {
    const PLACEHOLDER: &str = "__EVENTS_PLACEHOLDER__";
    let template = json!({
        "type": "cdc_transform",
        "connection_id": route.connection_id,
        "events": PLACEHOLDER,
        "transform_steps": route.transform_steps,
        "dest_schema": route.dest_schema,
        "dest_table": route.dest_table,
        "primary_key": route.primary_key,
        "destination": route.destination,
        "dest_connector_type": connector_type,
        "source": route.source,
        "source_schema": source_schema,
    })
    .to_string();
    let (prefix, suffix) = template.split_once(&format!("\"{PLACEHOLDER}\"")).expect("the template holds the placeholder");
    Body::V1 { prefix: prefix[1..].to_string(), suffix: suffix.to_string() }
}
