// Copies the tables of a source that nobody follows: no log is read, so the server needs neither
// a log nor a slot nor the right to read them.
use crate::first_load::{self, LoadSettings, OpenReader};
use crate::load_progress::LoadReporter;
use crate::mongo_connector::SourceConfig;
use crate::mongo_oplog::shape::SchemaBook;
use crate::mongo_oplog::{snapshot, snapshot_thread};
use crate::pipeline::{events_per_message, TableBook};
use crate::position::{SourceError, SourceState};
use crate::route_watch::{forget_lost, RouteWatch};
use crate::sources::{Services, SourceAssignment};
use std::collections::HashSet;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

/// Loads what is not loaded yet, then waits until `stop` is set or a connection needs a load.
pub fn run_tables(source: &SourceAssignment, sv: &Services, stop: &Arc<AtomicBool>, switch: &str, open: OpenReader) -> Result<(), SourceError> {
    let id = source.source_id.as_str();
    let state = SourceState { checkpoint: &sv.checkpoint, source_id: id };
    let tables = source.table_list();
    forget_lost(&sv.bridge, &state, &tables)?;
    let (epoch, place) = (state.epoch(), state.next_place_without_log());
    let plan = first_load::plan(&sv.bridge, &state, &tables, epoch, place)?;
    state.position_found();
    LoadReporter::new(source, sv).send_all(sv, &state, &tables)?;
    log::info!("source {id}: copying its tables without following changes");
    let mut watch = RouteWatch::new(tables, true, plan.planned.clone());
    let load = if plan.is_empty() {
        None
    } else {
        let book = Arc::new(TableBook::new(sv, id, &source.tenant_id, epoch));
        let settings = LoadSettings { settle: Duration::ZERO, ..LoadSettings::from_env(switch) };
        Some(first_load::start(sv, source, book, Arc::new(Mutex::new(place)), settings, plan, open)?)
    };
    while !stop.load(Ordering::SeqCst) && !watch.restart_needed(&sv.bridge, &state) {
        if let Some(load) = &load {
            load.check()?;
        }
        std::thread::sleep(Duration::from_millis(200));
    }
    Ok(())
}

pub fn run_mongo(source: &SourceConfig, sv: &Services, stop: &Arc<AtomicBool>, reporter: LoadReporter) -> Result<(), SourceError> {
    let id = source.source_id.as_str();
    let state = SourceState { checkpoint: &sv.checkpoint, source_id: id };
    let db = source.database_name.as_str();
    let collections: Vec<String> = source.assigned_tables.iter().filter(|(d, _)| d == db).map(|(_, c)| c.clone()).collect();
    let tables: Vec<_> = collections.iter().map(|c| (db.to_string(), c.clone())).collect();
    let routed = forget_lost(&sv.bridge, &state, &tables)?;
    let gone_before = sv.bridge.times_gone(&source.source_id);
    let place = state.next_place_without_log();
    let loading = snapshot::is_pending(&sv.bridge, &state, db, &collections)?;
    state.position_found();
    reporter.send_all(sv, &state, &tables)?;
    log::info!("source {id}: copying its collections without following changes");
    let failed = Arc::new(Mutex::new(None));
    if loading {
        snapshot_thread::spawn(snapshot::SnapshotCtx {
            src_id: id.to_string(),
            tenant_id: source.tenant_id.clone(),
            db: db.to_string(),
            login: source.login.clone(),
            collections,
            bridge: sv.bridge.clone(),
            redis_client: sv.redis_client.clone(),
            checkpoint: sv.checkpoint.clone(),
            metrics: sv.metrics.clone(),
            events_per_task: events_per_message(),
            pos: place,
            gone_before,
            safe_pos: Arc::new(move || place),
            book: Some(Arc::new(SchemaBook::new(sv.registry.clone(), state.epoch()))),
            reporter,
            failed: failed.clone(),
            ended: Arc::default(),
            pace: source.pace,
        });
    }
    let mut watch = RouteWatch::new(tables, true, if loading { routed } else { HashSet::new() });
    while !stop.load(Ordering::SeqCst) && !watch.restart_needed(&sv.bridge, &state) {
        if let Some(e) = failed.lock().unwrap().take() {
            return Err(e);
        }
        std::thread::sleep(Duration::from_millis(200));
    }
    Ok(())
}
