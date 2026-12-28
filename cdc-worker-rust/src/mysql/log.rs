// Reads the binary log and gives its row changes to the pipeline.
//
// An entry that cannot be read ends the source with an error. The position of a change is the
// number of the log file, the end of its entry and a count inside the entry.
use super::connect::{source_error, LogPos};
use super::layout::Layout;
use super::mariadb::{self, TransactionStart};
use super::statement::{names_table, parse, renamed_columns, Statement};
use super::tables::Tables;
use super::value::{from_log, item};
use crate::control_plane::ControlPlane;
use crate::first_load::FirstLoad;
use crate::pipeline::{Change, Pipeline, Row};
use crate::position::SourceError;
use ::mysql::{BinlogStream, Error, Value as Sql};
use mysql_common::binlog::consts::{BinlogChecksumAlg, BinlogVersion, EventFlags, EventType};
use mysql_common::binlog::events::{Event, EventData, RowsEventData, TableMapEvent, TransactionPayloadEvent};
use mysql_common::binlog::row::BinlogRow;
use mysql_common::binlog::value::BinlogValue;
use mysql_common::binlog::EventStreamReader;
use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

/// The first entry of every log file.
pub const FILE_START: u64 = 4;
/// Rows of prepared XA transactions are kept in memory until they are committed.
const MAX_HELD_ROWS: usize = 1_000_000;
const HEARTBEAT_V2: u8 = 41;
/// MariaDB: annotated rows, checkpoint, GTID, GTID list, start of encryption. Its GTID entry is
/// read before these are left out.
const MARIADB_MARKS: std::ops::RangeInclusive<u8> = 160..=164;

/// The description of a copied table.
struct Described {
    map: TableMapEvent<'static>,
    /// MariaDB: columns whose values are compressed one by one
    packed: Vec<usize>,
}

struct HeldRow {
    layout: Arc<Layout>,
    before: Option<Row>,
    after: Option<Row>,
}

struct Prepared {
    rows: Vec<HeldRow>,
    /// where to read again from to see the transaction once more
    from: (u64, LogPos),
}

pub struct LogReader<'a> {
    source_id: &'a str,
    api: &'a ControlPlane,
    tables: Tables<'a>,
    pipeline: Pipeline<'a>,
    /// the end of the current entry
    at: LogPos,
    file_number: u64,
    /// the next item number inside the current entry
    item: u64,
    commit_ts: Option<i64>,
    /// MariaDB: the transaction being read
    transaction: Option<TransactionStart>,
    /// needed to read rows
    maps: HashMap<u64, Described>,
    /// reads the entries inside a compressed transaction
    inner: EventStreamReader,
    /// the XA transaction being read
    xa: Option<(String, Prepared)>,
    prepared: HashMap<String, Prepared>,
    last_boundary: (u64, LogPos),
}

/// The first entry of a connection comes before the one that says whether entries end with a
/// checksum. MariaDB adds one, which then looks like the end of the file name.
pub fn file_name(event: &Event, name: &[u8]) -> String {
    let mut entry = Vec::new();
    let known = matches!(event.footer().get_checksum_alg(), Ok(Some(BinlogChecksumAlg::BINLOG_CHECKSUM_ALG_CRC32))) || event.write(BinlogVersion::Version4, &mut entry).is_err();
    let name = match (entry.split_last_chunk::<4>(), name.split_last_chunk::<4>()) {
        (Some((body, sum)), Some((short, _))) if !known => {
            let mut crc = flate2::Crc::new();
            crc.update(body);
            if crc.sum() == u32::from_le_bytes(*sum) { short } else { name }
        }
        _ => name,
    };
    String::from_utf8_lossy(name).into_owned()
}

fn unreadable(at: &LogPos, e: impl std::fmt::Display) -> SourceError {
    SourceError::Unreadable(format!("the log entry that ends at {at} cannot be read: {e}"))
}

impl<'a> LogReader<'a> {
    pub fn new(source_id: &'a str, api: &'a ControlPlane, tables: Tables<'a>, pipeline: Pipeline<'a>, start: LogPos) -> Result<Self, SourceError> {
        let file_number = start.file_number()?;
        Ok(Self {
            source_id,
            api,
            tables,
            pipeline,
            last_boundary: (file_number, start.clone()),
            at: start,
            file_number,
            item: 0,
            commit_ts: None,
            transaction: None,
            maps: HashMap::new(),
            inner: EventStreamReader::new(BinlogVersion::Version4),
            xa: None,
            prepared: HashMap::new(),
        })
    }

    /// Reads until `stop` is set, or until the source has to start again (both end with Ok).
    pub fn run(&mut self, stream: BinlogStream, stop: &AtomicBool, load: Option<&FirstLoad>) -> Result<(), SourceError> {
        let result = self.read(stream, stop, load);
        // Also after an error: what was read before an unreadable entry still has to arrive.
        self.pipeline.flush()?;
        result
    }

    fn read(&mut self, mut stream: BinlogStream, stop: &AtomicBool, load: Option<&FirstLoad>) -> Result<(), SourceError> {
        // The server sends a heartbeat twice a second, so this loop also turns when nothing changes.
        while !stop.load(Ordering::SeqCst) {
            load.map_or(Ok(()), FirstLoad::check)?;
            if self.pipeline.tick()? {
                log::info!("source {}: a connection needs a first load, starting again", self.source_id);
                break;
            }
            match stream.next() {
                Some(Ok(event)) => self.outer(&event)?,
                None => return Err(SourceError::Retry("the server closed the log stream".to_string())),
                // After a lost connection the stream is over. If it goes on, the connection is
                // fine and the entry itself could not be read.
                Some(Err(Error::IoError(e))) if stream.next().is_some() => {
                    return Err(SourceError::Unreadable(format!("the log entry after {} cannot be read: {e}", self.at)));
                }
                Some(Err(e)) => return Err(source_error("read the log", e)),
            }
        }
        Ok(())
    }

    fn outer(&mut self, event: &Event) -> Result<(), SourceError> {
        let header = event.header();
        let kind = header.event_type_raw();
        // These three carry no place of their own, or an old one when reading starts inside a file.
        let marks_no_place = [EventType::FORMAT_DESCRIPTION_EVENT as u8, EventType::HEARTBEAT_EVENT as u8, HEARTBEAT_V2].contains(&kind);
        if !marks_no_place && kind != EventType::ROTATE_EVENT as u8 && header.log_pos() != 0 {
            self.advance(header.log_pos());
        }
        if [EventType::HEARTBEAT_EVENT as u8, HEARTBEAT_V2].contains(&kind) {
            self.pipeline.is_up_to_date();
        }
        self.item = 0;
        self.check_sum(event)?;
        if kind == EventType::FORMAT_DESCRIPTION_EVENT as u8 {
            let mut copy = Vec::new();
            self.inner = EventStreamReader::new(BinlogVersion::Version4);
            event.write(BinlogVersion::Version4, &mut copy).and_then(|()| self.inner.read(&copy[..])).map_err(|e| unreadable(&self.at, e))?;
            return Ok(());
        }
        self.entry(event)
    }

    /// The log gives the low 32 bits of a position. Files can be larger than that.
    fn advance(&mut self, low: u32) {
        let mut pos = self.at.pos & !0xFFFF_FFFF | low as u64;
        if pos < self.at.pos {
            pos += 1 << 32;
        }
        self.at.pos = pos;
    }

    fn check_sum(&self, event: &Event) -> Result<(), SourceError> {
        let Ok(Some(alg @ BinlogChecksumAlg::BINLOG_CHECKSUM_ALG_CRC32)) = event.footer().get_checksum_alg() else {
            return Ok(());
        };
        match event.checksum() {
            Some(sum) if u32::from_le_bytes(sum) != event.calc_checksum(alg) => Err(unreadable(&self.at, "its checksum is wrong")),
            _ => Ok(()),
        }
    }

    /// One entry of the log, or one inside a compressed transaction.
    fn entry(&mut self, event: &Event) -> Result<(), SourceError> {
        let translated = mariadb::translate(event).map_err(|e| unreadable(&self.at, e))?;
        let (event, packed) = translated.as_ref().map_or((event, &[][..]), |t| (&t.event, &t.packed[..]));
        let header = event.header();
        let kind = header.event_type_raw();
        let ts = header.timestamp() as i64 * 1000;
        let Some(data) = event.read_data().map_err(|e| unreadable(&self.at, e))? else {
            if kind == mariadb::GTID_ENTRY {
                return self.transaction_starts(event);
            }
            if kind == HEARTBEAT_V2 || MARIADB_MARKS.contains(&kind) || header.flags().contains(EventFlags::LOG_EVENT_IGNORABLE_F) {
                return Ok(());
            }
            return Err(unreadable(&self.at, format!("its type {kind} is not known")));
        };
        match data {
            EventData::GtidEvent(g) => self.commit_ts = commit_ms(g.immediate_commit_timestamp()),
            EventData::AnonymousGtidEvent(g) => self.commit_ts = commit_ms(g.0.immediate_commit_timestamp()),
            EventData::TableMapEvent(map) => {
                self.tables.describe(&map, (self.file_number, self.at.pos))?;
                if matches!(self.tables.get(map.table_id()), Some(Some(_))) {
                    self.maps.insert(map.table_id(), Described { map: map.into_owned(), packed: packed.to_vec() });
                }
            }
            EventData::RowsEvent(rows) => self.rows(&rows, ts)?,
            EventData::QueryEvent(q) => self.statement(&q.query(), &q.schema(), ts)?,
            EventData::XidEvent(_) => self.transaction_ends(ts)?,
            EventData::TransactionPayloadEvent(payload) => self.compressed(&payload)?,
            EventData::XaPrepareLogEvent(data) => self.xa_prepared(data.first() == Some(&1), ts)?,
            EventData::RotateEvent(r) => self.rotate(LogPos { file: file_name(event, &r.name_raw()), pos: r.position(), gtids: None }, header.log_pos() == 0 || ts == 0, ts)?,
            EventData::IncidentEvent(i) => {
                return Err(unreadable(&self.at, format!("the server reports that changes are missing from its log: {}", i.message())));
            }
            EventData::ExecuteLoadQueryEvent(_) => self.statement_changed_rows(&String::from_utf8_lossy(event.data()))?,
            EventData::PreGaWriteRowsEvent(_) | EventData::PreGaUpdateRowsEvent(_) | EventData::PreGaDeleteRowsEvent(_) => {
                return Err(unreadable(&self.at, "its row format is older than MySQL 5.1"));
            }
            // Marks, and helpers of statements that are checked themselves
            _ => {}
        }
        Ok(())
    }

    fn transaction_starts(&mut self, event: &Event) -> Result<(), SourceError> {
        let mut start = mariadb::transaction_start(event).ok_or_else(|| unreadable(&self.at, "it is too short"))?;
        if let Some(id) = start.xa.take() {
            self.xa = Some((id, Prepared { rows: Vec::new(), from: self.last_boundary.clone() }));
        }
        self.transaction = Some(start);
        Ok(())
    }

    fn compressed(&mut self, payload: &TransactionPayloadEvent) -> Result<(), SourceError> {
        let at = self.at.clone();
        let failed = |e: std::io::Error| unreadable(&at, e);
        let mut data = payload.decompressed().map_err(failed)?;
        while data.has_data_left().map_err(failed)? {
            match self.inner.read_decompressed(&mut data).map_err(failed)? {
                Some(event) => self.entry(&event)?,
                None => break,
            }
        }
        Ok(())
    }

    fn rotate(&mut self, to: LogPos, announced_only: bool, ts: i64) -> Result<(), SourceError> {
        self.file_number = to.file_number()?;
        self.at = LogPos { gtids: self.at.gtids.take(), ..to };
        self.tables.forget_ids();
        self.maps.clear();
        // The first rotate of a connection only names the file; it is not in the log.
        if announced_only { Ok(()) } else { self.boundary(ts) }
    }

    fn rows(&mut self, rows: &RowsEventData, ts: i64) -> Result<(), SourceError> {
        if rows.num_columns() == 0 {
            return Ok(()); // only marks the end of a statement
        }
        let layout = match self.tables.get(rows.table_id()) {
            Some(Some(layout)) => layout,
            Some(None) => return Ok(()),
            None => return Err(unreadable(&self.at, "it holds rows of a table that was not described before")),
        };
        let described = self.maps.remove(&rows.table_id()).ok_or_else(|| unreadable(&self.at, "the description of its table is missing"))?;
        let packed = &described.packed;
        let mut result = Ok(());
        for row in rows.rows(&described.map) {
            result = row
                .map_err(|e| e.to_string())
                .and_then(|(before, after)| Ok((to_row(&layout, packed, before)?, to_row(&layout, packed, after)?)))
                .map_err(|e| unreadable(&self.at, format!("{}.{}: {e}", layout.def.schema, layout.def.table)))
                .and_then(|(before, after)| self.row(HeldRow { layout: layout.clone(), before, after }, ts));
            if result.is_err() {
                break;
            }
        }
        self.maps.insert(rows.table_id(), described);
        result
    }

    fn row(&mut self, row: HeldRow, ts: i64) -> Result<(), SourceError> {
        let Some((_, xa)) = &mut self.xa else {
            return self.send(row, ts);
        };
        if xa.rows.len() >= MAX_HELD_ROWS {
            return Err(SourceError::Unreadable(format!("an XA transaction before {} changes more than {MAX_HELD_ROWS} rows, which is more than can be held until it is committed", self.at)));
        }
        xa.rows.push(row);
        Ok(())
    }

    fn send(&mut self, row: HeldRow, ts: i64) -> Result<(), SourceError> {
        let pos = item([self.file_number, self.at.pos, 0], self.item);
        let change = Change { before: row.before.as_ref(), after: row.after.as_ref() };
        self.item += self.pipeline.row(&row.layout.def, change, pos, self.commit_ts.unwrap_or(ts))?;
        Ok(())
    }

    fn statement(&mut self, sql: &str, schema: &str, ts: i64) -> Result<(), SourceError> {
        match parse(sql) {
            Statement::Begin | Statement::Mark => Ok(()),
            Statement::End => self.transaction_ends(ts),
            Statement::Other => self.commit(ts),
            Statement::XaStart(id) => {
                self.xa = Some((id, Prepared { rows: Vec::new(), from: self.last_boundary.clone() }));
                Ok(())
            }
            Statement::XaCommit(id) => {
                let Some(transaction) = self.prepared.remove(&id) else {
                    return Err(SourceError::Unreadable(format!(
                        "at {} an XA transaction is committed that was prepared before this source began to read, so its changes are not known. Reload this source",
                        self.at
                    )));
                };
                transaction.rows.into_iter().try_for_each(|row| self.send(row, ts))?;
                self.transaction_ends(ts)
            }
            Statement::XaRollback(id) => {
                self.prepared.remove(&id);
                self.transaction_ends(ts)
            }
            Statement::Truncate(named, table) => {
                let schema = named.as_deref().unwrap_or(schema);
                if self.tables.is_assigned(schema, &table) {
                    let layout = self.tables.current(schema, &table)?;
                    self.pipeline.truncate(&layout.def, item([self.file_number, self.at.pos, 0], self.item), ts)?;
                }
                self.commit(ts)
            }
            Statement::TableChange => {
                self.report_change(sql, schema);
                self.tables.changed((self.file_number, self.at.pos));
                self.maps.clear();
                // The position moves past the change before new column lists are saved, so an
                // old entry is never read with a new list.
                self.commit(ts)?;
                self.pipeline.flush()
            }
            Statement::RowChange => self.statement_changed_rows(sql),
        }
    }

    fn statement_changed_rows(&self, sql: &str) -> Result<(), SourceError> {
        match self.tables.assigned().find(|(_, table)| names_table(sql, table)) {
            Some((schema, table)) => Err(unreadable(
                &self.at,
                format!("it changes {schema}.{table} by a statement instead of rows. Some session has set binlog_format to STATEMENT or MIXED"),
            )),
            None => Ok(()),
        }
    }

    /// Lets the control plane show the change to the people who run this source.
    fn report_change(&self, sql: &str, schema: &str) {
        let renamed = renamed_columns(sql).filter(|(.., columns)| !columns.is_empty());
        for (assigned_schema, table) in self.tables.assigned().filter(|(_, table)| names_table(sql, table)) {
            log::warn!("source {}: a statement in {} changes the table {}.{}", self.source_id, schema, assigned_schema, table);
            let columns = renamed.as_ref().filter(|(named, altered, _)| {
                table.eq_ignore_ascii_case(altered) && assigned_schema.eq_ignore_ascii_case(named.as_deref().unwrap_or(schema))
            });
            let body = serde_json::json!({
                "source_id": self.source_id,
                "schema_name": assigned_schema,
                "table_name": table,
                "ddl_query": sql,
                "change_type": "ddl_detected",
                "renamed": columns.map(|(.., columns)| columns.as_slice()).unwrap_or_default(),
            });
            self.api.post_best_effort("/report-ddl-change", &body);
        }
    }

    fn xa_prepared(&mut self, one_phase: bool, ts: i64) -> Result<(), SourceError> {
        if let Some((id, transaction)) = self.xa.take() {
            if one_phase {
                transaction.rows.into_iter().try_for_each(|row| self.send(row, ts))?;
            } else {
                self.prepared.insert(id, transaction);
            }
        }
        self.transaction_ends(ts)
    }

    fn transaction_ends(&mut self, ts: i64) -> Result<(), SourceError> {
        if let Some(t) = &mut self.transaction {
            t.standalone = true;
        }
        self.commit(ts)
    }

    fn commit(&mut self, ts: i64) -> Result<(), SourceError> {
        // A table change can also stand inside a transaction (CREATE TABLE ... SELECT), which is
        // not complete before its commit.
        if let Some(t) = self.transaction.take_if(|t| t.standalone) {
            if let Some(gtids) = &mut self.at.gtids {
                gtids.add(t.gtid);
            }
        }
        let ts = self.commit_ts.take().unwrap_or(ts);
        self.xa = None;
        self.boundary(ts)
    }

    /// The end of a transaction: everything up to here was given to the pipeline.
    fn boundary(&mut self, ts: i64) -> Result<(), SourceError> {
        self.last_boundary = (self.file_number, self.at.clone());
        if self.at.pos > u32::MAX as u64 {
            return Ok(()); // the protocol cannot start reading that far into a file
        }
        // A prepared transaction may still be committed, and its rows are only in memory.
        let oldest = self.prepared.values().map(|p| &p.from).min_by_key(|(file, at)| (*file, at.pos));
        let resume = oldest.map_or(&self.at, |(_, at)| at).to_string();
        self.pipeline.boundary(resume, [self.file_number, self.at.pos, 0], ts)
    }
}

/// Microseconds from a GTID entry; 0 before MySQL 8.
fn commit_ms(micros: u64) -> Option<i64> {
    (micros > 0).then_some(micros as i64 / 1000)
}

fn to_row(layout: &Layout, packed: &[usize], row: Option<BinlogRow>) -> Result<Option<Row>, String> {
    let Some(row) = row else {
        return Ok(None);
    };
    if row.len() != layout.columns.len() {
        return Err(format!("the row holds {} of {} columns. Some session has set binlog_row_image to something else than FULL", row.len(), layout.columns.len()));
    }
    let mut out = Row::with_capacity(row.len());
    for (i, column) in layout.columns.iter().enumerate() {
        let mut value = row.as_ref(i).ok_or("a value is missing")?;
        let unpacked;
        if let (true, BinlogValue::Value(Sql::Bytes(b))) = (packed.contains(&i), value) {
            unpacked = BinlogValue::Value(Sql::Bytes(mariadb::unpack(b).map_err(|e| format!("column '{}': {e}", column.name))?));
            value = &unpacked;
        }
        out.insert(column.name.clone(), from_log(value, &column.kind).map_err(|e| format!("column '{}': {e}", column.name))?);
    }
    Ok(Some(out))
}
