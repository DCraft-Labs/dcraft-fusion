// Tails the oplog and hands its entries to the workers.
use super::entry::{encode_checkpoint, pack, parse_entry, unpack, Chunk, Entry, Msg, Parsed, Wanted, OP_DROPPED, OP_REPLACED, transaction_of};
use super::tracker::Tracker;
use super::{prof, OplogTuning};
use crate::message::format2;
use crate::mongo_connector::SourceConfig;
use crate::position::SourceError;
use mongodb::bson::{doc, Document, RawDocumentBuf};
use mongodb::options::CursorType;
use mongodb::sync::Client;
use std::collections::HashSet;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{sync_channel, SyncSender};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

pub(super) fn edge_oplog_ts(client: &Client, natural: i32) -> Result<u64, String> {
    let oplog = client.database("local").collection::<Document>("oplog.rs");
    let mut cur = oplog.find(doc! {}).sort(doc! {"$natural": natural}).limit(1).run().map_err(|e| e.to_string())?;
    match cur.next() {
        Some(Ok(d)) => d.get_timestamp("ts").map(pack).map_err(|e| e.to_string()),
        Some(Err(e)) => Err(e.to_string()),
        None => Err("local.oplog.rs is empty (not a replica set member?)".into()),
    }
}

/// An oplog scan from a timestamp older than the oldest retained entry silently starts at
/// the oldest entry (a hole in the data). A change stream fails loudly (history lost); so must we.
pub(super) fn ensure_resume_point_retained(client: &Client, resume: u64, source_id: &str) -> Result<(), SourceError> {
    let oldest = edge_oplog_ts(client, 1)?;
    if resume < oldest {
        return Err(SourceError::Unreadable(format!(
            "source {}: oplog history lost: resume point {} is older than the oldest retained oplog entry {} -- events in between are gone; a full re-sync (initial load) is required. Refusing to continue silently",
            source_id, encode_checkpoint(resume), encode_checkpoint(oldest)
        )));
    }
    Ok(())
}

#[allow(clippy::too_many_arguments)]
pub(super) fn reader_loop(
    source: &SourceConfig,
    client: &Client,
    start: u64,
    txs: &[SyncSender<Chunk>],
    tracker: &Arc<Tracker>,
    tuning: &OplogTuning,
    stop: &Arc<AtomicBool>,
    rewind: &Arc<AtomicBool>,
    failed: &Arc<Mutex<Option<SourceError>>>,
    // called with a dropped or replaced collection, after everything before it is in Redis
    emptied: &dyn Fn(u64, &Parsed) -> Result<(), SourceError>,
    // collections whose documents must reach Redis in the order of the log, not only each for itself
    in_log_order: &dyn Fn(&str) -> bool,
) -> Result<(), SourceError> {
    let db_prefix = format!("{}.", source.database_name);
    let assigned: Option<HashSet<String>> = if source.assigned_tables.is_empty() {
        None
    } else {
        Some(source.assigned_tables.iter().filter(|(d, _)| d == &source.database_name).map(|(_, c)| c.clone()).collect())
    };
    let ns_filter: Document = match &assigned {
        Some(set) => doc! {"$in": set.iter().map(|c| format!("{}{}", db_prefix, c)).collect::<Vec<_>>()},
        None => doc! {"$regex": format!("^{}", db_prefix.replace('.', "\\."))},
    };
    let oplog = client.database("local").collection::<RawDocumentBuf>("oplog.rs");
    let n = txs.len();
    let mut bufs: Vec<Vec<Entry>> = (0..n).map(|_| Vec::with_capacity(tuning.chunk)).collect();
    let mut buf_since: Vec<Instant> = (0..n).map(|_| Instant::now()).collect();
    let mut last_read = start;

    macro_rules! dispatch {
        ($p:expr) => {{
            let entries = std::mem::replace(&mut bufs[$p], Vec::with_capacity(tuning.chunk));
            if !entries.is_empty() {
                let t_blk = Instant::now();
                if txs[$p].send(Chunk { entries }).is_err() {
                    let reason = failed.lock().unwrap().take();
                    return Err(reason.unwrap_or_else(|| SourceError::Retry("oplog worker stopped".to_string())));
                }
                if prof::on() {
                    prof::add(&prof::ROUTER_BLOCK_NS, t_blk);
                }
            }
        }};
    }

    // Adaptive partial flush (Nagle-like): a partially filled chunk is sent early only if its worker
    // has nothing else queued (-> low latency when quiet) or it has waited MAX_HOLD; while the worker
    // is busy the buffer keeps filling toward a full chunk, which makes the batched lookup and the
    // Redis round trip cheaper per event exactly when load is high.
    const MAX_HOLD: Duration = Duration::from_millis(200);
    macro_rules! flush_ready {
        () => {{
            for p in 0..n {
                if !bufs[p].is_empty() {
                    let worker_idle = tracker.unfinished(p) <= 1; // only this open buffer has not reached Redis
                    if worker_idle || buf_since[p].elapsed() >= MAX_HOLD {
                        dispatch!(p);
                    }
                }
            }
        }};
    }

    'reopen: loop {
        if stop.load(Ordering::Relaxed) {
            break;
        }
        ensure_resume_point_retained(client, last_read, &source.source_id)?;
        let mut kinds = vec![
            doc! {"op": {"$in": ["i", "u", "d"]}, "ns": ns_filter.clone()},
            doc! {"op": "c", "o.applyOps": {"$exists": true}},
        ];
        if format2() {
            // The server writes a no-op every few seconds, which moves the position of an idle source.
            kinds.push(doc! {"op": "n"});
            kinds.push(doc! {"op": "c", "$or": [{"o.drop": {"$exists": true}}, {"o.renameCollection": {"$exists": true}}]});
        }
        let filter = doc! {"ts": {"$gte": unpack(last_read)}, "$or": kinds};
        // The sync driver's tailable cursor blocks in advance() until data arrives (it never
        // returns "idle"), so it runs in its own thread, parsing each entry IN PLACE (no copy of
        // the oplog entry; only inserts keep their document bytes). This thread consumes with a
        // short timeout, which guarantees partially filled chunks flush on time however quiet
        // the oplog is.
        let mut cur = oplog
            .find(filter)
            .cursor_type(CursorType::TailableAwait)
            .batch_size(5000)
            .max_await_time(Duration::from_millis(250))
            .run()
            .map_err(|e| format!("open oplog cursor: {e}"))?;
        log::info!("source {}: oplog cursor opened at ts {}", source.source_id, encode_checkpoint(last_read));
        let (mtx, mrx) = sync_channel::<Msg>(32_768);
        {
            let mut wanted = Wanted::new(db_prefix.clone(), assigned.clone());
            let tracker = tracker.clone();
            std::thread::Builder::new()
                .name(format!("oplog-cursor-{}", source.source_id))
                .spawn(move || {
                    let mut parsed: Vec<Parsed> = Vec::new();
                    loop {
                        let t_adv = Instant::now();
                        let adv = cur.advance();
                        if prof::on() {
                            prof::add(&prof::ADVANCE_NS, t_adv);
                        }
                        match adv {
                            Ok(true) => {
                                let t_parse = Instant::now();
                                let d = cur.current();
                                let ts = d.get_timestamp("ts").map(pack).unwrap_or(0);
                                parsed.clear();
                                if let Some((txn, more)) = transaction_of(d) {
                                    tracker.transaction_entry(txn, ts, more);
                                }
                                if let Err(e) = parse_entry(d, &mut wanted, &mut parsed) {
                                    if format2() {
                                        let _ = mtx.send(Msg::Unreadable(format!("oplog entry {}: {e}", encode_checkpoint(ts))));
                                        return;
                                    }
                                    log::error!("oplog entry {} skipped: {}", encode_checkpoint(ts), e);
                                }
                                if prof::on() {
                                    prof::add(&prof::PARSE_NS, t_parse);
                                }
                                let t_send = Instant::now();
                                if parsed.is_empty() {
                                    if mtx.send(Msg::Progress(ts)).is_err() {
                                        return;
                                    }
                                } else {
                                    for p in parsed.drain(..) {
                                        if mtx.send(Msg::Item(ts, p)).is_err() {
                                            return; // router moved on (reopen/stop): let this cursor go
                                        }
                                    }
                                }
                                if prof::on() {
                                    prof::add(&prof::CHAN_BLOCK_NS, t_send);
                                }
                            }
                            Ok(false) => {
                                let _ = mtx.send(Msg::Closed);
                                return;
                            }
                            Err(e) => {
                                let _ = mtx.send(Msg::Err(e.to_string()));
                                return;
                            }
                        }
                    }
                })
                .map_err(|e| format!("spawn cursor thread: {e}"))?;
        }

        let mut logged_first = false;
        let mut last_partial_flush = Instant::now();
        let mut since_check = 0u32;
        loop {
            if stop.load(Ordering::Relaxed) {
                break 'reopen;
            }
            if rewind.load(Ordering::SeqCst) {
                return Err(SourceError::Retry("redis lost unacked tasks: rewinding to the last acked position".to_string()));
            }
            if let Some(e) = failed.lock().unwrap().take() {
                return Err(e);
            }
            match mrx.recv_timeout(Duration::from_millis(10)) {
                Ok(Msg::Item(ts, p)) if p.op >= OP_DROPPED => {
                    for q in 0..n {
                        dispatch!(q);
                    }
                    while (0..n).any(|q| tracker.unfinished(q) > 0) {
                        if stop.load(Ordering::Relaxed) || failed.lock().unwrap().is_some() {
                            continue 'reopen; // ends there, and reads this entry again next time
                        }
                        std::thread::sleep(Duration::from_millis(5));
                    }
                    emptied(ts, &p)?;
                    // A rename gives two items, "from" dropped and "to" replaced. Only after the second
                    // may the position pass the entry; before that a restart must read it again.
                    let replaced = p.op == OP_REPLACED;
                    last_read = if replaced { ts + 1 } else { ts };
                    tracker.last_read.store(last_read, Ordering::SeqCst);
                    if replaced {
                        return Ok(()); // starts again, with a first load of the collection
                    }
                }
                Ok(Msg::Item(ts, p)) => {
                    if !logged_first {
                        logged_first = true;
                        log::info!("source {}: oplog cursor delivering entries again", source.source_id);
                    }
                    let spread = if in_log_order(&p.coll) { p.coll.bytes().map(u64::from).sum() } else { p.id.partition_hash() };
                    let part = (spread % n as u64) as usize;
                    if bufs[part].is_empty() {
                        tracker.register(part, ts);
                        buf_since[part] = Instant::now();
                    }
                    bufs[part].push(Entry { ts, p });
                    if bufs[part].len() >= tuning.chunk {
                        dispatch!(part);
                    }
                    if ts > last_read {
                        last_read = ts;
                        tracker.last_read.store(ts, Ordering::SeqCst);
                    }
                    since_check += 1;
                    if since_check >= 64 {
                        since_check = 0;
                        // under sustained load: send partial chunks only to idle workers (see flush_ready)
                        if last_partial_flush.elapsed() >= Duration::from_millis(5) {
                            flush_ready!();
                            last_partial_flush = Instant::now();
                        }
                    }
                }
                Ok(Msg::Progress(ts)) => {
                    if ts > last_read {
                        last_read = ts;
                        tracker.last_read.store(ts, Ordering::SeqCst);
                    }
                }
                Ok(Msg::Unreadable(e)) => return Err(SourceError::Unreadable(e)),
                Ok(Msg::Err(e)) => {
                    log::warn!("source {}: oplog cursor error, reopening from ts {}: {}", source.source_id, encode_checkpoint(last_read), e);
                    for p in 0..n {
                        dispatch!(p);
                    }
                    std::thread::sleep(Duration::from_millis(500));
                    continue 'reopen;
                }
                Ok(Msg::Closed) | Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => {
                    log::warn!("source {}: oplog cursor closed, reopening from ts {}", source.source_id, encode_checkpoint(last_read));
                    for p in 0..n {
                        dispatch!(p);
                    }
                    std::thread::sleep(Duration::from_millis(500));
                    continue 'reopen;
                }
                Err(std::sync::mpsc::RecvTimeoutError::Timeout) => {
                    // idle (or between bursts): flush whatever is buffered
                    for p in 0..n {
                        dispatch!(p);
                    }
                    last_partial_flush = Instant::now();
                }
            }
        }
    }
    for p in 0..n {
        let entries = std::mem::take(&mut bufs[p]);
        if !entries.is_empty() {
            let _ = txs[p].send(Chunk { entries });
        }
    }
    Ok(())
}
