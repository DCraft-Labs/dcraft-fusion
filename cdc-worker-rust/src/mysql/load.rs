// Reads whole tables for the first load, in the order of the primary key and in pieces, so a
// restart can continue and no query holds a very old view of the data.
use super::connect::{source_error, Server};
use super::layout::{from_server, Layout, LayoutColumn, SqlType};
use super::value::from_query;
use crate::first_load::{Page, TableReader};
use crate::pipeline::Row;
use crate::position::{KeyRange, SourceError};
use ::mysql::prelude::Queryable;
use ::mysql::{Conn, Params, Value as Sql};
use base64::Engine;
use serde_json::Value;

const ROWS_PER_QUERY: usize = 50_000;
const ROWS_PER_PAGE: usize = 1_000;
const BYTES_PER_PAGE: usize = 8 << 20;

pub struct MysqlTableReader {
    conn: Conn,
}

impl MysqlTableReader {
    pub fn open(server: &Server) -> Result<Self, SourceError> {
        Ok(Self { conn: server.connect()? })
    }

    /// Runs one query and hands its rows over. Returns the number of rows and the last key.
    fn query(
        &mut self,
        layout: &Layout,
        keys: &[&LayoutColumn],
        range: &KeyRange,
        after: Option<&str>,
        on_page: &mut dyn FnMut(Page) -> Result<(), SourceError>,
    ) -> Result<(usize, Option<String>), SourceError> {
        let (sql, params) = select(layout, keys, range, after)?;
        let mut result = self.conn.exec_iter(sql, params).map_err(|e| source_error("read the table", e))?;
        let (mut count, mut last) = (0, None);
        let (mut rows, mut bytes) = (Vec::new(), 0);
        let mut hand_over = |rows: Vec<Row>, last: &mut Option<String>| {
            if let (Some(row), false) = (rows.last(), keys.is_empty()) {
                *last = Some(Value::from(keys.iter().map(|k| row[&k.name].clone()).collect::<Vec<_>>()).to_string());
            }
            on_page(Page { def: &layout.def, rows, after: last.clone() })
        };
        for sql_row in result.by_ref() {
            let values = sql_row.map_err(|e| source_error("read the table", e))?.unwrap();
            let mut row = Row::with_capacity(values.len());
            for (column, value) in layout.columns.iter().zip(&values) {
                bytes += if let Sql::Bytes(b) = value { b.len() } else { 8 };
                row.insert(column.name.clone(), from_query(value, &column.kind).map_err(|e| SourceError::Stop(format!("column '{}': {e}", column.name)))?);
            }
            rows.push(row);
            count += 1;
            if rows.len() >= ROWS_PER_PAGE || bytes >= BYTES_PER_PAGE {
                hand_over(std::mem::take(&mut rows), &mut last)?;
                bytes = 0;
            }
        }
        if !rows.is_empty() {
            hand_over(rows, &mut last)?;
        }
        Ok((count, last))
    }
}

impl TableReader for MysqlTableReader {
    fn read(&mut self, schema: &str, table: &str, range: &KeyRange, after: Option<&str>, on_page: &mut dyn FnMut(Page) -> Result<(), SourceError>) -> Result<(), SourceError> {
        let mut after = after.map(str::to_string);
        loop {
            // Asked for before every query: the table may be changed while it is loaded.
            let layout = from_server(&mut self.conn, schema, table)?;
            let keys: Vec<&LayoutColumn> = layout.def.keys.iter().filter_map(|k| layout.columns.iter().find(|c| &c.name == k)).collect();
            if keys.is_empty() || !keys.iter().all(|k| k.kind.sorts()) {
                // Nothing to continue after, so the table is read in one go.
                return self.query(&layout, &[], range, None, on_page).map(|_| ());
            }
            let (count, last) = self.query(&layout, &keys, range, after.as_deref(), on_page)?;
            if count < ROWS_PER_QUERY {
                return Ok(());
            }
            after = last;
        }
    }
}

fn quoted(name: &str) -> String {
    format!("`{}`", name.replace('`', "``"))
}

fn select(layout: &Layout, keys: &[&LayoutColumn], range: &KeyRange, after: Option<&str>) -> Result<(String, Params), SourceError> {
    let columns: Vec<String> = layout.columns.iter().map(|c| quoted(&c.name)).collect();
    let mut sql = format!("SELECT {} FROM {}.{}", columns.join(", "), quoted(&layout.def.schema), quoted(&layout.def.table));
    let mut params: Vec<Sql> = Vec::new();
    if keys.is_empty() {
        if !range.is_everything() {
            return Err(SourceError::Stop("only a table with a key that can be sorted can be loaded in part. Load the whole table again".to_string()));
        }
        return Ok((sql, Params::Empty));
    }
    let mut limits: Vec<String> = Vec::new();
    let names: Vec<String> = keys.iter().map(|k| quoted(&k.name)).collect();
    if let Some(after) = after {
        let last: Vec<Value> = serde_json::from_str(after).map_err(|e| SourceError::Stop(format!("the saved place in the table is damaged: {e}")))?;
        if last.len() != keys.len() {
            return Err(SourceError::Stop("the primary key was changed during the first load. Reload this source".to_string()));
        }
        let last: Vec<Sql> = keys.iter().zip(&last).map(|(k, v)| param(&k.kind, v)).collect::<Result<_, _>>()?;
        // a >= ? AND (a > ? OR (a = ? AND b > ?)): MySQL uses the index for this form, but
        // not for (a, b) > (?, ?).
        let mut cases = Vec::new();
        params.push(last[0].clone());
        for i in 0..keys.len() {
            let mut case: Vec<String> = names[..i].iter().map(|n| format!("{n} = ?")).collect();
            case.push(format!("{} > ?", names[i]));
            params.extend_from_slice(&last[..=i]);
            cases.push(format!("({})", case.join(" AND ")));
        }
        limits.push(format!("{} >= ? AND ({})", names[0], cases.join(" OR ")));
    }
    for (value, sign) in [(&range.from, ">="), (&range.to, "<=")] {
        if let Some(value) = value {
            let asked = |_| SourceError::Stop(format!("the key range does not fit the key column '{}'. Load the table again without a range", keys[0].name));
            params.push(param(&keys[0].kind, value).map_err(asked)?);
            limits.push(format!("{} {sign} ?", names[0]));
        }
    }
    if !limits.is_empty() {
        sql.push_str(&format!(" WHERE {}", limits.join(" AND ")));
    }
    sql.push_str(&format!(" ORDER BY {} LIMIT {ROWS_PER_QUERY}", names.join(", ")));
    Ok((sql, if params.is_empty() { Params::Empty } else { Params::Positional(params) }))
}

/// A key value as it was sent, turned back into something to compare the column with.
fn param(kind: &SqlType, value: &Value) -> Result<Sql, SourceError> {
    let param = match (kind, value) {
        (SqlType::Binary { .. }, Value::String(s)) => base64::engine::general_purpose::STANDARD.decode(s).ok().map(Sql::Bytes),
        (SqlType::DateTime | SqlType::Timestamp, Value::String(s)) => Some(Sql::from(s.replace('T', " ").trim_end_matches('Z'))),
        (_, Value::String(s)) => Some(Sql::from(s.as_str())),
        (_, Value::Number(n)) => n.as_i64().map(Sql::Int).or_else(|| n.as_u64().map(Sql::UInt)),
        _ => None,
    };
    param.ok_or_else(|| SourceError::Stop("the saved place in the table is damaged".to_string()))
}
