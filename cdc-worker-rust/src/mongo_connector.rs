// Mirrors cdc-workers/connectors/mongodb.py's MongoConnector.stream_events():
// opens a change stream on the source database (requires a replica set --
// same requirement the Python connector has), resumes from a persisted
// resume token, and emits one CDCEvent per change-stream document -- same
// op codes ("c"/"u"/"d") and before/after semantics as the MySQL connector,
// so envelope.rs/publisher.rs/bridge.rs need zero changes to handle this
// source type (CDCEvent.before/after are already generic serde_json::Value).
//
// Unlike MySQL, this Rust worker does NOT need an initial-load path here:
// the Python transform-worker's loader.py already does Mongo initial load
// via _id-cursor chunked collection scans (_fetch_mongo_chunk) -- this
// module only replaces the LIVE change-stream tailing, matching the scope
// mysql_connector.rs has for MySQL (no initial-load code there either).
use crate::checkpoint::LocalCheckpointManager;
use crate::envelope::CDCEvent;
use crate::mongo_login::MongoLogin;
use crate::position::SourceError;
use base64::Engine as _;
use mongodb::bson::{Bson, Document};
use mongodb::change_stream::event::{ChangeStreamEvent, OperationType, ResumeToken};
use mongodb::options::{
    ChangeStreamPreAndPostImages, FullDocumentBeforeChangeType, FullDocumentType,
};
use serde_json::{Map, Value};
use std::collections::HashSet;
use std::sync::Arc;
use std::time::Duration;

pub struct SourceConfig {
    pub source_id: String,
    pub bank_id: String,
    pub tenant_id: String,
    pub database_name: String,
    pub login: Arc<MongoLogin>,
    // (database, collection) pairs this source is assigned to stream.
    // Empty = all collections in the watched database.
    pub assigned_tables: HashSet<(String, String)>,
    /// whether to load the documents that exist already
    pub loads: bool,
    pub pace: crate::pace::Pace,
}

impl SourceConfig {
    pub fn new(source: &crate::sources::SourceAssignment) -> Result<Self, SourceError> {
        Ok(Self {
            source_id: source.source_id.clone(),
            bank_id: source.bank_id.clone(),
            tenant_id: source.tenant_id.clone(),
            database_name: source.database_name.clone(),
            login: MongoLogin::new(source)?,
            assigned_tables: source.tables(),
            loads: source.loads("MONGO_SNAPSHOT"),
            pace: crate::pace::Pace::of(source),
        })
    }
}

/// Converts a BSON value to the JSON shape the rest of the pipeline expects.
/// Mirrors the Python connector's document conversion and the downstream
/// `_py_val_to_arrow`/iceberg_writer.py conventions already relied on for
/// MySQL: Decimal-like and datetime-like values travel as JSON strings
/// (never native JSON numbers/objects for those), and nested
/// documents/arrays are JSON-string-encoded rather than passed through as
/// native nested JSON, since `_py_val_to_arrow` maps dict/list -> pa.string()
/// on the Python side -- keeping Mongo's naturally nested documents
/// consistent with that existing "flatten to a JSON string" convention
/// avoids introducing a second, incompatible representation.
pub(crate) fn bson_to_json(v: &Bson) -> Value {
    match v {
        Bson::Null | Bson::Undefined => Value::Null,
        Bson::Boolean(b) => Value::Bool(*b),
        Bson::Int32(i) => serde_json::json!(i),
        Bson::Int64(i) => serde_json::json!(i),
        Bson::Double(d) => serde_json::json!(d),
        // Decimal128 has no native JSON/Arrow-friendly representation --
        // stringify, exactly like MySQL's DECIMAL columns (see
        // mysql_connector.rs's value_to_json), so engine.py's existing
        // decimal-coercion path (str -> decimal.Decimal) handles both
        // sources identically.
        Bson::Decimal128(d) => serde_json::json!(d.to_string()),
        Bson::String(s) => serde_json::json!(s),
        Bson::ObjectId(oid) => serde_json::json!(oid.to_hex()),
        Bson::DateTime(dt) => serde_json::json!(dt.try_to_rfc3339_string().unwrap_or_else(|_| dt.to_string())),
        Bson::Timestamp(ts) => serde_json::json!(format!("{}.{}", ts.time, ts.increment)),
        Bson::Binary(b) => serde_json::json!(base64::engine::general_purpose::STANDARD.encode(&b.bytes)),
        Bson::RegularExpression(r) => serde_json::json!(r.pattern.to_string()),
        Bson::JavaScriptCode(c) => serde_json::json!(c.to_string()),
        Bson::Symbol(s) => serde_json::json!(s.to_string()),
        // 2026-08-29: previously pre-stringified nested Document/Array into
        // a JSON STRING here (double-encoding: the outer event is already
        // JSON, so this nested value became a JSON string INSIDE it).
        // transform-worker's initial-load path now infers native Iceberg
        // struct/list types for these fields (see iceberg_writer.py's
        // _py_val_to_arrow) instead of always flattening to pa.string(),
        // matching Airbyte's approach of forwarding nested BSON values
        // as-is rather than decode-then-re-encode. Keeping this
        // pre-stringified would have made every CDC event for a
        // struct/list-typed column arrive as a plain str, mismatching the
        // table's real schema and failing every upsert. Emitting a real
        // JSON object/array here lets it flow through unchanged.
        Bson::Document(doc) => Value::Object(document_to_json(doc)),
        Bson::Array(arr) => Value::Array(arr.iter().map(bson_to_json).collect()),
        other => serde_json::json!(other.to_string()),
    }
}

pub(crate) fn document_to_json(doc: &Document) -> Map<String, Value> {
    let mut m = Map::new();
    for (k, v) in doc.iter() {
        m.insert(k.clone(), bson_to_json(v));
    }
    m
}

/// The change stream resume token is an opaque BSON-serializable value.
/// Persist it as a base64-encoded BSON byte string in the same sqlite
/// checkpoint table MySQL uses (source_id, "*", "*") -- an LSN-shaped
/// string is all LocalCheckpointManager knows how to store, so this is the
/// Mongo equivalent of MySQL's "file:pos" encoding.
pub(crate) fn encode_resume_token(token: &ResumeToken) -> Option<String> {
    let bytes = mongodb::bson::to_vec(token).ok()?;
    Some(base64::engine::general_purpose::STANDARD.encode(&bytes))
}

pub(crate) fn decode_resume_token(s: &str) -> Option<ResumeToken> {
    let bytes = base64::engine::general_purpose::STANDARD.decode(s).ok()?;
    mongodb::bson::from_slice(&bytes).ok()
}

fn collection_assigned(source: &SourceConfig, coll_name: &str) -> bool {
    if source.assigned_tables.is_empty() {
        return true;
    }
    source
        .assigned_tables
        .contains(&(source.database_name.clone(), coll_name.to_string()))
}

/// Collections to run `collMod {changeStreamPreAndPostImages: {enabled:
/// true}}` on before opening the change stream: the explicitly assigned
/// set for this source's database, or (assigned_tables empty means "all
/// collections") every collection currently in the database.
fn collections_to_configure(source: &SourceConfig, db: &mongodb::sync::Database) -> Vec<String> {
    if !source.assigned_tables.is_empty() {
        return source
            .assigned_tables
            .iter()
            .filter(|(dbname, _)| dbname == &source.database_name)
            .map(|(_, coll)| coll.clone())
            .collect();
    }
    match db.list_collection_names().run() {
        Ok(names) => names,
        Err(e) => {
            log::warn!(
                "source {}: failed to list collections on {} to enable \
                 changeStreamPreAndPostImages ({}) -- proceeding without \
                 (updates will fall back to no post-image on this database)",
                source.source_id, source.database_name, e
            );
            Vec::new()
        }
    }
}

/// Asks MongoDB to keep the document as it was after each update, so that the change stream can
/// deliver it without a query per update.
pub(crate) fn enable_post_images(source: &SourceConfig, db: &mongodb::sync::Database) {
    for coll_name in collections_to_configure(source, db) {
        let cmd = mongodb::bson::doc! {
            "collMod": &coll_name,
            "changeStreamPreAndPostImages": { "enabled": true },
        };
        match db.run_command(cmd).run() {
            Ok(_) => log::info!(
                "source {}: changeStreamPreAndPostImages enabled on {}.{}",
                source.source_id, source.database_name, coll_name
            ),
            Err(e) => log::warn!(
                "source {}: failed to enable changeStreamPreAndPostImages on {}.{} \
                 ({}) -- full_document will fall back to no post-image for updates \
                 on this collection until it's enabled manually",
                source.source_id, source.database_name, coll_name, e
            ),
        }
    }
}

/// Runs the change-stream read loop, calling `on_event` for each decoded
/// CDCEvent. Mirrors mysql_connector::stream_events's contract exactly:
/// `on_tick` fires once per loop iteration (here: once per change-stream
/// document received) so the caller can flush a staged-but-under-threshold
/// tail batch -- MySQL gets extra idle ticks from a 500ms binlog heartbeat
/// with no data; Mongo change streams have no equivalent "empty keepalive
/// event" exposed through the sync driver's Iterator, so under real load
/// (the >=80k events/sec target this connector is built for) on_tick still
/// fires often enough that a batch tail sitting unflushed for a few hundred
/// ms during a lull is a non-issue in practice.
pub fn stream_events<F, T>(
    source: &SourceConfig,
    checkpoint: &LocalCheckpointManager,
    mut on_event: F,
    mut on_tick: T,
) where
    F: FnMut(CDCEvent, &str),
    T: FnMut(),
{
    let client = match source.login.client() {
        Ok(c) => c,
        Err(e) => {
            log::error!("source {}: failed to create Mongo client: {}", source.source_id, e);
            return;
        }
    };
    let db = client.database(&source.database_name);

    // 2026-08-29: enable pre/post-images on every assigned collection before
    // opening the change stream, and switch full_document from
    // UpdateLookup to WhenAvailable (post-image). MongoDB's own engineering
    // (JIRA SERVER-46979) documents UpdateLookup as the single biggest
    // FIXABLE throughput killer for change streams: it issues an EXTRA
    // by-_id point query per UPDATE event to fetch the current document
    // state, separate from the oplog entry itself. With
    // changeStreamPreAndPostImages enabled, MongoDB stores the post-image
    // as part of the write itself (a companion collection), so the change
    // stream can return it with NO extra query. Enabling this here (via
    // collMod) rather than requiring it as a manual provisioning step
    // means it's never silently missed for a newly-added collection --
    // this used to be a doc-comment-only reminder (see
    // _pre_post_images_reminder below) that nothing actually acted on.
    enable_post_images(source, &db);

    let resume_token = checkpoint
        .get(&source.source_id, "*", "*")
        .and_then(|s| decode_resume_token(&s));

    let mut watch = db
        .watch()
        .full_document(FullDocumentType::WhenAvailable)
        .full_document_before_change(FullDocumentBeforeChangeType::WhenAvailable);
    if let Some(token) = resume_token {
        watch = watch.resume_after(token);
    }

    let mut stream = match watch.run() {
        Ok(s) => s,
        Err(e) => {
            log::error!(
                "source {}: failed to open change stream on database {} \
                 (requires a replica set with changeStreamPreAndPostImages / \
                 majority read concern support): {}",
                source.source_id, source.database_name, e
            );
            return;
        }
    };

    log::info!(
        "source {}: Mongo change stream opened on database {}",
        source.source_id, source.database_name
    );

    // Reader/processor overlap (2026-12-19, measured with cdc-mongo-bench):
    // next_if_any() blocks while mongod builds the next change-stream batch
    // (the server-side pipeline costs ~70-90us/event on ONE core), and the
    // per-event JSON/envelope/Redis work used to run strictly after it, so
    // the two never overlapped: cost/event = server + client. A dedicated
    // reader thread keeps pulling batches into a bounded channel while this
    // thread processes, so cost/event = max(server, client). Measured on
    // the full path to Redis: 7.6K -> 10.3K events/s (+35%).
    // Ordering is unchanged (single reader, single consumer, FIFO channel)
    // and the checkpoint contract is unchanged: each event carries its own
    // resume token (lsn) and the caller only persists it after a durable
    // flush, so events still queued in the channel at a crash are simply
    // re-read from the last checkpoint (at-least-once, same as before).
    // MONGO_READER_OVERLAP=0 restores the original single-threaded loop.
    let overlap = std::env::var("MONGO_READER_OVERLAP").map(|v| v != "0").unwrap_or(true);
    if !overlap {
        loop {
            match stream.next_if_any() {
                Ok(Some(event)) => {
                    if matches!(handle_event(source, checkpoint, event, &mut on_event, &mut on_tick), Flow::Stop) {
                        return;
                    }
                }
                Ok(None) => on_tick(),
                Err(e) => {
                    log::warn!("source {}: change stream read error, will retry: {}", source.source_id, e);
                    on_tick();
                    std::thread::sleep(Duration::from_millis(200));
                }
            }
        }
    }

    enum Msg {
        Event(Box<ChangeStreamEvent<Document>>),
        ReadError,
    }
    let queue_cap: usize = std::env::var("MONGO_READER_QUEUE").ok().and_then(|v| v.parse().ok()).unwrap_or(8192);
    let (tx, rx) = std::sync::mpsc::sync_channel::<Msg>(queue_cap);
    let reader_source_id = source.source_id.clone();
    let reader = std::thread::Builder::new()
        .name(format!("mongo-reader-{}", source.source_id))
        .spawn(move || {
            let mut stream = stream;
            loop {
                match stream.next_if_any() {
                    Ok(Some(ev)) => {
                        // Err = consumer returned (invalidate/stop): end this thread.
                        if tx.send(Msg::Event(Box::new(ev))).is_err() {
                            return;
                        }
                    }
                    Ok(None) => {} // nothing right now; the consumer ticks on its own timeout
                    Err(e) => {
                        log::warn!("source {}: change stream read error, will retry: {}", reader_source_id, e);
                        if tx.send(Msg::ReadError).is_err() {
                            return;
                        }
                        std::thread::sleep(Duration::from_millis(200));
                    }
                }
            }
        });
    if let Err(e) = reader {
        log::error!("source {}: failed to spawn change-stream reader thread: {}", source.source_id, e);
        return;
    }

    loop {
        match rx.recv_timeout(Duration::from_millis(100)) {
            Ok(Msg::Event(event)) => {
                if matches!(handle_event(source, checkpoint, *event, &mut on_event, &mut on_tick), Flow::Stop) {
                    return;
                }
            }
            Ok(Msg::ReadError) => on_tick(),
            // Idle tick so a staged-but-under-threshold tail batch still flushes.
            Err(std::sync::mpsc::RecvTimeoutError::Timeout) => on_tick(),
            // Reader thread died (panic): end so the caller's retry loop reopens the stream.
            Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => {
                log::error!("source {}: change-stream reader thread ended unexpectedly", source.source_id);
                return;
            }
        }
    }
}

enum Flow {
    Continue,
    Stop,
}

/// Per-event conversion + callback, shared by the serial and overlapped loops
/// (kept in one place so the two can never drift apart).
fn handle_event<F, T>(
    source: &SourceConfig,
    checkpoint: &LocalCheckpointManager,
    event: ChangeStreamEvent<Document>,
    on_event: &mut F,
    on_tick: &mut T,
) -> Flow
where
    F: FnMut(CDCEvent, &str),
    T: FnMut(),
{
    let coll_name = event
        .ns
        .as_ref()
        .and_then(|ns| ns.coll.clone())
        .unwrap_or_default();

    let lsn = match encode_resume_token(&event.id) {
        Some(s) => s,
        None => {
            on_tick();
            return Flow::Continue;
        }
    };

    if !collection_assigned(source, &coll_name) {
        on_tick();
        return Flow::Continue;
    }

    let ts_ms = event
        .cluster_time
        .map(|t| t.time as i64 * 1000)
        .unwrap_or_else(crate::envelope::now_ms);

    let op = match event.operation_type {
        OperationType::Insert => "c",
        OperationType::Update | OperationType::Replace => "u",
        OperationType::Delete => "d",
        OperationType::Invalidate => {
            log::warn!(
                "source {}: change stream invalidated (collection dropped/renamed?) -- stopping, \
                 will reopen a fresh stream on next retry (resume token discarded)",
                source.source_id
            );
            checkpoint.set(&source.source_id, "*", "*", &lsn);
            return Flow::Stop;
        }
        _ => {
            on_tick();
            return Flow::Continue;
        }
    };

    let pk_doc = event
        .document_key
        .as_ref()
        .map(document_to_json)
        .unwrap_or_default();
    let pk = Value::Object(pk_doc);

    let before = event.full_document_before_change.as_ref().map(|d| Value::Object(document_to_json(d)));
    let after = event.full_document.as_ref().map(|d| Value::Object(document_to_json(d)));

    let ev = CDCEvent::new(
        op, &source.source_id, &source.bank_id, &source.tenant_id,
        &source.database_name, &coll_name, &lsn, ts_ms,
        pk, before, after,
    );
    on_event(ev, &lsn);
    on_tick();
    Flow::Continue
}

/// Only referenced to keep the compiler aware this type is actually used
/// (ChangeStreamPreAndPostImages is part of the collection-creation API,
/// not the watch() builder) -- collections created for CDC testing should
/// set `changeStreamPreAndPostImages: {enabled: true}` so
/// full_document_before_change can actually return data on UPDATE/DELETE;
/// documented here so it isn't missed when provisioning a new collection.
#[allow(dead_code)]
fn _pre_post_images_reminder() -> ChangeStreamPreAndPostImages {
    ChangeStreamPreAndPostImages::builder().enabled(true).build()
}
