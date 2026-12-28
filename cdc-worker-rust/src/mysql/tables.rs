// The tables being copied, and the layout each of them has at the current place in the log.
use super::connect::Server;
use super::layout::{from_log, from_server, Layout, SavedLayout, SqlType};
use crate::position::{SourceError, SourceState};
use mysql_common::binlog::events::TableMapEvent;
use ::mysql::Conn;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;

pub struct Tables<'a> {
    server: &'a Server,
    state: SourceState<'a>,
    assigned: HashSet<(String, String)>,
    charsets: HashMap<u16, String>,
    /// MariaDB's log does not tell UUID and INET columns from BINARY ones
    hides_types: bool,
    /// by the number the log gives a table version; None for tables that are not copied
    by_id: HashMap<u64, Option<Arc<Layout>>>,
}

impl<'a> Tables<'a> {
    pub fn new(server: &'a Server, state: SourceState<'a>, assigned: HashSet<(String, String)>, charsets: HashMap<u16, String>, hides_types: bool) -> Self {
        Self { server, state, assigned, charsets, hides_types, by_id: HashMap::new() }
    }

    pub fn is_assigned(&self, schema: &str, table: &str) -> bool {
        self.assigned.contains(&(schema.to_string(), table.to_string()))
    }

    pub fn assigned(&self) -> impl Iterator<Item = &(String, String)> {
        self.assigned.iter()
    }

    /// Call at the start of a log file: a restarted server gives out its numbers anew.
    pub fn forget_ids(&mut self) {
        self.by_id.clear();
    }

    /// A table description from the log. `at` is its place: (file number, position).
    pub fn describe(&mut self, map: &TableMapEvent, at: (u64, u64)) -> Result<(), SourceError> {
        if self.by_id.contains_key(&map.table_id()) {
            return Ok(());
        }
        let (schema, table) = (map.database_name().into_owned(), map.table_name().into_owned());
        let layout = if self.is_assigned(&schema, &table) {
            let named = from_log(map, &self.charsets).map_err(|e| SourceError::Unreadable(format!("{schema}.{table}: {e}")))?;
            Some(match named {
                Some(layout) if self.hides_types => Arc::new(self.with_hidden_types(layout, at)?),
                Some(layout) => Arc::new(layout),
                None => Arc::new(self.unnamed(map, &schema, &table, at)?),
            })
        } else {
            None
        };
        self.by_id.insert(map.table_id(), layout);
        Ok(())
    }

    /// `None`: no description of this table was read. `Some(None)`: it is not copied.
    pub fn get(&self, id: u64) -> Option<Option<Arc<Layout>>> {
        self.by_id.get(&id).cloned()
    }

    /// The layout when the log does not name the columns: the saved one while it holds, else
    /// what the server says now.
    fn unnamed(&self, map: &TableMapEvent, schema: &str, table: &str, at: (u64, u64)) -> Result<Layout, SourceError> {
        if let Some(s) = self.saved(schema, table, at) {
            let layout = Layout::new(schema, table, s.columns, s.keys);
            if layout.fits(map) {
                return Ok(layout);
            }
        }
        let layout = from_server(&mut self.server.connect()?, schema, table)?;
        if !layout.fits(map) {
            return Err(SourceError::Unreadable(format!(
                "the log entry at {}:{} does not match the columns {schema}.{table} has now, so its values cannot be named. The table was changed after this entry was written. \
                 Set binlog_row_metadata=FULL on the server, then reload this source",
                at.0, at.1
            )));
        }
        self.save(&layout, None);
        Ok(layout)
    }

    fn saved(&self, schema: &str, table: &str, at: (u64, u64)) -> Option<SavedLayout> {
        let saved: Option<SavedLayout> = self.state.layout(schema, table).and_then(|s| serde_json::from_str(&s).ok());
        saved.filter(|s| s.until.is_none_or(|until| at <= until))
    }

    /// Asks the server, once per version of the table, which BINARY columns are something else.
    fn with_hidden_types(&self, layout: Layout, at: (u64, u64)) -> Result<Layout, SourceError> {
        let may_hide = |kind: &SqlType| matches!(kind, SqlType::Binary { fixed: Some(4 | 16) });
        if !layout.columns.iter().any(|c| may_hide(&c.kind)) {
            return Ok(layout);
        }
        let (schema, table) = (layout.def.schema.clone(), layout.def.table.clone());
        let known = match self.saved(&schema, &table, at) {
            Some(s) => s.columns,
            None => {
                let now = from_server(&mut self.server.connect()?, &schema, &table)?;
                self.save(&now, None);
                now.columns
            }
        };
        let mut columns = layout.columns;
        for column in columns.iter_mut().filter(|c| may_hide(&c.kind)) {
            let Some(real) = known.iter().find(|k| k.name == column.name) else {
                return Err(SourceError::Unreadable(format!(
                    "the log entry at {}:{} has a column '{}' that {schema}.{table} no longer has, so its type is not known. The table was changed after this entry was written. Reload this source",
                    at.0, at.1, column.name
                )));
            };
            if matches!(real.kind, SqlType::Uuid | SqlType::Inet4 | SqlType::Inet6) {
                column.kind = real.kind.clone();
            }
        }
        Ok(Layout::new(&schema, &table, columns, layout.def.keys.clone()))
    }

    fn save(&self, layout: &Layout, until: Option<(u64, u64)>) {
        let saved = SavedLayout { columns: layout.columns.clone(), keys: layout.def.keys.clone(), until };
        self.state.save_layout(&layout.def.schema, &layout.def.table, &serde_json::json!(saved).to_string());
    }

    /// Saves how the tables look now, unless that is known, so a change of a table while the
    /// reader is down cannot be mistaken for its older shape.
    pub fn remember(&self, conn: &mut Conn) -> Result<(), SourceError> {
        for (schema, table) in &self.assigned {
            if self.state.layout(schema, table).is_none() {
                self.save(&from_server(conn, schema, table)?, None);
            }
        }
        Ok(())
    }

    /// Some table was changed at `at`. Which one cannot be told for certain from the SQL, so
    /// every saved layout is looked up again the next time its table appears.
    pub fn changed(&mut self, at: (u64, u64)) {
        self.by_id.clear();
        for (schema, table) in &self.assigned {
            let saved: Option<SavedLayout> = self.state.layout(schema, table).and_then(|s| serde_json::from_str(&s).ok());
            if let Some(s) = saved.filter(|s| s.until.is_none()) {
                self.save(&Layout::new(schema, table, s.columns, s.keys), Some(at));
            }
        }
    }

    /// For a statement that empties a table, which comes without a description of the table.
    pub fn current(&self, schema: &str, table: &str) -> Result<Layout, SourceError> {
        from_server(&mut self.server.connect()?, schema, table)
    }
}
