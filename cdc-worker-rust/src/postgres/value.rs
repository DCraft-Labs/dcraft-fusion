// PostgreSQL column types, and their values in the form contract/README.md gives them.
// Values always arrive as text, from a query and from the log alike.
use crate::schema::{Column, ColumnType};
use base64::Engine;
use serde_json::Value;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    Bool,
    Int,
    Long,
    Float,
    Double,
    Decimal { precision: u32, scale: u32 },
    Date,
    Time,
    Timestamp,
    Timestamptz,
    Bytes,
    /// Text, and everything the lake has no type for: JSON, arrays, UUIDs, intervals, enums
    Text,
}

impl Kind {
    /// The kind of a built-in type. None when the type has to be looked up.
    pub fn of(type_id: u32, modifier: i32) -> Option<Kind> {
        Some(match type_id {
            16 => Kind::Bool,
            21 | 23 => Kind::Int,
            20 | 26 => Kind::Long,
            700 => Kind::Float,
            701 => Kind::Double,
            1700 => decimal(modifier),
            1082 => Kind::Date,
            1083 => Kind::Time,
            1114 => Kind::Timestamp,
            1184 => Kind::Timestamptz,
            17 => Kind::Bytes,
            // text, varchar, char(n), name, json, jsonb, uuid
            25 | 1043 | 1042 | 19 | 114 | 3802 | 2950 => Kind::Text,
            _ => return None,
        })
    }

    /// As registered in `table_schemas`. Whether a column may be NULL can change without a
    /// trace in the log, so only key columns are declared to always have a value.
    pub fn column(&self, name: &str, is_key: bool) -> Column {
        let kind = match self {
            Kind::Decimal { precision, scale } => return Column::decimal(name, *precision, *scale, !is_key),
            Kind::Bool => ColumnType::Boolean,
            Kind::Int => ColumnType::Int,
            Kind::Long => ColumnType::Long,
            Kind::Float => ColumnType::Float,
            Kind::Double => ColumnType::Double,
            Kind::Date => ColumnType::Date,
            Kind::Time => ColumnType::Time,
            Kind::Timestamp => ColumnType::Timestamp,
            Kind::Timestamptz => ColumnType::Timestamptz,
            Kind::Bytes => ColumnType::Binary,
            Kind::Text => ColumnType::String,
        };
        Column::new(name, kind, !is_key)
    }
}

/// numeric(p,s). Without a precision, or outside what the lake can hold, the digits stay text.
fn decimal(modifier: i32) -> Kind {
    if modifier < 4 {
        return Kind::Text;
    }
    let precision = ((modifier - 4) >> 16 & 0xffff) as u32;
    let scale = ((modifier - 4) & 0x7ff ^ 1024) - 1024; // an 11-bit number with a sign
    match u32::try_from(scale) {
        Ok(scale) if precision <= 38 && scale <= precision => Kind::Decimal { precision, scale },
        _ => Kind::Text,
    }
}

/// Special values such as `infinity`, `NaN` or a year before Christ stay as they are written;
/// the sink keeps what does not fit a column beside the row.
pub fn from_text(text: &str, kind: Kind) -> Result<Value, String> {
    let wrong = || format!("a value does not have the type of its column ({kind:?})");
    Ok(match kind {
        Kind::Bool => match text {
            "t" => Value::Bool(true),
            "f" => Value::Bool(false),
            _ => return Err(wrong()),
        },
        Kind::Int | Kind::Long => Value::from(text.parse::<i64>().map_err(|_| wrong())?),
        Kind::Float | Kind::Double => match text.parse::<f64>().map_err(|_| wrong())? {
            number if number.is_finite() => Value::from(number),
            _ => Value::from(text),
        },
        Kind::Decimal { .. } | Kind::Date | Kind::Text => Value::from(text),
        Kind::Time => Value::String(six_digits(text)),
        Kind::Timestamp => Value::String(timestamp(text, "")),
        Kind::Timestamptz => Value::String(timestamp(text, "+00")),
        Kind::Bytes => {
            let bytes = text.strip_prefix("\\x").and_then(|digits| hex::decode(digits).ok()).ok_or_else(wrong)?;
            Value::String(base64::engine::general_purpose::STANDARD.encode(bytes))
        }
    })
}

/// `2026-12-24 10:15:30.5+00` as `2026-12-24T10:15:30.500000Z`
fn timestamp(text: &str, zone: &str) -> String {
    let Some((date, time)) = text.strip_suffix(zone).and_then(|t| t.split_once(' ')).filter(|(_, time)| !time.contains(' ')) else {
        return text.to_string();
    };
    format!("{date}T{}{}", six_digits(time), if zone.is_empty() { "" } else { "Z" })
}

fn six_digits(time: &str) -> String {
    let (seconds, fraction) = time.split_once('.').unwrap_or((time, ""));
    format!("{seconds}.{fraction:0<6}")
}
