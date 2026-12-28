// Mirrors cdc-workers/cdc_worker/routing.py's RoutingTable -- including
// tonight's fix: lookup() filters entries to those matching the caller's
// own source_id (entries with no source_id restriction still apply to
// everyone), so one source's events never get staged into an unrelated
// source's legacy stream key with nowhere for the consumer to deliver
// them (the root cause of a 19.7M-entry Redis PEL leak found live).
use serde::Deserialize;
use std::collections::HashMap;
use std::sync::RwLock;

#[derive(Clone, Debug, Deserialize)]
pub struct RoutingEntry {
    pub bank_id: Option<String>,
    pub tenant_id: Option<String>,
    pub source_id: Option<String>,
}

#[derive(Deserialize)]
struct RoutingRecord {
    schema_name: String,
    table_name: String,
    bank_id: Option<String>,
    tenant_id: Option<String>,
    source_id: Option<String>,
}

pub struct RoutingTable {
    base: String,
    worker_id: String,
    worker_token: String,
    table: RwLock<HashMap<(String, String), Vec<RoutingEntry>>>,
}

impl RoutingTable {
    pub fn new(control_plane_url: &str, worker_token: &str, worker_id: &str) -> Self {
        Self {
            base: control_plane_url.trim_end_matches('/').to_string(),
            worker_id: worker_id.to_string(),
            worker_token: worker_token.to_string(),
            table: RwLock::new(HashMap::new()),
        }
    }

    pub fn lookup(&self, schema_name: &str, table_name: &str, source_id: Option<&str>) -> Vec<RoutingEntry> {
        let table = self.table.read().unwrap();
        let mut entries: Vec<RoutingEntry> = Vec::new();
        if let Some(v) = table.get(&(schema_name.to_string(), table_name.to_string())) {
            entries.extend(v.iter().cloned());
        }
        if let Some(v) = table.get(&("*".to_string(), table_name.to_string())) {
            entries.extend(v.iter().cloned());
        }
        if let Some(v) = table.get(&("*".to_string(), "*".to_string())) {
            entries.extend(v.iter().cloned());
        }
        if let Some(sid) = source_id {
            entries.retain(|e| e.source_id.as_deref().map(|s| s.is_empty()).unwrap_or(true) || e.source_id.as_deref() == Some(sid));
        }
        entries
    }

    /// True if any realtime route (legacy cdc:* stream) applies to this source.
    /// The oplog reader only feeds the transform bridge, so main.rs uses this to
    /// keep such sources on the change-stream path.
    pub fn has_routes_for_source(&self, source_id: &str) -> bool {
        let table = self.table.read().unwrap();
        table.values().any(|v| {
            v.iter().any(|e| e.source_id.as_deref().map(|s| s.is_empty()).unwrap_or(true) || e.source_id.as_deref() == Some(source_id))
        })
    }

    pub fn fetch_and_reload(&self) -> bool {
        let url = format!("{}/api/v1/internal/workers/{}/routing", self.base, self.worker_id);
        let resp = ureq::get(&url)
            .set("X-Worker-Token", &self.worker_token)
            .set("X-Worker-ID", &self.worker_id)
            .timeout(std::time::Duration::from_secs(10))
            .call();
        match resp {
            Ok(r) => match r.into_json::<Vec<RoutingRecord>>() {
                Ok(records) => {
                    let mut new_table: HashMap<(String, String), Vec<RoutingEntry>> = HashMap::new();
                    let count = records.len();
                    for rec in records {
                        new_table
                            .entry((rec.schema_name, rec.table_name))
                            .or_default()
                            .push(RoutingEntry { bank_id: rec.bank_id, tenant_id: rec.tenant_id, source_id: rec.source_id });
                    }
                    *self.table.write().unwrap() = new_table;
                    log::info!("Routing table loaded: {} stream routes", count);
                    true
                }
                Err(e) => {
                    log::error!("routing response parse failed: {}", e);
                    false
                }
            },
            Err(e) => {
                log::error!("Failed to fetch routing table: {}", e);
                false
            }
        }
    }
}
