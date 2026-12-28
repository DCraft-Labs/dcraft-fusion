// Format 1 for MySQL and MongoDB change streams: one task per event, with the SQLite fallback
// when Redis is unreachable. Kept as it was until every reader understands format 2, then
// this file, mysql_connector.rs, publisher.rs and fallback.rs can go together.
use crate::envelope::CDCEvent;
use crate::message::format2;
use crate::sources::{Services, SourceAssignment};
use crate::tls::{TlsMode, TlsSettings};
use crate::{mongo_connector, mongo_oplog, mysql_connector, perf_stats};
use std::cell::{Cell, RefCell};
use std::time::{Duration, Instant};

type OnEvent<'a> = &'a mut dyn FnMut(CDCEvent, &str);
type OnTick<'a> = &'a mut dyn FnMut();

/// The format 1 reader of this source, or None when it does not have one.
pub fn runner(source: &SourceAssignment, sv: &Services) -> Option<fn(&SourceAssignment, &Services)> {
    if format2() {
        return None;
    }
    match source.connector_type.to_lowercase().as_str() {
        "mysql" => Some(run_mysql),
        "mongodb" | "mongo" if !mongo_oplog::enabled() => Some(run_change_stream),
        "mongodb" | "mongo" if sv.routing_table.has_routes_for_source(&source.source_id) => {
            log::warn!(
                "source {}: MONGO_CDC_MODE=oplog ignored -- a realtime (legacy cdc:*) route exists for this source and the oplog reader only feeds the transform bridge; using the change stream",
                source.source_id
            );
            Some(run_change_stream)
        }
        _ => None,
    }
}

/// Why the format 1 reader must not read this source, or None. It knows no TLS.
pub fn why_not(source: &SourceAssignment) -> Option<String> {
    let needs_tls = !matches!(TlsSettings::new(source).map(|t| t.mode), Ok(TlsMode::Disable | TlsMode::Prefer));
    (!format2() && !source.first_load && source.connector_type.eq_ignore_ascii_case("mysql") && needs_tls).then(|| {
        "this source needs TLS, which the reader of event format 1 does not have. Set CDC_EVENT_FORMAT=2 on the worker, add mysql to CAPTURE_FIRST_LOAD, or switch TLS off for the source".to_string()
    })
}

fn run_mysql(source: &SourceAssignment, sv: &Services) {
    let config = mysql_connector::SourceConfig::new(source, &sv.cfg);
    run(source, sv, |on_event, on_tick| mysql_connector::stream_events(&config, &sv.checkpoint, on_event, on_tick));
}

fn run_change_stream(source: &SourceAssignment, sv: &Services) {
    let config = loop {
        match mongo_connector::SourceConfig::new(source) {
            Ok(config) => break config,
            Err(e) => log::error!("source {}: {e}", source.source_id),
        }
        std::thread::sleep(Duration::from_secs(60));
    };
    run(source, sv, |on_event, on_tick| mongo_connector::stream_events(&config, &sv.checkpoint, on_event, on_tick));
}

/// Runs `stream` with batching, checkpoints after each flush, and restarts it after a panic.
fn run(source: &SourceAssignment, sv: &Services, stream: impl Fn(OnEvent, OnTick)) {
    let cfg = &sv.cfg;
    let flush_size = cfg.transform_bridge_flush_size;
    let flush_interval = Duration::from_secs_f64(cfg.transform_bridge_flush_interval_s);
    // Decodes and logs events without sending or checkpointing them.
    let dry_run = std::env::var("DRY_RUN").is_ok_and(|v| v == "1");
    let mut attempt = 0u32;
    loop {
        attempt += 1;
        let con = match sv.redis_client.get_connection() {
            Ok(c) => RefCell::new(c),
            Err(e) => {
                log::error!("source {}: redis connect failed: {}", source.source_id, e);
                std::thread::sleep(Duration::from_secs(5));
                continue;
            }
        };
        let latest_lsn: RefCell<Option<String>> = RefCell::new(None);
        let last_flush = Cell::new(Instant::now());
        let dry_run_count = Cell::new(0u64);

        let flush = || {
            let t0 = Instant::now();
            let con = &mut *con.borrow_mut();
            sv.publisher.flush(con, &sv.fallback);
            sv.bridge.flush(con, &sv.fallback);
            perf_stats::add(&perf_stats::REDIS_FLUSH_NS, t0.elapsed());
            let t1 = Instant::now();
            if let Some(lsn) = latest_lsn.borrow().as_ref() {
                sv.checkpoint.set(&source.source_id, "*", "*", lsn);
            }
            perf_stats::add(&perf_stats::CHECKPOINT_NS, t1.elapsed());
            sv.metrics.set_fallback_length(sv.fallback.queue_length());
            sv.metrics.set_fallback_bridge_length(sv.fallback.bridge_queue_length());
        };
        // Called for every event and on every idle tick, so the tail of a burst is sent too.
        let maybe_flush = || {
            let staged = sv.publisher.pending_count().max(sv.bridge.pending_count());
            if staged > 0 && (staged >= flush_size || last_flush.get().elapsed() >= flush_interval) {
                let t = Instant::now();
                flush();
                perf_stats::add(&perf_stats::FLUSH_NS, t.elapsed());
                last_flush.set(Instant::now());
            }
        };
        // The last table and whether it had no realtime route: nearly always the same answer,
        // so the routing table is not asked for every event.
        let last_route: RefCell<Option<(String, String, bool)>> = RefCell::new(None);

        let mut on_event = |event: CDCEvent, lsn: &str| {
            if dry_run {
                let n = dry_run_count.get() + 1;
                dry_run_count.set(n);
                if n <= 20 || n % 5000 == 0 {
                    log::info!("[DRY RUN #{}] op={} lsn={} pk={} after={:?}", n, event.op, lsn, event.pk_values, event.after.as_ref().map(|v| v.to_string()));
                }
                return;
            }
            *latest_lsn.borrow_mut() = Some(lsn.to_string());

            let t_route = Instant::now();
            let known_empty = last_route.borrow().as_ref().is_some_and(|(s, t, empty)| s == &event.schema_name && t == &event.table_name && *empty);
            if !known_empty {
                let routes = sv.routing_table.lookup(&event.schema_name, &event.table_name, Some(&event.source_id));
                if !routes.is_empty() {
                    sv.publisher.stage(&event, &routes);
                }
                *last_route.borrow_mut() = Some((event.schema_name.clone(), event.table_name.clone(), routes.is_empty()));
            }
            perf_stats::add(&perf_stats::ROUTING_NS, t_route.elapsed());

            let t_bridge = Instant::now();
            if sv.bridge.publish_event(&event) == 0 {
                log::debug!("no route for {}.{} (source={})", event.schema_name, event.table_name, event.source_id);
            }
            perf_stats::add(&perf_stats::BRIDGE_NS, t_bridge.elapsed());
            let t_metrics = Instant::now();
            sv.metrics.record_event(&event.tenant_id, &event.source_id, &event.schema_name, &event.table_name, &event.op, event.ts_ms);
            perf_stats::add(&perf_stats::METRICS_NS, t_metrics.elapsed());
            maybe_flush();
        };
        let mut on_tick = || {
            if !dry_run {
                maybe_flush();
            }
        };

        let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            stream(&mut on_event, &mut on_tick);
            flush(); // whatever is left when the stream ends
        }));
        if result.is_ok() {
            log::info!("source {}: stream_events() ended on its own", source.source_id);
            return;
        }
        sv.metrics.record_error(&source.tenant_id, &source.source_id, "connector_panic");
        if attempt >= cfg.source_max_retries {
            log::error!("source {}: crashed {} times in a row, giving up for now", source.source_id, attempt);
            return;
        }
        let delay = (cfg.source_retry_backoff_base_seconds * 2f64.powi(attempt as i32 - 1)).min(cfg.source_retry_backoff_max_seconds);
        log::error!("source {}: crashed (attempt {}/{}), restarting in {:.0}s", source.source_id, attempt, cfg.source_max_retries, delay);
        std::thread::sleep(Duration::from_secs_f64(delay));
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn a_source_that_needs_tls_is_not_read_without_it() {
        let source = |kind: &str, enabled: bool, mode: &str| -> SourceAssignment {
            serde_json::from_value(json!({"source_id": "s", "source_name": "s", "connector_type": kind, "host": "h", "port": 1, "database_name": "d", "username": "u",
                "password": "p", "bank_id": "b", "tenant_id": "t", "assigned_tables": [], "ssl_enabled": enabled, "ssl_config": {"ssl_mode": mode}})).unwrap()
        };
        for mode in ["require", "verify-ca", "verify-full", "strict"] {
            assert!(why_not(&source("mysql", true, mode)).unwrap().contains("TLS"), "{mode}");
        }
        assert!(why_not(&source("mysql", true, "prefer")).is_none());
        assert!(why_not(&source("mysql", false, "require")).is_none());
        assert!(why_not(&source("mongodb", true, "require")).is_none()); // its reader honours TLS
        assert!(why_not(&SourceAssignment { first_load: true, ..source("mysql", true, "require") }).is_none());
    }
}
