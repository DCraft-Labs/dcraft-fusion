// The connections each table goes to, with the key columns and schema_id each of them uses.
// Shared by the stream reader and the first load of a source.
use crate::bridge::{Route, StagedTask};
use crate::message::{Control, Pos, Stamp};
use crate::position::SourceError;
use crate::schema::TableDef;
use crate::sources::Services;
use std::collections::{HashMap, HashSet};
use std::sync::Mutex;
use std::time::Duration;

/// One connection's copy of one table.
pub struct Target {
    pub route: Route,
    pub keys: Vec<String>,
    pub schema_id: i64,
}

pub struct TableBook {
    sv: Services,
    source_id: String,
    tenant_id: String,
    epoch: u64,
    /// Use the table's own key even where a connection names other columns.
    own_keys: bool,
    /// (connection, schema, table) -> schema ids that connection has been told about
    announced: Mutex<HashMap<(String, String, String), HashSet<i64>>>,
}

impl TableBook {
    pub fn new(sv: &Services, source_id: &str, tenant_id: &str, epoch: u64) -> Self {
        Self {
            sv: sv.clone(),
            source_id: source_id.to_string(),
            tenant_id: tenant_id.to_string(),
            epoch,
            own_keys: false,
            announced: Mutex::new(HashMap::new()),
        }
    }

    /// For sources whose deletes hold nothing but the table's own key.
    pub fn with_own_keys(self) -> Self {
        Self { own_keys: true, ..self }
    }

    pub fn epoch(&self) -> u64 {
        self.epoch
    }

    /// Looks up the connections of a table and announces its schema_id to those that have not
    /// heard of it. Waits while the control plane cannot answer: the source keeps the changes.
    pub fn targets(&self, con: &mut Option<redis::Connection>, def: &TableDef, pos: Pos, safe_pos: Pos, ts: i64) -> Result<Vec<Target>, SourceError> {
        let mut attempt = 0u64;
        loop {
            match self.try_targets(con, def, pos, safe_pos, ts) {
                Err(SourceError::Retry(e)) => {
                    attempt += 1;
                    if attempt == 1 || attempt % 20 == 0 {
                        log::error!("source {}: cannot look up {}.{} ({}); holding its changes (attempt {})", self.source_id, def.schema, def.table, e, attempt);
                    }
                    self.sv.metrics.record_error(&self.tenant_id, &self.source_id, "route_lookup_failed");
                    std::thread::sleep(Duration::from_millis((250 * attempt).min(5_000)));
                }
                done => return done,
            }
        }
    }

    fn try_targets(&self, con: &mut Option<redis::Connection>, def: &TableDef, pos: Pos, safe_pos: Pos, ts: i64) -> Result<Vec<Target>, SourceError> {
        let routes = self.sv.bridge.routes(&self.source_id, &def.schema, &def.table)?;
        let mut targets = Vec::with_capacity(routes.len());
        for route in routes.iter() {
            let keys = self.keys(route, def)?;
            let chosen = match &route.choice {
                Some(choice) => Some(choice.apply(&def.columns, &keys).map_err(|e| {
                    SourceError::Stop(format!("{}.{} of connection {}: {e}", def.schema, def.table, route.connection_id))
                })?),
                None => None,
            };
            let columns = chosen.as_deref().unwrap_or(&def.columns);
            let schema_id = self.sv.registry.register(&route.connection_id, &def.schema, &def.table, columns, &keys, self.epoch, pos)?;
            targets.push(Target { route: route.with_keys(&keys), keys, schema_id });
        }
        // Held until the announcement is stored, so no other thread sends rows ahead of it.
        let mut announced = self.announced.lock().unwrap();
        for t in &targets {
            let ids = announced.entry((t.route.connection_id.clone(), def.schema.clone(), def.table.clone())).or_default();
            if !ids.contains(&t.schema_id) {
                let stamp = Stamp { schema_id: t.schema_id, epoch: self.epoch, safe_pos, snapshot: false };
                let task: Vec<StagedTask> = t.route.control_task(Control::SchemaChange, &stamp, ts).into_iter().collect();
                self.store(con, &task);
                ids.insert(t.schema_id);
            }
        }
        Ok(targets)
    }

    /// The columns chosen for the connection, else the table's own primary key.
    fn keys(&self, route: &Route, def: &TableDef) -> Result<Vec<String>, SourceError> {
        let keys = if self.own_keys || route.primary_keys.is_empty() { &def.keys } else { &route.primary_keys };
        if keys.is_empty() {
            return Err(SourceError::Stop(format!(
                "{}.{} has no primary key and connection {} names no key columns, so its rows cannot be told apart. Choose key columns for this table",
                def.schema, def.table, route.connection_id
            )));
        }
        if let Some(missing) = keys.iter().find(|k| !def.columns.iter().any(|c| &c.name == *k)) {
            return Err(SourceError::Stop(format!("{}.{} has no column '{}', which connection {} uses as a key", def.schema, def.table, missing, route.connection_id)));
        }
        Ok(keys.clone())
    }

    /// Hands messages to Redis and returns when they are stored.
    pub fn store(&self, con: &mut Option<redis::Connection>, tasks: &[StagedTask]) {
        self.sv.bridge.store(con, &self.sv.redis_client, tasks, |attempt, e| {
            if attempt == 1 || attempt % 20 == 0 {
                log::error!("source {}: Redis did not take {} message(s) ({}); trying again (attempt {})", self.source_id, tasks.len(), e, attempt);
            }
            self.sv.metrics.record_error(&self.tenant_id, &self.source_id, "redis_handoff_retry");
        });
    }
}
