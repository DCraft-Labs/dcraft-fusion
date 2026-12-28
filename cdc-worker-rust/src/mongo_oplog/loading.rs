// What a MongoDB first load is doing for whom, and the reports about it.
use super::ranges::RangeSpec;
use super::snapshot::SnapshotCtx;
use crate::load_progress::{LoadStatus, TableProgress};
use crate::position::{KeyRange, LoadPoint};
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::Arc;

pub(super) struct Progress {
    pub(super) docs: AtomicU64,
    pub(super) ranges_done: AtomicUsize,
    pub(super) finished: AtomicBool,
}

pub(super) struct Work {
    pub(super) coll: String,
    pub(super) connections: Arc<Vec<String>>,
    pub(super) spec: RangeSpec,
    /// documents of this collection sent so far, over all its ranges
    pub(super) sent: Arc<AtomicU64>,
}

/// A collection being loaded, for the progress reports.
pub(super) struct Loading {
    pub(super) coll: String,
    pub(super) connections: Arc<Vec<String>>,
    pub(super) estimated: u64,
    pub(super) sent: Arc<AtomicU64>,
}

impl Loading {
    /// The same without the connections that were paused meanwhile. None when nobody is left.
    pub(super) fn kept(&self, ctx: &SnapshotCtx) -> Option<Loading> {
        let connections: Vec<_> = self.connections.iter().filter(|c| !ctx.lost(c, &self.coll)).cloned().collect();
        let of = |connections| Loading { coll: self.coll.clone(), connections: Arc::new(connections), estimated: self.estimated, sent: self.sent.clone() };
        (!connections.is_empty()).then(|| of(connections))
    }
}

pub(super) fn report_of(db: &str, loading: &[Loading], status: LoadStatus) -> Vec<TableProgress> {
    let of = |l: &Loading, connection: &String| TableProgress {
        connection_id: connection.clone(),
        schema_name: db.to_string(),
        table_name: l.coll.clone(),
        status,
        rows: Some(l.sent.load(Ordering::Relaxed)),
        rows_estimated: Some(l.estimated),
    };
    loading.iter().flat_map(|l| l.connections.iter().map(move |c| of(l, c))).collect()
}

impl SnapshotCtx {
    /// Whether the connection was paused since this load began, also when it is back. It missed
    /// changes to documents that were already sent, so only a new load can complete its copy.
    pub(super) fn lost(&self, connection: &str, coll: &str) -> bool {
        self.book.is_some() && self.bridge.lost_since(&self.gone_before, &self.src_id, connection, &format!("{}.{coll}", self.db))
    }

    pub(super) fn lost_of(&self, w: &Work) -> usize {
        w.connections.iter().filter(|c| self.lost(c, &w.coll)).count()
    }

    /// Records that the copy has begun, and tells whether it may hold rows that the source no longer has.
    /// Without the record, nobody would know that about a copy which is paused halfway.
    pub(super) fn begins(&self, connection: &str, coll: &str, keys: &KeyRange) -> bool {
        let state = self.state();
        let reload = keys.is_everything() && state.is_loaded_again(connection, &self.db, coll);
        if let Some(book) = &self.book {
            let ts = self.pos[0] as i64 * 1000;
            let point = LoadPoint { pos: self.pos, epoch: book.epoch(), ts, after: None, rows: 0, sent: false, reload, keys: keys.clone() };
            state.save_load(connection, &self.db, coll, &point);
            if self.lost(connection, coll) {
                state.forget_load(connection, &format!("{}.{coll}", self.db));
            }
        }
        reload
    }
}
