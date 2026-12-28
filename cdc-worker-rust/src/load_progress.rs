// Tells the control plane how far the first load of each table is. It shows this on the
// connection page and decides from it when a connection's load has finished.
use crate::control_plane::ControlPlane;
use crate::position::{LoadState, SourceState};
use crate::sources::{Services, SourceAssignment};
use serde::Serialize;
use std::collections::HashMap;
use std::time::Duration;

const TABLES_PER_REPORT: usize = 1_000;
const TRIES: u64 = 20;

#[derive(Clone, Copy, Debug, PartialEq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum LoadStatus {
    Running,
    Completed,
    Failed,
}

/// One connection's copy of one table.
#[derive(Clone, Debug, PartialEq, Serialize)]
pub struct TableProgress {
    pub connection_id: String,
    pub schema_name: String,
    pub table_name: String,
    pub status: LoadStatus,
    /// all rows sent so far; None when they were not counted
    pub rows: Option<u64>,
    pub rows_estimated: Option<u64>,
}

/// Reports for one source. Does nothing when the control plane did not give the first load to
/// this worker: it then follows another one, and two reports would mix.
#[derive(Clone)]
pub struct LoadReporter {
    api: ControlPlane,
    path: Option<String>,
    /// which requested reload the rows belong to, so that a late report of an older load is told apart
    reload: Option<String>,
    /// the same for single tables, by (connection, schema, table)
    tables: HashMap<(String, String, String), String>,
}

impl LoadReporter {
    pub fn new(source: &SourceAssignment, sv: &Services) -> Self {
        Self {
            api: sv.api.clone(),
            path: source.first_load.then(|| format!("/sources/{}/first-load", source.source_id)),
            reload: source.reload.clone(),
            tables: source.table_reloads.iter().map(|r| ((r.connection_id.clone(), r.schema_name.clone(), r.table_name.clone()), r.tag.clone())).collect(),
        }
    }

    fn try_send(&self, tables: &[TableProgress], error: &str) -> Result<(), String> {
        let Some(path) = &self.path else {
            return Ok(());
        };
        let error: String = error.chars().take(2000).collect();
        let tagged: Vec<_> = tables
            .iter()
            .map(|t| {
                let mut one = serde_json::json!(t);
                one["tag"] = self.tables.get(&(t.connection_id.clone(), t.schema_name.clone(), t.table_name.clone())).cloned().into();
                one
            })
            .collect();
        for part in tagged.chunks(TABLES_PER_REPORT) {
            self.api.post::<serde_json::Value>(path, &serde_json::json!({"reload": self.reload, "error": error, "tables": part}))?;
        }
        Ok(())
    }

    /// For progress: the next report says the same and more.
    pub fn send(&self, tables: &[TableProgress], error: &str) {
        if let Err(e) = self.try_send(tables, error) {
            log::warn!("{e}");
        }
    }

    /// For the end of a load, which is said only once: tries for some minutes.
    pub fn send_surely(&self, tables: &[TableProgress], ended: impl Fn() -> bool) {
        for attempt in 1..=TRIES {
            let Err(e) = self.try_send(tables, "") else {
                return;
            };
            log::warn!("the end of a first load could not be reported ({e}); attempt {attempt} of {TRIES}");
            for _ in 0..(attempt * 10).min(150) {
                if ended() {
                    return;
                }
                std::thread::sleep(Duration::from_millis(200));
            }
        }
        log::error!("the end of a first load was not reported; it is reported again when the source starts the next time");
    }

    /// Says for every table whether it is loaded. Call when a source starts, before its load.
    pub fn send_all(&self, sv: &Services, state: &SourceState, tables: &[(String, String)]) -> Result<(), String> {
        if self.path.is_none() {
            return Ok(());
        }
        let mut all = Vec::new();
        for (schema, table) in tables {
            for (_, connection) in sv.bridge.route_streams(state.source_id, schema, table)? {
                let (status, rows) = match state.load(&connection, schema, table) {
                    LoadState::Done => (LoadStatus::Completed, None),
                    LoadState::Begun(point) => (LoadStatus::Running, Some(point.rows)),
                    LoadState::New => (LoadStatus::Running, Some(0)),
                };
                all.push(TableProgress { connection_id: connection, schema_name: schema.clone(), table_name: table.clone(), status, rows, rows_estimated: None });
            }
        }
        for _ in 0..3 {
            match self.try_send(&all, "") {
                Ok(()) => return Ok(()),
                Err(e) => log::warn!("source {}: {e}", state.source_id),
            }
            std::thread::sleep(Duration::from_secs(1));
        }
        Ok(())
    }
}
