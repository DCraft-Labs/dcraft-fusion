// MongoDB change streams for event format 2. Slower than the oplog reader, but needs no access
// to the `local` database.
//
// An update carries the whole document only when the collection keeps post-images. Otherwise
// the document is looked up as it is now, which may already hold later changes. Those follow
// in the stream, so the copy ends up right.
use crate::first_load::Plan;
use crate::message::Pos;
use crate::mongo_connector::{decode_resume_token, document_to_json, enable_post_images, encode_resume_token, SourceConfig};
use crate::mongo_oplog::shape::{KnownShapes, NewShapes, SchemaBook, MONGO_KEY};
use crate::mongo_oplog::{snapshot, snapshot_thread};
use crate::load_progress::LoadReporter;
use crate::pipeline::{events_per_message, Change, Pipeline, Row, TableBook};
use crate::position::{may_start_at_end, no_position_error, SourceError, SourceState};
use crate::route_watch::{forget_lost, RouteWatch};
use crate::schema::{Column, TableDef};
use crate::sources::Services;
use mongodb::bson::{doc, Bson, Document, RawDocument, RawDocumentBuf, Timestamp};
use mongodb::change_stream::event::{ChangeStreamEvent, OperationType, ResumeToken};
use mongodb::error::{Error, ErrorKind};
use mongodb::options::{FullDocumentType, ReadConcern, ReadPreference};
use mongodb::sync::{ChangeStream, Database};
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{sync_channel, Receiver, RecvTimeoutError, SyncSender};
use std::sync::{Arc, Mutex};
use std::time::Duration;

type Event = ChangeStreamEvent<RawDocumentBuf>;

/// Events read ahead while the ones before are being sent.
const QUEUE: usize = 1024;

/// A place in the stream. The token cannot be compared, so the time is kept beside it.
#[derive(Clone, Default, Serialize, Deserialize)]
struct Place {
    time: (u32, u32),
    /// Events of one transaction share a time and are numbered from 1.
    item: u64,
    /// None: read from `time` on
    token: Option<String>,
}

impl Place {
    /// Also understands what the other two readers of MongoDB save.
    fn parse(saved: &str) -> Option<Self> {
        if let Ok(place) = serde_json::from_str(saved) {
            return Some(place);
        }
        if let Some((time, counter)) = saved.strip_prefix("oplog:").and_then(|s| s.split_once(':')) {
            return Some(Self { time: (time.parse().ok()?, counter.parse().ok()?), ..Self::default() });
        }
        let time = time_in(&decode_resume_token(saved)?).unwrap_or_default();
        Some(Self { time, item: 0, token: Some(saved.to_string()) })
    }

    fn pos(&self) -> Pos {
        [self.time.0 as u64, self.time.1 as u64, self.item]
    }

    /// Before everything written at this time. A transaction's events share one time, so only
    /// this says for sure that none of it lies behind the position.
    fn before(&self) -> Pos {
        [self.time.0 as u64, self.time.1 as u64, 0]
    }

    fn save(&self) -> String {
        serde_json::json!(self).to_string()
    }
}

/// The time of a position this reader saved, for a source that moves to the oplog reader.
pub fn saved_time(saved: &str) -> Option<Timestamp> {
    let place: Place = serde_json::from_str(saved).ok()?;
    (place.time.0 > 0).then_some(Timestamp { time: place.time.0, increment: place.time.1 })
}

/// The time a resume token begins with. Only used to say how far a quiet stream has come: if
/// a later server writes tokens differently, a quiet source merely sends no heartbeats.
fn time_in(token: &ResumeToken) -> Option<(u32, u32)> {
    const TIMESTAMP: u8 = 0x82;
    let token = mongodb::bson::to_document(token).ok()?;
    let bytes = hex::decode(token.get_str("_data").ok()?.get(..18)?).ok()?;
    let number = |b: &[u8]| Some(u32::from_be_bytes(b.try_into().ok()?));
    (bytes[0] == TIMESTAMP).then_some((number(&bytes[1..5])?, number(&bytes[5..9])?))
}

pub fn run(source: &SourceConfig, sv: &Services, stop: &Arc<AtomicBool>, reporter: LoadReporter) -> Result<(), SourceError> {
    let id = source.source_id.as_str();
    let state = || SourceState { checkpoint: &sv.checkpoint, source_id: id };
    let db_name = source.database_name.as_str();
    let collections: Vec<String> = source.assigned_tables.iter().filter(|(d, _)| d == db_name).map(|(_, c)| c.clone()).collect();
    let tables: Vec<_> = collections.iter().map(|c| (db_name.to_string(), c.clone())).collect();
    let db = source.login.client().map_err(|e| source_error("connect", e))?.database(db_name);

    let routed = forget_lost(&sv.bridge, &state(), &tables)?;
    let gone_before = sv.bridge.times_gone(&source.source_id);
    let loading = source.loads && snapshot::is_pending(&sv.bridge, &state(), db_name, &collections)?;
    // Taken before the first document is read.
    let now = server_time(&db)?;
    enable_post_images(source, &db);
    let begin = || {
        let start = match state().position() {
            Some(saved) => Place::parse(&saved).ok_or_else(|| SourceError::Unreadable(format!("the saved position of source {id} is not a place in a change stream")))?,
            None if loading => now.clone(),
            // Nothing is copied, so what was written last is not a change that this source has to send.
            None if source.loads || may_start_at_end() => Place { time: (now.time.0, now.time.1 + 1), ..now.clone() },
            None => return Err(no_position_error(id, "MONGO_SNAPSHOT")),
        };
        state().save_position(&start.save());
        Ok((open(&db, &collections, &start)?, start))
    };
    let (stream, start) = begin().or_else(|e| state().give_up_position(e).and_then(|()| begin()))?;
    state().position_found();
    reporter.send_all(sv, &state(), &tables)?;

    let epoch = state().epoch();
    let shapes = Arc::new(SchemaBook::new(sv.registry.clone(), epoch));
    let book = Arc::new(TableBook::new(sv, id, &source.tenant_id, epoch).with_own_keys());
    let safe_pos = Arc::new(Mutex::new(start.before()));
    let planned = if loading { routed } else { Plan::default().planned };
    let watch = RouteWatch::new(tables.clone(), source.loads, planned);
    let pipeline = Pipeline::new(sv, id, &source.tenant_id, book, safe_pos.clone(), tables, watch);
    let load_failed = Arc::new(Mutex::new(None));
    if loading {
        snapshot_thread::spawn(snapshot::SnapshotCtx {
            src_id: id.to_string(),
            tenant_id: source.tenant_id.clone(),
            db: db_name.to_string(),
            login: source.login.clone(),
            collections,
            bridge: sv.bridge.clone(),
            redis_client: sv.redis_client.clone(),
            checkpoint: sv.checkpoint.clone(),
            metrics: sv.metrics.clone(),
            events_per_task: events_per_message(),
            pos: now.pos(),
            gone_before,
            safe_pos: Arc::new(move || *safe_pos.lock().unwrap()),
            book: Some(shapes.clone()),
            reporter,
            failed: load_failed.clone(),
            ended: Arc::default(),
            pace: source.pace,
        });
    }
    log::info!("source {id}: reading the change stream of {db_name}");
    let (events, queue) = sync_channel(QUEUE);
    std::thread::Builder::new()
        .name(format!("mongo-reader-{id}"))
        .spawn(move || read_ahead(stream, events))
        .map_err(|e| format!("spawn the reader: {e}"))?;
    let mut reader = Reader { source, sv, state: state(), db, shapes, pipeline, collections: HashMap::new(), place: start, settled: [0; 3], load_failed };
    let result = reader.run(queue, stop);
    // Also after an error: what was read before it still has to arrive.
    reader.pipeline.flush()?;
    result
}

/// The newest time of the server, as a place to read from.
fn server_time(db: &Database) -> Result<Place, SourceError> {
    let answer = db.run_command(doc! {"ping": 1}).run().map_err(|e| source_error("ask for the time of the server", e))?;
    let time = answer.get_timestamp("operationTime").map_err(|_| SourceError::Stop("the server has no operation time: change streams need a replica set".to_string()))?;
    Ok(Place { time: (time.time, time.increment), ..Place::default() })
}

fn open(db: &Database, collections: &[String], from: &Place) -> Result<ChangeStream<Event>, SourceError> {
    let mut watch = db.watch().full_document(FullDocumentType::WhenAvailable);
    if !collections.is_empty() {
        watch = watch.pipeline([doc! {"$match": {"$or": [
            {"ns.coll": {"$in": collections}},
            {"to.coll": {"$in": collections}},
            {"operationType": "invalidate"},
        ]}}]);
    }
    watch = match from.token.as_deref() {
        Some(token) => watch.start_after(decode_resume_token(token).ok_or_else(|| SourceError::Unreadable("the saved resume token is damaged".to_string()))?),
        None => watch.start_at_operation_time(Timestamp { time: from.time.0, increment: from.time.1 }),
    };
    Ok(watch.run().map_err(|e| source_error("open the change stream", e))?.with_type())
}

enum Item {
    Event(Box<Event>),
    /// Nothing new, and the server's place in its log
    Quiet(ResumeToken),
}

/// Fetches events while the ones before are being sent. Ends when nobody listens any more.
fn read_ahead(mut stream: ChangeStream<Event>, out: SyncSender<Result<Item, SourceError>>) {
    loop {
        let item = match stream.next_if_any() {
            Ok(Some(event)) => Ok(Item::Event(Box::new(event))),
            Ok(None) => match stream.resume_token() {
                Some(token) => Ok(Item::Quiet(token)),
                None => continue,
            },
            Err(e) => Err(source_error("read the change stream", e)),
        };
        let failed = item.is_err();
        if out.send(item).is_err() || failed {
            return;
        }
    }
}

struct Collection {
    def: Arc<TableDef>,
    known: KnownShapes,
}

struct Reader<'a> {
    source: &'a SourceConfig,
    sv: &'a Services,
    state: SourceState<'a>,
    db: Database,
    shapes: Arc<SchemaBook>,
    pipeline: Pipeline<'a>,
    collections: HashMap<String, Collection>,
    place: Place,
    /// the place up to which the last Quiet said that everything was read
    settled: Pos,
    load_failed: Arc<Mutex<Option<SourceError>>>,
}

impl Reader<'_> {
    /// Reads until `stop` is set, or until the source has to start again (both end with Ok).
    fn run(&mut self, queue: Receiver<Result<Item, SourceError>>, stop: &AtomicBool) -> Result<(), SourceError> {
        while !stop.load(Ordering::SeqCst) {
            if let Some(e) = self.load_failed.lock().unwrap().take() {
                return Err(e);
            }
            if self.pipeline.tick()? {
                log::info!("source {}: a connection needs a first load, starting again", self.source.source_id);
                return Ok(());
            }
            match queue.recv_timeout(Duration::from_millis(100)) {
                Ok(item) => match item? {
                    Item::Event(event) => {
                        if !self.event(*event)? {
                            return Ok(());
                        }
                    }
                    Item::Quiet(token) => self.quiet(&token)?,
                },
                Err(RecvTimeoutError::Timeout) => {}
                Err(RecvTimeoutError::Disconnected) => return Err(SourceError::Retry("the change stream reader ended".to_string())),
            }
        }
        Ok(())
    }

    /// Keeps the saved place young, so a quiet source is not left behind by the server's log.
    fn quiet(&mut self, token: &ResumeToken) -> Result<(), SourceError> {
        let encoded = encode_resume_token(token);
        if encoded.is_none() || (encoded == self.place.token && self.settled == self.place.pos()) {
            return Ok(());
        }
        self.place.token = encoded;
        // Nothing more to read, so every transaction up to here was read as a whole.
        if let Some(time) = time_in(token).filter(|t| *t > self.place.time) {
            (self.place.time, self.place.item) = (time, 0);
        }
        self.settled = self.place.pos();
        self.pipeline.boundary(self.place.save(), self.settled, self.place.time.0 as i64 * 1000)
    }

    fn is_copied(&self, collection: &str) -> bool {
        let assigned = &self.source.assigned_tables;
        if assigned.is_empty() { !collection.starts_with("system.") } else { assigned.contains(&(self.source.database_name.clone(), collection.to_string())) }
    }

    /// Returns false when the source has to start again.
    fn event(&mut self, event: Event) -> Result<bool, SourceError> {
        let time = event.cluster_time.ok_or_else(|| SourceError::Unreadable("a change stream event has no time".to_string()))?;
        let time = (time.time, time.increment);
        let token = encode_resume_token(&event.id).ok_or_else(|| SourceError::Unreadable("the resume token of an event cannot be saved".to_string()))?;
        self.place = Place { item: if time == self.place.time { self.place.item + 1 } else { 1 }, time, token: Some(token) };
        let (pos, ts) = (self.place.pos(), time.0 as i64 * 1000);
        let collection = event.ns.as_ref().and_then(|ns| ns.coll.clone()).unwrap_or_default();
        let mut go_on = true;
        match &event.operation_type {
            OperationType::Insert | OperationType::Update | OperationType::Replace if self.is_copied(&collection) => {
                self.document(&collection, &event, pos, ts)?;
            }
            OperationType::Delete if self.is_copied(&collection) => {
                let (key, raw) = key_of(&event)?;
                let def = self.def(&collection, &raw)?;
                self.pipeline.row(&def, Change { before: Some(&key), after: None }, pos, ts)?;
            }
            OperationType::Drop if self.is_copied(&collection) => self.emptied(&collection, pos, ts)?,
            OperationType::Rename => {
                if self.is_copied(&collection) {
                    self.emptied(&collection, pos, ts)?;
                }
                if let Some(target) = event.to.as_ref().and_then(|to| to.coll.clone()).filter(|c| self.is_copied(c)) {
                    replaced(&self.state, self.source.loads, &self.source.database_name, &target)?;
                    self.emptied(&target, pos, ts)?;
                    go_on = false;
                }
            }
            // The database was dropped. The stream has to be opened again after this event.
            OperationType::Invalidate => go_on = false,
            _ => {}
        }
        // More of this transaction may follow: what is complete lies before its time.
        self.pipeline.boundary(self.place.save(), self.place.before(), ts)?;
        Ok(go_on)
    }

    fn document(&mut self, collection: &str, event: &Event, pos: Pos, ts: i64) -> Result<(), SourceError> {
        let is_insert = event.operation_type == OperationType::Insert;
        let looked_up;
        let doc = match &event.full_document {
            Some(doc) => doc,
            None if is_insert => return Err(SourceError::Unreadable(format!("an insert into {collection} came without its document"))),
            None => {
                let id = event.document_key.as_ref().and_then(|k| k.get(MONGO_KEY)).cloned().unwrap_or(Bson::Null);
                // A secondary may not have this update yet.
                let documents = self.db.collection::<RawDocumentBuf>(collection);
                match documents.find_one(doc! {MONGO_KEY: id}).selection_criteria(ReadPreference::Primary.into()).read_concern(ReadConcern::majority()).run().map_err(|e| source_error("look up an updated document", e))? {
                    Some(doc) => {
                        looked_up = doc;
                        &looked_up
                    }
                    None => return Ok(()), // deleted since; that delete follows in the stream
                }
            }
        };
        let def = self.def(collection, doc)?;
        let row = row(doc)?;
        let key = Row::from_iter([(MONGO_KEY.to_string(), row.get(MONGO_KEY).cloned().unwrap_or_default())]);
        self.pipeline.row(&def, Change { before: (!is_insert).then_some(&key), after: Some(&row) }, pos, ts)?;
        Ok(())
    }

    /// The column list of a collection, with the fields of this document in it.
    fn def(&mut self, collection: &str, doc: &RawDocument) -> Result<Arc<TableDef>, SourceError> {
        let db = &self.source.database_name;
        let have = self.collections.get(collection);
        let mut new = NewShapes::default();
        new.observe(have.map(|c| &c.known), doc).map_err(SourceError::Unreadable)?;
        if let Some(c) = have.filter(|_| new.is_empty()) {
            return Ok(c.def.clone());
        }
        let routes = self.sv.bridge.routes(&self.source.source_id, db, collection)?;
        let mut known = self.collections.remove(collection).map(|c| c.known).unwrap_or_default();
        let columns: Vec<Column> = self.shapes.columns(&mut known, &new, db, collection, &routes)?;
        let def = Arc::new(TableDef { schema: db.clone(), table: collection.to_string(), columns, keys: vec![MONGO_KEY.to_string()] });
        self.collections.insert(collection.to_string(), Collection { def: def.clone(), known });
        Ok(def)
    }

    fn emptied(&mut self, collection: &str, pos: Pos, ts: i64) -> Result<(), SourceError> {
        log::warn!("source {}: {}.{} was dropped, renamed or replaced", self.source.source_id, self.source.database_name, collection);
        let (db, none) = (&self.source.database_name, NewShapes::default());
        let routes = self.sv.bridge.routes(&self.source.source_id, db, collection)?;
        let columns = self.shapes.columns(&mut KnownShapes::default(), &none, db, collection, &routes)?;
        if !columns.iter().any(|c| c.name == MONGO_KEY) {
            return Ok(()); // nothing of it was ever sent
        }
        let def = TableDef { schema: db.clone(), table: collection.to_string(), columns, keys: vec![MONGO_KEY.to_string()] };
        self.pipeline.truncate(&Arc::new(def), pos, ts)
    }
}

/// A collection was replaced by renaming another one to its name, as `$out` does. Its new
/// documents are not in the log, so it has to be loaded again.
pub fn replaced(state: &SourceState, loads: bool, db: &str, collection: &str) -> Result<(), SourceError> {
    if !loads {
        return Err(SourceError::Stop(format!(
            "{db}.{collection} was replaced by renaming another collection, and its new documents are not in the log. Name mongodb in CAPTURE_FIRST_LOAD of the control plane (or set MONGO_SNAPSHOT=1 here) to load it again"
        )));
    }
    if snapshot_thread::is_running(state.source_id) {
        // It would mark the collection as loaded although it read the old documents.
        return Err(SourceError::Retry(format!("{db}.{collection} was replaced during a first load; waiting for that load to end")));
    }
    state.forget_table_loads(db, collection);
    Ok(())
}

fn row(doc: &RawDocument) -> Result<Row, SourceError> {
    let doc = Document::try_from(doc).map_err(|e| SourceError::Unreadable(format!("a document cannot be read: {e}")))?;
    Ok(document_to_json(&doc))
}

/// The `_id` of a changed document. A sharded collection adds its shard key, which is left out.
fn key_of(event: &Event) -> Result<(Row, RawDocumentBuf), SourceError> {
    let id = event.document_key.as_ref().and_then(|k| k.get(MONGO_KEY)).ok_or_else(|| SourceError::Unreadable("a delete names no _id".to_string()))?;
    let raw = RawDocumentBuf::try_from(&doc! {MONGO_KEY: id.clone()}).map_err(|e| SourceError::Unreadable(format!("an _id cannot be read: {e}")))?;
    Ok((row(&raw)?, raw))
}

fn source_error(what: &str, e: Error) -> SourceError {
    let text = format!("{what}: {e}");
    match *e.kind {
        // 13 not allowed, 18 login, 40573 not a replica set
        ErrorKind::Command(ref c) if [13, 18, 40573].contains(&c.code) => SourceError::Stop(text),
        // An event over 16 MB
        ErrorKind::Command(ref c) if c.code == 10334 => SourceError::Unreadable(text),
        // The place to continue from is gone from the oplog.
        ErrorKind::Command(ref c) if [260, 280, 286].contains(&c.code) => {
            SourceError::Unreadable(format!("{text}. Changes are lost; start over with CDC_RELOAD_SOURCES"))
        }
        ErrorKind::Authentication { .. } => SourceError::Stop(text),
        ErrorKind::BsonDeserialization(_) => SourceError::Unreadable(text),
        _ => SourceError::Retry(text),
    }
}
