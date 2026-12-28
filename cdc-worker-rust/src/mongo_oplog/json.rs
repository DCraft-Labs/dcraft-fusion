// Raw BSON -> JSON TEXT writer for the oplog reader.
//
// The first version built a serde_json::Value tree per document and then
// serialized it. Profiling showed that dominated worker CPU: a String per key,
// an IndexMap insert (SipHash) per field, escaping, then freeing the whole tree.
// This writes JSON text directly from the raw BSON bytes into a reusable buffer:
// no allocation per field, no hashing, no tree.
//
// Output must be byte-for-byte what `serde_json::to_string(&bson_to_json(..))`
// produces for the same value (see tests): the consumer sees one representation
// whichever connector mode produced the event.
use super::ids::IdVal;
use crate::columns::ColumnChoice;
use crate::message::WriteJson;
use crate::mongo_connector::bson_to_json;
use base64::Engine as _;
use mongodb::bson::raw::{RawBsonRef, RawDocument};
use mongodb::bson::Bson;

const HEX: &[u8; 16] = b"0123456789abcdef";

/// JSON string with serde_json's escaping rules (", \, control chars; non-ASCII untouched).
pub(crate) fn write_str(out: &mut Vec<u8>, s: &str) {
    out.push(b'"');
    let bytes = s.as_bytes();
    let mut start = 0;
    for (i, &b) in bytes.iter().enumerate() {
        let esc: Option<&[u8]> = match b {
            b'"' => Some(b"\\\""),
            b'\\' => Some(b"\\\\"),
            0x08 => Some(b"\\b"),
            0x0c => Some(b"\\f"),
            b'\n' => Some(b"\\n"),
            b'\r' => Some(b"\\r"),
            b'\t' => Some(b"\\t"),
            0x00..=0x1f => None,
            _ => continue,
        };
        out.extend_from_slice(&bytes[start..i]);
        match esc {
            Some(e) => out.extend_from_slice(e),
            None => out.extend_from_slice(&[b'\\', b'u', b'0', b'0', HEX[(b >> 4) as usize], HEX[(b & 0xf) as usize]]),
        }
        start = i + 1;
    }
    out.extend_from_slice(&bytes[start..]);
    out.push(b'"');
}

fn write_i64(out: &mut Vec<u8>, v: i64) {
    out.extend_from_slice(itoa::Buffer::new().format(v).as_bytes());
}

fn write_f64(out: &mut Vec<u8>, v: f64) {
    // Same serializer the tree path used (finite -> number, NaN/inf -> null), so the bytes match exactly.
    match serde_json::Number::from_f64(v) {
        Some(n) => {
            let _ = serde_json::to_writer(&mut *out, &n);
        }
        None => out.extend_from_slice(b"null"),
    }
}

fn write_hex_quoted(out: &mut Vec<u8>, bytes: &[u8]) {
    out.push(b'"');
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize]);
        out.push(HEX[(b & 0xf) as usize]);
    }
    out.push(b'"');
}

fn push2(out: &mut Vec<u8>, v: u32) {
    out.push(b'0' + (v / 10) as u8);
    out.push(b'0' + (v % 10) as u8);
}

/// RFC 3339 UTC with the same shape bson's `try_to_rfc3339_string` gives:
/// fractional seconds only when non-zero, trailing zeros trimmed, "Z" suffix.
/// Returns false (writes nothing) for years outside 0..=9999 so the caller falls back.
fn write_datetime(out: &mut Vec<u8>, ms: i64) -> bool {
    let days = ms.div_euclid(86_400_000);
    let ms_of_day = ms.rem_euclid(86_400_000) as u32;
    // civil_from_days (Howard Hinnant)
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let y = yoe + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = (doy - (153 * mp + 2) / 5 + 1) as u32;
    let m = if mp < 10 { mp + 3 } else { mp - 9 } as u32;
    let year = if m <= 2 { y + 1 } else { y };
    if !(0..=9999).contains(&year) {
        return false;
    }
    let (h, mi, s, milli) = (ms_of_day / 3_600_000, ms_of_day / 60_000 % 60, ms_of_day / 1000 % 60, ms_of_day % 1000);
    out.push(b'"');
    let y = year as u32;
    out.extend_from_slice(&[b'0' + (y / 1000) as u8, b'0' + (y / 100 % 10) as u8, b'0' + (y / 10 % 10) as u8, b'0' + (y % 10) as u8, b'-']);
    push2(out, m);
    out.push(b'-');
    push2(out, d);
    out.push(b'T');
    push2(out, h);
    out.push(b':');
    push2(out, mi);
    out.push(b':');
    push2(out, s);
    if milli != 0 {
        out.push(b'.');
        let digits = [b'0' + (milli / 100) as u8, b'0' + (milli / 10 % 10) as u8, b'0' + (milli % 10) as u8];
        let mut n = 3;
        while digits[n - 1] == b'0' {
            n -= 1;
        }
        out.extend_from_slice(&digits[..n]);
    }
    out.extend_from_slice(b"Z\"");
    true
}

pub(crate) fn write_value(out: &mut Vec<u8>, v: RawBsonRef) {
    match v {
        RawBsonRef::Null | RawBsonRef::Undefined => out.extend_from_slice(b"null"),
        RawBsonRef::Boolean(b) => out.extend_from_slice(if b { b"true" } else { b"false" }),
        RawBsonRef::Int32(i) => write_i64(out, i as i64),
        RawBsonRef::Int64(i) => write_i64(out, i),
        RawBsonRef::Double(d) => write_f64(out, d),
        RawBsonRef::String(s) => write_str(out, s),
        RawBsonRef::ObjectId(o) => write_hex_quoted(out, &o.bytes()),
        RawBsonRef::DateTime(dt) => {
            if !write_datetime(out, dt.timestamp_millis()) {
                write_str(out, &dt.try_to_rfc3339_string().unwrap_or_else(|_| dt.to_string()));
            }
        }
        RawBsonRef::Timestamp(ts) => {
            out.push(b'"');
            write_i64(out, ts.time as i64);
            out.push(b'.');
            write_i64(out, ts.increment as i64);
            out.push(b'"');
        }
        RawBsonRef::Binary(b) => {
            out.push(b'"');
            let n = base64::encoded_len(b.bytes.len(), true).unwrap_or(0);
            let at = out.len();
            out.resize(at + n, 0);
            let _ = base64::engine::general_purpose::STANDARD.encode_slice(b.bytes, &mut out[at..]);
            out.push(b'"');
        }
        RawBsonRef::Decimal128(d) => write_str(out, &d.to_string()),
        RawBsonRef::Document(d) => write_doc(out, d),
        RawBsonRef::Array(a) => {
            out.push(b'[');
            let mut first = true;
            for e in a.into_iter().flatten() {
                if !first {
                    out.push(b',');
                }
                first = false;
                write_value(out, e);
            }
            out.push(b']');
        }
        // Rare types: reuse the Document path so the two stay identical.
        other => match Bson::try_from(other.to_raw_bson()) {
            Ok(b) => {
                let _ = serde_json::to_writer(&mut *out, &bson_to_json(&b));
            }
            Err(_) => out.extend_from_slice(b"null"),
        },
    }
}

pub(crate) fn write_doc(out: &mut Vec<u8>, d: &RawDocument) {
    out.push(b'{');
    let mut first = true;
    for r in d.iter().flatten() {
        if !first {
            out.push(b',');
        }
        first = false;
        write_str(out, r.0);
        out.push(b':');
        write_value(out, r.1);
    }
    out.push(b'}');
}

/// The fields of a document that a connection copies. None: all of them.
pub(crate) fn write_chosen(out: &mut Vec<u8>, d: &RawDocument, choice: Option<&ColumnChoice>) {
    let Some(choice) = choice else {
        return write_doc(out, d);
    };
    out.push(b'{');
    let start = out.len();
    let name = |out: &mut Vec<u8>, name: &str| {
        if out.len() > start {
            out.push(b',');
        }
        write_str(out, name);
        out.push(b':');
    };
    for (field, value) in d.iter().flatten().filter(|(field, _)| choice.copies(field)) {
        name(out, choice.name_of(field));
        write_value(out, value);
    }
    for field in choice.nulls(|f| d.get(f).is_ok_and(|v| v.is_some())) {
        name(out, field);
        out.extend_from_slice(b"null");
    }
    out.push(b'}');
}

pub(crate) fn write_id(out: &mut Vec<u8>, id: &IdVal) {
    match id {
        IdVal::I64(i) => write_i64(out, *i),
        IdVal::Oid(b) => write_hex_quoted(out, b),
        IdVal::Str(s) => write_str(out, s),
        IdVal::Other(_, b) => {
            let _ = serde_json::to_writer(&mut *out, &bson_to_json(b));
        }
    }
}

/// A document as the `after` value of an event.
pub(crate) struct Doc<'a>(pub(crate) &'a RawDocument, pub(crate) Option<&'a ColumnChoice>);

impl WriteJson for Doc<'_> {
    fn write_json(&self, out: &mut Vec<u8>) {
        write_chosen(out, self.0, self.1);
    }
}

/// `{"_id": ..}`, the key of an event.
pub(crate) struct IdKey<'a>(pub(crate) &'a IdVal);

impl WriteJson for IdKey<'_> {
    fn write_json(&self, out: &mut Vec<u8>) {
        out.extend_from_slice(b"{\"_id\":");
        write_id(out, self.0);
        out.push(b'}');
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::message::{write_event, EventParts};
    use crate::mongo_connector::document_to_json;
    use mongodb::bson::{doc, oid::ObjectId, Binary, DateTime, Document, RawDocumentBuf, Timestamp};
    use serde_json::Value;

    fn via_tree(d: &Document) -> String {
        serde_json::to_string(&Value::Object(document_to_json(d))).unwrap()
    }
    fn via_writer(d: &Document) -> String {
        let raw = RawDocumentBuf::from_document(d).unwrap();
        let mut out = Vec::new();
        write_doc(&mut out, &raw);
        String::from_utf8(out).unwrap()
    }

    #[test]
    fn matches_tree_serializer_on_all_common_types() {
        let d = doc! {
            "_id": 42i64, "i32": -7i32, "i64": 9_000_000_000i64, "f": 1.5f64, "f2": 1e21f64, "f3": 0.1f64, "f4": -0.0f64,
            "nan": f64::NAN, "inf": f64::INFINITY, "b": true, "n": Bson::Null,
            "s": "héllo \"q\" \\ \n\t\r \u{8}\u{c} \u{1f} end", "empty": "",
            "oid": ObjectId::parse_str("507f1f77bcf86cd799439011").unwrap(),
            "dt": DateTime::from_millis(1_700_000_000_123), "dt0": DateTime::from_millis(1_700_000_000_000),
            "dt1": DateTime::from_millis(1_700_000_000_100), "dt2": DateTime::from_millis(1_700_000_000_010),
            "dt3": DateTime::from_millis(1_700_000_000_001), "dtneg": DateTime::from_millis(-1),
            "ts": Timestamp { time: 5, increment: 9 },
            "bin": Binary { subtype: mongodb::bson::spec::BinarySubtype::Generic, bytes: vec![1, 2, 3, 255, 0] },
            "nested": {"a": {"b": [1i32, "x", {"c": 2.5f64}]}}, "arr": [Bson::Null, true, 3i64, [1i32]],
            "dec": Bson::Decimal128("123.456".parse().unwrap()),
            "re": Bson::RegularExpression(mongodb::bson::Regex { pattern: "^a".into(), options: "i".into() }),
        };
        assert_eq!(via_tree(&d), via_writer(&d));
    }

    #[test]
    fn datetime_matches_bson_formatter_across_ranges() {
        let mut x: u64 = 0x9E3779B97F4A7C15;
        let mut check = |ms: i64| {
            let d = doc! {"t": DateTime::from_millis(ms)};
            assert_eq!(via_tree(&d), via_writer(&d), "ms={ms}");
        };
        for ms in [0i64, 1, 999, 1000, 86_399_999, -1, -86_400_000, 951_782_400_000, 4_102_444_800_000, 253_402_300_799_999, 253_402_300_800_000, -62_167_219_200_000, -62_167_219_200_001, -62_198_755_200_000] {
            check(ms);
        }
        for _ in 0..20_000 {
            x ^= x << 13;
            x ^= x >> 7;
            x ^= x << 17;
            check((x % 253_402_300_800_000) as i64);
            check(-(((x >> 3) % 62_167_219_200_000) as i64));
            check(((x >> 5) % 4_000_000_000) as i64 * 1000); // whole seconds
        }
    }

    #[test]
    fn event_envelope_matches_json_macro() {
        let d = RawDocumentBuf::from_document(&doc! {"_id": 7i64, "x": "y"}).unwrap();
        let id = IdVal::I64(7);
        let after = Doc(&d, None);
        let event = |op, after: Option<&dyn WriteJson>, id: &IdVal| {
            let mut out = Vec::new();
            write_event(&mut out, false, &EventParts { op, pk: &IdKey(id), before: None, after, pos: [0; 3], ts: 0 });
            String::from_utf8(out).unwrap()
        };
        let expect = serde_json::json!({"op": "INSERT", "before": Value::Null, "after": serde_json::json!({"_id": 7, "x": "y"}), "pk": {"_id": 7}}).to_string();
        assert_eq!(event("INSERT", Some(&after), &id), expect);
        assert_eq!(event("DELETE", None, &IdVal::Str("a\"b".into())), serde_json::json!({"op":"DELETE","before":Value::Null,"after":Value::Null,"pk":{"_id":"a\"b"}}).to_string());
    }
}
