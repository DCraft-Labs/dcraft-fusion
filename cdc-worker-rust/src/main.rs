// CDC worker: reads the change logs of the sources the control plane assigns to it and sends
// the changes to Redis, one stream per connection. Also serves /health and /metrics.
mod bridge;
mod checkpoint;
mod columns;
mod config;
mod control_plane;
mod envelope;
mod fallback;
mod first_load;
mod heartbeat;
mod legacy;
mod load_progress;
mod log_watch;
mod message;
mod metrics;
mod mongo_change_stream;
mod mongo_connector;
mod mongo_login;
mod mongo_oplog;
mod mysql;
mod mysql_connector;
mod netguard;
mod once;
mod pace;
mod perf_stats;
mod pipeline;
mod position;
mod postgres;
mod publisher;
mod redis_address;
mod route_watch;
mod routing;
mod schema;
mod sources;
mod tls;
mod tunnel;

use bridge::TransformBridge;
use checkpoint::LocalCheckpointManager;
use config::Config;
use control_plane::ControlPlane;
use fallback::FallbackQueue;
use metrics::Metrics;
use publisher::RedisStreamPublisher;
use routing::RoutingTable;
use schema::SchemaRegistry;
use sources::Services;
use std::sync::Arc;
use std::time::Duration;

/// Trims each stream up to what every consumer group has acknowledged (see bridge::trim_acked).
fn trim_loop(sv: Services) {
    loop {
        std::thread::sleep(Duration::from_secs(10));
        let Ok(mut con) = sv.redis_client.get_connection() else {
            continue;
        };
        for key in sv.bridge.known_stream_keys() {
            bridge::trim_acked(&mut con, &key);
        }
    }
}

/// Tells the control plane that this worker is alive.
fn heartbeat_loop(sv: Services) {
    loop {
        std::thread::sleep(Duration::from_secs(sv.cfg.heartbeat_interval));
        let payload = serde_json::json!({
            "worker_id": sv.cfg.worker_id,
            "ts_ms": envelope::now_ms(),
            "status": "running",
        });
        sv.api.post_best_effort("/workers/heartbeat", &payload);
    }
}

fn fallback_drain_loop(sv: Services) {
    loop {
        std::thread::sleep(Duration::from_secs(sv.cfg.fallback_drain_interval));
        if let Ok(mut con) = sv.redis_client.get_connection() {
            let events = sv.fallback.drain_events(&mut con, sv.cfg.redis_stream_maxlen);
            let tasks = sv.fallback.drain_bridge_tasks(&mut con);
            if events > 0 || tasks > 0 {
                log::info!("Fallback drained {events} event(s), {tasks} bridge task(s)");
            }
        }
        sv.metrics.set_fallback_length(sv.fallback.queue_length());
        sv.metrics.set_fallback_bridge_length(sv.fallback.bridge_queue_length());
    }
}

fn routing_refresh_loop(sv: Services) {
    loop {
        std::thread::sleep(Duration::from_secs(60));
        sv.routing_table.fetch_and_reload();
    }
}

fn main() {
    env_logger_init();
    // Both TLS clients in this process (MySQL, PostgreSQL) use the same provider.
    let _ = rustls::crypto::ring::default_provider().install_default();
    let cfg = Arc::new(Config::from_env());
    log::info!("Rust CDC worker {} starting, event format {}", cfg.worker_id, if message::format2() { 2 } else { 1 });

    let api = ControlPlane::new(&cfg.control_plane_url, &cfg.worker_token, &cfg.worker_id);
    let checkpoint = Arc::new(LocalCheckpointManager::new(&cfg.checkpoint_db_path).expect("open checkpoint db"));
    let sv = Services {
        checkpoint: checkpoint.clone(),
        fallback: Arc::new(FallbackQueue::new(&cfg.fallback_db_path).expect("open fallback db")),
        publisher: Arc::new(RedisStreamPublisher::new(cfg.redis_stream_maxlen)),
        bridge: Arc::new(TransformBridge::new(api.clone(), Some(checkpoint))),
        registry: Arc::new(SchemaRegistry::new(api.clone())),
        routing_table: Arc::new(RoutingTable::new(&cfg.control_plane_url, &cfg.worker_token, &cfg.worker_id)),
        metrics: Arc::new(Metrics::new()),
        redis_client: redis_address::client(&cfg.redis_url).unwrap_or_else(|e| {
            log::error!("{e}");
            std::process::exit(2);
        }),
        api,
        cfg,
    };
    metrics::start_http_server(sv.cfg.http_port, sv.metrics.clone(), sv.cfg.worker_id.clone());
    sv.routing_table.fetch_and_reload();
    for task in [routing_refresh_loop, heartbeat_loop, fallback_drain_loop, trim_loop, redis_address::watch] {
        let sv = sv.clone();
        std::thread::spawn(move || task(sv));
    }
    sources::run_all(sv);
}

fn env_logger_init() {
    let level = std::env::var("LOG_LEVEL").unwrap_or_else(|_| "info".to_string());
    unsafe { std::env::set_var("RUST_LOG", level) };
    let _ = env_logger::try_init();
}
