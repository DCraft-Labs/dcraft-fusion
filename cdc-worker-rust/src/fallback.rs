// Mirrors cdc-workers/cdc_worker/fallback_queue.py exactly -- same two
// tables (fallback_events for the legacy cdc:* stream, fallback_bridge_tasks
// for the transform-worker bridge), same durability contract: an event or
// task that fails to XADD is persisted here immediately, then replayed in
// original order once Redis is reachable again.
use redis::Commands;
use rusqlite::Connection;
use std::sync::Mutex;
use std::time::{SystemTime, UNIX_EPOCH};

const SCHEMA: &str = "
CREATE TABLE IF NOT EXISTS fallback_events (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    event_json   TEXT    NOT NULL,
    routing_json TEXT    NOT NULL,
    queued_at    INTEGER NOT NULL,
    flushed      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_flushed ON fallback_events(flushed);
CREATE TABLE IF NOT EXISTS fallback_bridge_tasks (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    queue_name   TEXT    NOT NULL,
    task_json    TEXT    NOT NULL,
    queued_at    INTEGER NOT NULL,
    flushed      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_bridge_flushed ON fallback_bridge_tasks(flushed);
";

fn now_ms() -> i64 {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64
}

pub struct FallbackQueue {
    conn: Mutex<Connection>,
}

impl FallbackQueue {
    pub fn new(db_path: &str) -> rusqlite::Result<Self> {
        let conn = Connection::open(db_path)?;
        conn.execute_batch(SCHEMA)?;
        Ok(Self { conn: Mutex::new(conn) })
    }

    /// Persist one raw event (as its Redis field map) + routing dict for the
    /// legacy cdc:* stream path.
    pub fn enqueue_event(&self, event_fields_json: &str, routing_json: &str) {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO fallback_events (event_json, routing_json, queued_at) VALUES (?1, ?2, ?3)",
            (event_fields_json, routing_json, now_ms()),
        )
        .expect("fallback enqueue_event failed");
    }

    /// Persist one transform-worker task that failed to XADD.
    pub fn enqueue_bridge_task(&self, queue_name: &str, task_json: &str) {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO fallback_bridge_tasks (queue_name, task_json, queued_at) VALUES (?1, ?2, ?3)",
            (queue_name, task_json, now_ms()),
        )
        .expect("fallback enqueue_bridge_task failed");
    }

    /// Replay pending bridge tasks in original order via XADD, stopping on
    /// the first failure to preserve ordering -- same contract as the
    /// Python drain_bridge_tasks().
    pub fn drain_bridge_tasks(&self, con: &mut redis::Connection) -> i64 {
        let rows: Vec<(i64, String, String)> = {
            let conn = self.conn.lock().unwrap();
            let mut stmt = conn
                .prepare("SELECT id, queue_name, task_json FROM fallback_bridge_tasks WHERE flushed=0 ORDER BY id")
                .unwrap();
            let rows = stmt
                .query_map([], |row| {
                    Ok((row.get::<_, i64>(0)?, row.get::<_, String>(1)?, row.get::<_, String>(2)?))
                })
                .unwrap();
            rows.filter_map(Result::ok).collect()
        };

        let mut flushed = 0i64;
        for (row_id, queue_name, task_json) in rows {
            let res: redis::RedisResult<String> =
                con.xadd(&queue_name, "*", &[("task", task_json.as_str())]);
            if res.is_err() {
                break;
            }
            if let Ok(v) = serde_json::from_str::<serde_json::Value>(&task_json) {
                if let Some(cid) = v.get("connection_id").and_then(|x| x.as_str()) {
                    let _: redis::RedisResult<i64> =
                        con.sadd(crate::bridge::active_set_of(&queue_name), cid);
                }
            }
            let conn = self.conn.lock().unwrap();
            conn.execute("UPDATE fallback_bridge_tasks SET flushed=1 WHERE id=?1", [row_id])
                .expect("mark bridge task flushed");
            flushed += 1;
        }
        flushed
    }

    /// Replay pending raw events into the legacy cdc:* stream via XADD.
    pub fn drain_events(&self, con: &mut redis::Connection, maxlen: usize) -> i64 {
        let rows: Vec<(i64, String)> = {
            let conn = self.conn.lock().unwrap();
            let mut stmt = conn
                .prepare("SELECT id, event_json FROM fallback_events WHERE flushed=0 ORDER BY id")
                .unwrap();
            let rows = stmt
                .query_map([], |row| Ok((row.get::<_, i64>(0)?, row.get::<_, String>(1)?)))
                .unwrap();
            rows.filter_map(Result::ok).collect()
        };

        let mut flushed = 0i64;
        for (row_id, event_json) in rows {
            let fields: std::collections::HashMap<String, String> =
                match serde_json::from_str(&event_json) {
                    Ok(f) => f,
                    Err(_) => break,
                };
            // event_json stores {"stream_key": "...", "fields": {...}}
            let stream_key = fields.get("__stream_key").cloned().unwrap_or_default();
            let mut arg_pairs: Vec<(&str, &str)> = Vec::new();
            for (k, v) in fields.iter() {
                if k != "__stream_key" {
                    arg_pairs.push((k.as_str(), v.as_str()));
                }
            }
            let res: redis::RedisResult<String> = redis::cmd("XADD")
                .arg(&stream_key)
                .arg("MAXLEN")
                .arg("~")
                .arg(maxlen)
                .arg("*")
                .arg(&arg_pairs)
                .query(con);
            if res.is_err() {
                break;
            }
            let conn = self.conn.lock().unwrap();
            conn.execute("UPDATE fallback_events SET flushed=1 WHERE id=?1", [row_id])
                .expect("mark event flushed");
            flushed += 1;
        }
        flushed
    }

    pub fn queue_length(&self) -> i64 {
        let conn = self.conn.lock().unwrap();
        conn.query_row("SELECT COUNT(*) FROM fallback_events WHERE flushed=0", [], |r| r.get(0))
            .unwrap_or(0)
    }

    pub fn bridge_queue_length(&self) -> i64 {
        let conn = self.conn.lock().unwrap();
        conn.query_row("SELECT COUNT(*) FROM fallback_bridge_tasks WHERE flushed=0", [], |r| r.get(0))
            .unwrap_or(0)
    }
}
