"""Initial load (snapshot) + concurrent CDC churn, end to end: Mongo -> rust worker -> Redis -> cdc-sink-go -> Iceberg on OCI.
usage: vm_load_cdc.py seed=2000000 churn=2000000 cthreads=3 steps=1 batch=20000 workers=8
"""
import os, re, subprocess, sys, time, json, urllib.request
import redis
kv = dict(a.split("=", 1) for a in sys.argv[1:])
SEED = int(kv.get("seed", 2000000)); CHURN = int(kv.get("churn", 2000000)); CT = int(kv.get("cthreads", 3))
STEPS = kv.get("steps", "1") == "1"; MAXQ = kv.get("maxq", "2500"); NOSEED = kv.get("noseed", "0") == "1"; BATCH = kv.get("batch", "20000"); WORKERS = kv.get("workers", "8")
H = os.path.expanduser("~")
BENCH = f"{H}/cdc/cdc-mongo-bench/target/release/cdc_mongo_bench"; WORKER = f"{H}/cdc/cdc-worker-rust/target/release/cdc_worker_rust"; SINK = f"{H}/cdc/cdc-sink-go/cdc-sink"
URI = "mongodb://localhost:27020/?directConnection=true"
r = redis.Redis(port=6380, db=0, decode_responses=True)
def sh(cmd, **k): return subprocess.run(cmd, shell=True, capture_output=True, text=True, **k)
def memavail(): return int(re.search(r"MemAvailable:\s+(\d+)", open("/proc/meminfo").read()).group(1)) // 1024
def log(*a): print(time.strftime("%H:%M:%S"), *a, flush=True)

# --- reset
sh("sudo pkill -x cdc-sink; pkill -x cdc_worker_rust"); time.sleep(1)
r.flushdb()
sh("curl -s -X DELETE http://localhost:19120/iceberg/v1/main/namespaces/fusion_cdc/tables/orders")
env_b = dict(os.environ, BENCH_MONGO_URI=URI)
common = ["db=e2e", "coll=orders", f"template={H}/templates.ejson", "batch=500", f"seed={SEED}", "wc=majority", "images=off"]
if NOSEED:
    log("reusing the existing e2e.orders collection (noseed=1)")
else:
    log(f"seeding {SEED} docs ...")
    t0 = time.time()
    p = subprocess.run([BENCH, "produce"] + common + ["threads=4", "ops=0"], env=env_b, capture_output=True, text=True)
    log(f"seeded in {time.time()-t0:.0f}s; mem avail {memavail()}MB")

# --- sink (hard memory cap: only the sink can die) and worker
cp = "http://127.0.0.1:18200" if STEPS else "http://127.0.0.1:18000"
senv = {"REDIS_URL": "redis://localhost:6380/0", "SINK_SNAPSHOT": "1", "SINK_BATCH_EVENTS": BATCH, "SINK_PREP_WORKERS": WORKERS, "SINK_MEM_LIMIT_MB": "11000",
        "SINK_DUCKDB_MEMORY": "512MB", "SINK_DUCKDB_THREADS": "1", "SINK_TABLE_PROPS": "write.parquet.compression-codec=snappy", "SINK_STEP_TIMEOUT_S": "180"}
for k in ("S3_ACCESS_KEY", "S3_SECRET_KEY", "S3_ENDPOINT", "S3_REGION"): senv[k] = os.environ[k]
sink_log = open(f"{H}/load_sink.log", "w")
sargs = ["sudo", "systemd-run", "--scope", "-q", "-p", "MemoryMax=14G", "-p", "MemorySwapMax=0", "--uid=ubuntu", "--gid=ubuntu"] + sum([["-E", f"{k}={v}"] for k, v in senv.items()], []) + ["taskset", "-c", "5-7", SINK]
sink = subprocess.Popen(sargs, stdout=sink_log, stderr=subprocess.STDOUT)
os.makedirs(f"{H}/loadtmp", exist_ok=True); sh(f"rm -f {H}/loadtmp/*")
wenv = dict(os.environ, CONTROL_PLANE_URL=cp, REDIS_URL="redis://localhost:6380/0", CHECKPOINT_DB_PATH=f"{H}/loadtmp/ck.db", FALLBACK_DB_PATH=f"{H}/loadtmp/fb.db", HTTP_PORT="18081",
            WORKER_ID="w1", RUST_LOG="info", MONGO_CDC_MODE="oplog", CDC_E2E_CHECKPOINT="1", MONGO_SNAPSHOT="1", MONGO_SNAPSHOT_THREADS="3", MONGO_SNAPSHOT_MAX_STREAM_TASKS=MAXQ)
t_start = time.time()
worker = subprocess.Popen(["taskset", "-c", "0-1", WORKER], env=wenv, stdout=open(f"{H}/load_worker.log", "w"), stderr=subprocess.STDOUT)
log("sink + worker started (snapshot ON)")
time.sleep(3)
churn_out = open(f"{H}/load_churn.log", "w")
churn = subprocess.Popen(["taskset", "-c", "2-3", BENCH, "produce"] + common + [f"threads={CT}", f"ops={CHURN}", "reuse=1"], env=env_b, stdout=churn_out, stderr=subprocess.STDOUT)
t_churn0 = time.time(); log(f"churn started: {CHURN} ops, {CT} threads")

def metrics():
    try:
        txt = urllib.request.urlopen("http://localhost:18081/metrics", timeout=3).read().decode()
    except Exception:
        return 0, 0, 0
    snap = sum(float(x) for x in re.findall(r"^cdc_snapshot_docs_total\S*\s+([\d.e+]+)", txt, re.M))
    done = sum(float(x) for x in re.findall(r"^cdc_snapshot_done\S*\s+([\d.e+]+)", txt, re.M))
    cdc = sum(float(x) for x in re.findall(r"^cdc_events_total\{[^}]*\}\s+([\d.e+]+)", txt, re.M))
    return snap, cdc, done
def sink_applied():
    m = re.findall(r"\[SINK\] (\d+) events applied", open(f"{H}/load_sink.log").read())
    return int(m[-1]) if m else 0

series = []; t_snap_done = None; t_churn_end = None; drained_since = None; aborted = False; last = (0, 0, 0)
while time.time() - t_start < 2400:
    time.sleep(5)
    snap, cdc, done = metrics(); app = sink_applied(); mem = memavail()
    try:
        g = r.xinfo_groups("fusion:transforms:stream:conn-e2e"); pend = g[0]["pending"] if g else 0; xl = r.xlen("fusion:transforms:stream:conn-e2e")
    except Exception:
        pend, xl = 0, 0
    now = time.time() - t_start
    if t_snap_done is None and done >= 1: t_snap_done = now
    if t_churn_end is None and churn.poll() is not None: t_churn_end = now
    dt = 5.0
    series.append((now, snap, cdc, app, xl, mem))
    log(f"t={now:5.0f}s snap={snap:9.0f} ({(snap-last[0])/dt:6.0f}/s) cdc={cdc:9.0f} ({(cdc-last[1])/dt:6.0f}/s) sink_applied={app:9d} ({(app-last[2])/dt:6.0f}/s) xlen={xl:5d} pend={pend:4d} memavail={mem}MB snapdone={done:.0f} churn_running={churn.poll() is None}")
    last = (snap, cdc, app)
    if mem < 1500:
        log("!! MemAvailable < 1500MB: stopping the sink to protect the VM"); sh("sudo pkill -x cdc-sink"); aborted = True; break
    if t_snap_done is not None and t_churn_end is not None and xl == 0 and pend == 0:
        drained_since = drained_since or time.time()
        if time.time() - drained_since > 20: break
    else:
        drained_since = None
t_end = time.time() - t_start
log(f"DONE aborted={aborted} total={t_end:.0f}s snapshot_done_at={t_snap_done} churn_ended_at={t_churn_end}")
sh("sudo pkill -x cdc-sink"); worker.terminate(); time.sleep(2)
churn_line = [l for l in open(f"{H}/load_churn.log").read().splitlines() if l.startswith("PRODUCE")]
log("CHURN:", churn_line[-1] if churn_line else "?")
json.dump({"series": series, "t_snap_done": t_snap_done, "t_churn_end": t_churn_end, "total": t_end, "seed": SEED, "churn": CHURN}, open(f"{H}/load_series.json", "w"))
