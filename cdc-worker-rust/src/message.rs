// The one place that builds the messages sent to Redis (contract/README.md, section 1).
// Both the oplog reader and every other source go through here, so they cannot drift apart.
//
// CDC_EVENT_FORMAT=2 turns on format 2. The default is format 1, which stays byte for byte what
// it was, because the sink has to learn format 2 before any worker sends it.
use serde_json::Value;
use std::sync::OnceLock;

/// A place in the source's change log. Positions of one epoch sort in source order.
pub type Pos = [u64; 3];

pub fn format2() -> bool {
    static V: OnceLock<bool> = OnceLock::new();
    *V.get_or_init(|| match std::env::var("CDC_EVENT_FORMAT").as_deref().map(str::trim) {
        Ok("2") => true,
        Ok("1") | Ok("") | Err(_) => false,
        Ok(other) => {
            log::error!("CDC_EVENT_FORMAT={other} is not a known format (1 or 2); sending format 1");
            false
        }
    })
}

/// Something that can write itself as JSON text without building a tree first.
pub trait WriteJson {
    fn write_json(&self, out: &mut Vec<u8>);
}

impl WriteJson for Value {
    fn write_json(&self, out: &mut Vec<u8>) {
        let _ = serde_json::to_writer(out, self);
    }
}

/// JSON text that was already rendered.
pub struct Rendered<'a>(pub &'a [u8]);

impl WriteJson for Rendered<'_> {
    fn write_json(&self, out: &mut Vec<u8>) {
        out.extend_from_slice(self.0);
    }
}

/// One row change, whichever source it came from.
pub struct EventParts<'a> {
    pub op: &'a str,
    pub pk: &'a dyn WriteJson,
    /// Format 1 only. Format 2 never sends it.
    pub before: Option<&'a dyn WriteJson>,
    pub after: Option<&'a dyn WriteJson>,
    pub pos: Pos,
    /// Commit time at the source, in milliseconds.
    pub ts: i64,
}

pub fn write_event(out: &mut Vec<u8>, format2: bool, e: &EventParts) {
    out.extend_from_slice(b"{\"op\":\"");
    out.extend_from_slice(e.op.as_bytes());
    if format2 {
        out.extend_from_slice(b"\",\"pk\":");
        e.pk.write_json(out);
        out.extend_from_slice(b",\"pos\":");
        write_pos(out, e.pos);
        out.extend_from_slice(b",\"ts\":");
        out.extend_from_slice(itoa::Buffer::new().format(e.ts).as_bytes());
        if let Some(after) = e.after {
            out.extend_from_slice(b",\"after\":");
            after.write_json(out);
        }
    } else {
        out.extend_from_slice(b"\",\"before\":");
        write_or_null(out, e.before);
        out.extend_from_slice(b",\"after\":");
        write_or_null(out, e.after);
        out.extend_from_slice(b",\"pk\":");
        e.pk.write_json(out);
    }
    out.push(b'}');
}

fn write_or_null(out: &mut Vec<u8>, v: Option<&dyn WriteJson>) {
    match v {
        Some(v) => v.write_json(out),
        None => out.extend_from_slice(b"null"),
    }
}

fn write_pos(out: &mut Vec<u8>, pos: Pos) {
    let mut n = itoa::Buffer::new();
    out.push(b'[');
    for (i, p) in pos.iter().enumerate() {
        if i > 0 {
            out.push(b',');
        }
        out.extend_from_slice(n.format(*p).as_bytes());
    }
    out.push(b']');
}

/// The part of a format 2 message that differs from one message to the next.
#[derive(Clone, Copy, Debug, Default)]
pub struct Stamp {
    pub schema_id: i64,
    pub epoch: u64,
    /// Every event up to here was sent before this message.
    pub safe_pos: Pos,
    pub snapshot: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Control {
    /// Sent before the first read of a table, so that every change made after that read is
    /// noted by the reader and no loaded row can replace it. With `reload` the copy may hold
    /// rows that the source no longer has; the load brings every row that it does have.
    SnapshotBegin { reload: bool },
    SnapshotComplete,
    SchemaChange,
    Truncate,
    Heartbeat,
}

impl Control {
    fn name(self) -> &'static str {
        match self {
            Control::SnapshotBegin { .. } => "snapshot_begin",
            Control::SnapshotComplete => "snapshot_complete",
            Control::SchemaChange => "schema_change",
            Control::Truncate => "truncate",
            Control::Heartbeat => "heartbeat",
        }
    }
}

/// The unchanging fields of a format 2 message for one table of one connection, rendered once.
#[derive(Clone, Debug, PartialEq)]
pub struct Envelope {
    /// `"connection_id":..` to `"primary_keys":[..]`, without braces
    head: String,
    transform_steps: String,
}

pub struct EnvelopeFields<'a> {
    pub connection_id: &'a str,
    pub source_schema: &'a str,
    pub source_table: &'a str,
    pub dest_schema: &'a str,
    pub dest_table: &'a str,
    pub primary_keys: &'a [String],
    pub transform_steps: &'a [Value],
}

impl Envelope {
    pub fn new(f: &EnvelopeFields) -> Self {
        let head = serde_json::json!({
            "connection_id": f.connection_id,
            "source_schema": f.source_schema,
            "source_table": f.source_table,
            "dest_schema": f.dest_schema,
            "dest_table": f.dest_table,
            "primary_keys": f.primary_keys,
        })
        .to_string();
        Self { head: head[1..head.len() - 1].to_string(), transform_steps: Value::from(f.transform_steps).to_string() }
    }

    /// An envelope that belongs to a connection, not to one of its tables.
    pub fn for_connection(connection_id: &str) -> Self {
        Self::new(&EnvelopeFields {
            connection_id,
            source_schema: "",
            source_table: "",
            dest_schema: "",
            dest_table: "",
            primary_keys: &[],
            transform_steps: &[],
        })
    }

    /// Rows. `events` holds rendered events joined with commas, without brackets.
    pub fn rows(&self, stamp: &Stamp, events: &[u8]) -> Result<String, String> {
        let mut out = self.start("cdc_transform", stamp, events.len());
        out.extend_from_slice(b",\"events\":[");
        out.extend_from_slice(events);
        out.extend_from_slice(b"]}");
        String::from_utf8(out).map_err(|e| format!("message is not valid UTF-8: {e}"))
    }

    /// A message without rows. `ts` is the source's clock in milliseconds, for freshness.
    pub fn control(&self, kind: Control, stamp: &Stamp, ts: i64) -> String {
        let mut out = self.start(kind.name(), stamp, 0);
        if let Control::SnapshotBegin { reload } = kind {
            out.extend_from_slice(format!(",\"reload\":{reload}").as_bytes());
        }
        out.extend_from_slice(format!(",\"ts\":{ts},\"events\":[]}}").as_bytes());
        String::from_utf8(out).expect("control messages are built from text")
    }

    fn start(&self, kind: &str, stamp: &Stamp, events_len: usize) -> Vec<u8> {
        let mut out = Vec::with_capacity(self.head.len() + self.transform_steps.len() + events_len + 200);
        out.extend_from_slice(format!("{{\"format\":2,\"type\":\"{kind}\",").as_bytes());
        out.extend_from_slice(self.head.as_bytes());
        out.extend_from_slice(format!(",\"schema_id\":{},\"epoch\":{},\"safe_pos\":", stamp.schema_id, stamp.epoch).as_bytes());
        write_pos(&mut out, stamp.safe_pos);
        out.extend_from_slice(format!(",\"snapshot\":{},\"transform_steps\":{}", stamp.snapshot, self.transform_steps).as_bytes());
        out
    }
}
