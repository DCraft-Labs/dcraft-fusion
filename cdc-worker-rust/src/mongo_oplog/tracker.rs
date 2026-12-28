// Checkpoint watermark tracking for the oplog reader.
//
// The checkpoint may only ever point at or before the oldest oplog entry that
// is still "in flight" in ANY partition (including the reader's partial
// buffers), so a crash can replay events but never skip them.
//
// Two durability boundaries (CDC_E2E_CHECKPOINT):
//  * legacy (off): an entry stops being in flight once Redis accepted its task.
//  * end-to-end (on): it stops being in flight only once the CONSUMER has acked
//    the task (after the destination commit). Redis is then a pure buffer: a
//    Redis restart or eviction loses nothing, the worker rewinds to the
//    watermark and re-sends. Mongo's oplog is the source of truth.
use super::entry::position_before;
use crate::message::Pos;
use std::collections::{HashMap, VecDeque};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Mutex;

/// Redis stream id "ms-seq".
pub(crate) type StreamId = (u64, u64);

pub(crate) fn parse_stream_id(s: &str) -> Option<StreamId> {
    let (a, b) = s.split_once('-')?;
    Some((a.parse().ok()?, b.parse().ok()?))
}

/// The id immediately before `id` (inclusive upper bound of "everything older").
pub(crate) fn pred(id: StreamId) -> StreamId {
    if id.1 > 0 {
        (id.0, id.1 - 1)
    } else if id.0 > 0 {
        (id.0 - 1, u64::MAX)
    } else {
        (0, 0)
    }
}

struct Slot {
    first_ts: u64,
    /// set when the chunk's tasks are in Redis: (stream key, id of the last task written to it)
    tails: Option<Vec<(String, StreamId)>>,
}

/// A transaction too large for one oplog entry. Its entries have their own times.
struct Split {
    txn: Vec<u8>,
    first: u64,
    /// u64::MAX while its last entry has not been read
    last: u64,
}

pub(crate) struct Tracker {
    split: Mutex<Vec<Split>>,
    inflight: Mutex<Vec<VecDeque<Slot>>>, // per partition, FIFO
    pub(crate) last_read: AtomicU64,
    e2e: bool,
}

impl Tracker {
    pub(crate) fn new(parts: usize, e2e: bool) -> Self {
        Self { split: Mutex::new(Vec::new()), inflight: Mutex::new((0..parts).map(|_| VecDeque::new()).collect()), last_read: AtomicU64::new(0), e2e }
    }
    /// An entry of a transaction was read; `more` entries of it follow. Call before its operations are handed on.
    pub(crate) fn transaction_entry(&self, txn: Vec<u8>, ts: u64, more: bool) {
        let mut split = self.split.lock().unwrap();
        match split.iter_mut().find(|s| s.txn == txn && s.last == u64::MAX) {
            Some(open) if !more => open.last = ts,
            None if more => split.push(Split { txn, first: ts, last: u64::MAX }),
            _ => {}
        }
    }
    /// `reached`, moved back so that no split transaction lies on both sides of it.
    fn between_transactions(split: &[Split], mut reached: u64) -> u64 {
        while let Some(s) = split.iter().find(|s| s.first < reached && reached <= s.last) {
            reached = s.first;
        }
        reached
    }
    pub(crate) fn register(&self, part: usize, first_ts: u64) {
        self.inflight.lock().unwrap()[part].push_back(Slot { first_ts, tails: None });
    }
    /// The partition's oldest unfinished chunk was handed to Redis (`tails` = where it landed).
    pub(crate) fn complete(&self, part: usize, tails: Vec<(String, StreamId)>) {
        let mut g = self.inflight.lock().unwrap();
        let q = &mut g[part];
        if !self.e2e {
            q.pop_front();
            return;
        }
        if let Some(slot) = q.iter_mut().find(|s| s.tails.is_none()) {
            slot.tails = Some(tails);
        }
        while matches!(q.front(), Some(Slot { tails: Some(t), .. }) if t.is_empty()) {
            q.pop_front(); // produced no tasks (nothing to wait for)
        }
    }
    /// End-to-end mode: `acked[stream]` = highest id such that every task up to it was acked by the consumer.
    pub(crate) fn advance(&self, acked: &HashMap<String, StreamId>) {
        let mut g = self.inflight.lock().unwrap();
        for q in g.iter_mut() {
            while let Some(Slot { tails: Some(t), .. }) = q.front() {
                if t.iter().all(|(k, id)| acked.get(k).map(|a| id <= a).unwrap_or(false)) {
                    q.pop_front();
                } else {
                    break;
                }
            }
        }
    }
    /// For every stream: the smallest task id still waiting for a consumer ack (> acked). The poller
    /// verifies these still EXIST in Redis; a missing one means Redis lost it (restart/eviction).
    pub(crate) fn unacked_probes(&self, acked: &HashMap<String, StreamId>) -> Vec<(String, StreamId)> {
        let g = self.inflight.lock().unwrap();
        let mut min: HashMap<&str, StreamId> = HashMap::new();
        for q in g.iter() {
            for slot in q.iter() {
                if let Some(tails) = &slot.tails {
                    for (k, id) in tails {
                        let done = acked.get(k).map(|a| id <= a).unwrap_or(false);
                        if !done {
                            let e = min.entry(k.as_str()).or_insert(*id);
                            if *id < *e {
                                *e = *id;
                            }
                        }
                    }
                }
            }
        }
        min.into_iter().map(|(k, v)| (k.to_string(), v)).collect()
    }
    /// Chunks of this partition not yet handed to Redis (incl. the reader's open buffer): "is the worker idle?"
    pub(crate) fn unfinished(&self, part: usize) -> usize {
        self.inflight.lock().unwrap()[part].iter().filter(|s| s.tails.is_none()).count()
    }
    /// Every event up to this position is in Redis. Unlike `watermark` it does not wait for the
    /// consumer: it tells the consumer what was sent before the message that carries it.
    pub(crate) fn safe_pos(&self) -> Pos {
        // read `last_read` BEFORE the lock, for the same reason as in `watermark`
        let last = self.last_read.load(Ordering::SeqCst);
        let g = self.inflight.lock().unwrap();
        let oldest = g.iter().filter_map(|q| q.iter().find(|s| s.tails.is_none()).map(|s| s.first_ts)).min();
        // The entry at this timestamp may be a transaction of which only a part was read.
        position_before(Self::between_transactions(&self.split.lock().unwrap(), oldest.map_or(last, |t| t.min(last))))
    }
    /// Safe resume point: every entry with ts < watermark is durably handed off (per the active boundary).
    pub(crate) fn watermark(&self) -> u64 {
        // read `last_read` BEFORE the lock: entries read later have a larger ts.
        let last = self.last_read.load(Ordering::SeqCst);
        let g = self.inflight.lock().unwrap();
        let reached = g.iter().filter_map(|q| q.front().map(|s| s.first_ts)).min().unwrap_or(last);
        let mut split = self.split.lock().unwrap();
        // Behind the watermark, which only moves on: never needed again.
        split.retain(|s| s.last >= reached);
        Self::between_transactions(&split, reached)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_transaction_of_several_entries_is_never_cut() {
        let tracker = Tracker::new(2, false);
        let txn = || b"t".to_vec();
        let read = |part, ts, more| {
            tracker.transaction_entry(txn(), ts, more);
            tracker.register(part, ts);
            tracker.last_read.store(ts, Ordering::SeqCst);
        };
        read(0, 10, true);
        tracker.complete(0, Vec::new());
        read(1, 11, true);
        assert_eq!((tracker.safe_pos(), tracker.watermark()), (position_before(10), 10));
        read(0, 12, false);
        tracker.complete(0, Vec::new());
        // the entry at 11 is not in Redis yet
        assert_eq!((tracker.safe_pos(), tracker.watermark()), (position_before(10), 10));
        tracker.complete(1, Vec::new());
        tracker.last_read.store(20, Ordering::SeqCst);
        assert_eq!((tracker.safe_pos(), tracker.watermark()), (position_before(20), 20));
    }

    #[test]
    fn legacy_watermark_never_passes_an_unflushed_entry() {
        let t = Tracker::new(3, false);
        t.last_read.store(100, Ordering::SeqCst);
        assert_eq!(t.watermark(), 100); // nothing in flight: everything read is flushed
        t.register(0, 10);
        t.register(1, 20);
        t.last_read.store(500, Ordering::SeqCst);
        assert_eq!(t.watermark(), 10); // oldest in-flight chunk wins, not last_read
        t.register(0, 30);
        t.complete(0, vec![]); // partition 0's OLDEST chunk (10) done; 30 still in flight
        assert_eq!(t.watermark(), 20);
        t.complete(1, vec![]);
        assert_eq!(t.watermark(), 30);
        t.complete(0, vec![]);
        assert_eq!(t.watermark(), 500);
    }

    #[test]
    fn e2e_watermark_waits_for_the_consumer_ack() {
        let t = Tracker::new(2, true);
        t.last_read.store(900, Ordering::SeqCst);
        t.register(0, 10);
        t.register(0, 30);
        t.register(1, 20);
        t.complete(0, vec![("s".into(), (5, 0))]);
        t.complete(0, vec![("s".into(), (7, 0))]);
        t.complete(1, vec![("s".into(), (6, 0)), ("other".into(), (1, 1))]);
        // everything is in Redis but nothing acked yet: the watermark must not move
        assert_eq!(t.watermark(), 10);
        let mut acked = HashMap::new();
        acked.insert("s".to_string(), (5, 5));
        t.advance(&acked); // chunk (10, task 5-0) acked; 30 and 20 not
        assert_eq!(t.watermark(), 20);
        acked.insert("s".to_string(), (9, 0));
        t.advance(&acked); // partition 1's chunk also needs stream "other" acked
        assert_eq!(t.watermark(), 20);
        acked.insert("other".to_string(), (1, 1));
        t.advance(&acked);
        assert_eq!(t.watermark(), 900);
    }

    #[test]
    fn e2e_chunk_with_no_tasks_does_not_block() {
        let t = Tracker::new(1, true);
        t.last_read.store(50, Ordering::SeqCst);
        t.register(0, 10);
        t.complete(0, vec![]);
        assert_eq!(t.watermark(), 50);
    }

    #[test]
    fn unfinished_counts_only_chunks_not_yet_in_redis() {
        let t = Tracker::new(1, true);
        t.register(0, 1);
        t.register(0, 2);
        assert_eq!(t.unfinished(0), 2);
        t.complete(0, vec![("s".into(), (1, 0))]);
        assert_eq!(t.unfinished(0), 1);
    }

    #[test]
    fn stream_id_helpers() {
        assert_eq!(parse_stream_id("1700000000000-3"), Some((1_700_000_000_000, 3)));
        assert_eq!(parse_stream_id("garbage"), None);
        assert_eq!(pred((5, 3)), (5, 2));
        assert_eq!(pred((5, 0)), (4, u64::MAX));
        assert_eq!(pred((0, 0)), (0, 0));
    }
}
