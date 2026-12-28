// Heartbeats of format 2: a message without rows that says how far a source has come, sent to
// its connections when nothing else would tell them.
use crate::bridge::{StagedTask, TransformBridge};
use crate::message::{Control, Pos, Stamp};
use crate::sources::Services;
use std::collections::BTreeSet;
use std::sync::Arc;
use std::time::{Duration, Instant};

fn interval() -> Duration {
    let secs = std::env::var("CDC_HEARTBEAT_S").ok().and_then(|v| v.parse().ok()).unwrap_or(10);
    Duration::from_secs(std::cmp::max(secs, 1))
}

pub struct Heartbeat {
    bridge: Arc<TransformBridge>,
    redis_client: redis::Client,
    con: Option<redis::Connection>,
    source_id: String,
    /// (schema, table) whose connections are told
    tables: Vec<(String, String)>,
    every: Duration,
    last_sent: Instant,
    last_pos: Pos,
}

impl Heartbeat {
    pub fn new(sv: &Services, source_id: &str, tables: Vec<(String, String)>) -> Self {
        Self {
            bridge: sv.bridge.clone(),
            redis_client: sv.redis_client.clone(),
            con: None,
            source_id: source_id.to_string(),
            tables,
            every: interval(),
            last_sent: Instant::now(),
            last_pos: [0; 3],
        }
    }

    /// Tables that turn up while running, when a source copies everything it has.
    pub fn add_table(&mut self, schema: &str, table: &str) {
        if !self.tables.iter().any(|(s, t)| s == schema && t == table) {
            self.tables.push((schema.to_string(), table.to_string()));
        }
    }

    /// Sends one heartbeat per connection if the interval has passed and the position moved.
    /// A failure is not repeated: the next heartbeat says the same and more.
    pub fn send_if_due(&mut self, stamp: &Stamp, ts: i64) {
        if self.last_sent.elapsed() < self.every || stamp.safe_pos <= self.last_pos {
            return;
        }
        self.last_sent = Instant::now();
        if let Err(e) = self.send(stamp, ts) {
            log::warn!("source {}: heartbeat not sent: {}", self.source_id, e);
            return;
        }
        self.last_pos = stamp.safe_pos;
    }

    fn send(&mut self, stamp: &Stamp, ts: i64) -> Result<(), String> {
        let mut streams = BTreeSet::new();
        for (schema, table) in &self.tables {
            streams.extend(self.bridge.route_streams(&self.source_id, schema, table)?);
        }
        let tasks: Vec<StagedTask> =
            streams.iter().map(|(stream, connection)| StagedTask::for_connection(connection, stream, Control::Heartbeat, stamp, ts)).collect();
        if self.con.is_none() {
            self.con = Some(self.redis_client.get_connection().map_err(|e| e.to_string())?);
        }
        let con = self.con.as_mut().ok_or("no redis connection")?;
        let sent = self.bridge.add(con, &tasks);
        if sent.is_err() {
            self.con = None;
        }
        sent.map(|_| ())
    }
}
