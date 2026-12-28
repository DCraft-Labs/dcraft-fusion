// End-to-end mode: follows what the consumer has acknowledged.
use super::tracker::{parse_stream_id, pred, StreamId, Tracker};
use crate::bridge::group_of;
use std::collections::{HashMap, HashSet};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Duration;

fn val_str(v: &redis::Value) -> Option<String> {
    match v {
        redis::Value::BulkString(b) => Some(String::from_utf8_lossy(b).to_string()),
        redis::Value::SimpleString(s) => Some(s.clone()),
        redis::Value::Int(i) => Some(i.to_string()),
        _ => None,
    }
}

/// From an XINFO GROUPS reply: (last-delivered-id, pending count) of `group`.
fn parse_group_info(v: &redis::Value, group: &str) -> Option<(StreamId, u64)> {
    let groups = match v {
        redis::Value::Array(a) => a,
        _ => return None,
    };
    for g in groups {
        let mut fields: HashMap<String, redis::Value> = HashMap::new();
        match g {
            redis::Value::Array(kv) => {
                for pair in kv.chunks(2) {
                    if let [k, val] = pair {
                        if let Some(k) = val_str(k) {
                            fields.insert(k, val.clone());
                        }
                    }
                }
            }
            redis::Value::Map(m) => {
                for (k, val) in m {
                    if let Some(k) = val_str(k) {
                        fields.insert(k, val.clone());
                    }
                }
            }
            _ => continue,
        }
        if fields.get("name").and_then(val_str).as_deref() == Some(group) {
            let ld = fields.get("last-delivered-id").and_then(val_str).and_then(|s| parse_stream_id(&s))?;
            let pending = fields.get("pending").and_then(val_str).and_then(|s| s.parse::<u64>().ok())?;
            return Some((ld, pending));
        }
    }
    None
}

/// Polls the consumer group of every stream we wrote to and advances the tracker (= the checkpoint) to
/// what the consumer has acked. If a task that is still unacked has vanished from Redis (restart, eviction,
/// flush), sets `rewind` so the worker re-reads the oplog from the last acked position and re-sends.
pub(super) fn ack_poller(
    src_id: String,
    redis_client: redis::Client,
    streams: Arc<std::sync::Mutex<HashSet<String>>>,
    tracker: Arc<Tracker>,
    rewind: Arc<AtomicBool>,
    stop: Arc<AtomicBool>,
) {
    let mut con: Option<redis::Connection> = None;
    while !stop.load(Ordering::Relaxed) {
        std::thread::sleep(Duration::from_millis(200));
        if con.is_none() {
            con = redis_client.get_connection().ok();
        }
        let c = match con.as_mut() {
            Some(c) => c,
            None => continue, // Redis unreachable: acks cannot be observed, the checkpoint simply does not move
        };
        let keys: Vec<String> = streams.lock().unwrap().iter().cloned().collect();
        let mut acked: HashMap<String, StreamId> = HashMap::new();
        let mut broken = false;
        for key in &keys {
            let group = group_of(key);
            let info: redis::RedisResult<redis::Value> = redis::cmd("XINFO").arg("GROUPS").arg(key).query(c);
            let info = match info {
                Ok(v) => v,
                Err(e) => {
                    if e.to_string().to_lowercase().contains("no such key") {
                        acked.insert(key.clone(), (0, 0)); // stream gone: nothing acked; the probe below flags the loss
                    } else {
                        broken = true;
                    }
                    continue;
                }
            };
            match parse_group_info(&info, group) {
                Some((ld, 0)) => {
                    acked.insert(key.clone(), ld);
                }
                Some((ld, _pending)) => {
                    let pend: redis::RedisResult<redis::Value> = redis::cmd("XPENDING").arg(key).arg(group).query(c);
                    match pend {
                        Ok(redis::Value::Array(a)) => match a.get(1).and_then(val_str).and_then(|s| parse_stream_id(&s)) {
                            Some(min_pending) => {
                                acked.insert(key.clone(), pred(min_pending));
                            }
                            None => {
                                acked.insert(key.clone(), ld);
                            }
                        },
                        _ => broken = true,
                    }
                }
                None => {
                    // group missing (consumer not started yet / Redis restarted): recreate, nothing acked
                    let _: redis::RedisResult<String> = redis::cmd("XGROUP").arg("CREATE").arg(key).arg(group).arg("0").arg("MKSTREAM").query(c);
                    acked.insert(key.clone(), (0, 0));
                }
            }
        }
        if broken {
            con = None;
            continue;
        }
        // loss check: every task still waiting for an ack must still exist
        for (key, id) in tracker.unacked_probes(&acked) {
            let sid = format!("{}-{}", id.0, id.1);
            let r: redis::RedisResult<redis::Value> = redis::cmd("XRANGE").arg(&key).arg(&sid).arg(&sid).arg("COUNT").arg(1).query(c);
            if let Ok(redis::Value::Array(a)) = r {
                if a.is_empty() {
                    log::error!(
                        "source {}: task {} of stream {} is unacked but no longer in Redis (restart/eviction?) -- rewinding the oplog reader to the last acked position and re-sending",
                        src_id, sid, key
                    );
                    rewind.store(true, Ordering::SeqCst);
                    return;
                }
            }
        }
        tracker.advance(&acked);
    }
}
