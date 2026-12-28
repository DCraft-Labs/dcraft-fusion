"""Stand-in consumer: group transform-workers on the private stream (redis db 5); XACK+XDEL.
  snap_consumer.py <mode parse|count> <out.json> <name> [stopfile]
count: no JSON parsing (throughput). parse: records per-_id state with the consumer rule
'snapshot rows never override CDC rows, never resurrect deleted keys'."""
import json, os, signal, sys, time
import redis
mode, out, name = sys.argv[1], sys.argv[2], sys.argv[3]
STREAM, GROUP = "fusion:transforms:stream:conn-snap", "transform-workers"
r = redis.Redis(port=6380, db=5)
stats = dict(tasks=0, docs=0, snap_docs=0, cdc_docs=0, markers=0, first=None, last=None, marker_t=None)
state = {}   # id -> [op, bench_n, order_number, via]   (via: 's' snapshot, 'c' cdc)
seen_snap, seen_cdc = set(), set()
run = True
def stopf(*a):
    global run; run = False
signal.signal(signal.SIGTERM, stopf); signal.signal(signal.SIGINT, stopf)
def dump():
    d = dict(stats)
    if mode == "parse":
        d["state"] = {str(k): v for k, v in state.items()}
        d["seen_snap"] = len(seen_snap); d["seen_cdc"] = len(seen_cdc)
    tmp = out + ".tmp"; json.dump(d, open(tmp, "w")); os.replace(tmp, out)
last_dump = 0
while run:
    try:
        resp = r.xreadgroup(GROUP, name, {STREAM: ">"}, count=4, block=200)
    except redis.ResponseError:
        try: r.xgroup_create(STREAM, GROUP, id="0", mkstream=True)
        except Exception: pass
        continue
    except Exception:
        time.sleep(0.2); continue
    ids = []
    for _k, msgs in resp or []:
        for mid, f in msgs:
            raw = f[b"task"]; now = time.time()
            if stats["first"] is None: stats["first"] = now
            stats["last"] = now; stats["tasks"] += 1
            ids.append(mid)
            if raw.startswith(b'{"type":"snapshot_complete"'):
                stats["markers"] += 1; stats["marker_t"] = now; continue
            is_snap = raw.startswith(b'{"snapshot":true')
            if mode == "count":
                n = raw.count(b'"before":null,"after":')
                stats["docs"] += n; stats["snap_docs" if is_snap else "cdc_docs"] += n
            else:
                t = json.loads(raw)
                for ev in t["events"]:
                    pk = ev["pk"]["_id"]; op = ev["op"]; a = ev["after"]
                    stats["docs"] += 1; stats["snap_docs" if is_snap else "cdc_docs"] += 1
                    (seen_snap if is_snap else seen_cdc).add(pk)
                    if is_snap:
                        if pk not in state: state[pk] = ["INSERT", a.get("bench_n"), a.get("order_number"), "s"]
                    elif op == "DELETE": state[pk] = ["DELETE", None, None, "c"]
                    else: state[pk] = [op, a.get("bench_n"), a.get("order_number"), "c"]
    if ids:
        p = r.pipeline(transaction=False); p.xack(STREAM, GROUP, *ids); p.xdel(STREAM, *ids); p.execute()
    if time.time() - last_dump > 1.0:
        dump(); last_dump = time.time()
dump()
