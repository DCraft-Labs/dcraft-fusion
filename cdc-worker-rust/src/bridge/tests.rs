use super::route::TransformRoute;
use super::stream::*;
use super::*;
use serde_json::{json, Value};

fn bridge_with_route() -> TransformBridge {
    let b = TransformBridge::new(ControlPlane::new("http://127.0.0.1:1", "t", "w"), None);
    let route = TransformRoute {
        connection_id: "conn-1".into(),
        dest_connector_type: None,
        destination: json!({"connector_type": "iceberg", "config": {"warehouse": "s3://x"}}),
        dest_schema: "s".into(),
        dest_table: "orders".into(),
        primary_key: "_id".into(),
        primary_keys: vec!["_id".into()],
        transform_steps: vec![],
        source: json!({"source_id": "src"}),
        column_choice: None,
        outbox: None,
    };
    let routes = Arc::new(vec![Route::new(&route, "db", "orders").unwrap()]);
    b.route_cache.lock().unwrap().insert(("src".into(), "db".into(), "orders".into()), (Instant::now() + Duration::from_secs(60), routes));
    b
}

#[test]
fn each_kind_of_destination_has_its_own_stream() {
    let lanes = Lanes::new(|_| None);
    assert_eq!(lanes.for_destination("Iceberg").prefix, "fusion:sink:stream:");
    assert_eq!(lanes.for_destination("postgresql").prefix, "fusion:transforms:stream:");
    assert_eq!(lanes.for_destination("clickhouse").prefix, "fusion:connect:stream:");
    assert_eq!(lanes.of_stream("fusion:connect:stream:c").group, "connect-writers");
    assert_eq!(lanes.of_stream("fusion:sink:stream:c").active_set, "fusion:sink:active_connections");
    assert_eq!(lanes.of_stream("fusion:transforms:stream:c").active_set, "fusion:transforms:active_connections");
}

#[test]
fn stream_backpressure_gates_parse_and_evaluate() {
    assert_eq!(parse_u64_env(None, DEFAULT_STREAM_MAX_BACKLOG), 5_000);
    assert_eq!(parse_u64_env(Some(""), DEFAULT_STREAM_MAX_BACKLOG), 5_000);
    assert_eq!(parse_u64_env(Some("1200"), DEFAULT_STREAM_MAX_BACKLOG), 1_200);
    assert_eq!(parse_u64_env(Some("0"), DEFAULT_STREAM_MAX_BACKLOG), 0);
    assert_eq!(parse_u64_env(None, DEFAULT_STREAM_MAX_REDIS_MEM_PCT), 60);
    let (used, max) = parse_redis_memory_info("# Memory\r\nused_memory:3000000000\r\nmaxmemory:4000000000\r\n");
    assert_eq!((used, max), (3_000_000_000, 4_000_000_000));
    assert!(redis_mem_over_limit(used, max, 60));
    assert!(!redis_mem_over_limit(2_000_000_000, max, 60));
    assert!(!redis_mem_over_limit(used, 0, 60)); // maxmemory=0 skips gate
    assert!(!redis_mem_over_limit(used, max, 0)); // pct=0 disables gate
}

#[test]
fn snapshot_tasks_carry_the_flag_and_cdc_tasks_do_not() {
    let b = bridge_with_route();
    let groups = vec![br#"{"op":"INSERT","before":null,"after":{"_id":1},"pk":{"_id":1}},{"op":"INSERT","before":null,"after":{"_id":2},"pk":{"_id":2}}"#.to_vec()];
    let snap = b.build_tasks("src", "db", "orders", &groups, |_| Stamp { snapshot: true, ..Stamp::default() }).unwrap();
    assert_eq!(snap.len(), 1);
    let v: Value = serde_json::from_str(&snap[0].task_json).unwrap();
    assert_eq!(v["snapshot"], json!(true));
    assert_eq!(v["type"], "cdc_transform");
    assert_eq!(v["events"].as_array().unwrap().len(), 2);
    assert_eq!(v["dest_table"], "orders");
    assert_eq!(snap[0].stream_key, "fusion:sink:stream:conn-1");
    let cdc = b.build_tasks("src", "db", "orders", &groups, |_| Stamp::default()).unwrap();
    let v: Value = serde_json::from_str(&cdc[0].task_json).unwrap();
    assert!(v.get("snapshot").is_none());
    assert_eq!(b.route_streams("src", "db", "orders").unwrap(), vec![("fusion:sink:stream:conn-1".to_string(), "conn-1".to_string())]);
}

/// Pausing and resuming at once must not lose the changes in between.
#[test]
fn a_copy_that_loses_its_route_is_loaded_again() {
    let checkpoint = Arc::new(LocalCheckpointManager::new(":memory:").unwrap());
    let mut b = bridge_with_route();
    b.checkpoint = Some(checkpoint.clone());
    let state = SourceState { checkpoint: &checkpoint, source_id: "src" };
    for connection in ["conn-1", "conn-2"] {
        state.save_load_done(connection, "db", "orders");
    }
    let key = ("src".to_string(), "db".to_string(), "orders".to_string());
    let same = b.routes("src", "db", "orders").unwrap();
    b.note_gone(&key, &same);
    assert!(state.load_done("conn-1", "db", "orders") && b.times_gone("src").is_empty());
    b.note_gone(&key, &Arc::new(vec![]));
    let copy = ("conn-1".to_string(), "db.orders".to_string());
    assert_eq!((b.times_gone("src").get(&copy), b.times_gone("other").len()), (Some(&1), 0));
    let since = |before: &TimesGone, connection: &str| b.lost_since(before, "src", connection, "db.orders");
    assert!(since(&TimesGone::new(), "conn-1") && !since(&TimesGone::new(), "conn-2"));
    assert!(!since(&b.times_gone("src"), "conn-1"), "a load that begins now is complete");
    assert!(!state.load_done("conn-1", "db", "orders") && state.is_loaded_again("conn-1", "db", "orders"));
    assert!(state.load_done("conn-2", "db", "orders"));

    // Its load was still running and marks itself as done; the connection is back already.
    state.save_load_done("conn-1", "db", "orders");
    let tables = vec![("db".to_string(), "orders".to_string())];
    crate::route_watch::forget_lost(&b, &state, &tables).unwrap();
    assert!(!state.load_done("conn-1", "db", "orders"));
    assert!(b.take_gone("src").is_empty());
    // A load that runs beside the reader still sees it.
    assert_eq!(b.times_gone("src").get(&copy), Some(&1));

    // An old mark "everything is loaded" does not speak for a copy that has to be loaded again.
    let orders = ["orders".to_string()];
    assert!(crate::mongo_oplog::snapshot::is_copy_pending(&b, &state, "db", &orders, true).unwrap());
}

/// A control plane that has no routes, and what it was asked for.
fn asked_for(schema: &str, table: &str) -> String {
    use std::io::{BufRead, BufReader, Write};
    let server = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let base = format!("http://{}", server.local_addr().unwrap());
    let asked = std::thread::spawn(move || {
        let (mut stream, _) = server.accept().unwrap();
        let mut lines = BufReader::new(stream.try_clone().unwrap()).lines().map(|l| l.unwrap());
        let first = lines.next().unwrap();
        while lines.next().is_some_and(|l| !l.is_empty()) {}
        stream.write_all(b"HTTP/1.1 200 OK\r\ncontent-type: application/json\r\ncontent-length: 2\r\n\r\n[]").unwrap();
        first.split(' ').nth(1).unwrap().to_string()
    });
    TransformBridge::new(ControlPlane::new(&base, "t", "w"), None).fetch_routes("mine", schema, table).unwrap();
    asked.join().unwrap()
}

#[test]
fn a_table_name_never_leads_to_another_source() {
    let own = "/api/v1/internal/workers/w/transform-route/mine/";
    let path = |schema, table| asked_for(schema, table).split('?').next().unwrap().to_string();
    assert_eq!(path("public", "orders"), format!("{own}public/orders"));
    assert_eq!(path("a b", "täble?x=1#y%2F\\z"), format!("{own}a%20b/t%C3%A4ble%3Fx%3D1%23y%252F%5Cz"));
    for (schema, table) in [("a", "../../other/public/orders"), ("..", "x"), ("a", ".."), ("a/b", "c")] {
        let asked = asked_for(schema, table);
        assert!(asked.starts_with(&format!("{own}_/_?")), "{asked}");
        assert!(asked.contains("schema=") && asked.contains("table="), "{asked}");
    }
}
