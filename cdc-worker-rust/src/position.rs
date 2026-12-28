// What a source remembers between runs, beside its position: the epoch, which server the
// position belongs to, and the state of its first load. All of it lives in the checkpoint
// database, in rows whose schema is "*" or starts with one of the prefixes below.
use crate::checkpoint::LocalCheckpointManager;
use crate::message::Pos;
use crate::sources::TableReload;
use serde::{Deserialize, Serialize};
use std::collections::HashSet;

mod copies;

const ALL: &str = "*";
const EPOCH: &str = "__epoch__";
const SERVER: &str = "__server__";
const RELOAD: &str = "__reload__";
const RELOAD_ASKED: &str = "__reload_asked__";
const SLOT_DROPPED: &str = "__slot_dropped__";
const MONGO_LOAD: &str = "__snapshot__";
const DONE: &str = "done";
const LOAD_PREFIX: &str = "load:";
/// Tables that were loaded before, or partly, and have to be loaded once more
const AGAIN_PREFIX: &str = "again:";
/// The part of a table that a person asked to load again
const RANGE_PREFIX: &str = "range:";
/// The last reload of a single table that was done
const TABLE_RELOAD_PREFIX: &str = "reloaded:";
const LAYOUT_PREFIX: &str = "layout:";
/// A reload that is not under way yet: `KEEP` until the position was looked up, then `FROM` and
/// that position until a later one is saved. `ANEW`: the source needs a new position.
const STARTING: &str = "__starting__";
const KEEP: &str = "keep";
const FROM: &str = "from ";
const ANEW: &str = "anew";
/// The saved position at which the log could not be read on
const UNREADABLE: &str = "__unreadable__";

/// Values of the first key column, both ends included. An end that is missing is open.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct KeyRange {
    #[serde(default, rename = "key_from")]
    pub from: Option<serde_json::Value>,
    #[serde(default, rename = "key_to")]
    pub to: Option<serde_json::Value>,
}

impl KeyRange {
    pub fn is_everything(&self) -> bool {
        self.from.is_none() && self.to.is_none()
    }
}

/// How far the first load of one table for one connection has come.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct LoadPoint {
    /// The position every loaded row carries. Taken before the first row is read and kept over
    /// restarts, so a loaded row never looks newer than a change that was sent.
    pub pos: Pos,
    pub epoch: u64,
    /// when `pos` was taken, in milliseconds
    pub ts: i64,
    /// Where to go on reading, in the words of the reader that wrote it.
    pub after: Option<String>,
    /// rows sent so far
    #[serde(default)]
    pub rows: u64,
    /// Every row was sent; only the message that says so is missing.
    pub sent: bool,
    /// The copy may hold rows that the source no longer has.
    #[serde(default)]
    pub reload: bool,
    /// Only these rows are read. The others stay as they are, also those that are gone at the source.
    #[serde(default)]
    pub keys: KeyRange,
}

pub enum LoadState {
    New,
    Begun(LoadPoint),
    Done,
}

/// Why a source ended.
#[derive(Debug)]
pub enum SourceError {
    /// Trying again may help: a lost connection, a restart, a timeout.
    Retry(String),
    /// Trying again gives the same answer, and going on would lose data. A person has to act.
    Stop(String),
    /// Like `Stop`, and the reason is that the log cannot be read on from the saved position:
    /// it is gone, belongs to another server, or holds something this reader cannot read.
    Unreadable(String),
}

impl From<String> for SourceError {
    fn from(e: String) -> Self {
        SourceError::Retry(e)
    }
}

impl std::fmt::Display for SourceError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            SourceError::Retry(e) | SourceError::Stop(e) | SourceError::Unreadable(e) => f.write_str(e),
        }
    }
}

/// CDC_START_AT_END=1: a source without a saved position and without a first load may begin at
/// the newest change. Without it such a source refuses to start, because every row that exists
/// already would be missing and nothing would say so.
pub fn may_start_at_end() -> bool {
    std::env::var("CDC_START_AT_END").is_ok_and(|v| v == "1")
}

pub fn no_position_error(source_id: &str, load_switch: &str) -> SourceError {
    SourceError::Stop(format!(
        "source {source_id} has no saved position. Name its type in CAPTURE_FIRST_LOAD of the control plane (or set {load_switch}=1 here) to load the existing rows first, or CDC_START_AT_END=1 to copy only changes from now on"
    ))
}

/// The saved state of one source.
pub struct SourceState<'a> {
    pub checkpoint: &'a LocalCheckpointManager,
    pub source_id: &'a str,
}

impl SourceState<'_> {
    fn get(&self, table: &str) -> Option<String> {
        self.checkpoint.get(self.source_id, ALL, table)
    }

    pub fn position(&self) -> Option<String> {
        self.get(ALL)
    }

    pub fn save_position(&self, position: &str) {
        self.checkpoint.set(self.source_id, ALL, ALL, position);
    }

    pub fn epoch(&self) -> u64 {
        self.get(EPOCH).and_then(|e| e.parse().ok()).unwrap_or(1)
    }

    pub fn next_epoch(&self) -> u64 {
        let epoch = self.epoch() + 1;
        self.checkpoint.set(self.source_id, ALL, EPOCH, &epoch.to_string());
        epoch
    }

    /// The server the saved position belongs to.
    pub fn server(&self) -> Option<String> {
        self.get(SERVER)
    }

    pub fn save_server(&self, server: &str) {
        self.checkpoint.set(self.source_id, ALL, SERVER, server);
    }

    /// CDC_RELOAD_SOURCES="<source id>:<tag>,...": loads the tables of a source again, once per
    /// tag. This is also the way out after its log was lost or its server was replaced.
    pub fn apply_reload_request(&self) {
        let requests = std::env::var("CDC_RELOAD_SOURCES").unwrap_or_default();
        let Some(tag) = requests.split(',').filter_map(|r| r.trim().split_once(':')).find(|(id, _)| *id == self.source_id).map(|(_, tag)| tag) else {
            return;
        };
        self.reload_once(RELOAD, tag, "a reload was requested");
    }

    /// The same, asked for with the reload button. The control plane sends the tag of the last
    /// request every time.
    pub fn apply_reload(&self, tag: &str) {
        self.reload_once(RELOAD_ASKED, tag, "a reload was requested on the connection page");
    }

    pub fn is_reloaded(&self, tag: &str) -> bool {
        self.get(RELOAD_ASKED).as_deref() == Some(tag)
    }

    /// The control plane dropped the slot at this time, because no connection used the source.
    /// Whoever uses it now begins like a new source.
    pub fn apply_slot_drop(&self, dropped_at: &str) {
        if self.get(SLOT_DROPPED).as_deref() != Some(dropped_at) {
            self.start_over("its replication slot was dropped while no connection used it");
            self.checkpoint.set(self.source_id, ALL, SLOT_DROPPED, dropped_at);
        }
    }

    /// Forgets the loads but keeps the position: the log since then holds deletes and key
    /// changes that were not sent yet, and no load brings those. The position is dropped only
    /// where the log cannot be read on, here or in `give_up_position`.
    fn reload_once(&self, key: &str, tag: &str, why: &str) {
        if self.get(key).as_deref() == Some(tag) {
            return;
        }
        let position = self.position();
        if position.is_some() && self.get(UNREADABLE) == position {
            self.start_over(&format!("{why} ({tag}), and the log cannot be read on from the saved position"));
        } else {
            self.checkpoint.set(self.source_id, ALL, STARTING, KEEP);
            self.checkpoint.remove(self.source_id, ALL, MONGO_LOAD);
            self.forget_loads(|_, _| true);
            log::warn!("source {}: {why} ({tag}): loading its tables again", self.source_id);
        }
        self.checkpoint.set(self.source_id, ALL, key, tag);
    }

    /// Call when the saved position cannot be used. After a request to reload, this forgets it
    /// and the source may look for a new one. Otherwise a person has to decide: the error returns.
    pub fn give_up_position(&self, error: SourceError) -> Result<(), SourceError> {
        match error {
            SourceError::Unreadable(e) if self.is_reloading() => {
                self.start_over(&e);
                Ok(())
            }
            e => Err(e),
        }
    }

    /// The server accepts the position. That its log can be read there shows when the next
    /// position is saved.
    pub fn position_found(&self) {
        match self.position() {
            Some(position) if self.is_reloading() => self.checkpoint.set(self.source_id, ALL, STARTING, &format!("{FROM}{position}")),
            _ => self.checkpoint.remove(self.source_id, ALL, STARTING),
        }
    }

    /// Whether the source starts over and has not found its new place in the log yet.
    pub fn begins_anew(&self) -> bool {
        self.get(STARTING).as_deref() == Some(ANEW)
    }

    /// Whether a reload was asked for and nothing of the log was read since.
    pub fn is_reloading(&self) -> bool {
        self.get(STARTING).is_some_and(|s| s == KEEP || s.strip_prefix(FROM).is_some_and(|from| self.position().as_deref() == Some(from)))
    }

    /// Remembers that the log could not be read on from the saved position, for the next reload.
    pub fn log_is_unreadable(&self) {
        if let Some(position) = self.position() {
            self.checkpoint.set(self.source_id, ALL, UNREADABLE, &position);
        }
    }

    fn start_over(&self, why: &str) {
        let epoch = self.next_epoch();
        self.checkpoint.set(self.source_id, ALL, STARTING, ANEW);
        for table in [ALL, SERVER, MONGO_LOAD, UNREADABLE] {
            self.checkpoint.remove(self.source_id, ALL, table);
        }
        self.forget_loads(|_, _| true);
        self.checkpoint.remove_schemas_starting_with(self.source_id, LAYOUT_PREFIX);
        log::warn!(
            "source {}: starting over at the end of the log in epoch {epoch}: {why}. Rows that were deleted or got another key since the last saved position stay in the copies until the load that follows has removed them",
            self.source_id
        );
    }

    /// Forgets the loads that `which` (connection, "schema.table") names.
    fn forget_loads(&self, which: impl Fn(&str, &str) -> bool) -> Vec<(String, String)> {
        let saved = self.checkpoint.get_all_for_source(self.source_id).into_keys();
        let mine = saved.filter_map(|(schema, table)| Some((schema.strip_prefix(LOAD_PREFIX)?.to_string(), table)));
        let mine: Vec<_> = mine.filter(|(connection, table)| which(connection, table)).collect();
        for (connection, table) in &mine {
            self.checkpoint.set(self.source_id, &format!("{AGAIN_PREFIX}{connection}"), table, "1");
            self.checkpoint.remove(self.source_id, &format!("{LOAD_PREFIX}{connection}"), table);
            self.checkpoint.remove(self.source_id, &format!("{RANGE_PREFIX}{connection}"), table);
        }
        mine
    }

    /// Whether a table was loaded before, or partly. Its copy may then hold rows that are gone.
    pub fn is_loaded_again(&self, connection_id: &str, schema: &str, table: &str) -> bool {
        self.checkpoint.get(self.source_id, &format!("{AGAIN_PREFIX}{connection_id}"), &format!("{schema}.{table}")).is_some()
    }

    pub fn is_table_reloaded(&self, r: &TableReload) -> bool {
        let (schema, table) = (format!("{TABLE_RELOAD_PREFIX}{}", r.connection_id), format!("{}.{}", r.schema_name, r.table_name));
        self.checkpoint.get(self.source_id, &schema, &table).as_deref() == Some(&r.tag)
    }

    /// Loads one table of one connection again. The position stays, as with `apply_reload`.
    pub fn apply_table_reload(&self, r: &TableReload) {
        let table = format!("{}.{}", r.schema_name, r.table_name);
        // A part is enough only for a copy that has all the rest.
        let part = !r.keys.is_everything() && self.load_done(&r.connection_id, &r.schema_name, &r.table_name);
        self.forget_load(&r.connection_id, &table);
        // Also when this worker knows of no load: whoever asks has a copy already.
        self.checkpoint.set(self.source_id, &format!("{AGAIN_PREFIX}{}", r.connection_id), &table, "1");
        let range = format!("{RANGE_PREFIX}{}", r.connection_id);
        if part {
            self.checkpoint.set(self.source_id, &range, &table, &serde_json::json!(r.keys).to_string());
        } else {
            self.checkpoint.remove(self.source_id, &range, &table);
        }
        self.checkpoint.set(self.source_id, &format!("{TABLE_RELOAD_PREFIX}{}", r.connection_id), &table, &r.tag);
        log::warn!("source {}: loading {table} of connection {} again, as asked for ({})", self.source_id, r.connection_id, r.tag);
    }

    /// Which rows of a table a load has to read.
    pub fn keys_to_load(&self, connection_id: &str, schema: &str, table: &str) -> KeyRange {
        let saved = self.checkpoint.get(self.source_id, &format!("{RANGE_PREFIX}{connection_id}"), &format!("{schema}.{table}"));
        saved.and_then(|s| serde_json::from_str(&s).ok()).unwrap_or_default()
    }

    fn load_key(connection_id: &str, schema: &str, table: &str) -> (String, String) {
        (format!("{LOAD_PREFIX}{connection_id}"), format!("{schema}.{table}"))
    }

    fn saved_load(&self, connection_id: &str, schema: &str, table: &str) -> LoadState {
        let (s, t) = Self::load_key(connection_id, schema, table);
        match self.checkpoint.get(self.source_id, &s, &t).as_deref() {
            None => LoadState::New,
            Some(DONE) => LoadState::Done,
            Some(saved) => serde_json::from_str(saved).map_or(LoadState::New, LoadState::Begun),
        }
    }

    pub fn load_done(&self, connection_id: &str, schema: &str, table: &str) -> bool {
        matches!(self.load(connection_id, schema, table), LoadState::Done)
    }

    pub fn save_load_done(&self, connection_id: &str, schema: &str, table: &str) {
        let (s, t) = Self::load_key(connection_id, schema, table);
        self.checkpoint.set(self.source_id, &s, &t, DONE);
        self.checkpoint.remove(self.source_id, &format!("{AGAIN_PREFIX}{connection_id}"), &t);
        self.checkpoint.remove(self.source_id, &format!("{RANGE_PREFIX}{connection_id}"), &t);
    }

    pub fn save_load(&self, connection_id: &str, schema: &str, table: &str, load: &LoadPoint) {
        let (s, t) = Self::load_key(connection_id, schema, table);
        self.checkpoint.set(self.source_id, &s, &t, &serde_json::json!(load).to_string());
    }

    /// Forgets the loads of copies that are no longer routed, and names them. The source moves
    /// on without them, so a copy that comes back has to be loaded again.
    pub fn forget_loads_except(&self, routed: &HashSet<(String, String)>) -> Vec<String> {
        let forgotten = self.forget_loads(|connection, table| !routed.contains(&(connection.to_string(), table.to_string())));
        forgotten.into_iter().map(|(connection, table)| format!("{table} of connection {connection}")).collect()
    }

    /// Forgets one copy that misses changes from now on.
    pub fn forget_load(&self, connection_id: &str, table: &str) {
        self.forget_loads(|c, t| c == connection_id && t == table);
    }

    /// Forgets how far a table was loaded, for every connection. Returns whether there was anything.
    pub fn forget_table_loads(&self, schema: &str, table: &str) -> bool {
        let name = format!("{schema}.{table}");
        !self.forget_loads(|_, t| t == name).is_empty()
    }

    /// The column list a table had at the saved position.
    pub fn layout(&self, schema: &str, table: &str) -> Option<String> {
        self.checkpoint.get(self.source_id, &format!("{LAYOUT_PREFIX}{schema}"), table)
    }

    pub fn save_layout(&self, schema: &str, table: &str, layout: &str) {
        self.checkpoint.set(self.source_id, &format!("{LAYOUT_PREFIX}{schema}"), table, layout);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn checkpoint() -> LocalCheckpointManager {
        LocalCheckpointManager::new(":memory:").unwrap()
    }

    fn lost() -> SourceError {
        SourceError::Unreadable("the log is gone".to_string())
    }

    /// A source whose table was loaded once and which has read the log up to "p1".
    fn copied(checkpoint: &LocalCheckpointManager) -> SourceState<'_> {
        let state = SourceState { checkpoint, source_id: "s" };
        state.save_position("p1");
        state.save_server("server");
        state.save_load_done("c", "db", "t");
        state
    }

    #[test]
    fn a_reload_keeps_the_position_and_loads_again() {
        let checkpoint = checkpoint();
        let state = copied(&checkpoint);
        let epoch = state.epoch();
        assert!(!state.is_loaded_again("c", "db", "t"));
        state.apply_reload("tag");
        assert_eq!(state.position().as_deref(), Some("p1"));
        assert_eq!((state.server().as_deref(), state.epoch()), (Some("server"), epoch));
        assert!(matches!(state.load("c", "db", "t"), LoadState::New));
        assert!(state.is_loaded_again("c", "db", "t") && state.is_reloaded("tag"));
        state.save_load_done("c", "db", "t");
        state.apply_reload("tag"); // the same request again
        assert!(state.load_done("c", "db", "t") && !state.is_loaded_again("c", "db", "t"));
    }

    #[test]
    fn one_table_of_one_connection_is_loaded_again() {
        let checkpoint = checkpoint();
        let state = copied(&checkpoint);
        state.save_load_done("other", "db", "t");
        let ask = |tag: &str, keys: serde_json::Value| -> TableReload {
            let mut r = serde_json::json!({"connection_id": "c", "schema_name": "db", "table_name": "t", "tag": tag});
            r.as_object_mut().unwrap().extend(keys.as_object().unwrap().clone());
            serde_json::from_value(r).unwrap()
        };
        let part = ask("1", serde_json::json!({"key_from": 5, "key_to": null}));
        assert!(!state.is_table_reloaded(&part));
        state.apply_table_reload(&part);
        assert!(state.is_table_reloaded(&part) && state.load_done("other", "db", "t"));
        assert_eq!(state.position().as_deref(), Some("p1"));
        assert_eq!(state.keys_to_load("c", "db", "t").from, Some(5.into()));
        // a part of a table that was not loaded completely is not enough
        state.apply_table_reload(&ask("2", serde_json::json!({"key_to": 9})));
        assert!(state.keys_to_load("c", "db", "t").is_everything() && !state.load_done("c", "db", "t"));
        assert!(state.is_loaded_again("c", "db", "t"));
    }

    #[test]
    fn a_lost_log_stops_the_source_unless_a_reload_was_asked_for() {
        let checkpoint = checkpoint();
        let state = copied(&checkpoint);
        let epoch = state.epoch();
        assert!(state.give_up_position(lost()).is_err());
        state.apply_reload("tag");
        assert!(state.give_up_position(SourceError::Stop("login refused".to_string())).is_err());
        assert_eq!(state.position().as_deref(), Some("p1"));
        assert!(state.give_up_position(lost()).is_ok());
        assert!(state.position().is_none() && state.server().is_none() && state.begins_anew());
        assert!(state.epoch() > epoch && state.is_loaded_again("c", "db", "t"));
        state.save_position("p9");
        state.position_found();
        assert!(!state.begins_anew());
        assert!(state.give_up_position(lost()).is_err(), "one request starts over once");
    }

    /// Only so are rows removed that were deleted at the source while the connection was paused.
    #[test]
    fn a_load_that_was_left_halfway_counts_as_loaded_before() {
        let checkpoint = checkpoint();
        let state = SourceState { checkpoint: &checkpoint, source_id: "s" };
        state.forget_load("c", "db.t");
        assert!(!state.is_loaded_again("c", "db", "t"), "it never began");
        let point = LoadPoint { pos: [1, 0, 0], epoch: 1, ts: 0, after: None, rows: 0, sent: false, reload: false, keys: KeyRange::default() };
        state.save_load("c", "db", "t", &point);
        assert!(matches!(state.load("c", "db", "t"), LoadState::Begun(_)) && !state.load_done("c", "db", "t"));
        state.forget_load("c", "db.t");
        assert!(state.is_loaded_again("c", "db", "t") && matches!(state.load("c", "db", "t"), LoadState::New));
    }

    #[test]
    fn a_reload_ends_with_the_first_new_position() {
        let checkpoint = checkpoint();
        let state = copied(&checkpoint);
        state.apply_reload("tag");
        state.position_found();
        assert!(state.is_reloading(), "opened, but nothing was read yet");
        state.save_position("p2");
        assert!(!state.is_reloading());
        assert!(state.give_up_position(lost()).is_err());
        state.log_is_unreadable();
        state.apply_reload("next");
        assert!(state.position().is_none(), "reading on from there is known to fail");
    }
}
