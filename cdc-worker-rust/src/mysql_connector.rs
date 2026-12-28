// Mirrors cdc-workers/connectors/mysql.py's MySQLConnector.stream_events():
// resumes from the last checkpointed LSN, decodes WriteRows/UpdateRows/
// DeleteRows events using real column names + primary-key info from the
// binlog's own table metadata, and emits one CDCEvent per row -- same op
// codes ("c"/"u"/"d"), same before/after semantics.
use crate::checkpoint::LocalCheckpointManager;
use crate::envelope::CDCEvent;
use mysql_cdc::binlog_client::BinlogClient;
use mysql_cdc::binlog_options::BinlogOptions;
use mysql_cdc::events::binlog_event::BinlogEvent;
use mysql_cdc::events::row_events::mysql_value::MySqlValue;
use mysql_cdc::events::table_map_event::TableMapEvent;
use mysql_cdc::replica_options::ReplicaOptions;
use mysql_cdc::ssl_mode::SslMode;
use serde_json::{Map, Value};
use std::collections::{HashMap, HashSet};
use std::time::Duration;

pub struct SourceConfig {
    pub source_id: String,
    pub bank_id: String,
    pub tenant_id: String,
    pub host: String,
    pub port: u16,
    pub username: String,
    pub password: String,
    pub database_name: String,
    pub server_id: u32,
    // (schema, table) pairs this source is assigned to stream. Empty = all.
    pub assigned_tables: HashSet<(String, String)>,
    pub control_plane_url: String,
    pub worker_token: String,
}

impl SourceConfig {
    pub fn new(source: &crate::sources::SourceAssignment, cfg: &crate::config::Config) -> Self {
        Self {
            source_id: source.source_id.clone(),
            bank_id: source.bank_id.clone(),
            tenant_id: source.tenant_id.clone(),
            host: source.host.clone(),
            port: source.port,
            username: source.username.clone(),
            password: source.password.clone(),
            database_name: source.database_name.clone(),
            server_id: crate::mysql::server_id(&source.source_id),
            assigned_tables: source.tables(),
            control_plane_url: cfg.control_plane_url.clone(),
            worker_token: cfg.worker_token.clone(),
        }
    }
}

/// DDL statements that actually change table shape -- worth invalidating the
/// cached column-name schema and notifying the control plane about. Filters
/// out BEGIN/COMMIT and other non-DDL statements, which MySQL also emits as
/// QueryEvent in row-based replication for every transaction boundary.
/// Best-effort table-name extraction from a DDL statement, e.g.
/// "ALTER TABLE `mydb`.`orders` ADD COLUMN ..." -> "orders". Only used for
/// display/reporting purposes -- not relied on for correctness anywhere.
fn extract_ddl_table_name(sql: &str) -> Option<String> {
    let upper = sql.trim_start().to_uppercase();
    let keyword_end = ["ALTER TABLE", "CREATE TABLE", "DROP TABLE", "RENAME TABLE"]
        .iter()
        .find(|kw| upper.starts_with(*kw))
        .map(|kw| kw.len())?;
    let rest = sql.trim_start()[keyword_end..].trim_start();
    let token = rest.split_whitespace().next()?;
    let unquoted = token.trim_matches(|c| c == '`' || c == '"' || c == ';');
    // Strip a "schema." prefix if present.
    Some(unquoted.rsplit('.').next().unwrap_or(unquoted).trim_matches('`').to_string())
}

fn is_schema_ddl(sql: &str) -> bool {
    let s = sql.trim_start().to_uppercase();
    s.starts_with("ALTER TABLE")
        || s.starts_with("CREATE TABLE")
        || s.starts_with("DROP TABLE")
        || s.starts_with("RENAME TABLE")
}

/// Reports a detected DDL change to the control plane so it can create a
/// pending SchemaChangeEvent (MANUAL_APPROVAL) or apply it (AUTO_APPLY) --
/// mirrors the Python connector's DDL-invalidation behavior, which this
/// Rust worker previously had no equivalent of at all (every QueryEvent
/// silently fell through the `_ => {}` catch-all, so schema changes were
/// never detected, and the stale column-name cache from startup meant a
/// newly added column would show up under a synthetic "col_N" name forever).
fn report_ddl_change(source: &SourceConfig, schema_name: &str, table_name: &str, sql: &str) {
    let url = format!("{}/api/v1/internal/report-ddl-change", source.control_plane_url.trim_end_matches('/'));
    let body = serde_json::json!({
        "source_id": source.source_id,
        "schema_name": schema_name,
        "table_name": table_name,
        "ddl_query": sql,
        "change_type": "ddl_detected",
    });
    match ureq::post(&url)
        .set("X-Worker-Token", &source.worker_token)
        .timeout(std::time::Duration::from_secs(10))
        .send_json(body)
    {
        Ok(_) => log::info!("Reported DDL change for {}.{}: {}", schema_name, table_name, sql),
        Err(e) => log::error!("Failed to report DDL change for {}.{}: {}", schema_name, table_name, e),
    }
}

fn value_to_json(v: &Option<MySqlValue>) -> Value {
    match v {
        None => Value::Null,
        Some(MySqlValue::TinyInt(x)) => serde_json::json!(x),
        Some(MySqlValue::SmallInt(x)) => serde_json::json!(x),
        Some(MySqlValue::MediumInt(x)) => serde_json::json!(x),
        Some(MySqlValue::Int(x)) => serde_json::json!(x),
        Some(MySqlValue::BigInt(x)) => serde_json::json!(x),
        Some(MySqlValue::Float(x)) => serde_json::json!(x),
        Some(MySqlValue::Double(x)) => serde_json::json!(x),
        // Decimal columns (e.g. MySQL DECIMAL/NUMERIC) -- kept as a JSON
        // string, matching Python's default=str for Decimal in
        // event_envelope.to_redis_dict()/transform_bridge's task encoding.
        Some(MySqlValue::Decimal(s)) => serde_json::json!(s),
        Some(MySqlValue::String(s)) => serde_json::json!(s),
        Some(MySqlValue::Enum(x)) => serde_json::json!(x),
        Some(MySqlValue::Set(x)) => serde_json::json!(x),
        Some(MySqlValue::Year(x)) => serde_json::json!(x),
        Some(MySqlValue::Timestamp(x)) => serde_json::json!(x),
        Some(MySqlValue::Blob(b)) => serde_json::json!(String::from_utf8_lossy(b)),
        Some(MySqlValue::Bit(bits)) => serde_json::json!(bits),
        Some(MySqlValue::Date(d)) => serde_json::json!(format!("{}-{:02}-{:02}", d.year, d.month, d.day)),
        Some(MySqlValue::Time(t)) => serde_json::json!(format!("{}:{:02}:{:02}", t.hour, t.minute, t.second)),
        Some(MySqlValue::DateTime(dt)) => serde_json::json!(format!(
            "{}-{:02}-{:02} {:02}:{:02}:{:02}",
            dt.year, dt.month, dt.day, dt.hour, dt.minute, dt.second
        )),
    }
}

fn row_to_map(col_names: &[String], cells: &[Option<MySqlValue>]) -> Map<String, Value> {
    let mut m = Map::new();
    for (i, cell) in cells.iter().enumerate() {
        let name = col_names.get(i).cloned().unwrap_or_else(|| format!("col_{}", i));
        m.insert(name, value_to_json(cell));
    }
    m
}

fn pk_from_map(col_names: &[String], pk_indices: &[usize], row: &Map<String, Value>) -> Value {
    let mut pk = Map::new();
    for &idx in pk_indices {
        if let Some(name) = col_names.get(idx) {
            pk.insert(name.clone(), row.get(name).cloned().unwrap_or(Value::Null));
        }
    }
    if pk.is_empty() {
        // No primary-key metadata available -- fall back to the first
        // column, matching the "at least something deterministic" spirit
        // of the Python connector's own defensive fallback.
        if let Some(name) = col_names.first() {
            pk.insert(name.clone(), row.get(name).cloned().unwrap_or(Value::Null));
        }
    }
    Value::Object(pk)
}

/// (schema, table) -> (ordered column names, primary-key column names)
pub type SchemaInfo = HashMap<(String, String), (Vec<String>, Vec<String>)>;

/// Mirrors the Python connector's _fetch_column_names(): most MySQL
/// servers run with binlog_row_metadata=MINIMAL (confirmed live on this
/// test server), which means TableMapEvent carries NO column names at
/// all -- mysql_cdc falls back to "col_0", "col_1", etc, which would
/// silently corrupt every downstream field name if left as-is. Query
/// INFORMATION_SCHEMA directly instead, exactly like the Python
/// connector does, so real column/PK names are always available
/// regardless of that server setting.
pub fn fetch_schema_info(host: &str, port: u16, user: &str, password: &str) -> SchemaInfo {
    let mut info: SchemaInfo = HashMap::new();
    let opts = mysql::OptsBuilder::new()
        .ip_or_hostname(Some(host))
        .tcp_port(port)
        .user(Some(user))
        .pass(Some(password));
    let pool = match mysql::Pool::new(opts) {
        Ok(p) => p,
        Err(e) => {
            log::error!("fetch_schema_info: could not connect for INFORMATION_SCHEMA lookup: {}", e);
            return info;
        }
    };
    let mut conn = match pool.get_conn() {
        Ok(c) => c,
        Err(e) => {
            log::error!("fetch_schema_info: could not get connection: {}", e);
            return info;
        }
    };
    use mysql::prelude::Queryable;
    let cols: Vec<(String, String, String)> = conn
        .query(
            "SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS \
             ORDER BY TABLE_SCHEMA, TABLE_NAME, ORDINAL_POSITION",
        )
        .unwrap_or_default();
    for (schema, table, col) in cols {
        info.entry((schema, table)).or_insert_with(|| (Vec::new(), Vec::new())).0.push(col);
    }
    let pks: Vec<(String, String, String)> = conn
        .query(
            "SELECT k.TABLE_SCHEMA, k.TABLE_NAME, k.COLUMN_NAME \
             FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE k \
             JOIN INFORMATION_SCHEMA.TABLE_CONSTRAINTS tc \
               ON tc.CONSTRAINT_SCHEMA = k.CONSTRAINT_SCHEMA \
              AND tc.TABLE_NAME = k.TABLE_NAME \
              AND tc.CONSTRAINT_NAME = k.CONSTRAINT_NAME \
             WHERE tc.CONSTRAINT_TYPE = 'PRIMARY KEY' \
             ORDER BY k.TABLE_SCHEMA, k.TABLE_NAME, k.ORDINAL_POSITION",
        )
        .unwrap_or_default();
    for (schema, table, col) in pks {
        info.entry((schema, table)).or_insert_with(|| (Vec::new(), Vec::new())).1.push(col);
    }
    log::info!("Loaded column names for {} tables from INFORMATION_SCHEMA", info.len());
    info
}

fn col_names_for(tm: &TableMapEvent, schema_info: &SchemaInfo) -> Vec<String> {
    if let Some((cols, _)) = schema_info.get(&(tm.database_name.clone(), tm.table_name.clone())) {
        if !cols.is_empty() {
            return cols.clone();
        }
    }
    tm.table_metadata
        .as_ref()
        .and_then(|m| m.column_names.clone())
        .unwrap_or_else(|| (0..tm.column_types.len()).map(|i| format!("col_{}", i)).collect())
}

fn pk_indices_for(tm: &TableMapEvent, schema_info: &SchemaInfo, col_names: &[String]) -> Vec<usize> {
    if let Some((_, pk_cols)) = schema_info.get(&(tm.database_name.clone(), tm.table_name.clone())) {
        if !pk_cols.is_empty() {
            return pk_cols
                .iter()
                .filter_map(|pk| col_names.iter().position(|c| c == pk))
                .collect();
        }
    }
    tm.table_metadata
        .as_ref()
        .and_then(|m| m.simple_primary_keys.clone())
        .map(|v| v.into_iter().map(|x| x as usize).collect())
        .unwrap_or_else(|| vec![0])
}

/// Runs the binlog read loop, calling `on_event` for each decoded CDCEvent
/// and `on_lsn` after fully processing each binlog event (so the caller
/// can track "furthest LSN seen" independent of when it actually flushes/
/// checkpoints -- mirrors the Python connector yielding events and the
/// caller separately deciding when to persist the checkpoint).
///
/// Resumes from `checkpoint.get(source_id, "*", "*")` if present (a
/// synthetic all-tables position marker this connector maintains itself,
/// since unlike the Python schema/table-keyed checkpoint, one MySQL
/// binlog position covers every table on the server at once).
pub fn stream_events<F, T>(
    source: &SourceConfig,
    checkpoint: &LocalCheckpointManager,
    mut on_event: F,
    mut on_tick: T,
) where
    F: FnMut(CDCEvent, &str),
    T: FnMut(),
{
    let start_pos = checkpoint
        .get(&source.source_id, "*", "*")
        .and_then(|lsn| {
            let (file, pos) = lsn.split_once(':')?;
            pos.parse::<u32>().ok().map(|p| (file.to_string(), p))
        });

    // Tracks the CURRENT binlog file, updated on every RotateEvent (the
    // fake rotate emitted at stream start included) -- an LSN is only
    // meaningful as (file, position) together, since position resets
    // with every new file. Seeded from the resume position so events
    // processed before the first RotateEvent of a fresh connection still
    // get a correct file name.
    let mut current_file = start_pos.as_ref().map(|(f, _)| f.clone()).unwrap_or_default();

    let options = ReplicaOptions {
        hostname: source.host.clone(),
        port: source.port,
        username: source.username.clone(),
        password: source.password.clone(),
        server_id: source.server_id,
        ssl_mode: SslMode::Disabled,
        blocking: true,
        // 2026-08-28: found live -- the flush-size/flush-interval check
        // only ran from inside on_event(), which is only called for
        // actual row events. If a burst ends with fewer than flush_size
        // events staged, there's no LATER event to ever notice the
        // interval elapsed, so the tail of a batch could sit staged
        // forever once traffic goes quiet (confirmed: lost exactly the
        // last ~2000 rows of a 500K-row burst, stably, not a timing
        // fluke). A short heartbeat means MySQL sends a keepalive event
        // even when idle, which reaches the loop below and lets on_tick
        // fire the same flush check independent of real row traffic.
        heartbeat_interval: Duration::from_millis(500),
        binlog: match start_pos {
            Some((file, pos)) => BinlogOptions::from_position(file, pos),
            None => BinlogOptions::from_end(),
        },
        ..Default::default()
    };

    let mut schema_info = fetch_schema_info(&source.host, source.port, &source.username, &source.password);

    let mut client = BinlogClient::new(options);
    let mut table_map: HashMap<u64, TableMapEvent> = HashMap::new();

    let replicate_iter = match client.replicate() {
        Ok(it) => it,
        Err(e) => {
            log::error!("source {}: failed to start binlog replication: {:?}", source.source_id, e);
            return;
        }
    };

    for result in replicate_iter {
        // Runs on every loop iteration, including non-row events (the
        // heartbeat above keeps these arriving during idle periods) --
        // gives the caller a chance to flush a staged-but-under-threshold
        // tail batch even when no new row event ever arrives to trigger
        // the check from inside on_event().
        on_tick();

        let (header, event) = match result {
            Ok(v) => v,
            Err(e) => {
                // Mirrors ignore_decode_errors=True in the Python connector
                // (Bug #23): one malformed row must not kill the whole
                // stream. Skip it and keep going.
                log::warn!("source {}: binlog decode error, skipping event: {:?}", source.source_id, e);
                continue;
            }
        };

        if let BinlogEvent::RotateEvent(re) = &event {
            current_file = re.binlog_filename.clone();
        }
        let lsn = format!("{}:{}", current_file, header.next_event_position);

        match &event {
            BinlogEvent::TableMapEvent(tm) => {
                table_map.insert(tm.table_id, tm.clone());
            }
            BinlogEvent::QueryEvent(qe) => {
                if is_schema_ddl(&qe.sql_statement) {
                    log::warn!(
                        "DDL detected on {}: {}",
                        qe.database_name, qe.sql_statement
                    );
                    // Re-query INFORMATION_SCHEMA immediately so the very next row
                    // event for this table (and any other table altered concurrently)
                    // resolves column names correctly instead of falling back to a
                    // synthetic "col_N" name for whatever changed.
                    schema_info = fetch_schema_info(&source.host, source.port, &source.username, &source.password);
                    // Table name isn't structured in QueryEvent (it's embedded in
                    // free-form SQL) -- best-effort extraction for the report; the
                    // control plane just needs enough to show operators what changed.
                    let table_name = extract_ddl_table_name(&qe.sql_statement).unwrap_or_default();
                    report_ddl_change(source, &qe.database_name, &table_name, &qe.sql_statement);
                }
            }
            BinlogEvent::WriteRowsEvent(wr) => {
                if let Some(tm) = table_map.get(&wr.table_id).cloned() {
                    if !table_assigned(source, &tm) {
                        client.commit(&header, &event);
                        continue;
                    }
                    let col_names = col_names_for(&tm, &schema_info);
                    let pk_indices = pk_indices_for(&tm, &schema_info, &col_names);
                    let ts_ms = header.timestamp as i64 * 1000;
                    for row in &wr.rows {
                        let t0 = std::time::Instant::now();
                        let after = row_to_map(&col_names, &row.cells);
                        let pk = pk_from_map(&col_names, &pk_indices, &after);
                        let ev = CDCEvent::new(
                            "c", &source.source_id, &source.bank_id, &source.tenant_id,
                            &tm.database_name, &tm.table_name, &lsn, ts_ms,
                            pk, None, Some(Value::Object(after)),
                        );
                        crate::perf_stats::add(&crate::perf_stats::DECODE_NS, t0.elapsed());
                        let t1 = std::time::Instant::now();
                        on_event(ev, &lsn);
                        crate::perf_stats::add(&crate::perf_stats::CALLBACK_NS, t1.elapsed());
                        crate::perf_stats::maybe_report();
                    }
                }
            }
            BinlogEvent::UpdateRowsEvent(ur) => {
                if let Some(tm) = table_map.get(&ur.table_id).cloned() {
                    if !table_assigned(source, &tm) {
                        client.commit(&header, &event);
                        continue;
                    }
                    let col_names = col_names_for(&tm, &schema_info);
                    let pk_indices = pk_indices_for(&tm, &schema_info, &col_names);
                    let ts_ms = header.timestamp as i64 * 1000;
                    for pair in &ur.rows {
                        let before = row_to_map(&col_names, &pair.before_update.cells);
                        let after = row_to_map(&col_names, &pair.after_update.cells);
                        let pk = pk_from_map(&col_names, &pk_indices, &after);
                        let ev = CDCEvent::new(
                            "u", &source.source_id, &source.bank_id, &source.tenant_id,
                            &tm.database_name, &tm.table_name, &lsn, ts_ms,
                            pk, Some(Value::Object(before)), Some(Value::Object(after)),
                        );
                        on_event(ev, &lsn);
                    }
                }
            }
            BinlogEvent::DeleteRowsEvent(dr) => {
                if let Some(tm) = table_map.get(&dr.table_id).cloned() {
                    if !table_assigned(source, &tm) {
                        client.commit(&header, &event);
                        continue;
                    }
                    let col_names = col_names_for(&tm, &schema_info);
                    let pk_indices = pk_indices_for(&tm, &schema_info, &col_names);
                    let ts_ms = header.timestamp as i64 * 1000;
                    for row in &dr.rows {
                        let before = row_to_map(&col_names, &row.cells);
                        let pk = pk_from_map(&col_names, &pk_indices, &before);
                        let ev = CDCEvent::new(
                            "d", &source.source_id, &source.bank_id, &source.tenant_id,
                            &tm.database_name, &tm.table_name, &lsn, ts_ms,
                            pk, Some(Value::Object(before)), None,
                        );
                        on_event(ev, &lsn);
                    }
                }
            }
            _ => {}
        }
        client.commit(&header, &event);
    }
}

fn table_assigned(source: &SourceConfig, tm: &TableMapEvent) -> bool {
    if source.assigned_tables.is_empty() {
        return true;
    }
    source.assigned_tables.contains(&(tm.database_name.clone(), tm.table_name.clone()))
}
