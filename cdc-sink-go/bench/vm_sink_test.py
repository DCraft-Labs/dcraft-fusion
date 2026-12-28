"""Full new path on the clean VM: Mongo(real-shaped 3KB docs) -> rust worker (E2E checkpoint) -> Redis -> cdc-sink-go -> Iceberg -> DuckDB vs Mongo.
usage: vm_sink_test.py ops=200000 [sinkcpus=2-4] [workercpus=0-1]"""
import os, re, signal, subprocess, sys, tempfile, time, sqlite3, json
import redis
HOME = os.path.expanduser("~")
BENCH = f"{HOME}/cdc/cdc-mongo-bench/target/release/cdc_mongo_bench"
WORKER = f"{HOME}/cdc/cdc-worker-rust/target/release/cdc_worker_rust"
SINK = f"{HOME}/cdc/cdc-sink-go/cdc-sink"
kv = dict(a.split("=", 1) for a in sys.argv[1:])
ops = int(kv.get("ops", 200000)); scpus = kv.get("sinkcpus", "2-4"); wcpus = kv.get("workercpus", "0-1")
URI = "mongodb://localhost:27020/?directConnection=true"
env_b = dict(os.environ, BENCH_MONGO_URI=URI)
r = redis.Redis(port=6380); r.flushall()
subprocess.run(["curl", "-s", "-X", "DELETE", "http://localhost:19120/iceberg/v1/main/namespaces/fusion_cdc/tables/orders"], capture_output=True)

common = ["db=e2e", "coll=orders", f"template={HOME}/templates.ejson", "threads=8", "batch=500", "seed=50000", "wc=majority", "images=off"]
if not kv.get("replay"):  # replay=1 re-processes the oplog range of the previous produce (same end state in Mongo)
    subprocess.run([BENCH, "produce"] + common + ["ops=0"], env=env_b, check=True, capture_output=True)
    pr = subprocess.run([BENCH, "produce"] + common + [f"ops={ops}", "reuse=1"], env=env_b, capture_output=True, text=True)
    line = [l for l in pr.stdout.splitlines() if l.startswith("PRODUCE")][-1]; print(line)
    total = int(re.search(r"\| (\d+) ops", line).group(1))
t_s, i_s, _ = map(int, open("/tmp/e2e.meta").read().split())
tmp = tempfile.mkdtemp(prefix="snk_")
con = sqlite3.connect(f"{tmp}/ck.db")
con.execute("CREATE TABLE IF NOT EXISTS checkpoints (source_id TEXT NOT NULL, schema_name TEXT NOT NULL, table_name TEXT NOT NULL, lsn TEXT NOT NULL, updated_at INTEGER NOT NULL DEFAULT (strftime('%s','now')), PRIMARY KEY (source_id, schema_name, table_name))")
con.execute("INSERT OR REPLACE INTO checkpoints VALUES ('11111111-2222-3333-4444-555555555555','*','*',?,0)", (f"oplog:{t_s}:{i_s}",)); con.commit(); con.close()

senv = dict(os.environ, REDIS_URL="redis://localhost:6380/0", SINK_BATCH_EVENTS=kv.get("batch", "20000"))
sink = subprocess.Popen(["taskset", "-c", scpus, SINK], env=senv, stdout=open(f"{tmp}/sink.log", "w"), stderr=subprocess.STDOUT)
wenv = dict(os.environ, CONTROL_PLANE_URL="http://127.0.0.1:18000", REDIS_URL="redis://localhost:6380/0", CHECKPOINT_DB_PATH=f"{tmp}/ck.db", FALLBACK_DB_PATH=f"{tmp}/fb.db",
            HTTP_PORT="18081", WORKER_ID="w1", RUST_LOG="info", MONGO_CDC_MODE="oplog", CDC_E2E_CHECKPOINT="1")
t0 = time.time()
worker = subprocess.Popen(["taskset", "-c", wcpus, WORKER], env=wenv, stdout=open(f"{tmp}/worker.log", "w"), stderr=subprocess.STDOUT)

def sink_events():
    m = re.findall(r"\[SINK\] (\d+) events applied", open(f"{tmp}/sink.log").read())
    return int(m[-1]) if m else 0
last, lt = -1, time.time()
stream_key = "fusion:transforms:stream:conn-e2e"
drained_since = None
while time.time() - t0 < 900:
    n = sink_events()
    if n != last: last, lt = n, time.time()
    try:  # done = worker has sent everything (>= 90% of events seen), stream empty and no pending acks for 8s
        g = r.xinfo_groups(stream_key); drained = n > 0 and r.xlen(stream_key) == 0 and g and g[0]["pending"] == 0
    except Exception:
        drained = False
    drained_since = (drained_since or time.time()) if drained else None
    if drained_since and time.time() - drained_since > 8: break
    if n > 0 and time.time() - lt > 300: break   # hard stall guard
    time.sleep(1)
t_end = lt
if os.environ.get("HOLD"):
    print("HOLD: stalled; leaving worker and sink running", flush=True)
    k = "fusion:transforms:stream:conn-e2e"
    print("  xlen", r.xlen(k), "groups", [{a: g[a] for a in ("pending", "last-delivered-id", "entries-read", "lag")} for g in r.xinfo_groups(k)])
    for nm, pr_ in (("worker", worker), ("sink", sink)):
        th = []
        for t in os.listdir(f"/proc/{pr_.pid}/task"):
            try:
                th.append(open(f"/proc/{pr_.pid}/task/{t}/comm").read().strip() + ":" + open(f"/proc/{pr_.pid}/task/{t}/stat").read().split(")")[1].split()[0])
            except Exception:
                pass
        print("  ", nm, "threads", " ".join(sorted(th))[:500])
    print("  worker log tail:")
    for l in open(f"{tmp}/worker.log").read().splitlines()[-4:]:
        print("    " + l[:200])
    open("/tmp/sink_last_tmp", "w").write(tmp)
    sys.exit(0)
if os.environ.get("DUMP_ON_STALL"):
    sink.send_signal(signal.SIGQUIT); time.sleep(2)
worker.send_signal(signal.SIGTERM); sink.send_signal(signal.SIGTERM)
_, _, wru = os.wait4(worker.pid, 0); _, _, sru = os.wait4(sink.pid, 0)
cpu = lambda ru: ru.ru_utime + ru.ru_stime
print(f"CPU: worker {cpu(wru):.1f}s ({cpu(wru)/max(last,1)*1e6:.1f} us/event) | sink {cpu(sru):.1f}s ({cpu(sru)/max(last,1)*1e6:.1f} us/event) over {last} events")
print(f"SINK applied {last} events; first-event to last-commit window {t_end - t0:.0f}s (includes startup)")
print("sink log tail:"); print("\n".join(open(f"{tmp}/sink.log").read().splitlines()[-5:]))
open("/tmp/sink_last_tmp", "w").write(tmp)
