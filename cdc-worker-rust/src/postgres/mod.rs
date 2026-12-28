// PostgreSQL for event format 2: row changes from logical replication (pgoutput), and a first
// load from a snapshot (POSTGRES_SNAPSHOT=1). Switched on with POSTGRES_CDC=1.
mod catalog;
mod client;
mod load;
mod log;
mod messages;
mod setup;
mod value;

use self::log::LogReader;
use crate::first_load::{self, LoadSettings, OpenReader, Plan, TableReader};
use crate::load_progress::LoadReporter;
use crate::once;
use crate::pipeline::{Pipeline, TableBook};
use crate::position::{may_start_at_end, no_position_error, SourceError, SourceState};
use crate::route_watch::{forget_lost, RouteWatch};
use crate::sources::{Services, SourceAssignment};
use client::{Client, Server};
use load::{PgTableReader, Snapshots};
use setup::{create_slot, drop_slot, find_slot, format_lsn, identify, object_name, parse_lsn};
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, Mutex};

const LOAD_SWITCH: &str = "POSTGRES_SNAPSHOT";

/// Whether this worker reads PostgreSQL. The Python worker must then leave it alone.
pub fn enabled() -> bool {
    crate::message::format2() && std::env::var("POSTGRES_CDC").is_ok_and(|v| v == "1")
}

pub fn run(source: &SourceAssignment, sv: &Services, stop: &Arc<AtomicBool>) -> Result<(), SourceError> {
    let id = source.source_id.as_str();
    let state = || SourceState { checkpoint: &sv.checkpoint, source_id: id };
    let name = object_name(id);
    let table_list = source.table_list();
    if table_list.is_empty() {
        crate::sources::wait_for_change(id, stop);
        return Ok(());
    }
    let loads = source.loads(LOAD_SWITCH);
    if !source.follow {
        let snapshots = Arc::new(Snapshots::new(Arc::new(Server::new(source, &name)?), false));
        return once::run_tables(source, sv, stop, LOAD_SWITCH, reader_of(snapshots));
    }
    if let Some(dropped_at) = source.dropped_slots.get(&name) {
        state().apply_slot_drop(dropped_at);
    }
    if state().position().is_none() && !loads && !may_start_at_end() {
        return Err(no_position_error(id, LOAD_SWITCH));
    }
    let server = Arc::new(Server::new(source, &name)?);
    let mut sql = server.connect(stop)?;
    setup::check_server(&mut sql)?;
    let partitioned = setup::check_tables(&mut sql, &table_list)?;
    sv.api.report_columns(id, catalog::column_ids(&mut sql, &table_list)?);
    let mut stream = server.connect_for_log(stop)?;
    let (system, timeline, end) = identify(&mut stream)?;
    let split = |s: String| s.split_once(':').map(|(system, timeline)| (system.to_string(), timeline.to_string()));
    let mut known = state().server().and_then(split);
    if known.as_ref().is_some_and(|(s, _)| *s != system) {
        known = None;
        state().give_up_position(SourceError::Unreadable(format!(
            "another server answers at this address than before, and log positions are only valid on one server. Point the source back to the old server, or start over with CDC_RELOAD_SOURCES={id}:<any new tag>"
        )))?;
    }
    let failed_over = known.is_some_and(|(_, t)| t != timeline);

    forget_lost(&sv.bridge, &state(), &table_list)?;
    // Before the slot, so that the slot sees every change of a published table.
    for (schema, table) in setup::publish(&mut sql, &name, &table_list, &partitioned)? {
        if state().forget_table_loads(&schema, &table) && loads {
            ::log::warn!("source {id}: {schema}.{table} was not published for a while; it is loaded again");
        } else if !loads && state().position().is_some() {
            ::log::warn!("source {id}: {schema}.{table} is new; only its changes from now on are copied, because {LOAD_SWITCH} is off");
        }
    }
    let mut begin = || {
        if state().begins_anew() {
            // An old slot would send the same log again.
            drop_slot(&mut sql, &name)?;
        }
        let slot = find_slot(&mut sql, &name)?;
        start_position(&state(), &mut stream, &name, slot, failed_over, end, loads)
    };
    let (start, exported) = begin().or_else(|e| state().give_up_position(e).and_then(|()| begin()))?;
    state().position_found();
    state().save_server(&format!("{system}:{timeline}"));
    let start_pos = [start, 0, 0];
    let epoch = state().epoch();

    let plan = if loads { first_load::plan(&sv.bridge, &state(), &table_list, epoch, start_pos)? } else { Plan::default() };
    LoadReporter::new(source, sv).send_all(sv, &state(), &table_list)?;
    let book = Arc::new(TableBook::new(sv, id, &source.tenant_id, epoch));
    let safe_pos = Arc::new(Mutex::new(start_pos));
    let watch = RouteWatch::new(table_list.clone(), loads, plan.planned.clone());
    let pipeline = Pipeline::new(sv, id, &source.tenant_id, book.clone(), safe_pos.clone(), table_list, watch);
    let load = if plan.is_empty() {
        None
    } else {
        let snapshots = Arc::new(Snapshots::new(server.clone(), true));
        // The exported snapshot ends with the next command on `stream`.
        if let Some(Err(e)) = exported.map(|name| snapshots.take_over(&name, stop)) {
            ::log::warn!("source {id}: the snapshot of the replication slot cannot be used ({e}); a new one is taken");
        }
        Some(first_load::start(sv, source, book, safe_pos.clone(), LoadSettings::from_env(LOAD_SWITCH), plan, reader_of(snapshots))?)
    };
    drop(sql);

    stream.start_copy(&format!("START_REPLICATION SLOT {name} LOGICAL {} (proto_version '1', publication_names '{name}')", format_lsn(start)))?;
    ::log::info!("source {id}: reading the PostgreSQL log from {}", format_lsn(start));
    LogReader::new(id, &sv.api, state(), &server, pipeline, safe_pos, source.tables(), start, stop.clone()).run(stream, load.as_ref())
}

fn reader_of(snapshots: Arc<Snapshots>) -> OpenReader {
    Box::new(move |stop| PgTableReader::open(&snapshots, stop).map(|r| Box::new(r) as Box<dyn TableReader>))
}

/// Where to read from, and the slot's snapshot when the slot was created just now. The
/// position is saved at once, so a crash cannot move it forward.
fn start_position(
    state: &SourceState,
    stream: &mut Client,
    name: &str,
    slot: Option<u64>,
    failed_over: bool,
    end: u64,
    loads: bool,
) -> Result<(u64, Option<String>), SourceError> {
    let id = state.source_id;
    let saved = state.position();
    let start = match (saved.as_deref().map(|s| (s, parse_lsn(s))), slot) {
        (None, None) => {
            let (start, snapshot) = create_slot(stream, name, loads)?;
            state.save_position(&format_lsn(start));
            return Ok((start, snapshot));
        }
        // Created by a run that ended before it could save the position
        (None, Some(confirmed)) => confirmed,
        (Some(_), None) => {
            return Err(SourceError::Unreadable(format!(
                "the replication slot {name} is gone, and with it the changes since the last run. Start over with CDC_RELOAD_SOURCES={id}:<any new tag>"
            )));
        }
        (Some((text, None)), _) => return Err(SourceError::Unreadable(format!("the saved position '{text}' is not a place in a PostgreSQL log"))),
        (Some(_), Some(confirmed)) if failed_over => {
            // The new primary may lack the last changes of the old one, so its positions are
            // not comparable with what was sent before.
            let epoch = state.next_epoch();
            ::log::warn!("source {id}: the server was replaced by its standby: going on from {} in epoch {epoch}. Changes that were lost in the failover stay in the copy until the source is reloaded", format_lsn(confirmed));
            confirmed
        }
        (Some((_, Some(saved))), Some(_)) if saved > end => {
            return Err(SourceError::Unreadable(format!(
                "the server's log ends at {}, before the saved position {}: was it restored from a backup? Start over with CDC_RELOAD_SOURCES={id}:<any new tag>",
                format_lsn(end),
                format_lsn(saved)
            )));
        }
        (Some((_, Some(saved))), Some(confirmed)) => {
            if confirmed > saved {
                ::log::warn!("source {id}: the replication slot is at {}, after the saved position {}; going on from the slot", format_lsn(confirmed), format_lsn(saved));
            }
            saved.max(confirmed)
        }
    };
    state.save_position(&format_lsn(start));
    Ok((start, None))
}
