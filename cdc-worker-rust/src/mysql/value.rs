// MySQL column types, and their values in the form contract/README.md gives them.
use super::layout::SqlType;
use super::mariadb;
use crate::message::Pos;
use ::mysql::Value as Sql;
use base64::Engine;
use encoding_rs::Encoding;
use mysql_common::binlog::jsonb::{JsonContainer, JsonDom, JsonNumber, JsonScalar};
use mysql_common::binlog::value::BinlogValue;
use serde_json::Value;

/// A value from the binary log.
pub fn from_log(value: &BinlogValue, kind: &SqlType) -> Result<Value, String> {
    let sql = match value {
        BinlogValue::Value(Sql::NULL) => return Ok(Value::Null),
        BinlogValue::Value(v) => v,
        BinlogValue::Jsonb(json) => {
            let dom = json.clone().parse().map_err(|e| format!("damaged JSON value: {e}"))?;
            return Ok(Value::String(json_value(dom)?.to_string()));
        }
        BinlogValue::JsonDiff(_) => return Err("the log holds only a part of a JSON value (binlog_row_value_options=PARTIAL_JSON)".to_string()),
    };
    match (kind, sql) {
        // The log keeps ENUM as an index, SET as a bit mask and TIMESTAMP as seconds.
        (SqlType::Enum { labels }, Sql::Int(i)) => match *i {
            0 => Ok(Value::from("")), // what MySQL stores for a value that is not in the list
            i => labels.get(i as usize - 1).map(|l| Value::from(l.as_str())).ok_or_else(|| format!("ENUM index {i} is not in the list of {} values", labels.len())),
        },
        (SqlType::Set { labels }, Sql::Bytes(mask)) => {
            let bits = mask.iter().rev().fold(0u64, |n, b| n << 8 | *b as u64);
            if labels.len() < 64 && bits >> labels.len() != 0 {
                return Err(format!("SET value has more bits than the list of {} values", labels.len()));
            }
            let chosen: Vec<&str> = labels.iter().enumerate().filter(|(i, _)| bits >> i & 1 == 1).map(|(_, l)| l.as_str()).collect();
            Ok(Value::from(chosen.join(",")))
        }
        (SqlType::Timestamp, Sql::Bytes(text)) => timestamp(std::str::from_utf8(text).map_err(|e| e.to_string())?),
        (SqlType::Timestamp, Sql::Int(seconds)) => timestamp(&seconds.to_string()),
        (SqlType::Text { charset }, Sql::Bytes(b)) => Ok(Value::String(decode(b, charset)?)),
        (SqlType::Uuid, Sql::Bytes(b)) => mariadb::uuid(b).map(Value::String),
        (SqlType::Inet4, Sql::Bytes(b)) => mariadb::inet4(b).map(Value::String),
        (SqlType::Inet6, Sql::Bytes(b)) => mariadb::inet6(b).map(Value::String),
        (SqlType::Year, Sql::Bytes(text)) => match std::str::from_utf8(text) {
            Ok("1900") => Ok(Value::from(0)), // YEAR 0000 is stored as 0, which the library adds 1900 to
            Ok(year) => year.parse::<i64>().map(Value::from).map_err(|e| e.to_string()),
            Err(e) => Err(e.to_string()),
        },
        _ => from_sql(sql, kind),
    }
}

/// A value from a query. Text arrives as UTF-8, timestamps in UTC.
pub fn from_query(value: &Sql, kind: &SqlType) -> Result<Value, String> {
    match (kind, value) {
        (_, Sql::NULL) => Ok(Value::Null),
        (SqlType::Text { .. } | SqlType::Enum { .. } | SqlType::Set { .. } | SqlType::Uuid | SqlType::Inet4, Sql::Bytes(b)) => {
            String::from_utf8(b.clone()).map(Value::String).map_err(|e| e.to_string())
        }
        // One address has several spellings, so both sources use the one of the Rust library.
        (SqlType::Inet6, Sql::Bytes(b)) => {
            let address = std::str::from_utf8(b).ok().and_then(|s| s.parse::<std::net::Ipv6Addr>().ok()).ok_or("damaged INET6 value")?;
            Ok(Value::String(address.to_string()))
        }
        (SqlType::Json, Sql::Bytes(b)) => {
            let json: Value = serde_json::from_slice(b).map_err(|e| format!("damaged JSON value: {e}"))?;
            Ok(Value::String(sort_keys(json).to_string()))
        }
        (SqlType::Timestamp, Sql::Date(..)) => match from_sql(value, &SqlType::DateTime)? {
            Value::String(s) => Ok(Value::String(s + "Z")),
            other => Ok(other),
        },
        (SqlType::Year, Sql::Int(_) | Sql::UInt(_)) => from_sql(value, &SqlType::Int { bits: 16, unsigned: true }),
        _ => from_sql(value, kind),
    }
}

/// What both sources write the same way.
fn from_sql(value: &Sql, kind: &SqlType) -> Result<Value, String> {
    Ok(match (kind, value) {
        (SqlType::Int { bits, unsigned }, Sql::Int(_) | Sql::UInt(_)) => {
            let raw = match value {
                Sql::Int(i) => *i as u64,
                Sql::UInt(u) => *u,
                _ => unreachable!("matched above"),
            };
            // Without column metadata the log does not say whether a number is unsigned.
            let unused = 64 - *bits as u32;
            if *unsigned { Value::from(raw << unused >> unused) } else { Value::from((raw << unused) as i64 >> unused) }
        }
        (SqlType::Float, Sql::Float(f)) => f.to_string().parse::<f64>().map(Value::from).map_err(|e| e.to_string())?,
        (SqlType::Double, Sql::Double(d)) => Value::from(*d),
        (SqlType::Decimal { .. }, Sql::Bytes(b)) => Value::String(String::from_utf8(b.clone()).map_err(|e| e.to_string())?),
        (SqlType::Date, Sql::Date(y, m, d, ..)) => Value::String(format!("{y:04}-{m:02}-{d:02}")),
        (SqlType::DateTime, Sql::Date(y, m, d, h, min, s, us)) => Value::String(format!("{y:04}-{m:02}-{d:02}T{h:02}:{min:02}:{s:02}.{us:06}")),
        (SqlType::Time, Sql::Time(negative, days, h, m, s, us)) => {
            // Values outside one day stay readable text; the sink keeps them beside the row.
            let hours = *days * 24 + *h as u32;
            Value::String(format!("{}{hours:02}:{m:02}:{s:02}.{us:06}", if *negative { "-" } else { "" }))
        }
        (SqlType::Bit { bits }, Sql::Bytes(b)) => {
            let n = b.iter().fold(0u64, |n, b| n << 8 | *b as u64);
            if *bits == 1 { Value::from(n == 1) } else { Value::from(n) }
        }
        (SqlType::Binary { fixed }, Sql::Bytes(b)) => {
            // BINARY(n) loses its trailing zero bytes in the log.
            let mut bytes = b.clone();
            bytes.resize(bytes.len().max(fixed.unwrap_or(0) as usize), 0);
            Value::String(base64::engine::general_purpose::STANDARD.encode(bytes))
        }
        (SqlType::Json, Sql::Bytes(b)) => return from_query(&Sql::Bytes(b.clone()), &SqlType::Json),
        _ => return Err(format!("a value does not have the type of its column ({kind:?})")),
    })
}

/// Seconds since 1970 with an optional fraction.
fn timestamp(text: &str) -> Result<Value, String> {
    let (seconds, fraction) = text.split_once('.').unwrap_or((text, "0"));
    let seconds: i64 = seconds.parse().map_err(|_| "damaged TIMESTAMP value".to_string())?;
    let micros: u32 = fraction.parse().map_err(|_| "damaged TIMESTAMP value".to_string())?;
    if seconds == 0 && micros == 0 {
        return Ok(Value::from("0000-00-00T00:00:00.000000Z")); // MySQL's zero timestamp, not 1970
    }
    let time = chrono::DateTime::from_timestamp(seconds, micros * 1000).ok_or("TIMESTAMP out of range")?;
    Ok(Value::String(time.format("%Y-%m-%dT%H:%M:%S%.6fZ").to_string()))
}

/// Text in a column's own character set.
pub fn decode(bytes: &[u8], charset: &str) -> Result<String, String> {
    if matches!(charset, "utf8" | "utf8mb3" | "utf8mb4" | "ascii") || (bytes.is_ascii() && !matches!(charset, "ucs2" | "utf16" | "utf16le" | "utf32")) {
        return std::str::from_utf8(bytes).map(str::to_string).map_err(|e| format!("damaged {charset} text: {e}"));
    }
    if charset == "utf32" {
        let chars: Option<String> = bytes.chunks(4).map(|c| char::from_u32(u32::from_be_bytes(c.try_into().ok()?))).collect();
        return chars.ok_or_else(|| "damaged utf32 text".to_string());
    }
    // MySQL's names for the character sets encoding_rs knows
    let label = match charset {
        "latin1" => "windows-1252",
        "latin2" => "iso-8859-2",
        "latin5" => "windows-1254",
        "latin7" => "iso-8859-13",
        "greek" => "iso-8859-7",
        "hebrew" => "iso-8859-8",
        "cp1250" => "windows-1250",
        "cp1251" => "windows-1251",
        "cp1256" => "windows-1256",
        "cp1257" => "windows-1257",
        "cp866" => "ibm866",
        "koi8r" => "koi8-r",
        "koi8u" => "koi8-u",
        "macroman" => "macintosh",
        "tis620" => "windows-874",
        "gb2312" | "gbk" => "gbk",
        "gb18030" => "gb18030",
        "big5" => "big5",
        "sjis" | "cp932" => "shift_jis",
        "ujis" | "eucjpms" => "euc-jp",
        "euckr" => "euc-kr",
        "ucs2" | "utf16" => "utf-16be",
        "utf16le" => "utf-16le",
        _ => return Err(format!("the character set '{charset}' is not supported")),
    };
    let encoding = Encoding::for_label(label.as_bytes()).ok_or_else(|| format!("the character set '{charset}' is not supported"))?;
    let (text, damaged) = encoding.decode_without_bom_handling(bytes);
    if damaged {
        return Err(format!("damaged {charset} text"));
    }
    Ok(text.into_owned())
}

/// The same JSON a query returns, so a loaded row and a changed row look alike.
fn json_value(dom: JsonDom) -> Result<Value, String> {
    Ok(match dom {
        JsonDom::Container(JsonContainer::Array(items)) => Value::Array(items.into_iter().map(json_value).collect::<Result<_, _>>()?),
        JsonDom::Container(JsonContainer::Object(fields)) => {
            Value::Object(fields.into_iter().map(|(k, v)| Ok((k, json_value(v)?))).collect::<Result<_, String>>()?)
        }
        JsonDom::Scalar(JsonScalar::Number(JsonNumber::Decimal(d))) => serde_json::from_str(&d.to_string()).map_err(|e| e.to_string())?,
        JsonDom::Scalar(other) => Value::from(JsonDom::Scalar(other)),
    })
}

/// MySQL returns the fields of a JSON object by length, the log reader by name. Both are sent by name.
fn sort_keys(json: Value) -> Value {
    match json {
        Value::Array(items) => Value::Array(items.into_iter().map(sort_keys).collect()),
        Value::Object(fields) => {
            let sorted: std::collections::BTreeMap<String, Value> = fields.into_iter().map(|(k, v)| (k, sort_keys(v))).collect();
            Value::Object(sorted.into_iter().collect())
        }
        other => other,
    }
}

/// The position with this item number.
pub fn item(pos: Pos, n: u64) -> Pos {
    [pos[0], pos[1], n]
}
