use super::entry::*;
use super::ids::IdVal;
use super::json::write_chosen;
use super::views::Views;
use crate::bridge::Route;
use mongodb::bson::raw::{RawBsonRef, RawDocument};
use mongodb::bson::{doc, Document, RawDocumentBuf, Timestamp};

fn parse(d: Document, assigned: Option<&[&str]>) -> Vec<Parsed> {
    let raw = RawDocumentBuf::from_document(&d).unwrap();
    let mut out = Vec::new();
    let set = assigned.map(|a| a.iter().map(|s| s.to_string()).collect());
    parse_entry(&raw, &mut Wanted::new("db.".to_string(), set), &mut out).unwrap();
    out
}

#[test]
fn id_hash_is_stable_and_spreads() {
    assert_eq!(IdVal::I64(1).partition_hash(), IdVal::I64(1).partition_hash());
    // Int32 and Int64 of the same number are the same `_id`
    assert_eq!(IdVal::from_raw(RawBsonRef::Int32(5)).unwrap(), IdVal::from_raw(RawBsonRef::Int64(5)).unwrap());
    let mut parts = [0u32; 8];
    for i in 0..8000i64 {
        parts[(IdVal::I64(i).partition_hash() % 8) as usize] += 1;
    }
    assert!(parts.iter().all(|&c| (800..1200).contains(&c)), "{:?}", parts);
}

#[test]
fn parses_insert_update_delete() {
    let i = parse(doc! {"op":"i","ns":"db.orders","o":{"_id":1i64,"x":1}}, None);
    assert_eq!((i.len(), i[0].op), (1, OP_INSERT));
    assert!(i[0].after.is_some(), "inserts keep their document");
    let u = parse(doc! {"op":"u","ns":"db.orders","o":{"$v":2,"diff":{"u":{"x":2}}},"o2":{"_id":7i64}}, None);
    assert_eq!((u.len(), u[0].op, u[0].id.clone()), (1, OP_UPDATE, IdVal::I64(7)));
    assert!(u[0].after.is_none(), "updates drop the oplog diff (they are looked up)");
    let d = parse(doc! {"op":"d","ns":"db.orders","o":{"_id":3i64}}, None);
    assert_eq!((d.len(), d[0].op), (1, OP_DELETE));
    // other collection / other db / system collection / noop / migrate are ignored
    assert!(parse(doc! {"op":"i","ns":"db.other","o":{"_id":1i64}}, Some(&["orders"])).is_empty());
    assert!(parse(doc! {"op":"i","ns":"other.orders","o":{"_id":1i64}}, None).is_empty());
    assert!(parse(doc! {"op":"i","ns":"db.system.views","o":{"_id":1i64}}, None).is_empty());
    assert!(parse(doc! {"op":"n","ns":"","o":{"msg":"periodic noop"}}, None).is_empty());
    assert!(parse(doc! {"op":"i","ns":"db.orders","fromMigrate":true,"o":{"_id":1i64}}, None).is_empty());
}

#[test]
fn expands_apply_ops_transactions() {
    let t = parse(
        doc! {"op":"c","ns":"admin.$cmd","o":{"applyOps":[
            {"op":"i","ns":"db.orders","o":{"_id":1i64,"a":1}},
            {"op":"u","ns":"db.orders","o":{"$v":2,"diff":{"u":{"a":2}}},"o2":{"_id":1i64}},
            {"op":"d","ns":"db.orders","o":{"_id":2i64}},
            {"op":"i","ns":"db.other","o":{"_id":9i64}},
        ]}},
        Some(&["orders"]),
    );
    assert_eq!(t.iter().map(|p| p.op).collect::<Vec<_>>(), vec![OP_INSERT, OP_UPDATE, OP_DELETE]);
    // an insert and the update of the same _id must land in the same partition
    assert_eq!(t[0].id.partition_hash(), t[1].id.partition_hash());
    // the insert still has its full document
    let d = RawDocument::from_bytes(t[0].after.as_deref().unwrap()).unwrap();
    assert_eq!(d.get_i32("a").unwrap(), 1);
}

#[test]
fn checkpoint_roundtrip() {
    let v = pack(Timestamp { time: 1_700_000_000, increment: 77 });
    assert_eq!(decode_checkpoint(&encode_checkpoint(v)), Some(v));
    assert_eq!(decode_checkpoint("AAAA"), None);
}

fn route(connection: &str, choice: Option<serde_json::Value>) -> Route {
    let mut route = serde_json::json!({"connection_id": connection, "dest_connector_type": "iceberg", "dest_schema": "s", "dest_table": "t", "primary_key": "_id"});
    route["column_choice"] = choice.into();
    Route::new(&serde_json::from_value(route).unwrap(), "db", "people").unwrap()
}

/// Each connection gets its own fields, and a field that is left out is in no text for it.
#[test]
fn events_are_written_for_each_choice_of_fields() {
    let chosen = serde_json::json!({"columns": ["_id", "mail"], "renames": {"mail": "email"},
        "emptied": [{"name": "ssn", "type": "string", "nullable": true, "precision": null, "scale": null}]});
    let mut views = Views::new(vec![route("all", None), route("few", Some(chosen)), route("all too", None)]);
    assert_eq!(views.choices().count(), 2);
    let docs = [doc! {"_id": 1i64, "mail": "a@b", "ssn": "secret"}, doc! {"_id": 2i64, "new": true}, doc! {"_id": 3i64}];
    for d in &docs {
        let raw = RawDocumentBuf::from_document(d).unwrap();
        views.add(2, |_, choice, out| write_chosen(out, &raw, choice));
    }
    let sent: Vec<_> = views.messages().map(|(r, text)| (r.connection_id.as_str(), std::str::from_utf8(text).unwrap())).collect();
    let (first, second) = (r#"{"_id":1,"mail":"a@b","ssn":"secret"},{"_id":2,"new":true}"#, r#"{"_id":3}"#);
    assert_eq!(sent, [
        ("all", first), ("all", second),
        ("few", r#"{"_id":1,"email":"a@b","ssn":null},{"_id":2,"ssn":null}"#), ("few", r#"{"_id":3,"ssn":null}"#),
        ("all too", first), ("all too", second),
    ]);
}
