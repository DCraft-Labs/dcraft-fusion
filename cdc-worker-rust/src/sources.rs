// Which sources this worker reads, and keeping each of them running.
use crate::bridge::TransformBridge;
use crate::checkpoint::LocalCheckpointManager;
use crate::config::Config;
use crate::control_plane::ControlPlane;
use crate::fallback::FallbackQueue;
use crate::load_progress::LoadReporter;
use crate::message::format2;
use crate::metrics::Metrics;
use crate::position::{KeyRange, SourceError, SourceState};
use crate::publisher::RedisStreamPublisher;
use crate::routing::RoutingTable;
use crate::schema::SchemaRegistry;
use crate::mongo_login::MongoOptions;
use crate::tunnel::{self, Tunnel};
use crate::{legacy, mongo_change_stream, mongo_connector, mongo_oplog, mysql, netguard, once, postgres};
use serde::Deserialize;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const DISCOVERY_INTERVAL: Duration = Duration::from_secs(20);
/// A run that lasted this long counts as healthy.
const HEALTHY_AFTER: Duration = Duration::from_secs(60);
/// A stopped source is tried again this often, so that it resumes by itself once someone has
/// fixed the cause. If nothing changed it stops at the same place and loses nothing.
const STOPPED_RECHECK: Duration = Duration::from_secs(300);

/// What every source needs. Cheap to clone.
#[derive(Clone)]
pub struct Services {
    pub cfg: Arc<Config>,
    pub api: ControlPlane,
    pub checkpoint: Arc<LocalCheckpointManager>,
    pub fallback: Arc<FallbackQueue>,
    pub publisher: Arc<RedisStreamPublisher>,
    pub bridge: Arc<TransformBridge>,
    pub registry: Arc<SchemaRegistry>,
    pub routing_table: Arc<RoutingTable>,
    pub metrics: Arc<Metrics>,
    pub redis_client: redis::Client,
}

#[derive(Clone, Debug, Deserialize, PartialEq)]
pub struct AssignedTable {
    pub schema_name: String,
    pub table_name: String,
}

/// A request to load one table of one connection again.
#[derive(Clone, Debug, Deserialize, PartialEq)]
pub struct TableReload {
    pub connection_id: String,
    pub schema_name: String,
    pub table_name: String,
    /// a new value means: do it
    pub tag: String,
    #[serde(flatten)]
    pub keys: KeyRange,
}

#[derive(Clone, Deserialize, PartialEq)]
pub struct SourceAssignment {
    pub source_id: String,
    pub connector_type: String,
    pub host: String,
    pub port: u16,
    pub database_name: String,
    pub username: String,
    pub password: String,
    pub bank_id: String,
    pub tenant_id: String,
    #[serde(default)]
    pub assigned_tables: Vec<AssignedTable>,
    #[serde(default)]
    pub mongo: MongoOptions,
    #[serde(default)]
    pub ssl_enabled: Option<bool>,
    #[serde(default)]
    pub ssl_config: Option<serde_json::Value>,
    #[serde(default)]
    pub ssh_config: Option<serde_json::Value>,
    /// Open while the source is read, when it has one.
    #[serde(skip)]
    pub tunnel: Option<Arc<Tunnel>>,
    /// PostgreSQL: slot name -> when the control plane dropped it
    #[serde(default)]
    pub dropped_slots: HashMap<String, String>,
    /// The control plane leaves the first load of this source to this worker (its setting
    /// CAPTURE_FIRST_LOAD) and waits for its reports.
    #[serde(default)]
    pub first_load: bool,
    /// The last reload that somebody asked for. A new value means: load the tables again.
    #[serde(default)]
    pub reload: Option<String>,
    #[serde(default)]
    pub table_reloads: Vec<TableReload>,
    /// false: every connection copies only once, so nobody needs the changes
    #[serde(default = "yes")]
    pub follow: bool,
    /// connections that get only changes, not the rows that exist already
    #[serde(default)]
    pub without_first_copy: Vec<String>,
    /// Changes when somebody decided about a change of a table for which this source stopped.
    #[serde(default)]
    pub decided: String,
    /// How gently to load, see `pace`.
    #[serde(default)]
    pub page_pause_ms: u64,
    #[serde(default)]
    pub slow_page_ms: Option<u64>,
}

fn yes() -> bool {
    true
}

impl SourceAssignment {
    /// Where to connect to. The name in a certificate is still that of `host`.
    pub fn address(&self) -> (&str, u16) {
        self.tunnel.as_ref().map_or((self.host.as_str(), self.port), |t| ("127.0.0.1", t.port))
    }

    /// Whether to load the rows that exist already. `switch` turns it on for a control plane
    /// that does not give first loads to this worker.
    pub fn loads(&self, switch: &str) -> bool {
        self.first_load || std::env::var(switch).is_ok_and(|v| v == "1" || v.eq_ignore_ascii_case("true"))
    }

    /// The tables to copy, in a fixed order.
    pub fn table_list(&self) -> Vec<(String, String)> {
        let mut tables: Vec<_> = self.tables().into_iter().collect();
        tables.sort();
        tables
    }

    pub fn tables(&self) -> HashSet<(String, String)> {
        self.assigned_tables.iter().map(|t| (t.schema_name.clone(), t.table_name.clone())).collect()
    }
}

fn fetch(sv: &Services) -> Result<Vec<SourceAssignment>, String> {
    let path = format!("/workers/{}/sources", sv.cfg.worker_id);
    sv.api.get(&path, &[]).map(Option::unwrap_or_default)
}

/// A source with a running thread.
struct Running {
    assignment: Arc<Mutex<Option<SourceAssignment>>>,
    /// tells the current run to end; it is started again with the new assignment
    stop: Arc<AtomicBool>,
    thread: std::thread::JoinHandle<()>,
}

/// Follows the control plane: starts new sources, and in format 2 also restarts a source whose
/// tables or settings changed and stops one that is no longer assigned (its position is kept).
pub fn run_all(sv: Services) {
    let mut running: HashMap<String, Running> = HashMap::new();
    loop {
        match fetch(&sv) {
            Ok(sources) => follow(&sv, &mut running, sources),
            Err(e) => log::error!("could not fetch the assigned sources: {e}"),
        }
        std::thread::sleep(DISCOVERY_INTERVAL);
    }
}

fn follow(sv: &Services, running: &mut HashMap<String, Running>, sources: Vec<SourceAssignment>) {
    if format2() {
        running.retain(|_, r| !r.thread.is_finished());
        for (id, r) in running.iter() {
            if !sources.iter().any(|s| &s.source_id == id) && r.assignment.lock().unwrap().take().is_some() {
                log::info!("source {id}: no longer assigned, stopping");
                r.stop.store(true, Ordering::SeqCst);
            }
        }
    }
    for source in sources {
        let id = source.source_id.clone();
        if let Some(r) = running.get(&id) {
            let mut current = r.assignment.lock().unwrap();
            if format2() && current.as_ref() != Some(&source) {
                log::info!("source {id}: its tables or settings changed, restarting");
                *current = Some(source);
                r.stop.store(true, Ordering::SeqCst);
            }
            continue;
        }
        log::info!("source {id} assigned (connector_type={}, {} table(s))", source.connector_type, source.assigned_tables.len());
        let assignment = Arc::new(Mutex::new(Some(source)));
        let stop = Arc::new(AtomicBool::new(false));
        let (sv, a, s) = (sv.clone(), assignment.clone(), stop.clone());
        let thread = std::thread::spawn(move || supervise(&sv, &a, &s));
        running.insert(id, Running { assignment, stop, thread });
    }
}

fn supervise(sv: &Services, assignment: &Mutex<Option<SourceAssignment>>, stop: &Arc<AtomicBool>) {
    let mut attempt = 0i32;
    let mut failing_since = Instant::now();
    let mut stopped = false;
    loop {
        stop.store(false, Ordering::SeqCst);
        let Some(source) = assignment.lock().unwrap().clone() else {
            return;
        };
        let id = &source.source_id;
        let reachable = netguard::check(&source);
        if reachable.is_ok() && !source.first_load && !tunnel::is_wanted(&source) && legacy::why_not(&source).is_none() {
            if let Some(run_legacy) = legacy::runner(&source, sv) {
                return run_legacy(&source, sv);
            }
        }
        let started = Instant::now();
        let result = std::thread::scope(|scope| {
            let run = scope.spawn(|| reachable.and_then(|()| run_once(&source, sv, stop)));
            while stopped && !run.is_finished() {
                if started.elapsed() > HEALTHY_AFTER {
                    report(sv, id, "running", "");
                    stopped = false;
                }
                std::thread::sleep(Duration::from_millis(500));
            }
            run.join().unwrap_or_else(|_| Err(SourceError::Retry("the reader panicked".to_string())))
        });
        if stop.load(Ordering::SeqCst) {
            continue;
        }
        let result = result.or_else(|e| start_over_if_asked(sv, id, e));
        let wait = match result {
            Ok(()) => {
                log::info!("source {id}: the reader ended, starting it again");
                Duration::from_secs(1)
            }
            Err(SourceError::Stop(e) | SourceError::Unreadable(e)) => {
                log::error!("source {id} STOPPED: {e}");
                sv.metrics.record_error(&source.tenant_id, id, "source_stopped");
                report(sv, id, "stopped", &e);
                stopped = true;
                STOPPED_RECHECK
            }
            Err(SourceError::Retry(e)) => {
                sv.metrics.record_error(&source.tenant_id, id, "connector_error");
                attempt = if started.elapsed() > HEALTHY_AFTER { 1 } else { attempt + 1 };
                if attempt == 1 {
                    failing_since = Instant::now();
                }
                let failing = failing_since.elapsed().as_secs();
                if failing >= sv.cfg.source_failing_alert_seconds {
                    report(sv, id, "stopped", &format!("this source could not be read for {} minutes. It is tried again all the time, and goes on where it was. The last error: {e}", failing / 60));
                    stopped = true;
                }
                let secs = (sv.cfg.source_retry_backoff_base_seconds * 2f64.powi((attempt - 1).min(16))).min(sv.cfg.source_retry_backoff_max_seconds);
                log::error!("source {id}: {e}; trying again in {secs:.0}s (attempt {attempt})");
                Duration::from_secs_f64(secs)
            }
        };
        let until = Instant::now() + wait;
        while Instant::now() < until && !stop.load(Ordering::SeqCst) {
            std::thread::sleep(Duration::from_millis(200));
        }
    }
}

/// A log that cannot be read on ends the source, unless the reload that was asked for has only
/// now run into it: then the source starts over.
fn start_over_if_asked(sv: &Services, source_id: &str, error: SourceError) -> Result<(), SourceError> {
    let state = SourceState { checkpoint: &sv.checkpoint, source_id };
    if matches!(error, SourceError::Unreadable(_)) {
        state.log_is_unreadable();
        if state.is_reloading() {
            mongo_oplog::end_first_load(source_id);
        }
    }
    state.give_up_position(error)
}

/// Why each source is stopped, by its own fault.
static STOPPED: Mutex<BTreeMap<String, String>> = Mutex::new(BTreeMap::new());

fn assigned(sv: &Services) -> Vec<String> {
    fetch(sv).unwrap_or_default().into_iter().map(|s| s.source_id).collect()
}

/// Every source waits while Redis cannot be used, whatever it is doing.
pub fn redis_fails(sv: &Services, reason: &str) {
    assigned(sv).iter().for_each(|id| send_report(sv, id, "stopped", reason));
}

pub fn redis_works_again(sv: &Services) {
    for id in assigned(sv) {
        let own = STOPPED.lock().unwrap().get(&id).cloned();
        match own {
            Some(reason) => send_report(sv, &id, "stopped", &reason),
            None => send_report(sv, &id, "running", ""),
        }
    }
}

fn report(sv: &Services, source_id: &str, status: &str, reason: &str) {
    let mut stopped = STOPPED.lock().unwrap();
    match status {
        "stopped" => stopped.insert(source_id.to_string(), reason.to_string()),
        _ => stopped.remove(source_id),
    };
    drop(stopped);
    send_report(sv, source_id, status, reason);
}

fn send_report(sv: &Services, source_id: &str, status: &str, reason: &str) {
    let reason: String = reason.chars().take(2000).collect();
    sv.api.post_best_effort(&format!("/sources/{source_id}/capture-status"), &serde_json::json!({"status": status, "reason": reason}));
}

fn run_once(source: &SourceAssignment, sv: &Services, stop: &Arc<AtomicBool>) -> Result<(), SourceError> {
    let kind = source.connector_type.to_lowercase();
    if source.first_load {
        can_load(&kind)?;
    }
    sv.bridge.refresh(&source.source_id);
    let state = SourceState { checkpoint: &sv.checkpoint, source_id: &source.source_id };
    // Without tables there is nothing to begin: what comes next decides.
    if format2() && !source.assigned_tables.is_empty() && state.turns(source.follow) {
        mongo_oplog::end_first_load(&source.source_id);
        state.apply_following(source.follow);
    }
    state.apply_without_first_copy(&source.without_first_copy);
    if let Some(tag) = source.reload.as_deref().filter(|tag| !state.is_reloaded(tag)) {
        mongo_oplog::end_first_load(&source.source_id);
        state.apply_reload(tag);
    }
    let asked: Vec<_> = source.table_reloads.iter().filter(|r| !state.is_table_reloaded(r)).collect();
    if !asked.is_empty() {
        mongo_oplog::end_first_load(&source.source_id);
        asked.into_iter().for_each(|r| state.apply_table_reload(r));
    }
    state.apply_reload_request();
    if format2() && sv.routing_table.has_routes_for_source(&source.source_id) {
        return Err(SourceError::Stop(
            "a destination of this source reads the old cdc:* stream, which event format 2 does not feed. Run this source on a worker with CDC_EVENT_FORMAT=1".to_string(),
        ));
    }
    let read_here = match kind.as_str() {
        "mongodb" | "mongo" | "mysql" => true, // with format 1, too, where a tunnel is refused
        "mysql-binlog" | "mariadb" => format2(),
        "postgres" | "postgresql" => postgres::enabled(),
        _ => false,
    };
    if let Some(reason) = legacy::why_not(source) {
        return Err(SourceError::Stop(reason));
    }
    let mut source = source.clone();
    if read_here {
        source.tunnel = tunnel::open(&source)?;
    }
    let source = &source;
    match kind.as_str() {
        "mongodb" | "mongo" => {
            let config = mongo_connector::SourceConfig::new(source)?;
            // Without tables both readers would read all of them. With every connection paused the
            // position must stay where it is, so that nothing is missed.
            if format2() && !config.assigned_tables.iter().any(|(db, _)| db == &config.database_name) {
                wait_for_change(&source.source_id, stop);
                return Ok(());
            }
            if format2() && !source.follow {
                once::run_mongo(&config, sv, stop, LoadReporter::new(source, sv))
            } else if mongo_oplog::enabled() {
                mongo_oplog::run(&config, sv, stop, LoadReporter::new(source, sv))
            } else {
                mongo_change_stream::run(&config, sv, stop, LoadReporter::new(source, sv))
            }
        }
        "mysql" | "mysql-binlog" | "mariadb" if format2() => mysql::run(source, sv, stop),
        "postgres" | "postgresql" if postgres::enabled() => postgres::run(source, sv, stop),
        other => {
            log::warn!("source {}: connector_type={} is not read by this worker (the Python worker may read it)", source.source_id, other);
            wait_until(stop);
            Ok(())
        }
    }
}

/// The control plane counts on this worker for the first load. If it cannot do that, going on
/// would leave out every row that exists already, and nothing else would load them.
fn can_load(kind: &str) -> Result<(), SourceError> {
    let missing = if !format2() {
        "CDC_EVENT_FORMAT=2"
    } else if kind.starts_with("postgres") && !postgres::enabled() {
        "POSTGRES_CDC=1"
    } else {
        return Ok(());
    };
    Err(SourceError::Stop(format!(
        "the control plane leaves the first load of {kind} sources to this worker (CAPTURE_FIRST_LOAD), which needs {missing} here. Set it, or take the type out of CAPTURE_FIRST_LOAD, and restart this worker"
    )))
}

/// For a source without tables: waits until the control plane assigns some.
pub fn wait_for_change(source_id: &str, stop: &AtomicBool) {
    log::warn!("source {source_id}: no table is assigned, nothing to read");
    wait_until(stop);
}

fn wait_until(stop: &AtomicBool) {
    while !stop.load(Ordering::SeqCst) {
        std::thread::sleep(Duration::from_secs(1));
    }
}
