// Tells the control plane up to what time the log of a source was read and stored. It compares
// that with how long the source keeps its log, and warns before a part is deleted that is still
// needed: also when no worker reads any more.
use crate::control_plane::ControlPlane;
use std::time::{Duration, Instant};

const EVERY: Duration = Duration::from_secs(60);

pub struct LogWatch {
    api: ControlPlane,
    source_id: String,
    told: Option<Instant>,
}

impl LogWatch {
    pub fn new(api: &ControlPlane, source_id: &str) -> Self {
        Self { api: api.clone(), source_id: source_id.to_string(), told: None }
    }

    /// `until`: milliseconds since 1970. Does not wait for the answer.
    pub fn read_until(&mut self, until: i64) {
        if until <= 0 || self.told.is_some_and(|t| t.elapsed() < EVERY) {
            return;
        }
        self.told = Some(Instant::now());
        let (api, path) = (self.api.clone(), format!("/sources/{}/log-status", self.source_id));
        std::thread::spawn(move || api.post_best_effort(&path, &serde_json::json!({ "read_until_ms": until })));
    }
}
