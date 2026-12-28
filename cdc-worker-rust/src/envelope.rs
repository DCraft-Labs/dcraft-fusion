// Mirrors cdc-workers/cdc_worker/event_envelope.py's CDCEvent /
// compute_event_id / to_redis_dict.
use serde_json::{json, Map, Value};
use sha2::{Digest, Sha256};
use std::time::{SystemTime, UNIX_EPOCH};

pub fn now_ms() -> i64 {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64
}

/// Matches Python's json.dumps({"pk": pk_values, "lsn": lsn}, sort_keys=True,
/// default=str). serde_json's Map (backed by a BTreeMap when the
/// "preserve_order" feature is off, which we don't enable) already
/// serializes keys in sorted order, matching sort_keys=True.
pub fn compute_event_id(pk_values: &Value, lsn: &str) -> String {
    let payload = json!({"pk": pk_values, "lsn": lsn});
    let mut hasher = Sha256::new();
    hasher.update(payload.to_string().as_bytes());
    hex::encode(hasher.finalize())
}

#[derive(Clone, Debug)]
pub struct CDCEvent {
    pub event_id: String,
    pub op: String, // "c" | "u" | "d"
    pub source_id: String,
    pub bank_id: String,
    pub tenant_id: String,
    pub schema_name: String,
    pub table_name: String,
    pub lsn: String,
    pub ts_ms: i64,
    pub pk_values: Value,
    pub before: Option<Value>,
    pub after: Option<Value>,
    pub metadata: Value,
    pub processed_at: i64,
}

impl CDCEvent {
    pub fn new(
        op: &str,
        source_id: &str,
        bank_id: &str,
        tenant_id: &str,
        schema_name: &str,
        table_name: &str,
        lsn: &str,
        ts_ms: i64,
        pk_values: Value,
        before: Option<Value>,
        after: Option<Value>,
    ) -> Self {
        let event_id = compute_event_id(&pk_values, lsn);
        Self {
            event_id,
            op: op.to_string(),
            source_id: source_id.to_string(),
            bank_id: bank_id.to_string(),
            tenant_id: tenant_id.to_string(),
            schema_name: schema_name.to_string(),
            table_name: table_name.to_string(),
            lsn: lsn.to_string(),
            ts_ms,
            pk_values,
            before,
            after,
            metadata: json!({}),
            processed_at: now_ms(),
        }
    }

    /// Matches CDCEvent.to_redis_dict(): flat {str: str} map, all str
    /// values, nested dicts JSON-encoded (null literal for None).
    pub fn to_redis_fields(&self) -> Vec<(String, String)> {
        vec![
            ("event_id".into(), self.event_id.clone()),
            ("op".into(), self.op.clone()),
            ("source_id".into(), self.source_id.clone()),
            ("bank_id".into(), self.bank_id.clone()),
            ("tenant_id".into(), self.tenant_id.clone()),
            ("schema_name".into(), self.schema_name.clone()),
            ("table_name".into(), self.table_name.clone()),
            ("lsn".into(), self.lsn.clone()),
            ("ts_ms".into(), self.ts_ms.to_string()),
            ("pk_values".into(), self.pk_values.to_string()),
            (
                "before".into(),
                self.before.as_ref().map(|v| v.to_string()).unwrap_or_else(|| "null".into()),
            ),
            (
                "after".into(),
                self.after.as_ref().map(|v| v.to_string()).unwrap_or_else(|| "null".into()),
            ),
            ("metadata".into(), self.metadata.to_string()),
            ("processed_at".into(), self.processed_at.to_string()),
        ]
    }

    /// Op mapping used by transform_bridge.py: {"c":"INSERT","u":"UPDATE","d":"DELETE"}
    pub fn op_upper(&self) -> &'static str {
        match self.op.as_str() {
            "c" => "INSERT",
            "u" => "UPDATE",
            "d" => "DELETE",
            _ => "INSERT",
        }
    }
}

pub fn empty_object() -> Map<String, Value> {
    Map::new()
}
