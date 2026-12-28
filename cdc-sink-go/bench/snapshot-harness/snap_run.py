"""snapshot tests on the VM.  snap_run.py a|b|c [seed=300000] [ops=100000] [cpus=0-1]"""
import json, os, re, signal, sqlite3, subprocess, sys, tempfile, time
import redis
from pymongo import MongoClient
HOME = os.path.expanduser("~"); D = f"{HOME}/snaptest"
WORKER = f"{D}/cdc-worker-rust/target/release/cdc_worker_rust"
BENCH = f"{HOME}/cdc/cdc-mongo-bench/target/release/cdc_mongo_bench"
SID = "aaaaaaaa-1111-2222-3333-snap00000001"
STREAM = "fusion:transforms:stream:conn-snap"
scn = sys.argv[1]; kv = dict(a.split("=", 1) for a in sys.argv[2:])
seed = int(kv.get("seed", 300000)); ops = int(kv.get("ops", 100000)); cpus = kv.get("cpus", "0-1")
MONGO = "mongodb://localhost:27020/?directConnection=true"
envb = dict(os.environ, BENCH_MONGO_URI=MONGO)
r = redis.Redis(port=6380, db=5)
mc = MongoClient(MONGO); coll = mc["snap_test"]["orders"]
tmp = tempfile.mkdtemp(prefix="snap_", dir=D)
procs = []
def spawn(cmd, log, env=None):
    p = subprocess.Popen(cmd, env=env or os.environ, stdout=open(f"{tmp}/{log}", "w"), stderr=subprocess.STDOUT); procs.append(p); return p
def bench(*a):
    return subprocess.run([BENCH, "produce", "db=snap_test", "coll=orders", f"template={HOME}/templates.ejson", "wc=w1", "threads=8", "batch=500", f"seed={seed}", *a], env=envb, capture_output=True, text=True)

def reset_and_seed():
    r.flushdb(); mc.drop_database("snap_test")
    t = time.time(); p = bench("keep=1", "ops=0"); assert p.returncode == 0, p.stderr[-500:]
    print(f"seeded {coll.estimated_document_count()} docs in {time.time()-t:.0f}s", flush=True)

cp = spawn(["python3", f"{HOME}/snaptest/snap_cp.py", "18100", "27020", "localhost"], "cp.log")
time.sleep(1)
def wenv(extra=None):
    e = dict(os.environ, CONTROL_PLANE_URL="http://127.0.0.1:18100", REDIS_URL="redis://localhost:6380/5", CHECKPOINT_DB_PATH=f"{tmp}/ck.db",
             FALLBACK_DB_PATH=f"{tmp}/fb.db", HTTP_PORT="18090", WORKER_ID="snapw", RUST_LOG="info", MONGO_CDC_MODE="oplog",
             CDC_E2E_CHECKPOINT="1", MONGO_SNAPSHOT="1")
    e.update(extra or {}); return e
def start_worker(name, extra=None, pin=True):
    cmd = (["taskset", "-c", cpus] if pin else []) + [WORKER]
    return spawn(cmd, f"{name}.log", wenv(extra))
def consumer(mode, name, pin="4-7"):
    out = f"{tmp}/cons_{name}.json"
    return spawn(["taskset", "-c", pin, f"{HOME}/venv/bin/python", f"{D}/snap_consumer.py", mode, out, name], f"cons_{name}.log"), out
def jload(p):
    try: return json.load(open(p))
    except Exception: return None
def logtxt(n): return open(f"{tmp}/{n}.log").read()
def waitlog(n, pat, limit=300):
    t = time.time()
    while time.time() - t < limit:
        m = re.search(pat, logtxt(n))
        if m: return m
        time.sleep(0.2)
    raise SystemExit(f"timeout waiting for {pat} in {n}.log")
def flag():
    try:
        c = sqlite3.connect(f"{tmp}/ck.db", timeout=2)
        v = c.execute("select lsn from checkpoints where source_id=? and schema_name='*' and table_name='__snapshot__'", (SID,)).fetchone(); c.close(); return v and v[0]
    except Exception: return None
def drain(cout, limit=300):
    last, lt, t0 = -1, time.time(), time.time()
    while time.time() - t0 < limit:
        n = (jload(cout) or {}).get("tasks", 0)
        if n != last: last, lt = n, time.time()
        if time.time() - lt > 4 and r.xlen(STREAM) == 0: return
        time.sleep(0.5)
def cpu_of(p):
    s = open(f"/proc/{p.pid}/stat").read().rsplit(")", 1)[1].split(); tck = os.sysconf("SC_CLK_TCK"); return (int(s[11]) + int(s[12])) / tck
def cleanup():
    for p in procs:
        if p.poll() is None: p.kill()
    for p in procs:
        try: p.wait(timeout=5)
        except Exception: pass

try:
    if scn == "a":
        reset_and_seed()
        cons, cout = consumer("parse", "c1")
        import threading
        peak = [0]
        def sampler():
            rr = redis.Redis(port=6380, db=5)
            while True:
                try: peak[0] = max(peak[0], rr.xlen(STREAM))
                except Exception: pass
                time.sleep(0.02)
        threading.Thread(target=sampler, daemon=True).start()
        w = start_worker("w1", {"MONGO_SNAPSHOT_MAX_STREAM_TASKS": kv["maxq"]} if "maxq" in kv else None)
        waitlog("w1", r"snapshot: started")
        t0 = time.time()
        pr = bench("reuse=1", f"ops={ops}")          # inserts/updates/deletes concurrent with the snapshot
        print(pr.stdout.strip().splitlines()[-1] if pr.stdout.strip() else pr.stderr[-400:], flush=True)
        waitlog("w1", r"snapshot COMPLETE")
        # settle: stream drained and the consumer saw no new tasks for 6s
        last, lt = -1, time.time()
        while time.time() - lt < 8 or r.xlen(STREAM) > 0:
            j = jload(cout) or {}; n = j.get("tasks", 0)
            if n != last: last, lt = n, time.time()
            time.sleep(0.5)
            if time.time() - t0 > 400: break
        time.sleep(2)
        os.kill(cons.pid, signal.SIGTERM); cons.wait(timeout=20)
        j = jload(cout); st = j["state"]
        truth = {d["_id"]: d for d in coll.find({}, {"bench_n": 1, "order_number": 1})}
        missing = [k for k in truth if str(k) not in st]
        gone_but_live = [k for k in truth if str(k) in st and st[str(k)][0] == "DELETE"]
        stale = [k for k, d in truth.items() if str(k) in st and st[str(k)][0] != "DELETE" and (st[str(k)][1] != d.get("bench_n") or st[str(k)][2] != d.get("order_number"))]
        ghost = [k for k, v in st.items() if v[0] != "DELETE" and int(k) not in truth]
        print(f"A RESULT: mongo docs at end={len(truth)} | events consumed={j['docs']} (snapshot {j['snap_docs']}, cdc {j['cdc_docs']}) tasks={j['tasks']} markers={j['markers']}")
        print(f"  ids seen as snapshot={j['seen_snap']} as cdc={j['seen_cdc']} | MISSING (in mongo, never seen)={len(missing)} | live-in-mongo but last=DELETE={len(gone_but_live)}")
        print(f"  consumer-rule state vs mongo: stale-rows={len(stale)} ghost(not in mongo, not deleted)={len(ghost)}")
        print(f"  peak XLEN of the stream (tasks, incl. cdc)={peak[0]} maxq={kv.get('maxq','2000 (default)')}")
        print(f"  flag={flag()} | worker log:", [l for l in logtxt('w1').splitlines() if 'snapshot' in l][-3:])
    elif scn == "b":
        reset_and_seed()
        cons, cout = consumer("count", "c1", "4-5"); cons2, cout2 = consumer("count", "c2", "6-7")
        w = start_worker("w1", pin=True)
        waitlog("w1", r"snapshot: started")
        m = waitlog("w1", r"snapshot COMPLETE: (\d+) docs in ([\d.]+)s \((\d+)/s\)")
        cpu = cpu_of(w)
        time.sleep(3)
        print(f"B RESULT (worker pinned to cpus {cpus}): {m.group(0)}")
        print(f"  worker total CPU seconds (incl. startup+idle CDC)={cpu:.1f}")
        print("  " + "\n  ".join(l for l in logtxt('w1').splitlines() if 'docs sent' in l or 'range' in l)[:1500])
        for o in (cout, cout2):
            j = jload(o) or {}; print("  consumer", o[-12:], {k: j.get(k) for k in ("tasks", "docs", "snap_docs", "cdc_docs", "markers")})
    elif scn == "c":
        reset_and_seed()
        cons, cout = consumer("parse", "c1")
        w = start_worker("w1", {"MONGO_SNAPSHOT_THREADS": "1"})
        waitlog("w1", r"snapshot: started")
        while True:
            j = jload(cout) or {}
            if j.get("snap_docs", 0) >= seed * 0.3: break
            if "snapshot COMPLETE" in logtxt("w1"): print("snapshot finished before the kill (too fast); raise seed"); break
            time.sleep(0.05)
        w.send_signal(signal.SIGKILL); w.wait()
        print(f"C: killed -9 mid-snapshot after consumer saw {(jload(cout) or {}).get('snap_docs')} of {seed} snapshot docs; marker seen? {(jload(cout) or {}).get('markers')} | flag={flag()}")
        time.sleep(1)
        w2 = start_worker("w2")
        waitlog("w2", r"snapshot COMPLETE")
        drain(cout)
        j = jload(cout)
        print(f"C: restart #1 done: flag={flag()} markers_seen_by_consumer={j['markers']} snapshot docs seen (with dups)={j['snap_docs']} distinct ids={j['seen_snap']}")
        w2.send_signal(signal.SIGTERM); w2.wait(timeout=20)
        w3 = start_worker("w3"); time.sleep(12); drain(cout)
        txt = logtxt("w3"); j2 = jload(cout)
        print(f"C: restart #2 (flag set): snapshot started again? {'snapshot: started' in txt} | markers now={j2['markers']} | snapshot docs now={j2['snap_docs']} | flag={flag()}")
        w3.send_signal(signal.SIGTERM); w3.wait(timeout=20)
        drain(cout); os.kill(cons.pid, signal.SIGTERM); cons.wait(timeout=20)
        truth = set(d["_id"] for d in coll.find({}, {"_id": 1}))
        st = jload(cout)["state"]
        jf = jload(cout); print(f"C: mongo docs={len(truth)} missing_in_stream={len([k for k in truth if str(k) not in st])} | FINAL markers={jf['markers']} snapshot docs consumed={jf['snap_docs']} (first run partial + full rerun), distinct={jf['seen_snap']}")
    elif scn == "d":
        reset_and_seed()
        cons, cout = consumer("parse", "c1")
        w = start_worker("w1", {"MONGO_SNAPSHOT_THREADS": "2"})
        waitlog("w1", r"snapshot: started")
        killed = 0
        for frac in (0.2, 0.5, 0.8):
            while (jload(cout) or {}).get("snap_docs", 0) < seed * frac and "snapshot COMPLETE" not in logtxt("w1"): time.sleep(0.05)
            rk = redis.Redis(port=6380)
            for line in rk.execute_command("CLIENT", "LIST").decode().splitlines():
                f = dict(x.split("=", 1) for x in line.split(" ") if "=" in x)
                if f.get("db") == "5":
                    try: rk.execute_command("CLIENT", "KILL", "ID", f["id"]); killed += 1
                    except Exception: pass
        waitlog("w1", r"snapshot COMPLETE", 600); drain(cout)
        os.kill(cons.pid, signal.SIGTERM); cons.wait(timeout=20)
        j = jload(cout); truth = set(d["_id"] for d in coll.find({}, {"_id": 1}))
        txt = logtxt("w1")
        print(f"D: killed {killed} redis connections (db 5) at 20/50/80%; mongo docs={len(truth)} missing_in_stream={len([k for k in truth if str(k) not in j['state']])} snapshot docs consumed={j['snap_docs']} distinct={j['seen_snap']} markers={j['markers']}")
        print("   worker log retry lines:", len([l for l in txt.splitlines() if 'hand-off' in l or 'retrying' in l]), "| e.g.", [l[60:200] for l in txt.splitlines() if 'retrying' in l][:2])
finally:
    print("workdir", tmp)
    cleanup()
