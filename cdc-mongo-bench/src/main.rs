// cdc-mongo-bench: isolate where the MongoDB -> Redis CDC leg loses time.
//
//   produce  db=<name> images=on|off wc=majority|w1|w1nj threads=N batch=B seed=S ops=O
//   oplog    db=<name>                                  (raw local.oplog.rs tail: server floor)
//   drain    db=<name> level=L0..L4 fd=none|lookup|post bc=0|1 bs=<batch size, 0=default>
//
// produce writes a backlog of mixed insert/update/delete ops (55/27/18) after
// a seed phase, and records the cluster time just before the measured phase
// in /tmp/<db>.meta. oplog/drain replay that backlog from that time, so the
// consumer is measured on its own, with no producer competing for the server.
//
// drain levels are cumulative, mirroring cdc-worker-rust's per-event path:
//   L0 change stream, whole event left as RawDocumentBuf (server pipeline + driver framing)
//   L1 change stream, payloads decoded to Document       (what mongo_connector.rs does)
//   L2 + resume-token encode + BSON->serde_json          (document_to_json on key/before/after)
//   L3 + CDCEvent::new (sha256 event id) + to_redis_fields (stringify)
//   L4 + Redis XADD pipeline flush every 200 events      (publisher.flush)
use mongodb::bson::{Bson, DateTime, Document, RawDocumentBuf, Timestamp, doc};
use mongodb::change_stream::event::{ChangeStreamEvent, OperationType};
use mongodb::options::{CursorType, FullDocumentBeforeChangeType, FullDocumentType};
use mongodb::sync::Client;
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::time::{Duration, Instant};

#[path = "../../cdc-worker-rust/src/envelope.rs"]
mod envelope;

fn uri() -> String {
    std::env::var("BENCH_MONGO_URI").unwrap_or_else(|_| "mongodb://localhost:27019/?directConnection=true".into())
}
const REDIS: &str = "redis://localhost:6380/0";
const STATUS: [&str; 5] = ["NEW", "PAID", "SHIPPED", "DELIVERED", "RETURNED"];
const CITIES: [&str; 6] = ["Bengaluru", "Chennai", "Mumbai", "Delhi", "Pune", "Hyderabad"];

struct Rng(u64);
impl Rng {
    fn next(&mut self) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        self.0
    }
}

fn args() -> (String, HashMap<String, String>) {
    let mut it = std::env::args().skip(1);
    let cmd = it.next().unwrap_or_default();
    let kv = it
        .filter_map(|a| a.split_once('=').map(|(k, v)| (k.to_string(), v.to_string())))
        .collect();
    (cmd, kv)
}
fn get<'a>(kv: &'a HashMap<String, String>, k: &str, d: &'a str) -> &'a str {
    kv.get(k).map(|s| s.as_str()).unwrap_or(d)
}
fn num(kv: &HashMap<String, String>, k: &str, d: u64) -> u64 {
    get(kv, k, "").parse().unwrap_or(d)
}

static TEMPLATES: std::sync::OnceLock<Vec<Document>> = std::sync::OnceLock::new();

/// Real-shaped documents (sampled EJSON lines): used instead of the synthetic row when template=<file> is given.
fn load_templates(path: &str) {
    let txt = std::fs::read_to_string(path).expect("template file");
    let docs: Vec<Document> = txt
        .lines()
        .filter(|l| !l.trim().is_empty())
        .filter_map(|l| serde_json::from_str::<serde_json::Value>(l).ok())
        .filter_map(|v| Bson::try_from(v).ok())
        .filter_map(|b| if let Bson::Document(d) = b { Some(d) } else { None })
        .collect();
    assert!(!docs.is_empty(), "no usable template documents in {path}");
    let _ = TEMPLATES.set(docs);
}

fn gen_doc(id: i64, r: &mut Rng) -> Document {
    if let Some(t) = TEMPLATES.get() {
        let mut d = t[(r.next() as usize) % t.len()].clone();
        d.insert("_id", id);
        // fields the update ops touch exist from the start, so a table inferred from inserts already has them
        d.insert("bench_n", 0i32);
        d.insert("bench_touch", DateTime::now());
        return d;
    }
    let items: Vec<Bson> = (0..3)
        .map(|_| {
            Bson::Document(doc! {
                "sku": format!("SKU-{}", r.next() % 100_000),
                "qty": (r.next() % 5 + 1) as i32,
                "price": (r.next() % 50_000) as f64 / 100.0,
            })
        })
        .collect();
    doc! {
        "_id": id,
        "customer_id": (r.next() % 1_000_000) as i32,
        "product_id": (r.next() % 50_000) as i32,
        "status": STATUS[(r.next() % 5) as usize],
        "amount": (r.next() % 1_000_000) as f64 / 100.0,
        "currency": "INR",
        "created_at": DateTime::now(),
        "updated_at": DateTime::now(),
        "address": {
            "line1": format!("{} MG Road", r.next() % 999),
            "city": CITIES[(r.next() % 6) as usize],
            "state": "KA",
            "pin": format!("{:06}", r.next() % 999_999),
            "country": "IN",
        },
        "items": items,
        "tags": ["retail", "online", "priority"],
        "notes": format!("{:0>120}", r.next()),
    }
}

fn wc_doc(wc: &str) -> Document {
    match wc {
        "w1" => doc! {"w": 1},
        "w1nj" => doc! {"w": 1, "j": false},
        _ => doc! {"w": "majority"},
    }
}

fn cluster_time(db: &mongodb::sync::Database) -> Timestamp {
    let r = db.run_command(doc! {"hello": 1}).run().expect("hello");
    r.get_timestamp("operationTime").expect("operationTime")
}

fn produce(kv: &HashMap<String, String>) {
    let dbname = get(kv, "db", "bench").to_string();
    let images = get(kv, "images", "off") == "on";
    let wc = get(kv, "wc", "majority").to_string();
    let threads = num(kv, "threads", 4) as usize;
    let batch = num(kv, "batch", 500) as usize;
    let seed = num(kv, "seed", 200_000) as usize;
    let ops = num(kv, "ops", 1_000_000);
    let reuse = get(kv, "reuse", "0") == "1";
    let coll = get(kv, "coll", "orders").to_string();
    if let Some(t) = kv.get("template") {
        load_templates(t);
    }
    // SAFETY: only scratch databases may ever be dropped/recreated. Real data (e.g. bench_mongo) must use reuse=1.
    let scratch = dbname.starts_with("e2e") || dbname.starts_with("p_") || dbname.starts_with("smoke");
    let keep = get(kv, "keep", "0") == "1"; // keep=1: seed documents but never run DDL (drop/create/collMod)
    assert!(reuse || keep || scratch, "refusing to drop/recreate database '{dbname}': use keep=1 or reuse=1 for non-scratch databases");
    let ddl = !reuse && !keep;
    let id_base: i64 = num(kv, "idbase", 0) as i64;
    let client = Client::with_uri_str(&uri()).expect("client");
    let db = client.database(&dbname);
    if ddl {
        let _ = db.drop().run();
        db.run_command(doc! {"create": coll.as_str()}).run().expect("create");
    }
    if images && ddl {
        db.run_command(doc! {"collMod": coll.as_str(), "changeStreamPreAndPostImages": {"enabled": true}})
            .run()
            .expect("collMod");
    }

    // Seed phase (not measured, before the recorded start time).
    let per_thread_seed = seed / threads;
    let mut hs = vec![];
    for t in 0..threads {
        let (db, coll) = (db.clone(), coll.clone());
        hs.push(std::thread::spawn(move || {
            let mut r = Rng(0x9E3779B97F4A7C15 ^ (t as u64 + 1));
            let lo = id_base + (t * per_thread_seed) as i64;
            let mut i = 0;
            while !reuse && i < per_thread_seed {
                let n = 1000.min(per_thread_seed - i);
                let docs: Vec<Document> = (0..n).map(|k| gen_doc(lo + (i + k) as i64, &mut r)).collect();
                db.run_command(doc! {"insert":coll.as_str(),"documents":docs,"ordered":false,"writeConcern":{"w":1}})
                    .run()
                    .expect("seed insert");
                i += n;
            }
        }));
    }
    for h in hs {
        h.join().unwrap();
    }
    let start_ts = cluster_time(&db);

    // Measured phase.
    let (c_ins, c_upd, c_del) = (Arc::new(AtomicU64::new(0)), Arc::new(AtomicU64::new(0)), Arc::new(AtomicU64::new(0)));
    let done = Arc::new(AtomicBool::new(false));
    let t0 = Instant::now();
    let quota = ops / threads as u64;
    let rate = num(kv, "rate", 0); // total ops/s target, 0 = unthrottled
    let mut hs = vec![];
    for t in 0..threads {
        let (db, ci, cu, cd, coll) = (db.clone(), c_ins.clone(), c_upd.clone(), c_del.clone(), coll.clone());
        let wcd = wc_doc(&wc);
        hs.push(std::thread::spawn(move || {
            let mut r = Rng(0xD1B54A32D192ED03 ^ (t as u64 + 7));
            let lo = id_base + (t * per_thread_seed) as i64;
            let mut alive: Vec<i64> = (lo..lo + per_thread_seed as i64).collect();
            let mut next_id = id_base + 1_000_000_000i64 * (t as i64 + 1);
            let mut done_ops = 0u64;
            let thread_start = Instant::now();
            while done_ops < quota {
                if rate > 0 {
                    // pace this thread to rate/threads ops/s
                    let due = Duration::from_secs_f64(done_ops as f64 * threads as f64 / rate as f64);
                    if let Some(wait) = due.checked_sub(thread_start.elapsed()) {
                        std::thread::sleep(wait);
                    }
                }
                let n_ins = batch * 55 / 100;
                let n_upd = batch * 27 / 100;
                let n_del = batch - n_ins - n_upd;
                let docs: Vec<Document> = (0..n_ins)
                    .map(|_| {
                        let id = next_id;
                        next_id += 1;
                        alive.push(id);
                        gen_doc(id, &mut r)
                    })
                    .collect();
                db.run_command(doc! {"insert":coll.as_str(),"documents":docs,"ordered":false,"writeConcern":wcd.clone()}).run().expect("insert");
                ci.fetch_add(n_ins as u64, Ordering::Relaxed);

                let updates: Vec<Document> = (0..n_upd)
                    .map(|_| {
                        let id = alive[(r.next() as usize) % alive.len()];
                        if TEMPLATES.get().is_some() {
                            // real-shaped docs: touch two small fields, the rest of the 3 KB document is unchanged
                            doc! {"q":{"_id":id},"u":{"$set":{"bench_touch":DateTime::now()},"$inc":{"bench_n":1i32}}}
                        } else {
                            doc! {"q":{"_id":id},"u":{"$set":{"status":STATUS[(r.next()%5) as usize],"updated_at":DateTime::now(),"amount":(r.next()%1_000_000) as f64/100.0}}}
                        }
                    })
                    .collect();
                db.run_command(doc! {"update":coll.as_str(),"updates":updates,"ordered":false,"writeConcern":wcd.clone()}).run().expect("update");
                cu.fetch_add(n_upd as u64, Ordering::Relaxed);

                let deletes: Vec<Document> = (0..n_del)
                    .map(|_| {
                        let idx = (r.next() as usize) % alive.len();
                        doc! {"q":{"_id":alive.swap_remove(idx)},"limit":1}
                    })
                    .collect();
                db.run_command(doc! {"delete":coll.as_str(),"deletes":deletes,"ordered":false,"writeConcern":wcd.clone()}).run().expect("delete");
                cd.fetch_add(n_del as u64, Ordering::Relaxed);
                done_ops += batch as u64;
            }
        }));
    }
    let (ci, cu, cd, dn) = (c_ins.clone(), c_upd.clone(), c_del.clone(), done.clone());
    let rep = std::thread::spawn(move || {
        let mut last = 0u64;
        while !dn.load(Ordering::Relaxed) {
            std::thread::sleep(Duration::from_millis(500));
            let tot = ci.load(Ordering::Relaxed) + cu.load(Ordering::Relaxed) + cd.load(Ordering::Relaxed);
            last = tot;
            let _ = last;
        }
    });
    for h in hs {
        h.join().unwrap();
    }
    let el = t0.elapsed().as_secs_f64(); // stop the clock before the reporter's sleep
    done.store(true, Ordering::Relaxed);
    let _ = rep.join();
    let (i, u, d) = (c_ins.load(Ordering::Relaxed), c_upd.load(Ordering::Relaxed), c_del.load(Ordering::Relaxed));
    let total = i + u + d;
    println!(
        "PRODUCE db={} images={} wc={} threads={} batch={} | {} ops (ins {} upd {} del {}) in {:.1}s = {:.0} ops/s",
        dbname, images, wc, threads, batch, total, i, u, d, el, total as f64 / el
    );
    std::fs::write(
        format!("/tmp/{}.meta", dbname),
        format!("{} {} {}\n", start_ts.time, start_ts.increment, total),
    )
    .unwrap();
}

fn read_meta(dbname: &str) -> (Timestamp, u64) {
    let s = std::fs::read_to_string(format!("/tmp/{}.meta", dbname)).expect("meta (run produce first)");
    let p: Vec<u64> = s.split_whitespace().map(|x| x.parse().unwrap()).collect();
    (Timestamp { time: p[0] as u32, increment: p[1] as u32 }, p[2])
}

fn oplog(kv: &HashMap<String, String>) {
    let dbname = get(kv, "db", "bench");
    let (ts, expected) = read_meta(dbname);
    let client = Client::with_uri_str(&uri()).unwrap();
    let coll = client.database("local").collection::<RawDocumentBuf>("oplog.rs");
    let ns = format!("^{}\\.orders$", dbname);
    let mut cur = coll
        .find(doc! {"ts": {"$gt": ts}, "ns": {"$regex": ns}, "op": {"$in": ["i","u","d"]}})
        .cursor_type(CursorType::TailableAwait)
        .max_await_time(Duration::from_millis(500))
        .run()
        .unwrap();
    let t0 = Instant::now();
    let (mut n, mut idle) = (0u64, Instant::now());
    let mut wait = Duration::ZERO;
    loop {
        let w = Instant::now();
        let got = cur.next();
        wait += w.elapsed();
        match got {
            Some(Ok(_)) => {
                n += 1;
                idle = Instant::now();
                if n >= expected {
                    break;
                }
            }
            Some(Err(e)) => panic!("{e}"),
            None => {
                if idle.elapsed() > Duration::from_secs(5) {
                    break;
                }
            }
        }
    }
    let el = t0.elapsed().as_secs_f64();
    println!("OPLOG db={} | {} entries (expected {}) in {:.2}s = {:.0}/s  (time inside cursor.next: {:.2}s)", dbname, n, expected, el, n as f64 / el, wait.as_secs_f64());
}

// ---- verbatim copies of mongo_connector.rs conversion + resume-token code ----
fn bson_to_json(v: &Bson) -> Value {
    use base64::Engine;
    match v {
        Bson::Null | Bson::Undefined => Value::Null,
        Bson::Boolean(b) => Value::Bool(*b),
        Bson::Int32(i) => serde_json::json!(i),
        Bson::Int64(i) => serde_json::json!(i),
        Bson::Double(d) => serde_json::json!(d),
        Bson::Decimal128(d) => serde_json::json!(d.to_string()),
        Bson::String(s) => serde_json::json!(s),
        Bson::ObjectId(oid) => serde_json::json!(oid.to_hex()),
        Bson::DateTime(dt) => serde_json::json!(dt.try_to_rfc3339_string().unwrap_or_else(|_| dt.to_string())),
        Bson::Timestamp(ts) => serde_json::json!(format!("{}.{}", ts.time, ts.increment)),
        Bson::Binary(b) => serde_json::json!(base64::engine::general_purpose::STANDARD.encode(&b.bytes)),
        Bson::Document(doc) => Value::Object(document_to_json(doc)),
        Bson::Array(arr) => Value::Array(arr.iter().map(bson_to_json).collect()),
        other => serde_json::json!(other.to_string()),
    }
}
fn document_to_json(doc: &Document) -> Map<String, Value> {
    let mut m = Map::new();
    for (k, v) in doc.iter() {
        m.insert(k.clone(), bson_to_json(v));
    }
    m
}

fn drain(kv: &HashMap<String, String>) {
    use base64::Engine;
    let dbname = get(kv, "db", "bench");
    let level = get(kv, "level", "L1");
    let fd = get(kv, "fd", "post");
    let bc = get(kv, "bc", "1") == "1";
    let bs = num(kv, "bs", 0) as u32;
    let lv: u8 = level[1..].parse().unwrap();
    let (ts, mut expected) = read_meta(dbname);
    // part=k/N: this stream only sees documents whose hashed _id mod N == k.
    let part: Option<(i64, i64)> = kv.get("part").and_then(|p| p.split_once('/')).map(|(a, b)| (a.parse().unwrap(), b.parse().unwrap()));
    let by_coll = get(kv, "coll", "0") == "1";
    let overlap = get(kv, "overlap", "0") == "1";
    if part.is_some() {
        expected = u64::MAX; // unknown share: stop on idle instead
    }
    let client = Client::with_uri_str(&uri()).unwrap();
    let db = client.database(dbname);
    let orders = db.collection::<Document>("orders");

    let fdt = match fd {
        "lookup" => Some(FullDocumentType::UpdateLookup),
        "post" => Some(FullDocumentType::WhenAvailable),
        _ => None,
    };
    let (mut redis_con, mut pipe_n) = (None, 0usize);
    if lv >= 4 {
        let rc = redis::Client::open(REDIS).unwrap();
        let mut c = rc.get_connection().unwrap();
        let _: redis::Value = redis::cmd("FLUSHALL").query(&mut c).unwrap();
        redis_con = Some(c);
    }
    let mut pipe = redis::pipe();

    let (mut read_ns, mut json_ns, mut event_ns, mut redis_ns) = (0u128, 0u128, 0u128, 0u128);
    let (mut n, mut bytes) = (0u64, 0u64);
    let idle_limit = Duration::from_secs(8);

    macro_rules! build {
        () => {{
            let mut w = if by_coll { orders.watch() } else { db.watch() }.start_at_operation_time(ts);
            if let Some((k, n)) = part {
                w = w.pipeline(vec![doc! {"$match": {"$expr": {"$eq": [
                    {"$mod": [{"$abs": {"$toHashedIndexKey": "$documentKey._id"}}, n]}, k]}}}]);
            }
            if let Some(f) = fdt.clone() {
                w = w.full_document(f);
            }
            if bc {
                w = w.full_document_before_change(FullDocumentBeforeChangeType::WhenAvailable);
            }
            if bs > 0 {
                w = w.batch_size(bs);
            }
            w.run().expect("watch")
        }};
    }

    let t0 = Instant::now();
    let mut idle = Instant::now();
    let mut last_ev = Duration::ZERO;
    if lv == 0 {
        let mut s = build!().with_type::<RawDocumentBuf>();
        loop {
            let t = Instant::now();
            let it = s.next_if_any();
            read_ns += t.elapsed().as_nanos();
            match it {
                Ok(Some(_)) => {
                    n += 1;
                    idle = Instant::now();
                    last_ev = t0.elapsed();
                    if n >= expected {
                        break;
                    }
                }
                Ok(None) => {
                    if idle.elapsed() > idle_limit {
                        break;
                    }
                }
                Err(e) => panic!("{e}"),
            }
        }
    } else {
        let mut s_direct = None;
        let mut rx = None;
        if overlap {
            // Reader thread owns the change stream and keeps pulling batches
            // while this thread does JSON/envelope/Redis work.
            let mut s = build!();
            let (tx, r) = std::sync::mpsc::sync_channel::<ChangeStreamEvent<Document>>(16384);
            let exp = expected;
            std::thread::spawn(move || {
                let (mut sent, mut idle) = (0u64, Instant::now());
                loop {
                    match s.next_if_any() {
                        Ok(Some(e)) => {
                            idle = Instant::now();
                            if tx.send(e).is_err() { break; }
                            sent += 1;
                            if sent >= exp { break; }
                        }
                        Ok(None) => { if idle.elapsed() > idle_limit { break; } }
                        Err(e) => panic!("{e}"),
                    }
                }
            });
            rx = Some(r);
        } else {
            s_direct = Some(build!());
        }
        loop {
            let t = Instant::now();
            let it = match (&rx, s_direct.as_mut()) {
                (Some(r), _) => match r.recv() { Ok(e) => Ok(Some(e)), Err(_) => break },
                (None, Some(s)) => s.next_if_any(),
                _ => unreachable!(),
            };
            read_ns += t.elapsed().as_nanos();
            let ev: ChangeStreamEvent<Document> = match it {
                Ok(Some(e)) => e,
                Ok(None) => {
                    if idle.elapsed() > idle_limit {
                        break;
                    }
                    continue;
                }
                Err(e) => panic!("{e}"),
            };
            idle = Instant::now();
            last_ev = t0.elapsed();
            n += 1;
            if let Some(d) = &ev.full_document {
                bytes += mongodb::bson::to_vec(d).map(|v| v.len() as u64).unwrap_or(0);
            }
            if lv >= 2 {
                let t = Instant::now();
                let coll = ev.ns.as_ref().and_then(|x| x.coll.clone()).unwrap_or_default();
                let lsn = mongodb::bson::to_vec(&ev.id)
                    .map(|b| base64::engine::general_purpose::STANDARD.encode(&b))
                    .unwrap_or_default();
                let op = match ev.operation_type {
                    OperationType::Insert => "c",
                    OperationType::Update | OperationType::Replace => "u",
                    OperationType::Delete => "d",
                    _ => "c",
                };
                let pk = Value::Object(ev.document_key.as_ref().map(document_to_json).unwrap_or_default());
                let before = ev.full_document_before_change.as_ref().map(|d| Value::Object(document_to_json(d)));
                let after = ev.full_document.as_ref().map(|d| Value::Object(document_to_json(d)));
                json_ns += t.elapsed().as_nanos();
                if lv >= 3 {
                    let t = Instant::now();
                    let ts_ms = ev.cluster_time.map(|t| t.time as i64 * 1000).unwrap_or(0);
                    let e = envelope::CDCEvent::new(op, "src", "bank", "tenant", dbname, &coll, &lsn, ts_ms, pk, before, after);
                    let fields = e.to_redis_fields();
                    event_ns += t.elapsed().as_nanos();
                    if lv >= 4 {
                        let t = Instant::now();
                        let mut cmd = redis::cmd("XADD");
                        cmd.arg(format!("cdc:bank:tenant:src:{}:{}", dbname, coll)).arg("MAXLEN").arg("~").arg(100_000).arg("*");
                        for (k, v) in &fields {
                            cmd.arg(k).arg(v);
                        }
                        pipe.add_command(cmd).ignore();
                        pipe_n += 1;
                        if pipe_n >= 200 {
                            let _: () = pipe.query(redis_con.as_mut().unwrap()).unwrap();
                            pipe.clear();
                            pipe_n = 0;
                        }
                        redis_ns += t.elapsed().as_nanos();
                    }
                }
            }
            if n >= expected {
                break;
            }
        }
        if pipe_n > 0 {
            let _: () = pipe.query(redis_con.as_mut().unwrap()).unwrap();
        }
    }
    let el = last_ev.as_secs_f64().max(1e-9); // time to LAST event (excludes idle tail)
    let ms = |x: u128| x as f64 / 1e6;
    println!(
        "DRAIN db={} {} fd={} bc={} bs={} part={:?} coll={} overlap={} | {} of {} events in {:.2}s = {:.0} ev/s | per-event us: read={:.1} json={:.1} envelope={:.1} redis={:.1}",
        dbname, level, fd, bc as u8, bs, part, by_coll as u8, overlap as u8, n, if expected == u64::MAX { 0 } else { expected }, el, n as f64 / el,
        ms(read_ns) * 1000.0 / n.max(1) as f64, ms(json_ns) * 1000.0 / n.max(1) as f64,
        ms(event_ns) * 1000.0 / n.max(1) as f64, ms(redis_ns) * 1000.0 / n.max(1) as f64,
    );
    let _ = bytes;
}


// ---- direct oplog pipeline prototype (bypasses the change-stream API) ----
// oplog2 db=<name> level=0..4 readers=N ns=exact|regex bs=<batch>
//   L0 raw count   L1 decode+extract   L2 + batched $in lookups for updates
//   L3 + JSON/event string (bridge shape)   L4 + Redis XADD (pipeline 200)
fn oplog2(kv: &HashMap<String, String>) {
    let dbname = get(kv, "db", "bench").to_string();
    let level = num(kv, "level", 1) as u8;
    let readers = num(kv, "readers", 1) as usize;
    let ns_mode = get(kv, "ns", "exact").to_string();
    let bs = num(kv, "bs", 5000) as u32;
    let (start, expected) = read_meta(&dbname);
    let client = Client::with_uri_str(&uri()).unwrap();
    let ns = format!("{}.orders", dbname);
    let oplog = client.database("local").collection::<Document>("oplog.rs");
    let last = oplog
        .find(doc! {"ns": &ns})
        .sort(doc! {"$natural": -1})
        .limit(1)
        .run()
        .unwrap()
        .next()
        .unwrap()
        .unwrap();
    let end = last.get_timestamp("ts").unwrap();
    // split [start, end] into `readers` contiguous time ranges
    let (a, b) = (start.time as u64, end.time as u64 + 1);
    let step = ((b - a) as f64 / readers as f64).ceil().max(1.0) as u64;
    let mut ranges = vec![];
    for i in 0..readers as u64 {
        let lo = if i == 0 { Timestamp { time: a as u32, increment: start.increment + 1 } } else { Timestamp { time: (a + i * step) as u32, increment: 0 } };
        let hi = if i == readers as u64 - 1 { Timestamp { time: (b + 1) as u32, increment: 0 } } else { Timestamp { time: (a + (i + 1) * step) as u32, increment: 0 } };
        ranges.push((lo, hi));
    }
    let total = Arc::new(AtomicU64::new(0));
    let looked = Arc::new(AtomicU64::new(0));
    let t0 = Instant::now();
    let mut hs = vec![];
    for (lo, hi) in ranges {
        let (total, looked, uri_s, dbname, ns, ns_mode) = (total.clone(), looked.clone(), uri(), dbname.clone(), ns.clone(), ns_mode.clone());
        hs.push(std::thread::spawn(move || {
            let client = Client::with_uri_str(&uri_s).unwrap();
            let orders = client.database(&dbname).collection::<Document>("orders");
            let oplog = client.database("local").collection::<Document>("oplog.rs");
            let mut filter = doc! {"ts": {"$gte": lo, "$lt": hi}, "op": {"$in": ["i","u","d"]}};
            if ns_mode == "or" {
                // same shape as the worker: ns/op branch OR applyOps branch
                filter = doc! {"ts": {"$gte": lo, "$lt": hi}, "$or": [
                    {"op": {"$in": ["i","u","d"]}, "ns": &ns},
                    {"op": "c", "o.applyOps": {"$exists": true}}]};
            }
            match ns_mode.as_str() {
                "or" => {}
                "regex" => { filter.insert("ns", doc! {"$regex": format!("^{}\\.orders$", dbname)}); }
                "none" => {}
                _ => { filter.insert("ns", &ns); }
            }
            let mut n = 0u64;
            let (mut redis_con, mut pipe, mut pipe_n) = (None, redis::pipe(), 0usize);
            if level >= 4 {
                redis_con = Some(redis::Client::open(REDIS).unwrap().get_connection().unwrap());
            }
            if level == 0 {
                let raw = oplog.clone_with_type::<RawDocumentBuf>();
                for it in raw.find(filter).batch_size(bs).run().unwrap() {
                    it.unwrap();
                    n += 1;
                }
                total.fetch_add(n, Ordering::Relaxed);
                return;
            }
            let mut pending_upd: Vec<(i64, usize)> = vec![]; // (id, slot in batch)
            let mut batch: Vec<(u8, i64, Option<Document>)> = vec![]; // (op, id, after)
            let flush = |batch: &mut Vec<(u8, i64, Option<Document>)>, pending: &mut Vec<(i64, usize)>,
                         redis_con: &mut Option<redis::Connection>, pipe: &mut redis::Pipeline, pipe_n: &mut usize,
                         looked: &AtomicU64| {
                if level >= 2 && !pending.is_empty() {
                    let ids: Vec<i64> = pending.iter().map(|(i, _)| *i).collect();
                    let mut found: HashMap<i64, Document> = HashMap::with_capacity(ids.len());
                    if let Ok(cur) = orders.find(doc! {"_id": {"$in": ids}}).run() {
                        for d in cur.flatten() {
                            if let Ok(id) = d.get_i64("_id") { found.insert(id, d); }
                        }
                    }
                    looked.fetch_add(pending.len() as u64, Ordering::Relaxed);
                    for (id, slot) in pending.iter() {
                        batch[*slot].2 = found.get(id).cloned();
                    }
                }
                pending.clear();
                if level >= 3 {
                    for (op, id, after) in batch.iter() {
                        let aft = after.as_ref().map(|d| Value::Object(document_to_json(d))).unwrap_or(Value::Null);
                        let ev = serde_json::json!({"op": match op {0=>"INSERT",1=>"UPDATE",_=>"DELETE"}, "before": Value::Null, "after": aft, "pk": {"_id": id}});
                        let task = format!("{{\"prefix\":\"static-route-config-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\",\"events\":[{}]}}", ev);
                        if level >= 4 {
                            pipe.cmd("XADD").arg("fusion:transforms:stream:oplog2").arg("*").arg("task").arg(task);
                            *pipe_n += 1;
                            if *pipe_n >= 200 {
                                let _: () = pipe.query(redis_con.as_mut().unwrap()).unwrap();
                                pipe.clear();
                                *pipe_n = 0;
                            }
                        }
                    }
                }
                batch.clear();
            };
            for it in oplog.find(filter).batch_size(bs).run().unwrap() {
                let d = it.unwrap();
                n += 1;
                let op = d.get_str("op").unwrap_or("i");
                match op {
                    "i" => {
                        let o = d.get_document("o").unwrap();
                        batch.push((0, o.get_i64("_id").unwrap_or(0), Some(o.clone())));
                    }
                    "u" => {
                        let id = d.get_document("o2").ok().and_then(|x| x.get_i64("_id").ok()).unwrap_or(0);
                        pending_upd.push((id, batch.len()));
                        batch.push((1, id, None));
                    }
                    _ => {
                        let id = d.get_document("o").ok().and_then(|x| x.get_i64("_id").ok()).unwrap_or(0);
                        batch.push((2, id, None));
                    }
                }
                if batch.len() >= 1000 {
                    flush(&mut batch, &mut pending_upd, &mut redis_con, &mut pipe, &mut pipe_n, &looked);
                }
            }
            flush(&mut batch, &mut pending_upd, &mut redis_con, &mut pipe, &mut pipe_n, &looked);
            if pipe_n > 0 {
                let _: () = pipe.query(redis_con.as_mut().unwrap()).unwrap();
            }
            total.fetch_add(n, Ordering::Relaxed);
        }));
    }
    for h in hs { h.join().unwrap(); }
    let el = t0.elapsed().as_secs_f64();
    let n = total.load(Ordering::Relaxed);
    println!(
        "OPLOG2 db={} L{} readers={} ns={} bs={} | {} entries (expected {}; lookups {}) in {:.2}s = {:.0}/s",
        dbname, level, readers, ns_mode, bs, n, expected, looked.load(Ordering::Relaxed), el, n as f64 / el
    );
}

// ---- lookup microbenchmark: what does fetching update post-images really cost? ----
// lookup db=<name> ids=81000 batch=300 mode=doc|raw threads=1
fn lookup(kv: &HashMap<String, String>) {
    let dbname = get(kv, "db", "bench").to_string();
    let n = num(kv, "ids", 81_000) as i64;
    let batch = num(kv, "batch", 300) as usize;
    let mode = get(kv, "mode", "raw").to_string();
    let threads = num(kv, "threads", 1) as usize;
    let client = Client::with_uri_str(&uri()).unwrap();
    let t0 = Instant::now();
    let mut hs = vec![];
    for t in 0..threads {
        let (mode, dbname, uri_s) = (mode.clone(), dbname.clone(), uri());
        hs.push(std::thread::spawn(move || {
            let c = Client::with_uri_str(&uri_s).unwrap();
            let coll = c.database(&dbname).collection::<Document>("orders");
            let rawc = coll.clone_with_type::<RawDocumentBuf>();
            let mut found = 0u64;
            let (lo, hi) = (n * t as i64 / threads as i64, n * (t as i64 + 1) / threads as i64);
            let mut i = lo;
            while i < hi {
                let ids: Vec<i64> = (i..(i + batch as i64).min(hi)).map(|x| x * 2 % 200_000).collect();
                if mode == "raw" {
                    for d in rawc.find(doc! {"_id": {"$in": ids.clone()}}).run().unwrap() { d.unwrap(); found += 1; }
                } else {
                    for d in coll.find(doc! {"_id": {"$in": ids.clone()}}).run().unwrap() { d.unwrap(); found += 1; }
                }
                i += batch as i64;
            }
            found
        }));
    }
    let found: u64 = hs.into_iter().map(|h| h.join().unwrap()).sum();
    let el = t0.elapsed().as_secs_f64();
    let _ = client;
    println!("LOOKUP db={} mode={} batch={} threads={} | {} ids -> {} docs in {:.2}s = {:.0} docs/s ({:.1} us/doc)", dbname, mode, batch, threads, n, found, el, found as f64 / el, el * 1e6 / found.max(1) as f64);
}

// ---- oplog3: single raw oplog reader -> hash(_id)-partitioned workers ----
// oplog3 db=<name> workers=N chunk=512 xadd=1|0
// Reader: one cursor over local.oplog.rs (raw BSON, exact ns), routes each entry by hash(_id) % N
// (per-_id order preserved). Worker: batched raw $in lookup for updates, raw BSON -> JSON,
// bridge-shaped task string, Redis XADD pipeline.
use mongodb::bson::raw::{RawBsonRef, RawDocument};

fn raw_to_json(d: &RawDocument) -> Value {
    let mut m = Map::new();
    for r in d.iter() {
        if let Ok((k, v)) = r {
            m.insert(k.to_string(), rawbson_to_json(v));
        }
    }
    Value::Object(m)
}
fn rawbson_to_json(v: RawBsonRef) -> Value {
    match v {
        RawBsonRef::Double(x) => serde_json::json!(x),
        RawBsonRef::String(x) => Value::String(x.to_string()),
        RawBsonRef::Document(x) => raw_to_json(x),
        RawBsonRef::Array(a) => Value::Array(a.into_iter().filter_map(|e| e.ok()).map(rawbson_to_json).collect()),
        RawBsonRef::Boolean(b) => Value::Bool(b),
        RawBsonRef::Null => Value::Null,
        RawBsonRef::Int32(x) => serde_json::json!(x),
        RawBsonRef::Int64(x) => serde_json::json!(x),
        RawBsonRef::DateTime(dt) => serde_json::json!(dt.try_to_rfc3339_string().unwrap_or_default()),
        RawBsonRef::ObjectId(o) => serde_json::json!(o.to_hex()),
        other => Value::String(format!("{:?}", other)),
    }
}

struct Entry {
    op: u8, // 0 insert 1 update 2 delete
    id: i64,
    raw: RawDocumentBuf, // the oplog entry
}

fn oplog3(kv: &HashMap<String, String>) {
    use std::sync::mpsc::sync_channel;
    let dbname = get(kv, "db", "bench").to_string();
    let workers = num(kv, "workers", 4) as usize;
    let chunk = num(kv, "chunk", 512) as usize;
    let xadd = get(kv, "xadd", "1") == "1";
    let tb = num(kv, "tb", 1).max(1) as usize;
    let lz4 = get(kv, "lz4", "0") == "1";
    let bytes_out = Arc::new(AtomicU64::new(0));
    let (start, expected) = read_meta(&dbname);
    let c0 = Client::with_uri_str(&uri()).unwrap();
    let ns = format!("{}.orders", dbname);
    let oplog = c0.database("local").collection::<Document>("oplog.rs");
    let last = oplog.find(doc! {"ns": &ns}).sort(doc! {"$natural": -1}).limit(1).run().unwrap().next().unwrap().unwrap();
    let end = last.get_timestamp("ts").unwrap();
    let lo = Timestamp { time: start.time, increment: start.increment + 1 };
    let filter = doc! {"ts": {"$gte": lo, "$lte": end}, "ns": &ns, "op": {"$in": ["i","u","d"]}};

    let done = Arc::new(AtomicU64::new(0));
    let hits = Arc::new(AtomicU64::new(0));
    let mut txs = vec![];
    let mut hs = vec![];
    for w in 0..workers {
        let (tx, rx) = sync_channel::<Vec<Entry>>(64);
        txs.push(tx);
        let (done, hits, uri_s, dbname, bytes_out) = (done.clone(), hits.clone(), uri(), dbname.clone(), bytes_out.clone());
        hs.push(std::thread::spawn(move || {
            let c = Client::with_uri_str(&uri_s).unwrap();
            let orders = c.database(&dbname).collection::<RawDocumentBuf>("orders");
            let mut rc = if xadd { Some(redis::Client::open(REDIS).unwrap().get_connection().unwrap()) } else { None };
            let (mut tj, mut tl, mut tr) = (0u128, 0u128, 0u128);
            for batch in rx {
                // 1. batched lookup for updates
                let t = Instant::now();
                let ids: Vec<i64> = batch.iter().filter(|e| e.op == 1).map(|e| e.id).collect();
                let mut found: HashMap<i64, RawDocumentBuf> = HashMap::with_capacity(ids.len());
                if !ids.is_empty() {
                    for d in orders.find(doc! {"_id": {"$in": ids}}).run().unwrap().flatten() {
                        if let Ok(id) = d.get_i64("_id") { found.insert(id, d); }
                    }
                }
                tl += t.elapsed().as_nanos();
                // 2. JSON + task string
                let t = Instant::now();
                let mut evs: Vec<String> = Vec::with_capacity(batch.len());
                for e in &batch {
                    let after: Value = match e.op {
                        0 => e.raw.get_document("o").map(raw_to_json).unwrap_or(Value::Null),
                        1 => found.get(&e.id).map(|d| { hits.fetch_add(1, Ordering::Relaxed); raw_to_json(d) }).unwrap_or(Value::Null),
                        _ => Value::Null,
                    };
                    let ev = serde_json::json!({"op": match e.op {0=>"INSERT",1=>"UPDATE",_=>"DELETE"}, "before": Value::Null, "after": after, "pk": {"_id": e.id}});
                    evs.push(ev.to_string());
                }
                // tb events per Redis task (tb=1 reproduces the current one-event-per-task bridge)
                let tasks: Vec<String> = evs.chunks(tb).map(|g| format!("{{\"prefix\":\"static-route-config-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\",\"events\":[{}]}}", g.join(","))).collect();
                tj += t.elapsed().as_nanos();
                // 3. Redis
                let t = Instant::now();
                if let Some(con) = rc.as_mut() {
                    let mut pipe = redis::pipe();
                    if lz4 {
                        // one compressed blob per group of tb events (route prefix kept uncompressed as a separate field)
                        for g in evs.chunks(tb) {
                            let blob = lz4_flex::compress_prepend_size(g.join(",").as_bytes());
                            bytes_out.fetch_add(blob.len() as u64, Ordering::Relaxed);
                            pipe.cmd("XADD").arg("fusion:transforms:stream:oplog3").arg("*").arg("route").arg("static-route-config-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx").arg("ev_lz4").arg(blob).ignore();
                        }
                    } else {
                    for task in &tasks {
                        bytes_out.fetch_add(task.len() as u64, Ordering::Relaxed);
                        pipe.cmd("XADD").arg("fusion:transforms:stream:oplog3").arg("*").arg("task").arg(task).ignore();
                    }
                    }
                    let _: () = pipe.query(con).unwrap();
                }
                tr += t.elapsed().as_nanos();
                done.fetch_add(batch.len() as u64, Ordering::Relaxed);
            }
            let n = (tj + tl + tr).max(1) as f64;
            println!("   worker{}: lookup {:.0}% json {:.0}% redis {:.0}% (busy {:.1}s)", w, tl as f64 / n * 100.0, tj as f64 / n * 100.0, tr as f64 / n * 100.0, n / 1e9);
        }));
    }
    // reader
    if xadd {
        let mut c = redis::Client::open(REDIS).unwrap().get_connection().unwrap();
        let _: redis::Value = redis::cmd("FLUSHALL").query(&mut c).unwrap();
    }
    let t0 = Instant::now();
    let raw_oplog = c0.database("local").collection::<RawDocumentBuf>("oplog.rs");
    let mut bufs: Vec<Vec<Entry>> = (0..workers).map(|_| Vec::with_capacity(chunk)).collect();
    let mut read = 0u64;
    for it in raw_oplog.find(filter).batch_size(5000).run().unwrap() {
        let raw = it.unwrap();
        read += 1;
        let (op, id) = {
            let op = raw.get_str("op").unwrap_or("i");
            match op {
                "i" => (0u8, raw.get_document("o").ok().and_then(|o| o.get_i64("_id").ok()).unwrap_or(0)),
                "u" => (1u8, raw.get_document("o2").ok().and_then(|o| o.get_i64("_id").ok()).unwrap_or(0)),
                _ => (2u8, raw.get_document("o").ok().and_then(|o| o.get_i64("_id").ok()).unwrap_or(0)),
            }
        };
        let w = (id as u64).wrapping_mul(0x9E3779B97F4A7C15) as usize % workers;
        bufs[w].push(Entry { op, id, raw });
        if bufs[w].len() >= chunk {
            let full = std::mem::replace(&mut bufs[w], Vec::with_capacity(chunk));
            txs[w].send(full).unwrap();
        }
    }
    let read_el = t0.elapsed().as_secs_f64();
    for (w, b) in bufs.into_iter().enumerate() {
        if !b.is_empty() { txs[w].send(b).unwrap(); }
    }
    drop(txs);
    for h in hs { h.join().unwrap(); }
    let el = t0.elapsed().as_secs_f64();
    let n = done.load(Ordering::Relaxed);
    println!("OPLOG3 db={} workers={} chunk={} xadd={} tb={} lz4={} bytes_to_redis={}MB | {} of {} events (reader done at {:.2}s, update lookups hit {}) in {:.2}s = {:.0} ev/s",
        dbname, workers, chunk, xadd as u8, tb, lz4 as u8, bytes_out.load(Ordering::Relaxed) / 1_000_000, n, expected, read_el, hits.load(Ordering::Relaxed), el, n as f64 / el);
    let _ = read;
}

// tailtest: how does the sync tailable oplog cursor behave when caught up?
fn tailtest(_kv: &HashMap<String, String>) {
    let client = Client::with_uri_str(&uri()).unwrap();
    let oplog = client.database("local").collection::<RawDocumentBuf>("oplog.rs");
    let last = client.database("local").collection::<Document>("oplog.rs").find(doc! {}).sort(doc! {"$natural": -1}).limit(1).run().unwrap().next().unwrap().unwrap();
    let ts = last.get_timestamp("ts").unwrap();
    let mut cur = oplog.find(doc! {"ts": {"$gte": ts}, "ns": "tailtest.t"})
        .cursor_type(CursorType::TailableAwait).batch_size(5000).max_await_time(Duration::from_millis(250)).run().unwrap();
    let t0 = Instant::now();
    let mut nones = 0;
    while t0.elapsed() < Duration::from_secs(8) {
        let t = Instant::now();
        let r = cur.next();
        let ms = t.elapsed().as_millis();
        match r {
            Some(Ok(_)) => println!("  +{:>5}ms next() -> Some(doc) (blocked {}ms)", t0.elapsed().as_millis(), ms),
            Some(Err(e)) => println!("  +{:>5}ms next() -> Err {}", t0.elapsed().as_millis(), e),
            None => { nones += 1; if nones <= 5 { println!("  +{:>5}ms next() -> None (blocked {}ms)", t0.elapsed().as_millis(), ms); } std::thread::sleep(Duration::from_millis(2)); }
        }
    }
    println!("TAILTEST total None returns: {}", nones);
}

/// cleanup db=<name> coll=<name> idbase=<n>: delete ONLY documents with numeric _id >= idbase (the producer's own documents).
fn cleanup(kv: &HashMap<String, String>) {
    let (dbname, coll) = (get(kv, "db", "bench").to_string(), get(kv, "coll", "orders").to_string());
    let idbase = num(kv, "idbase", 0) as i64;
    assert!(idbase >= 1_000_000_000_000, "refusing to clean up without a large idbase (would risk real documents)");
    let client = Client::with_uri_str(&uri()).unwrap();
    let r = client.database(&dbname).collection::<Document>(&coll).delete_many(doc! {"_id": {"$gte": idbase}}).run().unwrap();
    println!("CLEANUP {}.{}: deleted {} documents with numeric _id >= {}", dbname, coll, r.deleted_count, idbase);
}

/// ctest template=<file> events=500: compression ratio and speed on real event payloads (LZ4 vs zstd).
fn ctest(kv: &HashMap<String, String>) {
    let path = get(kv, "template", "templates.ejson");
    let per = num(kv, "events", 500) as usize;
    let txt = std::fs::read_to_string(path).expect("template file");
    let evs: Vec<String> = txt.lines().filter(|l| !l.trim().is_empty()).map(|l| format!("{{\"op\":\"INSERT\",\"before\":null,\"after\":{},\"pk\":{{\"_id\":1}}}}", l)).collect();
    let groups: Vec<String> = evs.chunks(per).filter(|c| c.len() == per).map(|c| c.join(",")).collect();
    let raw: usize = groups.iter().map(|g| g.len()).sum();
    let n_events = groups.len() * per;
    println!("payloads: {} groups x {} events, raw {:.1} MB ({:.0} B/event)", groups.len(), per, raw as f64 / 1e6, raw as f64 / n_events as f64);
    let t = Instant::now();
    let lz: Vec<Vec<u8>> = groups.iter().map(|g| lz4_flex::compress_prepend_size(g.as_bytes())).collect();
    let el = t.elapsed().as_secs_f64();
    let lzs: usize = lz.iter().map(|g| g.len()).sum();
    let t2 = Instant::now();
    for g in &lz { let _ = lz4_flex::decompress_size_prepended(g).unwrap(); }
    let del = t2.elapsed().as_secs_f64();
    println!("LZ4      : ratio {:.2}x ({:.0} B/event) | compress {:.2} us/event ({:.0} MB/s) | decompress {:.2} us/event", raw as f64 / lzs as f64, lzs as f64 / n_events as f64, el * 1e6 / n_events as f64, raw as f64 / el / 1e6, del * 1e6 / n_events as f64);
    for lvl in [1, 3] {
        let t = Instant::now();
        let z: Vec<Vec<u8>> = groups.iter().map(|g| zstd::bulk::compress(g.as_bytes(), lvl).unwrap()).collect();
        let el = t.elapsed().as_secs_f64();
        let zs: usize = z.iter().map(|g| g.len()).sum();
        let t2 = Instant::now();
        for g in &z { let _ = zstd::bulk::decompress(g, 64 << 20).unwrap(); }
        let del = t2.elapsed().as_secs_f64();
        println!("zstd -{}   : ratio {:.2}x ({:.0} B/event) | compress {:.2} us/event ({:.0} MB/s) | decompress {:.2} us/event", lvl, raw as f64 / zs as f64, zs as f64 / n_events as f64, el * 1e6 / n_events as f64, raw as f64 / el / 1e6, del * 1e6 / n_events as f64);
    }
}

/// rbench template=<file> events=500 writers=2 readers=2 secs=15 [port=6380]
/// Redis under the real pattern: tasks of N real events (XADD), consumers XREADGROUP + XACK + XDEL, at full speed.
fn rbench(kv: &HashMap<String, String>) {
    let txt = std::fs::read_to_string(get(kv, "template", "templates.ejson")).expect("template file");
    let per = num(kv, "events", 500) as usize;
    let evs: Vec<String> = txt.lines().filter(|l| !l.trim().is_empty()).map(|l| format!("{{\"op\":\"INSERT\",\"before\":null,\"after\":{},\"pk\":{{\"_id\":1}}}}", l)).collect();
    let payload = Arc::new(format!("{{\"prefix\":\"route\",\"events\":[{}]}}", evs[..per].join(",")));
    let (writers, readers, secs) = (num(kv, "writers", 2) as usize, num(kv, "readers", 2) as usize, num(kv, "secs", 15));
    let url = format!("redis://localhost:{}/0", get(kv, "port", "6380"));
    let client = redis::Client::open(url.as_str()).unwrap();
    let mut c = client.get_connection().unwrap();
    let _: redis::Value = redis::cmd("FLUSHALL").query(&mut c).unwrap();
    let _: redis::RedisResult<String> = redis::cmd("XGROUP").arg("CREATE").arg("rb").arg("g").arg("0").arg("MKSTREAM").query(&mut c);
    let stop = Arc::new(AtomicBool::new(false));
    let (wcount, rcount) = (Arc::new(AtomicU64::new(0)), Arc::new(AtomicU64::new(0)));
    let mut hs = vec![];
    for _ in 0..writers {
        let (client, payload, stop, wcount) = (client.clone(), payload.clone(), stop.clone(), wcount.clone());
        hs.push(std::thread::spawn(move || {
            let mut c = client.get_connection().unwrap();
            while !stop.load(Ordering::Relaxed) {
                // back-pressure like the real worker: keep the stream bounded
                let len: u64 = redis::cmd("XLEN").arg("rb").query(&mut c).unwrap_or(0);
                if len > 400 { std::thread::sleep(Duration::from_millis(2)); continue; }
                let _: String = redis::cmd("XADD").arg("rb").arg("*").arg("task").arg(payload.as_str()).query(&mut c).unwrap();
                wcount.fetch_add(per as u64, Ordering::Relaxed);
            }
        }));
    }
    for r in 0..readers {
        let (client, stop, rcount) = (client.clone(), stop.clone(), rcount.clone());
        hs.push(std::thread::spawn(move || {
            let mut c = client.get_connection().unwrap();
            while !stop.load(Ordering::Relaxed) {
                let resp: redis::Value = redis::cmd("XREADGROUP").arg("GROUP").arg("g").arg(format!("c{r}")).arg("COUNT").arg(1).arg("BLOCK").arg(50).arg("STREAMS").arg("rb").arg(">").query(&mut c).unwrap_or(redis::Value::Nil);
                if let redis::Value::Array(streams) = resp {
                    for st in streams { if let redis::Value::Array(p) = st { if let Some(redis::Value::Array(entries)) = p.get(1) {
                        for e in entries { if let redis::Value::Array(ep) = e { if let Some(redis::Value::BulkString(id)) = ep.first() {
                            let id = String::from_utf8_lossy(id).to_string();
                            let _: i64 = redis::cmd("XACK").arg("rb").arg("g").arg(&id).query(&mut c).unwrap_or(0);
                            let _: i64 = redis::cmd("XDEL").arg("rb").arg(&id).query(&mut c).unwrap_or(0);
                            rcount.fetch_add(per as u64, Ordering::Relaxed);
                        } } }
                    } } }
                }
            }
        }));
    }
    let t0 = Instant::now();
    std::thread::sleep(Duration::from_secs(secs));
    stop.store(true, Ordering::Relaxed);
    for h in hs { let _ = h.join(); }
    let el = t0.elapsed().as_secs_f64();
    let (w, r) = (wcount.load(Ordering::Relaxed) as f64, rcount.load(Ordering::Relaxed) as f64);
    println!("RBENCH {} writers/{} readers, {} events/task ({:.2} MB/task): written {:.0} ev/s ({:.0} MB/s) | consumed {:.0} ev/s ({:.0} MB/s)", writers, readers, per, payload.len() as f64 / 1e6, w / el, w / el * payload.len() as f64 / per as f64 / 1e6, r / el, r / el * payload.len() as f64 / per as f64 / 1e6);
}

fn main() {
    let (cmd, kv) = args();
    match cmd.as_str() {
        "produce" => produce(&kv),
        "oplog" => oplog(&kv),
        "drain" => drain(&kv),
        "oplog2" => oplog2(&kv),
        "lookup" => lookup(&kv),
        "oplog3" => oplog3(&kv),
        "tailtest" => tailtest(&kv),
        "cleanup" => cleanup(&kv),
        "ctest" => ctest(&kv),
        "rbench" => rbench(&kv),
        _ => eprintln!("usage: produce|oplog|drain k=v ..."),
    }
}
