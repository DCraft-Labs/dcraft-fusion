// Sources that are copied without following their changes, and connections that want only changes.
use super::{LoadState, SourceState, ALL};
use crate::message::Pos;
use std::collections::HashSet;

/// The place the rows of the last copy without the log got. Its presence says that the log is not read.
const WITHOUT_LOG: &str = "__without_log__";
/// Connections that do not get the rows that exist already
const NO_LOAD_PREFIX: &str = "no_load:";

impl SourceState<'_> {
    /// Says whether anybody needs the changes of this source. When that turns, positions from before
    /// say nothing about those after it: a new epoch begins, and everything is loaded again.
    pub fn apply_following(&self, follow: bool) {
        let without_log = self.get(WITHOUT_LOG).is_some();
        if follow && without_log {
            self.start_over("its changes are followed from now on");
            self.checkpoint.remove(self.source_id, ALL, WITHOUT_LOG);
        } else if !follow && !without_log {
            if self.position().is_some() || !self.checkpoint.get_all_for_source(self.source_id).is_empty() {
                self.start_over("every connection of it copies only once now");
            }
            self.checkpoint.set(self.source_id, ALL, WITHOUT_LOG, "[0,0,0]");
        }
    }

    /// Whether `apply_following` would begin anew.
    pub fn turns(&self, follow: bool) -> bool {
        follow == self.get(WITHOUT_LOG).is_some()
    }

    /// The place for rows that are read without the log. It is later than any before it.
    pub fn next_place_without_log(&self) -> Pos {
        let last: Pos = self.get(WITHOUT_LOG).and_then(|s| serde_json::from_str(&s).ok()).unwrap_or_default();
        let seconds = (crate::envelope::now_ms() / 1000) as u64;
        let next = if seconds > last[0] { [seconds, 0, 0] } else { [last[0], last[1] + 1, 0] };
        self.checkpoint.set(self.source_id, ALL, WITHOUT_LOG, &serde_json::json!(next).to_string());
        next
    }

    /// These connections get only changes: all their tables count as loaded.
    pub fn apply_without_first_copy(&self, connections: &[String]) {
        let before: HashSet<String> = self
            .checkpoint
            .get_all_for_source(self.source_id)
            .into_keys()
            .filter_map(|(schema, _)| schema.strip_prefix(NO_LOAD_PREFIX).map(str::to_string))
            .collect();
        for gone in before.iter().filter(|c| !connections.contains(c)) {
            self.checkpoint.remove(self.source_id, &format!("{NO_LOAD_PREFIX}{gone}"), ALL);
        }
        for new in connections.iter().filter(|c| !before.contains(*c)) {
            self.checkpoint.set(self.source_id, &format!("{NO_LOAD_PREFIX}{new}"), ALL, "1");
        }
    }

    fn gets_only_changes(&self, connection_id: &str) -> bool {
        self.checkpoint.get(self.source_id, &format!("{NO_LOAD_PREFIX}{connection_id}"), ALL).is_some()
    }

    pub fn load(&self, connection_id: &str, schema: &str, table: &str) -> LoadState {
        if self.gets_only_changes(connection_id) { LoadState::Done } else { self.saved_load(connection_id, schema, table) }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::checkpoint::LocalCheckpointManager;

    #[test]
    fn every_turn_begins_a_new_epoch_and_loads_again() {
        let checkpoint = LocalCheckpointManager::new(":memory:").unwrap();
        let state = SourceState { checkpoint: &checkpoint, source_id: "s" };
        state.apply_following(true);
        assert_eq!(state.epoch(), 1, "nothing changes for a source that was always followed");
        state.save_position("p1");
        state.save_load_done("c", "db", "t");
        state.apply_following(false);
        assert_eq!((state.epoch(), state.position()), (2, None));
        assert!(!state.load_done("c", "db", "t") && state.is_loaded_again("c", "db", "t"));
        state.position_found();
        state.save_load_done("c", "db", "t");
        let (first, second) = (state.next_place_without_log(), state.next_place_without_log());
        assert!(second > first);
        state.apply_following(false);
        assert_eq!((state.epoch(), state.load_done("c", "db", "t")), (2, true), "the same as before");
        state.apply_following(true);
        assert!(state.epoch() == 3 && state.begins_anew() && !state.load_done("c", "db", "t"));
    }

    #[test]
    fn only_the_named_connections_go_without_a_first_copy() {
        let checkpoint = LocalCheckpointManager::new(":memory:").unwrap();
        let state = SourceState { checkpoint: &checkpoint, source_id: "s" };
        state.apply_without_first_copy(&["c".to_string()]);
        assert!(state.load_done("c", "db", "t") && !state.load_done("other", "db", "t"));
        state.apply_without_first_copy(&[]);
        assert!(!state.load_done("c", "db", "t"), "it wants everything now");
    }
}
