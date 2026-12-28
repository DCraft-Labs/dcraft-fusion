// Oplog timestamps, and turning one oplog document into row operations.
use super::ids::IdVal;
use crate::message::Pos;
use mongodb::bson::raw::{RawBsonRef, RawDocument};
use mongodb::bson::Timestamp;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;

pub(super) const OP_INSERT: u8 = 0;
pub(super) const OP_UPDATE: u8 = 1;
pub(super) const OP_DELETE: u8 = 2;
/// The collection was dropped or renamed. It has no `_id`. Format 2 only.
pub(super) const OP_DROPPED: u8 = 3;
/// Another collection was renamed to this name.
pub(super) const OP_REPLACED: u8 = 4;

pub(super) fn pack(ts: Timestamp) -> u64 {
    ((ts.time as u64) << 32) | ts.increment as u64
}
pub(super) fn unpack(v: u64) -> Timestamp {
    Timestamp { time: (v >> 32) as u32, increment: (v & 0xFFFF_FFFF) as u32 }
}
pub(super) fn encode_checkpoint(v: u64) -> String {
    format!("oplog:{}:{}", v >> 32, v & 0xFFFF_FFFF)
}
pub(super) fn decode_checkpoint(s: &str) -> Option<u64> {
    let mut it = s.strip_prefix("oplog:")?.split(':');
    let t: u64 = it.next()?.parse().ok()?;
    let i: u64 = it.next()?.parse().ok()?;
    Some((t << 32) | i)
}

/// The position of item `item` of the entry at `ts`: seconds, counter, item.
pub(super) fn position(ts: u64, item: u32) -> Pos {
    [ts >> 32, ts & 0xFFFF_FFFF, item as u64]
}

/// The highest position below every item of the entry at `ts`.
pub(super) fn position_before(ts: u64) -> Pos {
    match ts.checked_sub(1) {
        Some(before) => position(before, u32::MAX),
        None => [0; 3],
    }
}

/// One operation extracted from an oplog entry. Updates and deletes keep only
/// the `_id` (the oplog's diff is not needed: updates are looked up); inserts
/// keep the document bytes.
pub(super) struct Parsed {
    pub(super) op: u8,
    pub(super) coll: Arc<str>,
    pub(super) id: IdVal,
    pub(super) after: Option<Vec<u8>>,
    /// place inside the entry: a transaction holds many operations under one timestamp
    pub(super) item: u32,
}

pub(super) struct Entry {
    pub(super) ts: u64,
    pub(super) p: Parsed,
}

pub(super) struct Chunk {
    pub(super) entries: Vec<Entry>,
}

pub(super) enum Msg {
    Item(u64, Parsed),
    /// entry with nothing for us (e.g. applyOps of other collections): advances the read position
    Progress(u64),
    Err(String),
    /// an entry of an assigned collection that cannot be read
    Unreadable(String),
    Closed,
}

/// The collections being copied.
pub(super) struct Wanted {
    pub(super) db_prefix: String,
    /// None: every collection of the database
    pub(super) assigned: Option<HashSet<String>>,
    pub(super) colls: HashMap<String, Arc<str>>,
}

impl Wanted {
    pub(super) fn new(db_prefix: String, assigned: Option<HashSet<String>>) -> Self {
        Self { db_prefix, assigned, colls: HashMap::new() }
    }

    fn collection(&mut self, ns: &str) -> Option<Arc<str>> {
        let coll = ns.strip_prefix(&self.db_prefix).filter(|c| !c.is_empty() && !c.starts_with("system."))?;
        if self.assigned.as_ref().is_some_and(|a| !a.contains(coll)) {
            return None;
        }
        if let Some(a) = self.colls.get(coll) {
            return Some(a.clone());
        }
        let a: Arc<str> = Arc::from(coll);
        self.colls.insert(coll.to_string(), a.clone());
        Some(a)
    }
}

/// The transaction of an `applyOps` entry, and whether more entries of it follow.
pub(super) fn transaction_of(raw: &RawDocument) -> Option<(Vec<u8>, bool)> {
    if raw.get_str("op").ok()? != "c" {
        return None;
    }
    let command = raw.get_document("o").ok()?;
    command.get("applyOps").ok()??;
    let mut txn = raw.get_document("lsid").ok()?.as_bytes().to_vec();
    txn.extend(raw.get_i64("txnNumber").ok()?.to_le_bytes());
    Some((txn, command.get_bool("partialTxn").unwrap_or(false)))
}

/// Parses one oplog document into 0..n operations for our database. Handles
/// plain i/u/d entries and expands `applyOps` (multi-document transactions).
/// An error means that an operation we should copy could not be read. The readable operations
/// of the same entry are in `out` all the same.
pub(super) fn parse_entry(raw: &RawDocument, wanted: &mut Wanted, out: &mut Vec<Parsed>) -> Result<(), String> {
    let op = raw.get_str("op").map_err(|e| format!("entry without a readable 'op': {e}"))?;
    if raw.get_bool("fromMigrate").unwrap_or(false) {
        return Ok(());
    }
    match op {
        "i" | "u" | "d" => {
            let ns = raw.get_str("ns").map_err(|e| format!("'{op}' entry without a readable 'ns': {e}"))?;
            push_op(op, ns, raw, wanted, 0, out)
        }
        // applyOps: {op:"c", ns:"admin.$cmd", o:{applyOps:[{op,ns,o,o2},...]}}
        "c" => {
            let command = raw.get_document("o").map_err(|e| e.to_string())?;
            let Ok(Some(RawBsonRef::Array(arr))) = command.get("applyOps") else {
                collection_command(raw.get_str("ns").unwrap_or(""), command, wanted, out);
                return Ok(());
            };
            let mut result = Ok(());
            for (item, inner) in arr.into_iter().enumerate() {
                let r = match inner {
                    Ok(RawBsonRef::Document(d)) => match (d.get_str("op"), d.get_str("ns")) {
                        (Ok(op), Ok(ns)) => push_op(op, ns, d, wanted, item as u32, out),
                        _ => Err("applyOps holds an operation without 'op' or 'ns'".to_string()),
                    },
                    Ok(_) => Err("applyOps holds something that is not an operation".to_string()),
                    Err(e) => Err(format!("applyOps: {e}")),
                };
                result = result.and(r);
            }
            result
        }
        _ => Ok(()),
    }
}

/// Dropping a database is logged as a drop of each collection.
fn collection_command(ns: &str, command: &RawDocument, wanted: &mut Wanted, out: &mut Vec<Parsed>) {
    let mut push = |op, ns: &str| {
        if let Some(coll) = wanted.collection(ns) {
            out.push(Parsed { op, coll, id: IdVal::I64(0), after: None, item: 0 });
        }
    };
    if let Ok(coll) = command.get_str("drop") {
        push(OP_DROPPED, &format!("{}.{coll}", ns.trim_end_matches(".$cmd")));
    }
    if let (Ok(from), Ok(to)) = (command.get_str("renameCollection"), command.get_str("to")) {
        push(OP_DROPPED, from);
        push(OP_REPLACED, to);
    }
}

fn push_op(op: &str, ns: &str, d: &RawDocument, wanted: &mut Wanted, item: u32, out: &mut Vec<Parsed>) -> Result<(), String> {
    let (code, id_src) = match op {
        "i" => (OP_INSERT, "o"),
        "u" => (OP_UPDATE, "o2"),
        "d" => (OP_DELETE, "o"),
        _ => return Ok(()),
    };
    let Some(coll) = wanted.collection(ns) else {
        return Ok(());
    };
    let id_doc = d.get_document(id_src).map_err(|e| format!("'{op}' on {ns}: {e}"))?;
    let id = id_doc
        .get("_id")
        .map_err(|e| format!("'{op}' on {ns}: {e}"))?
        .and_then(IdVal::from_raw)
        .ok_or_else(|| format!("'{op}' on {ns} has no usable _id"))?;
    let after = (code == OP_INSERT).then(|| id_doc.as_bytes().to_vec());
    out.push(Parsed { op: code, coll, id, after, item });
    Ok(())
}
