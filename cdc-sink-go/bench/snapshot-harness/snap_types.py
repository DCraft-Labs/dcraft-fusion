"""_id type coverage: ObjectId / string / mixed ints + stray types / small / empty / double. snap_types.py"""
import json, os, subprocess, sys, tempfile, threading, time
import redis
from bson import ObjectId, Int64
from pymongo import MongoClient
HOME = os.path.expanduser("~"); D = f"{HOME}/snaptest"; WORKER = f"{D}/cdc-worker-rust/target/release/cdc_worker_rust"
MONGO = "mongodb://localhost:27020/?directConnection=true"
STREAM = "fusion:transforms:stream:conn-snap"; GROUP = "transform-workers"
tmp = tempfile.mkdtemp(prefix="types_", dir=D)
r = redis.Redis(port=6380, db=5); r.flushdb()
mc = MongoClient(MONGO); mc.drop_database("snap_test"); db = mc["snap_test"]
pad = "x" * 800
def ins(name, docs):
    for i in range(0, len(docs), 5000): db[name].insert_many(docs[i:i+5000], ordered=False)
expect = {}
ins("t_oid", [{"_id": ObjectId(), "p": pad} for _ in range(60000)]); expect["t_oid"] = 60000
ins("t_str", [{"_id": f"k-é-{i:06d}", "p": pad} for i in range(60000)]); expect["t_str"] = 60000
mixed = [{"_id": i if i % 2 else Int64(i), "p": pad} for i in range(60000)]
mixed += [{"_id": "stray-str"}, {"_id": ObjectId()}, {"_id": "stray-2"}, {"_id": -5}, {"_id": 10**15}]
ins("t_num", mixed); expect["t_num"] = len(mixed)
ins("t_small", [{"_id": i} for i in range(100)]); expect["t_small"] = 100
db.create_collection("t_empty"); expect["t_empty"] = 0
ins("t_dbl", [{"_id": i + 0.5, "p": pad} for i in range(30000)]); expect["t_dbl"] = 30000
got = {k: set() for k in expect}; marker = []; cdc = []
stop = threading.Event()
def cons():
    c = redis.Redis(port=6380, db=5)
    while not stop.is_set():
        try: resp = c.xreadgroup(GROUP, "tc", {STREAM: ">"}, count=4, block=200)
        except redis.ResponseError:
            try: c.xgroup_create(STREAM, GROUP, id="0", mkstream=True)
            except Exception: pass
            continue
        ids = []
        for _k, msgs in resp or []:
            for mid, f in msgs:
                ids.append(mid); t = json.loads(f[b"task"])
                if t.get("type") == "snapshot_complete": marker.append(t); continue
                assert t["type"] == "cdc_transform"
                if not t.get("snapshot"): cdc.append(len(t["events"])); continue
                for ev in t["events"]: got[t["dest_table"]].add(json.dumps(ev["pk"]["_id"]))
        if ids: c.xack(STREAM, GROUP, *ids); c.xdel(STREAM, *ids)
th = threading.Thread(target=cons, daemon=True); th.start()
cp = subprocess.Popen(["python3", f"{D}/snap_cp.py", "18100", "27020", "localhost"], env=dict(os.environ, SNAP_ALL="1"))
time.sleep(1)
env = dict(os.environ, CONTROL_PLANE_URL="http://127.0.0.1:18100", REDIS_URL="redis://localhost:6380/5", CHECKPOINT_DB_PATH=f"{tmp}/ck.db", FALLBACK_DB_PATH=f"{tmp}/fb.db",
           HTTP_PORT="18090", WORKER_ID="snapw", RUST_LOG="info", MONGO_CDC_MODE="oplog", CDC_E2E_CHECKPOINT="1", MONGO_SNAPSHOT="1")
w = subprocess.Popen(["taskset", "-c", "0-1", WORKER], env=env, stdout=open(f"{tmp}/w.log", "w"), stderr=subprocess.STDOUT)
t0 = time.time()
while not marker and time.time() - t0 < 120: time.sleep(0.3)
time.sleep(2); stop.set(); th.join()
w.kill(); w.wait(); cp.kill(); cp.wait()
log = open(f"{tmp}/w.log").read()
for l in log.splitlines():
    if "split into" in l or "no transform route" in l or "snapshot COMPLETE" in l: print(l.split("snapshot:")[-1].strip() if "split" in l else l[-160:])
ok = True
for k, n in expect.items():
    ok &= len(got[k]) == n
    print(f"{k}: expected {n} distinct _ids, got {len(got[k])} {'OK' if len(got[k]) == n else 'MISMATCH'}")
print("non-snapshot (CDC replay of the T0 boundary entry) tasks:", cdc)
print("markers:", marker, "ALL OK" if ok and len(marker) == 1 else "FAIL")
mc.drop_database("snap_test")
