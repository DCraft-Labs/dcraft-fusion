//! How large and how fast the pages of a load are.

pub(super) struct SnapTuning {
    pub(super) threads: usize,
    pub(super) max_stream_tasks: u64,
    pub(super) batch_size: u32,
    /// below this many documents a collection is read as one range
    pub(super) min_split_docs: u64,
}

impl SnapTuning {
    pub(super) fn from_env() -> Self {
        let env = |k: &str| std::env::var(k).ok().and_then(|v| v.parse::<u64>().ok());
        Self {
            threads: env("MONGO_SNAPSHOT_THREADS").unwrap_or(3).max(1) as usize,
            max_stream_tasks: env("MONGO_SNAPSHOT_MAX_STREAM_TASKS").unwrap_or(2000).max(1),
            batch_size: env("MONGO_SNAPSHOT_BATCH_SIZE").unwrap_or(4000).clamp(1, 100_000) as u32,
            min_split_docs: env("MONGO_SNAPSHOT_MIN_SPLIT_DOCS").unwrap_or(10_000),
        }
    }
}
