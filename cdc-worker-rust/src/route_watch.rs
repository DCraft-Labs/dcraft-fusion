// Notices connections that come and go while a source is being read.
//
// A paused connection has no route, so the changes made meanwhile are not sent to it. When it
// comes back its tables must be loaded again, or it would miss them without a word.
use crate::bridge::TransformBridge;
use crate::position::SourceState;
use std::collections::HashSet;
use std::time::{Duration, Instant};

const EVERY: Duration = Duration::from_secs(60);

pub struct RouteWatch {
    /// (schema, table) being copied. Empty means everything: nothing is watched then.
    tables: Vec<(String, String)>,
    /// whether tables that were never loaded should be
    loads: bool,
    /// (connection, "schema.table") whose load this run already takes care of
    planned: HashSet<(String, String)>,
    checked: Instant,
}

impl RouteWatch {
    pub fn new(tables: Vec<(String, String)>, loads: bool, planned: HashSet<(String, String)>) -> Self {
        Self { tables, loads, planned, checked: Instant::now() }
    }

    /// True when the source has to start again to load a copy that is new or came back.
    pub fn restart_needed(&mut self, bridge: &TransformBridge, state: &SourceState) -> bool {
        if self.checked.elapsed() < EVERY {
            return false;
        }
        self.checked = Instant::now();
        // A load that ended after its route was gone has marked itself as done once more.
        for copy in bridge.take_gone(state.source_id) {
            state.forget_load(&copy.0, &copy.1);
            self.planned.remove(&copy);
        }
        match forget_lost(bridge, state, &self.tables) {
            Ok(routed) => {
                // One that went away was forgotten, so it is loaded again when it returns.
                self.planned.retain(|copy| routed.contains(copy));
                self.loads
                    && routed.iter().any(|(connection, table)| {
                        let (schema, name) = table.split_once('.').unwrap_or(("", table));
                        !self.planned.contains(&(connection.clone(), table.clone())) && !state.load_done(connection, schema, name)
                    })
            }
            Err(e) => {
                log::warn!("source {}: could not check its connections: {}", state.source_id, e);
                false
            }
        }
    }
}

/// Forgets the loads of copies without a route. Returns the (connection, "schema.table") that
/// have one. Also called when a source starts, for what happened while it was down.
pub fn forget_lost(bridge: &TransformBridge, state: &SourceState, tables: &[(String, String)]) -> Result<HashSet<(String, String)>, String> {
    let mut routed = HashSet::new();
    for (connection, table) in bridge.take_gone(state.source_id) {
        state.forget_load(&connection, &table);
    }
    for (schema, table) in tables {
        for (_, connection) in bridge.route_streams(state.source_id, schema, table)? {
            routed.insert((connection, format!("{schema}.{table}")));
        }
    }
    if !tables.is_empty() {
        for lost in state.forget_loads_except(&routed) {
            log::warn!("source {}: {} has no route any more; it will need a new first load if it returns", state.source_id, lost);
        }
    }
    Ok(routed)
}
