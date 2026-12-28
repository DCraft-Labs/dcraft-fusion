// HTTP calls to the control plane's internal routes. Every call carries the worker token.
use crate::position::SourceError;
use serde::de::DeserializeOwned;
use std::time::Duration;

#[derive(Clone)]
pub struct ControlPlane {
    base: String,
    token: String,
    worker_id: String,
}

/// One part of a path: whatever it holds, it cannot end the part or lead out of it. The names "."
/// and ".." are read as steps even when they are encoded, so a caller sends those another way.
pub fn path_part(name: &str) -> String {
    name.bytes().fold(String::with_capacity(name.len()), |mut out, b| {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => out.push(b as char),
            _ => out.push_str(&format!("%{b:02X}")),
        }
        out
    })
}

impl ControlPlane {
    pub fn new(base: &str, token: &str, worker_id: &str) -> Self {
        Self { base: base.trim_end_matches('/').to_string(), token: token.to_string(), worker_id: worker_id.to_string() }
    }

    pub fn worker_id(&self) -> &str {
        &self.worker_id
    }

    fn request(&self, method: &str, path: &str, timeout_s: u64) -> ureq::Request {
        ureq::request(method, &format!("{}/api/v1/internal{}", self.base, path))
            .set("X-Worker-Token", &self.token)
            .set("X-Worker-ID", &self.worker_id)
            .timeout(Duration::from_secs(timeout_s))
    }

    /// `Ok(None)` when the control plane answered 404. Anything else that fails is an error.
    pub fn get<T: DeserializeOwned>(&self, path: &str, query: &[(&str, &str)]) -> Result<Option<T>, String> {
        let mut req = self.request("GET", path, 10);
        for (k, v) in query {
            req = req.query(k, v);
        }
        match req.call() {
            Ok(r) => r.into_json::<T>().map(Some).map_err(|e| format!("GET {path}: unreadable answer: {e}")),
            Err(ureq::Error::Status(404, _)) => Ok(None),
            Err(e) => Err(format!("GET {path} failed: {}", describe(e))),
        }
    }

    pub fn post<T: DeserializeOwned>(&self, path: &str, body: &serde_json::Value) -> Result<T, String> {
        match self.request("POST", path, 10).send_json(body) {
            Ok(r) => r.into_json::<T>().map_err(|e| format!("POST {path}: unreadable answer: {e}")),
            Err(e) => Err(format!("POST {path} failed: {}", describe(e))),
        }
    }

    /// Like `post`. The control plane answers 423 when a person has to decide first: then the
    /// source stops with the reason, and goes on when its assignment changes.
    pub fn post_unless_held<T: DeserializeOwned>(&self, path: &str, body: &serde_json::Value) -> Result<T, SourceError> {
        match self.request("POST", path, 10).send_json(body) {
            Ok(r) => r.into_json::<T>().map_err(|e| SourceError::Retry(format!("POST {path}: unreadable answer: {e}"))),
            Err(ureq::Error::Status(423, r)) => {
                let answer: serde_json::Value = r.into_json().unwrap_or_default();
                Err(SourceError::Stop(answer["detail"].as_str().unwrap_or("the control plane waits for a decision about this source").to_string()))
            }
            Err(e) => Err(SourceError::Retry(format!("POST {path} failed: {}", describe(e)))),
        }
    }

    /// What the source says about its columns. A column that only got a new name is recognised by its number.
    pub fn report_columns(&self, source_id: &str, tables: Vec<serde_json::Value>) {
        if !tables.is_empty() {
            self.post_best_effort(&format!("/sources/{source_id}/table-columns"), &serde_json::json!({ "tables": tables }));
        }
    }

    /// For reports that must never hold up capture: a failure is logged and dropped.
    pub fn post_best_effort(&self, path: &str, body: &serde_json::Value) {
        if let Err(e) = self.post::<serde_json::Value>(path, body) {
            log::warn!("{e}");
        }
    }
}

/// The status or the kind of transport failure, without the URL (it can hold table names).
fn describe(e: ureq::Error) -> String {
    match e {
        ureq::Error::Status(code, _) => format!("status {code}"),
        ureq::Error::Transport(t) => t.kind().to_string(),
    }
}
