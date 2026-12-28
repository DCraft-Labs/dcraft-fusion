// The columns of a table, in the order of its log entries.
//
// With binlog_row_metadata=FULL the log itself names them. Otherwise they come from
// INFORMATION_SCHEMA, which only knows the table as it is now: the answer is saved with the
// position and asked for again after a change of the table was read from the log.
use super::connect::source_error;
use super::value::decode;
use crate::position::SourceError;
use crate::schema::{Column, ColumnType, TableDef};
use ::mysql::prelude::Queryable;
use ::mysql::Conn;
use mysql_common::binlog::events::{OptionalMetaExtractor, OptionalMetadataField, TableMapEvent};
use mysql_common::constants::ColumnType as LogType;
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::sync::Arc;

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub enum SqlType {
    Int { bits: u8, unsigned: bool },
    Float,
    Double,
    Decimal { precision: u32, scale: u32 },
    Date,
    Time,
    DateTime,
    Timestamp,
    Year,
    Bit { bits: u32 },
    Enum { labels: Vec<String> },
    Set { labels: Vec<String> },
    Text { charset: String },
    /// `fixed`: the length of BINARY(n)
    Binary { fixed: Option<u32> },
    Json,
    /// MariaDB; the log shows these three as BINARY(n)
    Uuid,
    Inet4,
    Inet6,
}

impl SqlType {
    /// As registered in `table_schemas`.
    fn column(&self, name: &str, nullable: bool) -> Column {
        let kind = match self {
            SqlType::Decimal { precision, scale } if *precision <= 38 => return Column::decimal(name, *precision, *scale, nullable),
            // Too wide for a decimal of the lake
            SqlType::Decimal { .. } => ColumnType::String,
            SqlType::Int { bits: 64, unsigned: true } | SqlType::Bit { bits: 64 } => return Column::decimal(name, 20, 0, nullable),
            SqlType::Int { bits: 64, .. } | SqlType::Int { bits: 32, unsigned: true } => ColumnType::Long,
            SqlType::Int { .. } | SqlType::Year => ColumnType::Int,
            SqlType::Bit { bits: 1 } => ColumnType::Boolean,
            SqlType::Bit { .. } => ColumnType::Long,
            SqlType::Float => ColumnType::Float,
            SqlType::Double => ColumnType::Double,
            SqlType::Date => ColumnType::Date,
            SqlType::Time => ColumnType::Time,
            SqlType::DateTime => ColumnType::Timestamp,
            SqlType::Timestamp => ColumnType::Timestamptz,
            SqlType::Enum { .. } | SqlType::Set { .. } | SqlType::Text { .. } | SqlType::Json => ColumnType::String,
            SqlType::Uuid | SqlType::Inet4 | SqlType::Inet6 => ColumnType::String,
            SqlType::Binary { .. } => ColumnType::Binary,
        };
        Column::new(name, kind, nullable)
    }

    /// Whether a column of this type can appear in the log as `log`.
    fn fits(&self, log: LogType, meta: &[u8]) -> bool {
        use LogType::*;
        match self {
            SqlType::Int { bits, .. } => int_bits(log) == Some(*bits),
            SqlType::Float => log == MYSQL_TYPE_FLOAT,
            SqlType::Double => log == MYSQL_TYPE_DOUBLE,
            SqlType::Decimal { precision, scale } => log == MYSQL_TYPE_NEWDECIMAL && meta == [*precision as u8, *scale as u8],
            SqlType::Date => matches!(log, MYSQL_TYPE_DATE | MYSQL_TYPE_NEWDATE),
            SqlType::Time => matches!(log, MYSQL_TYPE_TIME | MYSQL_TYPE_TIME2),
            SqlType::DateTime => matches!(log, MYSQL_TYPE_DATETIME | MYSQL_TYPE_DATETIME2),
            SqlType::Timestamp => matches!(log, MYSQL_TYPE_TIMESTAMP | MYSQL_TYPE_TIMESTAMP2),
            SqlType::Year => log == MYSQL_TYPE_YEAR,
            SqlType::Bit { bits } => log == MYSQL_TYPE_BIT && meta.len() == 2 && meta[1] as u32 * 8 + meta[0] as u32 == *bits,
            SqlType::Enum { .. } => log == MYSQL_TYPE_ENUM,
            SqlType::Set { .. } => log == MYSQL_TYPE_SET,
            SqlType::Text { .. } | SqlType::Binary { .. } => is_bytes(log),
            // MariaDB keeps JSON as text, and its INFORMATION_SCHEMA says so.
            SqlType::Json => log == MYSQL_TYPE_JSON,
            SqlType::Uuid | SqlType::Inet6 => log == MYSQL_TYPE_STRING && fixed_length(meta) == 16,
            SqlType::Inet4 => log == MYSQL_TYPE_STRING && fixed_length(meta) == 4,
        }
    }

    /// Whether rows can be read in the order of this type and continued after a value.
    pub fn sorts(&self) -> bool {
        matches!(
            self,
            SqlType::Int { .. }
                | SqlType::Decimal { .. }
                | SqlType::Date
                | SqlType::DateTime
                | SqlType::Timestamp
                | SqlType::Text { .. }
                | SqlType::Binary { .. }
                | SqlType::Uuid
                | SqlType::Inet4
                | SqlType::Inet6
        )
    }
}

fn int_bits(log: LogType) -> Option<u8> {
    match log {
        LogType::MYSQL_TYPE_TINY => Some(8),
        LogType::MYSQL_TYPE_SHORT => Some(16),
        LogType::MYSQL_TYPE_INT24 => Some(24),
        LogType::MYSQL_TYPE_LONG => Some(32),
        LogType::MYSQL_TYPE_LONGLONG => Some(64),
        _ => None,
    }
}

fn is_bytes(log: LogType) -> bool {
    use LogType::*;
    matches!(
        log,
        MYSQL_TYPE_STRING | MYSQL_TYPE_VAR_STRING | MYSQL_TYPE_VARCHAR | MYSQL_TYPE_TINY_BLOB | MYSQL_TYPE_MEDIUM_BLOB | MYSQL_TYPE_LONG_BLOB | MYSQL_TYPE_BLOB
            | MYSQL_TYPE_GEOMETRY | MYSQL_TYPE_VECTOR
    )
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct LayoutColumn {
    pub name: String,
    pub kind: SqlType,
    pub nullable: bool,
}

/// A table version: how to read its rows, and how it is registered.
#[derive(Clone, Debug, PartialEq)]
pub struct Layout {
    pub columns: Vec<LayoutColumn>,
    pub def: Arc<TableDef>,
}

impl Layout {
    pub fn new(schema: &str, table: &str, columns: Vec<LayoutColumn>, keys: Vec<String>) -> Self {
        let def = TableDef {
            schema: schema.to_string(),
            table: table.to_string(),
            columns: columns.iter().map(|c| c.kind.column(&c.name, c.nullable)).collect(),
            keys,
        };
        Self { columns, def: Arc::new(def) }
    }

    /// Whether rows described by this log entry can be read with this layout.
    pub fn fits(&self, map: &TableMapEvent) -> bool {
        map.columns_count() as usize == self.columns.len()
            && self.columns.iter().enumerate().all(|(i, c)| match map.get_column_type(i) {
                Ok(Some(log)) => c.kind.fits(log, map.get_column_metadata(i).unwrap_or(&[])),
                _ => false,
            })
    }
}

/// Reads the layout from the log entry. None when the server does not write column names.
pub fn from_log(map: &TableMapEvent, charsets: &HashMap<u16, String>) -> Result<Option<Layout>, String> {
    let meta = OptionalMetaExtractor::new(map.iter_optional_meta()).map_err(|e| e.to_string())?;
    let names: Vec<String> = meta.iter_column_name().map(|n| n.map(|n| n.name().into_owned())).collect::<Result<_, _>>().map_err(|e| e.to_string())?;
    if names.len() != map.columns_count() as usize {
        return Ok(None);
    }
    let (mut enums, mut sets) = labels(map)?;
    let mut unsigned = meta.iter_signedness();
    let mut text_charsets = meta.iter_charset();
    let mut label_charsets = meta.iter_enum_and_set_charset();
    let charset = |id: Option<Result<u16, std::io::Error>>| -> Result<String, String> {
        let id = id.ok_or("a text column has no character set")?.map_err(|e| e.to_string())?;
        charsets.get(&id).cloned().ok_or_else(|| format!("collation {id} is not known to the server"))
    };
    let mut columns = Vec::with_capacity(names.len());
    for (i, name) in names.into_iter().enumerate() {
        let log = map.get_column_type(i).map_err(|e| e.to_string())?.ok_or("a column has no type")?;
        let bytes = map.get_column_metadata(i).unwrap_or(&[]);
        let is_unsigned = if log.is_numeric_type() { unsigned.next().unwrap_or(false) } else { false };
        use LogType::*;
        let kind = match log {
            _ if int_bits(log).is_some() => SqlType::Int { bits: int_bits(log).unwrap_or(64), unsigned: is_unsigned },
            MYSQL_TYPE_FLOAT => SqlType::Float,
            MYSQL_TYPE_DOUBLE => SqlType::Double,
            MYSQL_TYPE_NEWDECIMAL if bytes.len() == 2 => SqlType::Decimal { precision: bytes[0] as u32, scale: bytes[1] as u32 },
            MYSQL_TYPE_DATE | MYSQL_TYPE_NEWDATE => SqlType::Date,
            MYSQL_TYPE_TIME | MYSQL_TYPE_TIME2 => SqlType::Time,
            MYSQL_TYPE_DATETIME | MYSQL_TYPE_DATETIME2 => SqlType::DateTime,
            MYSQL_TYPE_TIMESTAMP | MYSQL_TYPE_TIMESTAMP2 => SqlType::Timestamp,
            MYSQL_TYPE_YEAR => SqlType::Year,
            MYSQL_TYPE_BIT if bytes.len() == 2 => SqlType::Bit { bits: bytes[1] as u32 * 8 + bytes[0] as u32 },
            MYSQL_TYPE_JSON => SqlType::Json,
            MYSQL_TYPE_ENUM | MYSQL_TYPE_SET => {
                let own = charset(label_charsets.next())?;
                let raw = if log == MYSQL_TYPE_ENUM { enums.next() } else { sets.next() }.ok_or("an ENUM or SET column has no list of values")?;
                let labels = raw.iter().map(|l| if own == "binary" { Ok(String::from_utf8_lossy(l).into_owned()) } else { decode(l, &own) }).collect::<Result<_, _>>()?;
                if log == MYSQL_TYPE_ENUM { SqlType::Enum { labels } } else { SqlType::Set { labels } }
            }
            _ if log.is_character_type() => match charset(text_charsets.next())? {
                c if c == "binary" => SqlType::Binary { fixed: (log == MYSQL_TYPE_STRING).then(|| fixed_length(bytes)) },
                charset => SqlType::Text { charset },
            },
            _ if is_bytes(log) => SqlType::Binary { fixed: None },
            other => return Err(format!("column '{name}' has the type {other:?}, which is not supported")),
        };
        let nullable = map.null_bitmask().get(i).is_none_or(|b| *b);
        columns.push(LayoutColumn { name, kind, nullable });
    }
    let mut keys = Vec::new();
    for index in meta.iter_primary_key() {
        let index = index.map_err(|e| e.to_string())? as usize;
        keys.push(columns.get(index).ok_or("the primary key names a column that does not exist")?.name.clone());
    }
    Ok(Some(Layout::new(&map.database_name(), &map.table_name(), columns, keys)))
}

type Labels = std::vec::IntoIter<Vec<Vec<u8>>>;

/// The value lists of the ENUM columns and of the SET columns, in column order.
fn labels(map: &TableMapEvent) -> Result<(Labels, Labels), String> {
    let (mut enums, mut sets) = (Vec::new(), Vec::new());
    for field in map.iter_optional_meta() {
        match field.map_err(|e| e.to_string())? {
            OptionalMetadataField::EnumStrValue(all) => {
                for column in all.iter_values() {
                    enums.push(column.map_err(|e| e.to_string())?.values().iter().map(|v| v.value_raw().to_vec()).collect());
                }
            }
            OptionalMetadataField::SetStrValue(all) => {
                for column in all.iter_values() {
                    sets.push(column.map_err(|e| e.to_string())?.values().iter().map(|v| v.value_raw().to_vec()).collect());
                }
            }
            _ => {}
        }
    }
    Ok((enums.into_iter(), sets.into_iter()))
}

/// The length of CHAR(n) or BINARY(n) in bytes. Two bits of a length above 255 are kept,
/// inverted, in the type byte.
fn fixed_length(meta: &[u8]) -> u32 {
    let (Some(kind), Some(low)) = (meta.first(), meta.get(1)) else {
        return 0;
    };
    let high = if kind & 0x30 == 0x30 { 0 } else { ((kind & 0x30) ^ 0x30) as u32 };
    *low as u32 | high << 4
}

/// The table as it is now.
pub fn from_server(conn: &mut Conn, schema: &str, table: &str) -> Result<Layout, SourceError> {
    type Row = (String, String, String, String, Option<String>, Option<u64>, Option<u32>, Option<u32>);
    let rows: Vec<Row> = conn
        .exec(
            "SELECT COLUMN_NAME, LOWER(DATA_TYPE), COLUMN_TYPE, IS_NULLABLE, CHARACTER_SET_NAME, CHARACTER_MAXIMUM_LENGTH, NUMERIC_PRECISION, NUMERIC_SCALE \
             FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION",
            (schema, table),
        )
        .map_err(|e| source_error("read the columns", e))?;
    if rows.is_empty() {
        return Err(SourceError::Stop(format!("the table {schema}.{table} does not exist, or this user may not read it")));
    }
    let kind: Option<String> = conn
        .exec_first("SELECT TABLE_TYPE FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", (schema, table))
        .map_err(|e| source_error("read the kind of the table", e))?;
    if kind.is_some_and(|k| k.eq_ignore_ascii_case("SYSTEM VERSIONED")) {
        return Err(SourceError::Stop(format!(
            "{schema}.{table} is a system-versioned table. Its log also holds the old versions of rows, which would replace the current ones, so it cannot be copied"
        )));
    }
    let mut columns = Vec::with_capacity(rows.len());
    for (name, data_type, column_type, nullable, charset, length, precision, scale) in rows {
        let unsigned = column_type.to_lowercase().contains("unsigned");
        let int = |bits| SqlType::Int { bits, unsigned };
        let kind = match data_type.as_str() {
            "tinyint" => int(8),
            "smallint" => int(16),
            "mediumint" => int(24),
            "int" | "integer" => int(32),
            "bigint" => int(64),
            "float" => SqlType::Float,
            "double" | "real" => SqlType::Double,
            "decimal" | "numeric" => SqlType::Decimal { precision: precision.unwrap_or(10), scale: scale.unwrap_or(0) },
            "date" => SqlType::Date,
            "time" => SqlType::Time,
            "datetime" => SqlType::DateTime,
            "timestamp" => SqlType::Timestamp,
            "year" => SqlType::Year,
            "bit" => SqlType::Bit { bits: precision.unwrap_or(1) },
            "json" => SqlType::Json,
            "uuid" => SqlType::Uuid,
            "inet4" => SqlType::Inet4,
            "inet6" => SqlType::Inet6,
            "enum" => SqlType::Enum { labels: parse_labels(&column_type) },
            "set" => SqlType::Set { labels: parse_labels(&column_type) },
            "binary" => SqlType::Binary { fixed: length.and_then(|l| u32::try_from(l).ok()) },
            _ => match charset {
                Some(charset) if charset != "binary" => SqlType::Text { charset },
                _ => SqlType::Binary { fixed: None },
            },
        };
        columns.push(LayoutColumn { name, kind, nullable: nullable.eq_ignore_ascii_case("YES") });
    }
    let keys: Vec<String> = conn
        .exec(
            "SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND INDEX_NAME = 'PRIMARY' ORDER BY SEQ_IN_INDEX",
            (schema, table),
        )
        .map_err(|e| source_error("read the primary key", e))?;
    Ok(Layout::new(schema, table, columns, keys))
}

/// The values of `enum('a','it''s')`.
fn parse_labels(column_type: &str) -> Vec<String> {
    let inside = column_type.split_once('(').map_or("", |(_, rest)| rest.trim_end().trim_end_matches(')'));
    let mut labels = Vec::new();
    let mut chars = inside.chars().peekable();
    while let Some(c) = chars.next() {
        if c != '\'' {
            continue; // the comma between two values
        }
        let mut label = String::new();
        while let Some(c) = chars.next() {
            if c == '\\' {
                label.push(match chars.next() {
                    Some('n') => '\n',
                    Some('r') => '\r',
                    Some('0') => '\0',
                    Some(c) => c,
                    None => break,
                });
            } else if c != '\'' {
                label.push(c);
            } else if chars.next_if_eq(&'\'').is_some() {
                label.push('\''); // a doubled quote is one quote
            } else {
                break;
            }
        }
        labels.push(label);
    }
    labels
}

/// A layout as it is kept in the checkpoint database.
#[derive(Serialize, Deserialize)]
pub struct SavedLayout {
    pub columns: Vec<LayoutColumn>,
    pub keys: Vec<String>,
    /// The table may look different from this place in the log on: (file number, position).
    pub until: Option<(u64, u64)>,
}
