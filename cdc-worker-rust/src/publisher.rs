// Mirrors cdc-workers/cdc_worker/redis_publisher.py's RedisStreamPublisher:
// stage()/flush() batching (fixed tonight's ~2,049 evt/s ceiling in the
// Python version -- one pipelined round trip per flush instead of one
// XADD per event), consumer-group auto-creation, MAXLEN capping, and
// per-item fallback to the durable SQLite queue on failure.
use crate::envelope::CDCEvent;
use crate::fallback::FallbackQueue;
use crate::routing::RoutingEntry;
use std::collections::HashSet;
use std::sync::Mutex;

const CONSUMER_GROUP: &str = "fusion-spark";

fn stream_key(bank_id: &str, tenant_id: &str, source_id: &str, schema: &str, table: &str) -> String {
    format!("cdc:{}:{}:{}:{}:{}", bank_id, tenant_id, source_id, schema, table)
}

struct Staged {
    key: String,
    event: CDCEvent,
}

pub struct RedisStreamPublisher {
    maxlen: usize,
    known_streams: Mutex<HashSet<String>>,
    pending: Mutex<Vec<Staged>>,
}

impl RedisStreamPublisher {
    pub fn new(maxlen: usize) -> Self {
        Self {
            maxlen,
            known_streams: Mutex::new(HashSet::new()),
            pending: Mutex::new(Vec::new()),
        }
    }

    /// Like publish() in the Python version but buffers instead of sending.
    /// `routing` mirrors _get_routing()'s output filtered by source_id
    /// (see routing.rs) -- only called by main.rs when non-empty, so this
    /// never fires for a source with no real pg-dest realtime route
    /// (tonight's routing-leak fix).
    pub fn stage(&self, event: &CDCEvent, routing: &[RoutingEntry]) {
        let mut pending = self.pending.lock().unwrap();
        for target in routing {
            let bank_id = target.bank_id.clone().unwrap_or_else(|| event.bank_id.clone());
            let tenant_id = target.tenant_id.clone().unwrap_or_else(|| event.tenant_id.clone());
            let source_id = target.source_id.clone().unwrap_or_else(|| event.source_id.clone());
            let mut routed = event.clone();
            routed.bank_id = bank_id;
            routed.tenant_id = tenant_id;
            routed.source_id = source_id;
            let key = stream_key(&routed.bank_id, &routed.tenant_id, &routed.source_id, &routed.schema_name, &routed.table_name);
            pending.push(Staged { key, event: routed });
        }
    }

    pub fn pending_count(&self) -> usize {
        self.pending.lock().unwrap().len()
    }

    fn ensure_consumer_group(&self, con: &mut redis::Connection, key: &str) {
        let mut known = self.known_streams.lock().unwrap();
        if known.contains(key) {
            return;
        }
        let res: redis::RedisResult<String> = redis::cmd("XGROUP")
            .arg("CREATE").arg(key).arg(CONSUMER_GROUP).arg("0").arg("MKSTREAM")
            .query(con);
        if let Err(e) = res {
            if !e.to_string().contains("BUSYGROUP") {
                log::warn!("xgroup_create failed for {}: {}", key, e);
            }
        }
        known.insert(key.to_string());
    }

    /// Sends every staged XADD in one pipeline round trip. Failures fall
    /// back to the durable SQLite queue, same contract as the Python
    /// version -- caller only advances its checkpoint after this returns.
    pub fn flush(&self, con: &mut redis::Connection, fallback: &FallbackQueue) {
        let batch: Vec<Staged> = std::mem::take(&mut *self.pending.lock().unwrap());
        if batch.is_empty() {
            return;
        }
        for item in &batch {
            self.ensure_consumer_group(con, &item.key);
        }
        let mut pipe = redis::pipe();
        for item in &batch {
            let mut cmd = redis::cmd("XADD");
            cmd.arg(&item.key).arg("MAXLEN").arg("~").arg(self.maxlen).arg("*");
            for (k, v) in item.event.to_redis_fields() {
                cmd.arg(k).arg(v);
            }
            pipe.add_command(cmd);
        }
        let results: redis::RedisResult<Vec<redis::Value>> = pipe.query(con);
        match results {
            Ok(vals) => {
                for (item, val) in batch.iter().zip(vals.iter()) {
                    if matches!(val, redis::Value::Nil) {
                        self.enqueue_fallback(fallback, item);
                    }
                }
            }
            Err(e) => {
                log::warn!("publisher: pipeline execute failed for {} event(s), falling back individually: {}", batch.len(), e);
                for item in &batch {
                    self.enqueue_fallback(fallback, item);
                }
            }
        }
    }

    fn enqueue_fallback(&self, fallback: &FallbackQueue, item: &Staged) {
        let mut fields_map = serde_json::Map::new();
        for (k, v) in item.event.to_redis_fields() {
            fields_map.insert(k, serde_json::Value::String(v));
        }
        fields_map.insert("__stream_key".into(), serde_json::Value::String(item.key.clone()));
        let event_json = serde_json::Value::Object(fields_map).to_string();
        fallback.enqueue_event(&event_json, "{}");
    }
}
