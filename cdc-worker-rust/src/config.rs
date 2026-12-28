// Mirrors cdc-workers/cdc_worker/config.py's WorkerConfig exactly --
// same env var names, same defaults, so this binary is a drop-in
// replacement (same docker-compose environment block works unchanged).
use std::env;

#[derive(Clone)]
pub struct Config {
    pub control_plane_url: String,
    pub worker_token: String,
    pub worker_id: String,
    pub redis_url: String,
    pub redis_stream_maxlen: usize,
    pub checkpoint_db_path: String,
    pub fallback_db_path: String,
    pub max_concurrent_tables: usize,
    pub source_max_retries: u32,
    pub source_retry_backoff_base_seconds: f64,
    pub source_retry_backoff_max_seconds: f64,
    /// How long a source may fail before somebody is told.
    pub source_failing_alert_seconds: u64,
    pub heartbeat_interval: u64,
    pub checkpoint_sync_interval: u64,
    pub fallback_drain_interval: u64,
    pub transform_bridge_flush_size: usize,
    pub transform_bridge_flush_interval_s: f64,
    pub http_port: u16,
}

fn env_or(key: &str, default: &str) -> String {
    env::var(key).unwrap_or_else(|_| default.to_string())
}

fn env_or_num<T: std::str::FromStr>(key: &str, default: T) -> T {
    env::var(key).ok().and_then(|v| v.parse().ok()).unwrap_or(default)
}

impl Config {
    pub fn from_env() -> Self {
        let redis_password = env_or("REDIS_PASSWORD", "");
        let mut redis_url = env_or("REDIS_URL", "redis://localhost:6379/0");
        if !redis_password.is_empty() && !redis_url.contains('@') {
            if let Some((scheme, rest)) = redis_url.split_once("://") {
                redis_url = format!("{}://:{}@{}", scheme, redis_password, rest);
            }
        }
        Config {
            control_plane_url: env_or("CONTROL_PLANE_URL", "http://localhost:8000"),
            worker_token: env_or("WORKER_TOKEN", "change-me-worker-secret-token"),
            worker_id: env_or("WORKER_ID", "worker-1"),
            redis_url,
            redis_stream_maxlen: env_or_num("REDIS_STREAM_MAXLEN", 100_000),
            checkpoint_db_path: env_or("CHECKPOINT_DB_PATH", "/var/lib/cdc/checkpoints.db"),
            fallback_db_path: env_or("FALLBACK_DB_PATH", "/var/lib/cdc/fallback.db"),
            max_concurrent_tables: env_or_num("MAX_CONCURRENT_TABLES", 20),
            source_max_retries: env_or_num("SOURCE_MAX_RETRIES", 10),
            source_retry_backoff_base_seconds: env_or_num("SOURCE_RETRY_BACKOFF_BASE_SECONDS", 2.0),
            source_retry_backoff_max_seconds: env_or_num("SOURCE_RETRY_BACKOFF_MAX_SECONDS", 60.0),
            source_failing_alert_seconds: env_or_num("SOURCE_FAILING_ALERT_SECONDS", 300),
            heartbeat_interval: env_or_num("HEARTBEAT_INTERVAL", 30),
            checkpoint_sync_interval: env_or_num("CHECKPOINT_SYNC_INTERVAL", 300),
            fallback_drain_interval: env_or_num("FALLBACK_DRAIN_INTERVAL", 5),
            transform_bridge_flush_size: env_or_num("TRANSFORM_BRIDGE_FLUSH_SIZE", 200),
            transform_bridge_flush_interval_s: env_or_num("TRANSFORM_BRIDGE_FLUSH_INTERVAL_S", 0.5),
            http_port: env_or_num("HTTP_PORT", 8081),
        }
    }
}
