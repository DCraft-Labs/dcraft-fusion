// The first load of relational tables: copies the rows that exist already, while the source's
// change log is being read next to it. Format 2 only.
//
// Every loaded row carries the position that was recorded before reading began, so a change
// from the log always wins over a loaded row of the same key. Progress is saved per connection
// and table; a restart goes on after the last page Redis stored.
use crate::bridge::{wait_for_length, StagedTask, TimesGone, TransformBridge};
use crate::columns::ChosenRow;
use crate::load_progress::{LoadReporter, LoadStatus, TableProgress};
use crate::message::{write_event, Control, EventParts, Pos, Rendered, Stamp, WriteJson};
use crate::pace::Pace;
use crate::pipeline::{events_per_message, KeyOf, Row, RowJson, TableBook, Target};
use crate::position::{KeyRange, LoadPoint, LoadState, SourceError, SourceState};
use crate::schema::TableDef;
use crate::sources::{Services, SourceAssignment};
use std::collections::{BTreeSet, HashSet};
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::thread::JoinHandle;
use std::time::{Duration, Instant};

const MAX_MESSAGE_BYTES: usize = 4 << 20;
const PROGRESS_EVERY: Duration = Duration::from_secs(5);

/// Rows of one read, in reading order, and where to continue after them.
pub struct Page<'a> {
    pub def: &'a Arc<TableDef>,
    pub rows: Vec<Row>,
    /// None when the table cannot be continued halfway, because it has no key to sort by
    pub after: Option<String>,
}

type OnPage<'a> = &'a mut dyn FnMut(Page) -> Result<(), SourceError>;

/// One connection to the source that reads tables.
pub trait TableReader {
    /// Reads every row with its key in `keys` after `after` and hands them over page by page. Returns when the table
    /// has no more rows; a failed read is an error, never the end of the table.
    fn read(&mut self, schema: &str, table: &str, keys: &KeyRange, after: Option<&str>, on_page: OnPage) -> Result<(), SourceError>;
}

/// Opens a reader for each table. The flag is set when the load has to end.
pub type OpenReader = Box<dyn Fn(&Arc<AtomicBool>) -> Result<Box<dyn TableReader>, SourceError> + Send + Sync>;

/// One table for the connections that have reached the same point in it.
struct Job {
    schema: String,
    table: String,
    connections: Vec<String>,
    point: LoadPoint,
    /// rows sent so far, with those of earlier runs
    rows: AtomicU64,
}

#[derive(Default)]
pub struct Plan {
    jobs: Vec<Job>,
    gone_before: TimesGone,
    /// (connection, "schema.table") this run loads
    pub planned: HashSet<(String, String)>,
}

impl Plan {
    pub fn is_empty(&self) -> bool {
        self.jobs.is_empty()
    }
}

/// Lists what is still to be loaded. Tables that were not begun yet get `now` as their position:
/// the position the change log is read from, so no change after it can be missed.
pub fn plan(bridge: &TransformBridge, state: &SourceState, tables: &[(String, String)], epoch: u64, now: Pos) -> Result<Plan, String> {
    let mut plan = Plan { gone_before: bridge.times_gone(state.source_id), ..Plan::default() };
    for (schema, table) in tables {
        for (_, connection) in bridge.route_streams(state.source_id, schema, table)? {
            let point = match state.load(&connection, schema, table) {
                LoadState::Done => continue,
                LoadState::Begun(p) if p.epoch == epoch => p,
                begun => {
                    let keys = state.keys_to_load(&connection, schema, table);
                    let again = matches!(begun, LoadState::Begun(_)) || state.is_loaded_again(&connection, schema, table);
                    let reload = again && keys.is_everything();
                    let p = LoadPoint { pos: now, epoch, ts: crate::envelope::now_ms(), after: None, rows: 0, sent: false, reload, keys };
                    state.save_load(&connection, schema, table, &p);
                    p
                }
            };
            plan.planned.insert((connection.clone(), format!("{schema}.{table}")));
            let same = |j: &&mut Job| &j.schema == schema && &j.table == table && j.point == point;
            match plan.jobs.iter_mut().find(same) {
                Some(job) => job.connections.push(connection),
                None => {
                    let rows = AtomicU64::new(point.rows);
                    plan.jobs.push(Job { schema: schema.clone(), table: table.clone(), connections: vec![connection], point, rows });
                }
            }
        }
    }
    Ok(plan)
}

pub struct LoadSettings {
    pub threads: usize,
    /// a connection's stream may hold this many messages before the load waits
    pub max_stream_tasks: u64,
    /// how long to wait after the position was recorded before the first row is read
    pub settle: Duration,
}

impl LoadSettings {
    /// Reads `<prefix>_THREADS` and `<prefix>_MAX_STREAM_TASKS`.
    pub fn from_env(prefix: &str) -> Self {
        let env = |k: &str| std::env::var(format!("{prefix}_{k}")).ok().and_then(|v| v.parse::<u64>().ok());
        Self {
            threads: env("THREADS").unwrap_or(3).clamp(1, 32) as usize,
            max_stream_tasks: env("MAX_STREAM_TASKS").unwrap_or(2_000).max(1),
            settle: Duration::from_secs(10),
        }
    }
}

/// A load that runs in the background. It ends when this is dropped.
pub struct FirstLoad {
    stop: Arc<AtomicBool>,
    failed: Arc<Mutex<Option<SourceError>>>,
    thread: Option<JoinHandle<()>>,
}

impl FirstLoad {
    /// Ask regularly: a load that cannot go on has to end the source.
    pub fn check(&self) -> Result<(), SourceError> {
        self.failed.lock().unwrap().take().map_or(Ok(()), Err)
    }
}

impl Drop for FirstLoad {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::SeqCst);
        if let Some(t) = self.thread.take() {
            let _ = t.join();
        }
    }
}

struct Loader {
    sv: Services,
    source_id: String,
    tenant_id: String,
    reporter: LoadReporter,
    book: Arc<TableBook>,
    /// kept current by the pipeline of the same source
    safe_pos: Arc<Mutex<Pos>>,
    settings: LoadSettings,
    pace: Pace,
    open: OpenReader,
    jobs: Vec<Job>,
    gone_before: TimesGone,
    stop: Arc<AtomicBool>,
    failed: Arc<Mutex<Option<SourceError>>>,
    rows: AtomicU64,
    /// a connection stopped copying a table while it was loaded
    route_lost: AtomicBool,
}

#[allow(clippy::too_many_arguments)]
pub fn start(
    sv: &Services,
    source: &SourceAssignment,
    book: Arc<TableBook>,
    safe_pos: Arc<Mutex<Pos>>,
    settings: LoadSettings,
    plan: Plan,
    open: OpenReader,
) -> Result<FirstLoad, SourceError> {
    let stop = Arc::new(AtomicBool::new(false));
    let failed = Arc::new(Mutex::new(None));
    let loader = Loader {
        sv: sv.clone(),
        source_id: source.source_id.clone(),
        tenant_id: source.tenant_id.clone(),
        reporter: LoadReporter::new(source, sv),
        book,
        safe_pos,
        settings,
        pace: Pace::of(source),
        open,
        jobs: plan.jobs,
        gone_before: plan.gone_before,
        stop: stop.clone(),
        failed: failed.clone(),
        rows: AtomicU64::new(0),
        route_lost: AtomicBool::new(false),
    };
    let thread = std::thread::Builder::new()
        .name(format!("load-{}", source.source_id))
        .spawn(move || loader.run())
        .map_err(|e| format!("spawn the first load: {e}"))?;
    Ok(FirstLoad { stop, failed, thread: Some(thread) })
}

impl Loader {
    fn state(&self) -> SourceState<'_> {
        SourceState { checkpoint: &self.sv.checkpoint, source_id: &self.source_id }
    }

    fn stopped(&self) -> bool {
        self.stop.load(Ordering::SeqCst)
    }

    fn sleep(&self, time: Duration) {
        let until = Instant::now() + time;
        while !self.stopped() {
            let left = until.saturating_duration_since(Instant::now());
            if left.is_zero() {
                return;
            }
            std::thread::sleep(left.min(Duration::from_millis(100)));
        }
    }

    fn connections(&self) -> BTreeSet<&str> {
        self.jobs.iter().flat_map(|j| j.connections.iter().map(String::as_str)).collect()
    }

    fn progress<'a>(&self, jobs: impl Iterator<Item = &'a Job>, status: LoadStatus) -> Vec<TableProgress> {
        let of = |j: &Job, connection: &String| TableProgress {
            connection_id: connection.clone(),
            schema_name: j.schema.clone(),
            table_name: j.table.clone(),
            status,
            rows: Some(j.rows.load(Ordering::Relaxed)),
            rows_estimated: None,
        };
        jobs.flat_map(|j| j.connections.iter().map(move |c| of(j, c))).collect()
    }

    /// Reports the tables that moved on since the last call.
    fn report_running(&self, last: &mut [u64]) {
        let mut moved = Vec::new();
        for (job, last) in self.jobs.iter().zip(last) {
            let rows = job.rows.load(Ordering::Relaxed);
            if std::mem::replace(last, rows) != rows {
                moved.push(job);
            }
        }
        self.reporter.send(&self.progress(moved.into_iter(), LoadStatus::Running), "");
    }

    fn run(self) {
        log::info!("source {}: first load of {} table(s) starts", self.source_id, self.jobs.len());
        self.sleep(self.settings.settle);
        let started = Instant::now();
        let next = AtomicUsize::new(0);
        let threads = self.settings.threads.min(self.jobs.len());
        let results: Vec<Result<(), SourceError>> = std::thread::scope(|scope| {
            let workers: Vec<_> = (0..threads).map(|_| scope.spawn(|| self.work(&next))).collect();
            let mut reported = Instant::now();
            let mut last = vec![0; self.jobs.len()];
            while workers.iter().any(|w| !w.is_finished()) {
                std::thread::sleep(Duration::from_millis(200));
                if reported.elapsed() >= PROGRESS_EVERY {
                    self.report_running(&mut last);
                    reported = Instant::now();
                }
            }
            workers.into_iter().map(|w| w.join().unwrap_or_else(|_| Err(SourceError::Retry("a loading thread panicked".to_string())))).collect()
        });
        let finished = results.into_iter().find_map(Result::err).map_or_else(|| self.finish(), Err);
        let finished = match finished {
            Ok(connections) => connections,
            Err(e) => {
                log::error!("source {}: the first load failed: {}", self.source_id, e);
                self.sv.metrics.record_error(&self.tenant_id, &self.source_id, "snapshot_failed");
                self.reporter.send(&self.progress(self.jobs.iter(), LoadStatus::Failed), &e.to_string());
                *self.failed.lock().unwrap() = Some(e);
                return;
            }
        };
        if !self.stopped() {
            let mut done = self.progress(self.jobs.iter(), LoadStatus::Completed);
            done.retain(|t| finished.contains(&t.connection_id));
            self.reporter.send_surely(&done, || self.stopped());
            self.sv.metrics.set_snapshot_done(&self.tenant_id, &self.source_id, true);
            log::info!("source {}: first load complete: {} rows in {:.0}s", self.source_id, self.rows.load(Ordering::Relaxed), started.elapsed().as_secs_f64());
        }
    }

    fn work(&self, next: &AtomicUsize) -> Result<(), SourceError> {
        let mut con = None;
        while let Some(job) = self.jobs.get(next.fetch_add(1, Ordering::SeqCst)) {
            let r = self.load_table(job, &mut con);
            if r.is_err() {
                self.stop.store(true, Ordering::SeqCst); // the other threads end after their page
                return r;
            }
        }
        Ok(())
    }

    /// Loads one table. Repeats what may work the next time, and goes on after the last page.
    fn load_table(&self, job: &Job, con: &mut Option<redis::Connection>) -> Result<(), SourceError> {
        let mut point = job.point.clone();
        let mut attempt = 0u64;
        if !point.sent {
            self.announce(job, con)?;
        }
        while !point.sent && !self.stopped() {
            let after = point.after.clone();
            if after.is_none() {
                point.rows = 0; // read again from the beginning
            }
            let read = (self.open)(&self.stop).and_then(|mut reader| {
                let mut asked = Instant::now();
                reader.read(&job.schema, &job.table, &job.point.keys, after.as_deref(), &mut |page| {
                    if self.stopped() {
                        return Err(SourceError::Retry("the source is ending".to_string()));
                    }
                    attempt = 0;
                    let took = asked.elapsed();
                    self.send(job, &mut point, con, page)?;
                    self.sleep(self.pace.after(took));
                    asked = Instant::now();
                    Ok(())
                })
            });
            match read {
                Ok(()) => {
                    point.sent = true;
                    self.save(job, &point);
                    log::info!("source {}: loaded {}.{}", self.source_id, job.schema, job.table);
                }
                Err(SourceError::Stop(e) | SourceError::Unreadable(e)) => return Err(SourceError::Stop(format!("first load of {}.{}: {e}", job.schema, job.table))),
                Err(SourceError::Retry(_)) if self.stopped() => {}
                // The plan is out of date, so the source starts again and makes a new one.
                Err(e) if self.route_lost.load(Ordering::SeqCst) => return Err(e),
                Err(SourceError::Retry(e)) => {
                    attempt += 1;
                    log::warn!("source {}: reading {}.{} failed ({}); trying again (attempt {})", self.source_id, job.schema, job.table, e, attempt);
                    self.sv.metrics.record_error(&self.tenant_id, &self.source_id, "snapshot_retry");
                    self.sleep(Duration::from_secs((2 * attempt).min(30)));
                }
            }
        }
        Ok(())
    }

    /// Tells the readers that the table is loaded from here on. Again after a restart: it does
    /// no harm twice.
    fn announce(&self, job: &Job, con: &mut Option<redis::Connection>) -> Result<(), SourceError> {
        let routes = self.sv.bridge.routes(&self.source_id, &job.schema, &job.table)?;
        let stamp = Stamp { schema_id: 0, epoch: job.point.epoch, safe_pos: *self.safe_pos.lock().unwrap(), snapshot: true };
        let mine = routes.iter().filter(|r| job.connections.contains(&r.connection_id));
        let tasks: Vec<_> = mine.filter_map(|r| r.control_task(Control::SnapshotBegin { reload: job.point.reload }, &stamp, job.point.ts)).collect();
        self.book.store(con, &tasks);
        Ok(())
    }

    fn save(&self, job: &Job, point: &LoadPoint) {
        for connection in &job.connections {
            self.state().save_load(connection, &job.schema, &job.table, point);
            self.forget_if_lost(connection, job);
        }
    }

    /// Whether the connection was paused since this load was planned, also when it is back.
    fn lost(&self, connection: &str, job: &Job) -> bool {
        self.sv.bridge.lost_since(&self.gone_before, &self.source_id, connection, &format!("{}.{}", job.schema, job.table))
    }

    fn any_lost(&self, job: &Job) -> bool {
        job.connections.iter().any(|c| self.lost(c, job))
    }

    fn lost_one(&self, job: &Job) -> SourceError {
        self.route_lost.store(true, Ordering::SeqCst);
        SourceError::Retry(format!("a connection stopped copying {}.{} during its first load", job.schema, job.table))
    }

    /// Whoever was paused has missed changes, so what was just saved must not count.
    fn forget_if_lost(&self, connection: &str, job: &Job) {
        if self.lost(connection, job) {
            self.state().forget_load(connection, &format!("{}.{}", job.schema, job.table));
        }
    }

    /// Hands one page to Redis, then saves how far the table is.
    fn send(&self, job: &Job, point: &mut LoadPoint, con: &mut Option<redis::Connection>, page: Page) -> Result<(), SourceError> {
        if !page.rows.is_empty() {
            let mut targets = self.book.targets(con, page.def, point.pos, *self.safe_pos.lock().unwrap(), point.ts)?;
            targets.retain(|t| job.connections.contains(&t.route.connection_id));
            if targets.len() < job.connections.len() {
                return Err(self.lost_one(job));
            }
            for tasks in self.messages(&targets, point, &page.rows)? {
                // Nobody empties the stream of a paused connection, so the others must not wait for it.
                wait_for_length(con, &self.sv.redis_client, &tasks, self.settings.max_stream_tasks, &self.source_id, &|| self.stopped() || self.any_lost(job));
                if self.any_lost(job) {
                    return Err(self.lost_one(job));
                }
                self.book.store(con, &tasks);
            }
            point.rows += page.rows.len() as u64;
            job.rows.store(point.rows, Ordering::Relaxed);
            self.rows.fetch_add(page.rows.len() as u64, Ordering::Relaxed);
            self.sv.metrics.record_snapshot_docs(&self.tenant_id, &self.source_id, page.rows.len() as u64);
        }
        if page.after.is_some() {
            point.after = page.after;
            self.save(job, point);
        }
        Ok(())
    }

    /// The rows as messages, one group per batch of rows with one message per connection.
    fn messages(&self, targets: &[Target], point: &LoadPoint, rows: &[Row]) -> Result<Vec<Vec<StagedTask>>, SourceError> {
        let mut out = Vec::new();
        let mut buffers = vec![Vec::new(); targets.len()];
        let mut waiting = 0;
        let safe_pos = *self.safe_pos.lock().unwrap();
        for (i, row) in rows.iter().enumerate() {
            let mut all = Vec::new();
            if targets.iter().any(|t| t.route.choice.is_none()) {
                RowJson(row).write_json(&mut all);
            }
            for (target, buffer) in targets.iter().zip(&mut buffers) {
                if !buffer.is_empty() {
                    buffer.push(b',');
                }
                let (all, chosen) = (Rendered(&all), target.route.choice.as_deref().map(|c| ChosenRow(row, c)));
                let after: &dyn WriteJson = chosen.as_ref().map_or(&all, |c| c);
                let event = EventParts { op: "INSERT", pk: &KeyOf(row, &target.keys), before: None, after: Some(after), pos: point.pos, ts: point.ts };
                write_event(buffer, true, &event);
            }
            waiting += 1;
            if i + 1 == rows.len() || waiting >= events_per_message() || buffers.iter().any(|b| b.len() >= MAX_MESSAGE_BYTES) {
                let tasks: Result<Vec<Vec<_>>, String> = targets
                    .iter()
                    .zip(&buffers)
                    .map(|(t, b)| t.route.rows_tasks(&Stamp { schema_id: t.schema_id, epoch: point.epoch, safe_pos, snapshot: true }, b))
                    .collect();
                out.push(tasks.map_err(SourceError::Stop)?.concat());
                buffers.iter_mut().for_each(Vec::clear);
                waiting = 0;
            }
        }
        Ok(out)
    }

    /// Tells each connection that its load is complete, then marks its tables as loaded.
    /// Returns the connections that were told.
    fn finish(&self) -> Result<HashSet<String>, SourceError> {
        let mut finished = HashSet::new();
        if self.stopped() {
            return Ok(finished);
        }
        let mut con = None;
        for connection in self.connections() {
            let mine: Vec<&Job> = self.jobs.iter().filter(|j| j.connections.iter().any(|c| c == connection)).collect();
            let Some(stream) = self.stream_of(connection, &mine)? else {
                log::warn!("source {}: connection {} went away during its first load", self.source_id, connection);
                continue;
            };
            let safe_pos = *self.safe_pos.lock().unwrap();
            let stamp = Stamp { schema_id: 0, epoch: self.book.epoch(), safe_pos, snapshot: true };
            let ts = mine.iter().map(|j| j.point.ts).max().unwrap_or(0);
            self.book.store(&mut con, &[StagedTask::for_connection(connection, &stream, Control::SnapshotComplete, &stamp, ts)]);
            for job in mine {
                self.state().save_load_done(connection, &job.schema, &job.table);
                self.forget_if_lost(connection, job);
            }
            finished.insert(connection.to_string());
        }
        Ok(finished)
    }

    fn stream_of(&self, connection: &str, jobs: &[&Job]) -> Result<Option<String>, SourceError> {
        for job in jobs {
            let streams = self.sv.bridge.route_streams(&self.source_id, &job.schema, &job.table)?;
            if let Some((stream, _)) = streams.into_iter().find(|(_, c)| c == connection) {
                return Ok(Some(stream));
            }
        }
        Ok(None)
    }
}
