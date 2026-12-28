// Mirrors cdc-workers/cdc_worker/metrics.py's CDCMetrics -- same metric
// names (cdc_events_total, cdc_stream_lag_seconds, etc.) so existing
// Grafana dashboards/alerts keep working unchanged. Also replicates
// tonight's O(n^2) rolling-throughput fix from the start (a VecDeque
// pruned from the front, not a full-list rebuild per event).
//
// 2026-08-28: tried a "hot slot" cache here to cut per-event allocation
// (see git history in this session's transcript) -- measured SLOWER
// (23.4K/sec vs 28.3K/sec) because it added more total mutex locks than
// it removed. Reverted to this simpler version. Honest negative result,
// not touching this again without new profiling evidence.
use std::collections::{HashMap, VecDeque};
use std::sync::atomic::{AtomicI64, AtomicU64, Ordering};
use std::sync::Mutex;
use std::time::{SystemTime, UNIX_EPOCH};

fn now_secs_f64() -> f64 {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs_f64()
}

#[derive(Default)]
struct Counter(AtomicU64);
impl Counter {
    fn inc(&self) {
        self.0.fetch_add(1, Ordering::Relaxed);
    }
    fn add(&self, n: u64) {
        self.0.fetch_add(n, Ordering::Relaxed);
    }
    fn get(&self) -> u64 {
        self.0.load(Ordering::Relaxed)
    }
}

pub struct Metrics {
    events_total: Mutex<HashMap<(String, String, String, String), Counter>>, // tenant, source, stream, op
    stream_lag_seconds: Mutex<HashMap<(String, String, String), f64>>,
    stream_throughput: Mutex<HashMap<(String, String, String), VecDeque<f64>>>,
    // (timestamp, event count) buckets fed by record_batch(); added to the
    // per-event deque above when rendering cdc_stream_throughput_per_second.
    batch_throughput: Mutex<HashMap<(String, String, String), VecDeque<(f64, u64)>>>,
    errors_total: Mutex<HashMap<(String, String, String), Counter>>,
    snapshot_docs: Mutex<HashMap<(String, String), Counter>>, // tenant, source: initial-load documents sent
    snapshot_done: Mutex<HashMap<(String, String), bool>>,
    checkpoint_age_seconds: Mutex<HashMap<(String, String), f64>>,
    fallback_queue_length: AtomicI64,
    fallback_bridge_queue_length: AtomicI64,
}

impl Metrics {
    pub fn new() -> Self {
        Self {
            events_total: Mutex::new(HashMap::new()),
            stream_lag_seconds: Mutex::new(HashMap::new()),
            stream_throughput: Mutex::new(HashMap::new()),
            batch_throughput: Mutex::new(HashMap::new()),
            errors_total: Mutex::new(HashMap::new()),
            snapshot_docs: Mutex::new(HashMap::new()),
            snapshot_done: Mutex::new(HashMap::new()),
            checkpoint_age_seconds: Mutex::new(HashMap::new()),
            fallback_queue_length: AtomicI64::new(0),
            fallback_bridge_queue_length: AtomicI64::new(0),
        }
    }

    pub fn record_event(&self, tenant: &str, source: &str, schema: &str, table: &str, op: &str, ts_ms: i64) {
        let stream = format!("{}.{}", schema, table);
        let key = (tenant.to_string(), source.to_string(), stream.clone(), op.to_string());
        self.events_total.lock().unwrap().entry(key).or_default().inc();

        let lag = (now_secs_f64() * 1000.0 - ts_ms as f64) / 1000.0;
        let lag_key = (tenant.to_string(), source.to_string(), stream.clone());
        self.stream_lag_seconds.lock().unwrap().insert(lag_key.clone(), lag);

        let now = now_secs_f64();
        let mut tp = self.stream_throughput.lock().unwrap();
        let bucket = tp.entry(lag_key).or_default();
        bucket.push_back(now);
        while let Some(&front) = bucket.front() {
            if now - front >= 1.0 {
                bucket.pop_front();
            } else {
                break;
            }
        }
    }

    /// Batch variant of record_event() for high-rate paths (the oplog reader):
    /// ONE set of mutex locks + string allocations per chunk instead of per
    /// event. `counts` = (op, n) per operation; `last_ts_ms` = newest event time.
    pub fn record_batch(&self, tenant: &str, source: &str, schema: &str, table: &str, counts: &[(&str, u64)], last_ts_ms: i64) {
        let total: u64 = counts.iter().map(|(_, n)| *n).sum();
        if total == 0 {
            return;
        }
        let stream = format!("{}.{}", schema, table);
        {
            let mut ev = self.events_total.lock().unwrap();
            for (op, n) in counts {
                if *n > 0 {
                    ev.entry((tenant.to_string(), source.to_string(), stream.clone(), op.to_string())).or_default().add(*n);
                }
            }
        }
        let lag_key = (tenant.to_string(), source.to_string(), stream);
        let now = now_secs_f64();
        let lag = (now * 1000.0 - last_ts_ms as f64) / 1000.0;
        self.stream_lag_seconds.lock().unwrap().insert(lag_key.clone(), lag);
        let mut tp = self.batch_throughput.lock().unwrap();
        let bucket = tp.entry(lag_key).or_default();
        bucket.push_back((now, total));
        while let Some(&(t, _)) = bucket.front() {
            if now - t >= 1.0 {
                bucket.pop_front();
            } else {
                break;
            }
        }
    }

    pub fn record_error(&self, tenant: &str, source: &str, error_type: &str) {
        let key = (tenant.to_string(), source.to_string(), error_type.to_string());
        self.errors_total.lock().unwrap().entry(key).or_default().inc();
    }

    pub fn record_snapshot_docs(&self, tenant: &str, source: &str, n: u64) {
        let key = (tenant.to_string(), source.to_string());
        self.snapshot_docs.lock().unwrap().entry(key).or_default().add(n);
    }

    pub fn set_snapshot_done(&self, tenant: &str, source: &str, done: bool) {
        self.snapshot_done.lock().unwrap().insert((tenant.to_string(), source.to_string()), done);
    }

    pub fn update_checkpoint_age(&self, tenant: &str, source: &str, last_flush_epoch_secs: f64) {
        let age = now_secs_f64() - last_flush_epoch_secs;
        self.checkpoint_age_seconds
            .lock()
            .unwrap()
            .insert((tenant.to_string(), source.to_string()), age);
    }

    pub fn set_fallback_length(&self, n: i64) {
        self.fallback_queue_length.store(n, Ordering::Relaxed);
    }

    pub fn set_fallback_bridge_length(&self, n: i64) {
        self.fallback_bridge_queue_length.store(n, Ordering::Relaxed);
    }

    pub fn render_prometheus(&self) -> String {
        let mut out = String::new();
        out.push_str("# HELP cdc_events_total Total CDC events processed\n# TYPE cdc_events_total counter\n");
        for ((tenant, source, stream, op), c) in self.events_total.lock().unwrap().iter() {
            out.push_str(&format!(
                "cdc_events_total{{op=\"{}\",source=\"{}\",stream=\"{}\",tenant=\"{}\"}} {}\n",
                op, source, stream, tenant, c.get()
            ));
        }
        out.push_str("# HELP cdc_stream_lag_seconds Consumer lag in seconds\n# TYPE cdc_stream_lag_seconds gauge\n");
        for ((tenant, source, stream), v) in self.stream_lag_seconds.lock().unwrap().iter() {
            out.push_str(&format!(
                "cdc_stream_lag_seconds{{source=\"{}\",stream=\"{}\",tenant=\"{}\"}} {}\n",
                source, stream, tenant, v
            ));
        }
        out.push_str("# HELP cdc_stream_throughput_per_second Rolling 1s throughput\n# TYPE cdc_stream_throughput_per_second gauge\n");
        let now = now_secs_f64();
        let batch_tp = self.batch_throughput.lock().unwrap();
        let mut seen: std::collections::HashSet<(String, String, String)> = std::collections::HashSet::new();
        for ((tenant, source, stream), bucket) in self.stream_throughput.lock().unwrap().iter() {
            let k = (tenant.clone(), source.clone(), stream.clone());
            let extra: u64 = batch_tp.get(&k).map(|b| b.iter().filter(|(t, _)| now - *t < 1.0).map(|(_, n)| *n).sum()).unwrap_or(0);
            seen.insert(k);
            out.push_str(&format!(
                "cdc_stream_throughput_per_second{{source=\"{}\",stream=\"{}\",tenant=\"{}\"}} {}\n",
                source, stream, tenant, bucket.len() as u64 + extra
            ));
        }
        for ((tenant, source, stream), bucket) in batch_tp.iter() {
            if seen.contains(&(tenant.clone(), source.clone(), stream.clone())) {
                continue;
            }
            let n: u64 = bucket.iter().filter(|(t, _)| now - *t < 1.0).map(|(_, n)| *n).sum();
            out.push_str(&format!(
                "cdc_stream_throughput_per_second{{source=\"{}\",stream=\"{}\",tenant=\"{}\"}} {}\n",
                source, stream, tenant, n
            ));
        }
        drop(batch_tp);
        out.push_str("# HELP cdc_errors_total Total errors\n# TYPE cdc_errors_total counter\n");
        for ((tenant, source, error_type), c) in self.errors_total.lock().unwrap().iter() {
            out.push_str(&format!(
                "cdc_errors_total{{error_type=\"{}\",source=\"{}\",tenant=\"{}\"}} {}\n",
                error_type, source, tenant, c.get()
            ));
        }
        out.push_str("# HELP cdc_snapshot_docs_total Initial-load documents sent\n# TYPE cdc_snapshot_docs_total counter\n");
        for ((tenant, source), c) in self.snapshot_docs.lock().unwrap().iter() {
            out.push_str(&format!("cdc_snapshot_docs_total{{source=\"{}\",tenant=\"{}\"}} {}\n", source, tenant, c.get()));
        }
        out.push_str("# HELP cdc_snapshot_done 1 when the initial load finished\n# TYPE cdc_snapshot_done gauge\n");
        for ((tenant, source), d) in self.snapshot_done.lock().unwrap().iter() {
            out.push_str(&format!("cdc_snapshot_done{{source=\"{}\",tenant=\"{}\"}} {}\n", source, tenant, *d as u8));
        }
        out.push_str("# HELP cdc_checkpoint_age_seconds Age of the last checkpoint flush\n# TYPE cdc_checkpoint_age_seconds gauge\n");
        for ((tenant, source), v) in self.checkpoint_age_seconds.lock().unwrap().iter() {
            out.push_str(&format!(
                "cdc_checkpoint_age_seconds{{source=\"{}\",tenant=\"{}\"}} {}\n",
                source, tenant, v
            ));
        }
        out.push_str("# HELP cdc_fallback_queue_length Pending fallback events\n# TYPE cdc_fallback_queue_length gauge\n");
        out.push_str(&format!("cdc_fallback_queue_length {}\n", self.fallback_queue_length.load(Ordering::Relaxed)));
        out.push_str("# HELP cdc_fallback_bridge_queue_length Pending fallback bridge tasks\n# TYPE cdc_fallback_bridge_queue_length gauge\n");
        out.push_str(&format!("cdc_fallback_bridge_queue_length {}\n", self.fallback_bridge_queue_length.load(Ordering::Relaxed)));
        out
    }
}

/// Serves /health and /metrics on the given port, matching the Python
/// worker's HTTP_PORT endpoints. Runs until the process exits.
pub fn start_http_server(port: u16, metrics: std::sync::Arc<Metrics>, worker_id: String) {
    let server = tiny_http::Server::http(format!("0.0.0.0:{}", port)).expect("bind metrics server");
    std::thread::spawn(move || {
        for request in server.incoming_requests() {
            let (status, body, content_type) = match request.url() {
                "/health" => (
                    200,
                    format!("{{\"status\": \"healthy\", \"worker_id\": \"{}\"}}", worker_id),
                    "application/json",
                ),
                "/metrics" => (200, metrics.render_prometheus(), "text/plain; version=0.0.4"),
                _ => (404, "not found".to_string(), "text/plain"),
            };
            let header = tiny_http::Header::from_bytes(&b"Content-Type"[..], content_type.as_bytes()).unwrap();
            let response = tiny_http::Response::from_string(body)
                .with_status_code(status)
                .with_header(header);
            let _ = request.respond(response);
        }
    });
}
