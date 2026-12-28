"""Sink ceiling: fill Redis with real tasks FIRST (worker alone, no consumer), then start the sink and measure the drain.
usage: vm_prefill_drain.py fillgb=4 workers=16 batch=20000 steps=1
Uses the oplog range of the last 'produce' (/tmp/e2e.meta)."""
import os, re, sqlite3, subprocess, sys, time
import redis
kv = dict(a.split("=", 1) for a in sys.argv[1:])
FILL = float(kv.get("fillgb", 4)); WORKERS = kv.get("workers", "16"); BATCH = kv.get("batch", "20000"); STEPS = kv.get("steps", "1") == "1"
H = os.path.expanduser("~"); WORKER = f"{H}/cdc/cdc-worker-rust/target/release/cdc_worker_rust"; SINK = f"{H}/cdc/cdc-sink-go/cdc-sink"
r = redis.Redis(port=6380, db=0, decode_responses=True)
def sh(c): return subprocess.run(c, shell=True, capture_output=True, text=True)
def log(*a): print(time.strftime("%H:%M:%S"), *a, flush=True)
sh("sudo pkill -x cdc-sink; pkill -x cdc_worker_rust"); time.sleep(1); r.flushdb()
sh("curl -s -X DELETE http://localhost:19120/iceberg/v1/main/namespaces/fusion_cdc/tables/orders")
t_s, i_s, _ = map(int, open("/tmp/e2e.meta").read().split())
tmp = f"{H}/pdtmp"; sh(f"rm -rf {tmp}; mkdir -p {tmp}")
con = sqlite3.connect(f"{tmp}/ck.db")
con.execute("CREATE TABLE IF NOT EXISTS checkpoints (source_id TEXT NOT NULL, schema_name TEXT NOT NULL, table_name TEXT NOT NULL, lsn TEXT NOT NULL, updated_at INTEGER NOT NULL DEFAULT (strftime('%s','now')), PRIMARY KEY (source_id, schema_name, table_name))")
con.execute("INSERT OR REPLACE INTO checkpoints VALUES ('11111111-2222-3333-4444-555555555555','*','*',?,0)", (f"oplog:{t_s}:{i_s}",)); con.commit(); con.close()
cp = "http://127.0.0.1:18200" if STEPS else "http://127.0.0.1:18000"
wenv = dict(os.environ, CONTROL_PLANE_URL=cp, REDIS_URL="redis://localhost:6380/0", CHECKPOINT_DB_PATH=f"{tmp}/ck.db", FALLBACK_DB_PATH=f"{tmp}/fb.db", HTTP_PORT="18081", WORKER_ID="w1", RUST_LOG="info", MONGO_CDC_MODE="oplog", CDC_E2E_CHECKPOINT="1")
worker = subprocess.Popen(["taskset", "-c", "0-1", WORKER], env=wenv, stdout=open(f"{tmp}/worker.log", "w"), stderr=subprocess.STDOUT)
log(f"worker filling Redis to {FILL}GB (no consumer yet) ...")
t0 = time.time()
while time.time() - t0 < 900:
    time.sleep(3); used = r.info("memory")["used_memory"] / 1e9
    if int(time.time() - t0) % 15 < 3: log(f"  redis {used:.2f}GB xlen={r.xlen('fusion:transforms:stream:conn-e2e')}")
    if used >= FILL: break
tasks = r.xlen("fusion:transforms:stream:conn-e2e")
log(f"filled: {r.info('memory')['used_memory']/1e9:.2f}GB, {tasks} tasks (~{tasks*500} events) in {time.time()-t0:.0f}s -> starting the sink")
senv = {"REDIS_URL": "redis://localhost:6380/0", "SINK_BATCH_EVENTS": BATCH, "SINK_PREP_WORKERS": WORKERS, "SINK_MEM_LIMIT_MB": "11000", "SINK_DUCKDB_MEMORY": "512MB",
        "SINK_DUCKDB_THREADS": "1", "SINK_TABLE_PROPS": "write.parquet.compression-codec=snappy", "SINK_STEP_TIMEOUT_S": "180"}
for k in ("S3_ACCESS_KEY", "S3_SECRET_KEY", "S3_ENDPOINT", "S3_REGION"): senv[k] = os.environ[k]
slog = f"{tmp}/sink.log"
sargs = ["sudo", "systemd-run", "--scope", "-q", "-p", "MemoryMax=14G", "-p", "MemorySwapMax=0", "--uid=ubuntu", "--gid=ubuntu"] + sum([["-E", f"{k}={v}"] for k, v in senv.items()], []) + ["taskset", "-c", "2-7", SINK]
sink = subprocess.Popen(sargs, stdout=open(slog, "w"), stderr=subprocess.STDOUT)
def applied():
    m = re.findall(r"\[SINK\] (\d+) events applied", open(slog).read()); return int(m[-1]) if m else 0
samples = []; t1 = time.time(); last_xl = None
while time.time() - t1 < 600:
    time.sleep(2); a = applied(); samples.append((time.time() - t1, a)); xl = r.xlen("fusion:transforms:stream:conn-e2e")
    if a > 0 and xl == 0 and (last_xl == 0): break
    last_xl = xl
worker.terminate(); sh("sudo pkill -x cdc-sink"); time.sleep(1)
# steady-state: slide a 20s window over the samples that were taken while the backlog was still large
best = 0; avg_mid = 0
tot = samples[-1][1]
for i in range(len(samples)):
    for j in range(i + 1, len(samples)):
        if samples[j][0] - samples[i][0] >= 20:
            rate = (samples[j][1] - samples[i][1]) / (samples[j][0] - samples[i][0]); best = max(best, rate); break
lo, hi = tot * 0.15, tot * 0.85
mid = [s for s in samples if lo <= s[1] <= hi]
if len(mid) > 2: avg_mid = (mid[-1][1] - mid[0][1]) / max(mid[-1][0] - mid[0][0], 1)
log(f"RESULT total={tot} events | best 20s window={best:.0f}/s | middle-70% average={avg_mid:.0f}/s | workers={WORKERS} batch={BATCH} steps={STEPS}")
print(open(slog).read().count("failed (attempt"), "failed attempts")
for l in open(slog).read().splitlines():
    if "PHASE" in l: last = l
print(last[20:260])
