// What the database says about its tables: columns, types and primary keys.
use super::client::Client;
use super::value::Kind;
use crate::position::SourceError;
use crate::schema::TableDef;
use postgres_protocol::escape::{escape_identifier, escape_literal};
use std::collections::HashMap;
use std::sync::Arc;

/// Name, type and type modifier, as the log and the catalog both give them.
pub type RawColumn = (String, u32, i32);

/// A table version: how to read its values, and how it is registered.
pub struct Shape {
    pub kinds: Vec<Kind>,
    pub def: Arc<TableDef>,
}

/// Remembers what user-defined types are made of.
#[derive(Default)]
pub struct Types(HashMap<(u32, i32), Kind>);

impl Types {
    pub fn shape(&mut self, client: &mut Client, schema: &str, table: &str, columns: &[RawColumn], keys: Vec<String>) -> Result<Shape, SourceError> {
        let kinds = columns.iter().map(|(_, id, modifier)| self.kind(client, *id, *modifier)).collect::<Result<Vec<_>, _>>()?;
        let def = TableDef {
            schema: schema.to_string(),
            table: table.to_string(),
            columns: columns.iter().zip(&kinds).map(|((name, ..), kind)| kind.column(name, keys.contains(name))).collect(),
            keys,
        };
        Ok(Shape { kinds, def: Arc::new(def) })
    }

    /// A domain is read as the type below it. Other types that are not built in are text.
    fn kind(&mut self, client: &mut Client, id: u32, modifier: i32) -> Result<Kind, SourceError> {
        if let Some(kind) = Kind::of(id, modifier).or_else(|| self.0.get(&(id, modifier)).copied()) {
            return Ok(kind);
        }
        let sql = format!("SELECT typbasetype, typtypmod FROM pg_catalog.pg_type WHERE oid = {id} AND typtype = 'd'");
        let domain = client.rows("read a column type", &sql)?;
        let base = domain.first().and_then(|row| Some((row.first()?.as_ref()?.parse().ok()?, row.get(1)?.as_ref()?.parse().ok()?)));
        let kind = match base {
            Some((base, base_modifier)) => self.kind(client, base, base_modifier)?,
            None => Kind::Text,
        };
        self.0.insert((id, modifier), kind);
        Ok(kind)
    }
}

pub fn quoted(schema: &str, table: &str) -> String {
    format!("{}.{}", escape_identifier(schema), escape_identifier(table))
}

/// A table as the catalog describes it. Two equal answers mean that it was not changed or
/// rewritten in between.
#[derive(Debug, PartialEq)]
pub struct TableFacts {
    pub partitioned: bool,
    pub columns: Vec<RawColumn>,
    pub keys: Vec<String>,
    id: String,
    /// The files of the table and its partitions. They change when it is rewritten or emptied.
    files: String,
}

impl TableFacts {
    /// The table in a FROM clause. Child tables are tables of their own; partitions are not.
    pub fn from_clause(&self, schema: &str, table: &str) -> String {
        format!("{}{}", if self.partitioned { "" } else { "ONLY " }, quoted(schema, table))
    }
}

/// None when there is no such table.
pub fn describe(client: &mut Client, schema: &str, table: &str) -> Result<Option<TableFacts>, SourceError> {
    const WHAT: &str = "describe the table";
    let sql = format!(
        "SELECT c.oid, c.relkind, (SELECT string_agg(l.oid || ':' || l.relfilenode, ',' ORDER BY l.oid) FROM pg_catalog.pg_class l \
           WHERE l.oid = c.oid OR l.oid IN (SELECT p.relid::oid FROM pg_catalog.pg_partition_tree(c.oid) p)) \
         FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace \
         WHERE n.nspname = {} AND c.relname = {} AND c.relkind IN ('r', 'p')",
        escape_literal(schema),
        escape_literal(table)
    );
    let Some(row) = client.rows(WHAT, &sql)?.into_iter().next() else {
        return Ok(None);
    };
    let mut row = row.into_iter().map(Option::unwrap_or_default);
    let (id, kind, files) = (row.next().unwrap_or_default(), row.next().unwrap_or_default(), row.next().unwrap_or_default());
    // Generated columns are not in the log, so the first load leaves them out as well.
    let sql = format!(
        "SELECT attname, atttypid, atttypmod FROM pg_catalog.pg_attribute \
         WHERE attrelid = {id} AND attnum > 0 AND NOT attisdropped AND attgenerated = '' ORDER BY attnum"
    );
    let columns = client.rows(WHAT, &sql)?.into_iter().map(raw_column).collect::<Option<Vec<_>>>();
    let columns = columns.ok_or_else(|| SourceError::Retry("the column list cannot be read".to_string()))?;
    Ok(Some(TableFacts { partitioned: kind == "p", columns, keys: keys_of(client, &id)?, id, files }))
}

fn raw_column(row: Vec<Option<String>>) -> Option<RawColumn> {
    let mut row = row.into_iter();
    Some((row.next()??, row.next()??.parse().ok()?, row.next()??.parse().ok()?))
}

fn keys_of(client: &mut Client, table_id: &str) -> Result<Vec<String>, SourceError> {
    let sql = format!(
        "SELECT a.attname FROM pg_catalog.pg_index i CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, place) \
         JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum \
         WHERE i.indrelid = {table_id} AND i.indisprimary AND k.place <= i.indnkeyatts ORDER BY k.place"
    );
    Ok(client.rows("read the primary key", &sql)?.into_iter().filter_map(|row| row.into_iter().next().flatten()).collect())
}

/// The numbers of the columns of these tables as they are now, as the control plane wants them.
/// A column keeps its number when it is renamed.
pub fn column_ids(client: &mut Client, tables: &[(String, String)]) -> Result<Vec<serde_json::Value>, SourceError> {
    let names: Vec<_> = tables.iter().map(|(s, t)| format!("({}, {})", escape_literal(s), escape_literal(t))).collect();
    let sql = format!(
        "SELECT n.nspname, c.relname, json_object_agg(a.attname, a.attnum) FROM pg_catalog.pg_class c \
         JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace \
         JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped \
         WHERE (n.nspname, c.relname) IN ({}) GROUP BY 1, 2",
        names.join(", ")
    );
    let rows = client.rows("read the column numbers", &sql)?;
    Ok(rows.into_iter().filter_map(|row| {
        let mut row = row.into_iter().flatten();
        let (schema, table, ids) = (row.next()?, row.next()?, row.next()?);
        let ids: serde_json::Value = serde_json::from_str(&ids).ok()?;
        Some(serde_json::json!({"schema_name": schema, "table_name": table, "column_ids": ids}))
    }).collect())
}

/// The primary key of a table by its id, as it is now.
pub fn primary_key(client: &mut Client, table_id: u32) -> Result<Vec<String>, SourceError> {
    keys_of(client, &table_id.to_string())
}
