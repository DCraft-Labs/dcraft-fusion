// MySQL and MariaDB for event format 2: row changes from the binary log, and a first load that
// records the log position before it reads (MYSQL_SNAPSHOT=1).
//
// A MariaDB source can move to another server of the same replication setup: the saved global
// transaction ids tell the place in the new server's log, and a new epoch begins there.
mod connect;
mod layout;
mod load;
mod log;
mod mariadb;
mod statement;
mod tables;
mod value;

use crate::first_load::{self, LoadSettings, OpenReader, Plan, TableReader};
use crate::load_progress::LoadReporter;
use crate::once;
use crate::pipeline::{Pipeline, TableBook};
use crate::position::{may_start_at_end, no_position_error, SourceError, SourceState};
use crate::route_watch::{forget_lost, RouteWatch};
use crate::sources::{Services, SourceAssignment};
use ::mysql::prelude::Queryable;
use ::mysql::{BinlogRequest, BinlogStream, Conn};
use mysql_common::binlog::events::EventData;
use connect::{charsets, check_log_holds, check_server, current_position, gtids_at, gtids_in_log, source_error, LogPos, Server, ServerFacts, BY_GTID};
use load::MysqlTableReader;
use self::log::{LogReader, FILE_START};
use sha2::{Digest, Sha256};
use std::collections::HashSet;
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, Mutex};
use tables::Tables;

const LOAD_SWITCH: &str = "MYSQL_SNAPSHOT";

/// The replica id this worker uses towards MySQL: the same for one source every time, so a
/// restart replaces the old connection. Matches the Python worker.
pub fn server_id(source_id: &str) -> u32 {
    let digest = Sha256::digest(source_id.as_bytes());
    u32::from_be_bytes([digest[0], digest[1], digest[2], digest[3]])
}

pub fn run(source: &SourceAssignment, sv: &Services, stop: &Arc<AtomicBool>) -> Result<(), SourceError> {
    let id = source.source_id.as_str();
    let state = SourceState { checkpoint: &sv.checkpoint, source_id: id };
    let table_list = source.table_list();
    if table_list.is_empty() {
        crate::sources::wait_for_change(id, stop);
        return Ok(());
    }
    let loads = source.loads(LOAD_SWITCH);
    let server = Arc::new(Server::new(source)?);
    let open: OpenReader = {
        let server = server.clone();
        Box::new(move |_| MysqlTableReader::open(&server).map(|r| Box::new(r) as Box<dyn TableReader>))
    };
    if !source.follow {
        return once::run_tables(source, sv, stop, LOAD_SWITCH, open);
    }
    let mut conn = server.connect()?;
    let facts = check_server(&mut conn)?;
    let mut found = begin(&state, &server, &mut conn, &facts, loads);
    if let Err(e) = found {
        state.give_up_position(e)?;
        found = begin(&state, &server, &mut conn, &facts, loads);
    }
    let (start, stream) = found?;
    state.position_found();
    let start_pos = start.as_pos()?;
    let epoch = state.epoch();

    forget_lost(&sv.bridge, &state, &table_list)?;
    let plan = if loads { first_load::plan(&sv.bridge, &state, &table_list, epoch, start_pos)? } else { Plan::default() };
    LoadReporter::new(source, sv).send_all(sv, &state, &table_list)?;
    let book = Arc::new(TableBook::new(sv, id, &source.tenant_id, epoch));
    let safe_pos = Arc::new(Mutex::new(start_pos));
    let watch = RouteWatch::new(table_list.clone(), loads, plan.planned.clone());
    let pipeline = Pipeline::new(sv, id, &source.tenant_id, book.clone(), safe_pos.clone(), table_list, watch);
    let load = if plan.is_empty() {
        None
    } else {
        Some(first_load::start(sv, source, book, safe_pos, LoadSettings::from_env(LOAD_SWITCH), plan, open)?)
    };

    let assigned: HashSet<_> = source.tables();
    let tables = Tables::new(&server, state, assigned, charsets(&mut conn)?, facts.mariadb);
    if !facts.names_columns || facts.mariadb {
        tables.remember(&mut conn)?;
    }
    drop(conn);
    let stream = match stream {
        Some(found) => found,
        None => {
            let request = BinlogRequest::new(server_id(id)).with_filename(start.file.clone().into_bytes()).with_pos(start.pos);
            server.connect_for_log(None)?.get_binlog_stream(request).map_err(|e| source_error("ask for the log", e))?
        }
    };
    ::log::info!("source {id}: reading the MySQL log from {start}");
    LogReader::new(id, &sv.api, tables, pipeline, start)?.run(stream, stop, load.as_ref())
}

/// Finds the place to read from. Returns the stream, too, when the server had to look for it.
fn begin(state: &SourceState, server: &Server, conn: &mut Conn, facts: &ServerFacts, loads: bool) -> Result<(LogPos, Option<BinlogStream>), SourceError> {
    let id = state.source_id;
    let moved_from = state.server().filter(|known| *known != facts.identity);
    let mut start = match &moved_from {
        Some(known) => position_elsewhere(state, facts, known)?,
        None => start_position(state, conn, loads)?,
    };
    if state.is_reloading() && start.pos != BY_GTID {
        check_log_holds(conn, &start)?;
    }
    if facts.mariadb && start.gtids.is_none() {
        start.gtids = Some(gtids_at(conn, &start)?);
        state.save_position(&start.to_string());
    }
    let mut stream = None;
    if start.pos == BY_GTID {
        // Without this, a server that does not know them sends nothing and reports no error.
        let has = gtids_in_log(conn)?;
        if !start.gtids.as_ref().is_some_and(|gtids| gtids.are_in(&has)) {
            return Err(behind(state, &format!("its log has '{has}', and {start} was read")));
        }
        let (file, found) = find_by_gtid(server, state, &start)?;
        start.file = file;
        stream = Some(found);
        if moved_from.is_some() {
            // Positions of the new server say nothing about those of the old one.
            let epoch = state.next_epoch();
            state.save_position(&start.to_string());
            ::log::warn!("source {id}: another MariaDB server took over; reading on in its log at {start} in epoch {epoch}");
        }
    }
    state.save_server(&facts.identity);
    Ok((start, stream))
}

/// Where to go on when another server answers than before.
fn position_elsewhere(state: &SourceState, facts: &ServerFacts, known: &str) -> Result<LogPos, SourceError> {
    let id = state.source_id;
    let saved = state.position().and_then(|p| LogPos::parse(&p)).filter(|p| p.gtids.is_some());
    match saved.filter(|_| facts.may_replace(known)) {
        Some(saved) => Ok(LogPos { pos: BY_GTID, ..saved }),
        None => Err(SourceError::Unreadable(format!(
            "another server answers at this address than before, and it cannot be told where to go on in its log. Only MariaDB servers of one replication setup, each with its own server_id, can take over from one another. Point the source back to the old server, or start over with CDC_RELOAD_SOURCES={id}:<any new tag>"
        ))),
    }
}

/// Lets a MariaDB server find the transactions that follow. Returns the file they are in, and the
/// stream after the entry that named it.
fn find_by_gtid(server: &Server, state: &SourceState, start: &LogPos) -> Result<(String, BinlogStream), SourceError> {
    let request = BinlogRequest::new(server_id(state.source_id)).with_pos(FILE_START);
    let mut stream = server.connect_for_log(start.gtids.as_ref())?.get_binlog_stream(request).map_err(|e| source_error("ask for the log", e))?;
    loop {
        let event = stream.next().ok_or_else(|| SourceError::Retry("the server closed the log stream".to_string()))?;
        match event {
            Ok(event) => {
                if let Ok(Some(EventData::RotateEvent(r))) = event.read_data() {
                    return Ok((log::file_name(&event, r.name_raw()), stream));
                }
            }
            Err(::mysql::Error::MySqlError(e)) if e.message.contains("not in the master's binlog") && !e.message.contains("diverged") => {
                return Err(behind(state, &e.to_string()));
            }
            Err(e) => return Err(source_error("find the place to go on in the log", e)),
        }
    }
}

/// It may be a replica that has not caught up. If it never does, transactions were lost when it
/// took over, and only a person can decide what to do about them.
fn behind(state: &SourceState, why: &str) -> SourceError {
    let error = format!("this server does not have the last transactions that were read before ({why}). If it does not catch up, reload this source");
    if state.is_reloading() { SourceError::Unreadable(error) } else { SourceError::Retry(error) }
}

/// The saved place, or the end of the log on a first start. The latter is saved at once, so a
/// crash cannot move it forward.
fn start_position(state: &SourceState, conn: &mut Conn, loads: bool) -> Result<LogPos, SourceError> {
    if let Some(saved) = state.position() {
        let at = LogPos::parse(&saved).ok_or_else(|| SourceError::Unreadable(format!("the saved position '{saved}' is not a place in a MySQL log")))?;
        if state.server().is_some() {
            return Ok(at);
        }
        // Format 1 saved places inside transactions, where rows cannot be read without the
        // table description before them. A transaction never spans two files.
        ::log::warn!("source {}: first start in event format 2: reading {} again from its beginning", state.source_id, at.file);
        return Ok(LogPos { pos: FILE_START, gtids: None, ..at });
    }
    if !loads && !may_start_at_end() {
        return Err(no_position_error(state.source_id, LOAD_SWITCH));
    }
    // The rows of a transaction that is prepared now were logged before this place. The user
    // may lack the right to ask; then a later commit of one stops the source.
    if conn.query_first::<::mysql::Row, _>("XA RECOVER").is_ok_and(|row| row.is_some()) {
        return Err(SourceError::Retry("the server has prepared XA transactions; waiting until they are committed or rolled back".to_string()));
    }
    let at = current_position(conn)?;
    state.save_position(&at.to_string());
    Ok(at)
}
