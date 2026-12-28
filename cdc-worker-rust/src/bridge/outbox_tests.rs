use super::route::TransformRoute;
use super::*;
use crate::message::{Control, Stamp};
use serde_json::{json, Value};
use std::io::{BufRead, BufReader, Read, Write};

/// A control plane that knows one outbox table. Returns its address and what was posted to it.
fn control_plane() -> (String, Arc<Mutex<Vec<(String, Value)>>>) {
    let server = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let base = format!("http://{}", server.local_addr().unwrap());
    let posted = Arc::new(Mutex::new(Vec::new()));
    let seen = posted.clone();
    std::thread::spawn(move || {
        for stream in server.incoming() {
            let mut stream = stream.unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let (mut first, mut line, mut length) = (String::new(), String::new(), 0);
            reader.read_line(&mut first).unwrap();
            while reader.read_line(&mut line).unwrap() > 2 {
                if let Some(n) = line.to_lowercase().strip_prefix("content-length:") {
                    length = n.trim().parse().unwrap();
                }
                line.clear();
            }
            let mut body = vec![0; length];
            reader.read_exact(&mut body).unwrap();
            let path = first.split(' ').nth(1).unwrap().split('?').next().unwrap().replace("/api/v1/internal", "");
            let body: Value = serde_json::from_slice(&body).unwrap_or(Value::Null);
            let column = |name: &str, kind: &str| json!({"name": name, "type": kind, "nullable": true, "precision": null, "scale": null});
            let answer = match path.as_str() {
                "/outbox-tables" => json!({"table": format!("outbox_{}", body["value"].as_str().unwrap()), "full": false}),
                "/table-schemas/7" => json!({"schema_id": 7, "columns": [column("id", "long"), column("kind", "string"), column("made", "timestamptz"), column("body", "struct")]}),
                "/table-schemas/latest" => Value::Null,
                _ => json!({"schema_id": 100 + seen.lock().unwrap().len()}),
            };
            if !body.is_null() {
                seen.lock().unwrap().push((path, body));
            }
            let answer = answer.to_string();
            write!(stream, "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\nconnection: close\r\ncontent-length: {}\r\n\r\n{answer}", answer.len()).unwrap();
        }
    });
    (base, posted)
}

fn route(bridge: &TransformBridge, steps: Vec<Value>) -> Result<Route, String> {
    let found: TransformRoute = serde_json::from_value(json!({
        "connection_id": "c", "dest_connector_type": "iceberg", "dest_schema": "lake", "dest_table": "outbox", "primary_key": "id",
        "primary_keys": ["id"], "transform_steps": steps, "outbox": {"route_column": "kind", "payload_column": "body"},
    }))
    .unwrap();
    bridge.route(&found, &("src".into(), "app".into(), "outbox".into()))
}

fn event(op: &str, id: u64, kind: Value, body: Value) -> String {
    json!({"op": op, "pk": {"id": id}, "pos": [1, id, 0], "ts": 5, "after": {"id": id, "kind": kind, "made": "2026-01-01T00:00:00Z", "body": body}}).to_string()
}

#[test]
fn inserted_rows_go_to_their_own_tables_with_the_payload_as_columns() {
    let (base, posted) = control_plane();
    let posted_so_far = posted.clone();
    let bridge = TransformBridge::new(ControlPlane::new(&base, "t", "w"), None);
    let route = route(&bridge, vec![]).unwrap();
    let events = [
        event("INSERT", 1, json!("order"), json!({"total": 12.5, "paid": true, "id": "o-1", "note": null})),
        event("INSERT", 2, json!("customer"), json!("{\"name\": \"x\"}")),
        event("UPDATE", 1, json!("order"), json!({"total": 99})),
        r#"{"op":"DELETE","pk":{"id":1},"pos":[1,3,0],"ts":5}"#.to_string(),
        event("INSERT", 4, json!("order"), json!({"total": 1, "lines": [1], "big": 18446744073709551615u64})),
        event("INSERT", 5, Value::Null, json!("not an object")),
    ]
    .join(",");
    let stamp = Stamp { schema_id: 7, epoch: 3, safe_pos: [1, 0, 0], snapshot: true };
    let tasks = route.rows_tasks(&stamp, events.as_bytes()).unwrap();
    let messages: Vec<Value> = tasks.iter().map(|t| serde_json::from_str(&t.task_json).unwrap()).collect();
    let by_table: Vec<(&str, usize)> = messages.iter().map(|m| (m["dest_table"].as_str().unwrap(), m["events"].as_array().unwrap().len())).collect();
    assert_eq!(by_table, [("outbox_order", 2), ("outbox_customer", 1), ("outbox", 1)]);
    let order = &messages[0];
    assert_eq!((&order["safe_pos"], &order["epoch"], &order["snapshot"], &order["source_table"]), (&json!([1, 0, 0]), &json!(3), &json!(false), &json!("outbox")));
    assert_eq!(order["events"][0]["after"], json!({"id": 1, "kind": "order", "made": "2026-01-01T00:00:00Z", "total": 12.5, "paid": true, "payload_id": "o-1", "note": null}));
    assert_eq!(order["events"][1]["pos"], json!([1, 4, 0]));
    assert_eq!(messages[1]["events"][0]["after"]["name"], json!("x"));
    assert_eq!(messages[2]["events"][0]["after"]["body"], json!("not an object"));

    let posted = posted.lock().unwrap();
    let registered = posted.iter().find(|(p, b)| p == "/table-schemas" && b["source_table"] == "outbox:outbox_order").unwrap();
    let columns: Vec<(&str, &str)> = registered.1["columns"].as_array().unwrap().iter().map(|c| (c["name"].as_str().unwrap(), c["type"].as_str().unwrap())).collect();
    assert_eq!(columns, [("id", "long"), ("kind", "string"), ("made", "timestamptz"), ("paid", "boolean"), ("payload_id", "string"), ("total", "double"), ("big", "string"), ("lines", "list")]);
    let asked = posted.iter().filter(|(path, _)| path == "/outbox-tables").count();
    drop(posted);
    // The second time nothing has to be asked for, and nothing is registered anew.
    let known = posted_so_far.lock().unwrap().len();
    assert_eq!(route.rows_tasks(&stamp, events.as_bytes()).unwrap().len(), 3);
    assert_eq!((posted_so_far.lock().unwrap().len(), asked), (known, 2));
}

#[test]
fn an_outbox_never_empties_a_table_and_takes_no_steps() {
    let bridge = TransformBridge::new(ControlPlane::new("http://127.0.0.1:1", "t", "w"), None);
    let outbox = route(&bridge, vec![]).unwrap();
    for kind in [Control::Truncate, Control::SnapshotBegin { reload: true }, Control::SnapshotComplete, Control::SchemaChange] {
        assert!(outbox.control_task(kind, &Stamp::default(), 0).is_none());
    }
    assert!(route(&bridge, vec![json!({"type": "mask"})]).err().unwrap().contains("steps"));
}
