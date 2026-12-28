// Column lists of source tables, and the `schema_id` the control plane gives each of them.
use crate::control_plane::ControlPlane;
use crate::message::Pos;
use crate::position::SourceError;
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::sync::Mutex;

/// Column types as they are named in `table_schemas`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum ColumnType {
    Boolean,
    Int,
    Long,
    Float,
    Double,
    Decimal,
    Date,
    Time,
    Timestamp,
    Timestamptz,
    String,
    Binary,
    Struct,
    List,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct Column {
    pub name: String,
    #[serde(rename = "type")]
    pub kind: ColumnType,
    pub nullable: bool,
    pub precision: Option<u32>,
    pub scale: Option<u32>,
}

impl Column {
    pub fn new(name: &str, kind: ColumnType, nullable: bool) -> Self {
        Self { name: name.to_string(), kind, nullable, precision: None, scale: None }
    }

    pub fn decimal(name: &str, precision: u32, scale: u32, nullable: bool) -> Self {
        Self { precision: Some(precision), scale: Some(scale), ..Self::new(name, ColumnType::Decimal, nullable) }
    }
}

/// One version of a relational table.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct TableDef {
    pub schema: String,
    pub table: String,
    pub columns: Vec<Column>,
    /// The table's own primary key, in key order. Empty when it has none.
    pub keys: Vec<String>,
}

#[derive(Deserialize)]
struct Registered {
    schema_id: i64,
    #[serde(default)]
    columns: Vec<Column>,
}

type CacheKey = (String, String, String, Vec<Column>, Vec<String>);

/// Turns column lists into schema ids. The same list always gives the same id.
pub struct SchemaRegistry {
    api: ControlPlane,
    ids: Mutex<HashMap<CacheKey, i64>>,
}

impl SchemaRegistry {
    pub fn new(api: ControlPlane) -> Self {
        Self { api, ids: Mutex::new(HashMap::new()) }
    }

    #[allow(clippy::too_many_arguments)]
    pub fn register(
        &self,
        connection_id: &str,
        schema: &str,
        table: &str,
        columns: &[Column],
        keys: &[String],
        epoch: u64,
        pos: Pos,
    ) -> Result<i64, SourceError> {
        let key = (connection_id.to_string(), schema.to_string(), table.to_string(), columns.to_vec(), keys.to_vec());
        if let Some(id) = self.ids.lock().unwrap().get(&key) {
            return Ok(*id);
        }
        let body = serde_json::json!({
            "connection_id": connection_id,
            "source_schema": schema,
            "source_table": table,
            "columns": columns,
            "primary_keys": keys,
            "valid_from": {"epoch": epoch, "pos": pos},
        });
        let r: Registered = self.api.post_unless_held("/table-schemas", &body)?;
        self.ids.lock().unwrap().insert(key, r.schema_id);
        Ok(r.schema_id)
    }

    /// The column list behind an id.
    pub fn columns_of(&self, schema_id: i64) -> Result<Vec<Column>, String> {
        let found: Option<Registered> = self.api.get(&format!("/table-schemas/{schema_id}"), &[])?;
        found.map(|r| r.columns).ok_or_else(|| format!("schema_id {schema_id} is not known"))
    }

    /// The newest registered column list of a table. Empty when there is none.
    pub fn latest(&self, connection_id: &str, schema: &str, table: &str) -> Result<Vec<Column>, String> {
        let query = [("connection_id", connection_id), ("source_schema", schema), ("source_table", table)];
        let found: Option<Option<Registered>> = self.api.get("/table-schemas/latest", &query)?;
        Ok(found.flatten().map(|r| r.columns).unwrap_or_default())
    }
}
