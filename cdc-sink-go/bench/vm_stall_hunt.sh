#!/bin/bash
# repeat full-path runs until one stalls (Redis still holds entries after 20s of no sink progress); then probe live
for n in $(seq 1 10); do
  pkill -x cdc-sink; pkill -x cdc_worker_rust; sleep 1
  GOGC=400 GOMEMLIMIT=10GiB HOLD=1 ~/venv/bin/python -u ~/vm_sink_test.py ops=600000 > ~/hunt_$n.log 2>&1
  if grep -q "xlen 0 " ~/hunt_$n.log; then echo "run $n ok"; continue; fi
  echo "run $n STALLED"; cat ~/hunt_$n.log | grep -E "xlen" | cut -c1-300
  ~/venv/bin/python - <<'PY'
import redis
r=redis.Redis(port=6380,decode_responses=True)
print(r.info("server")["redis_version"])
for c in r.client_list(): print("client:", {k:c[k] for k in ("id","name","cmd","flags","age","idle","qbuf","tot-mem") if k in c})
print("blocked_clients", r.info("clients").get("blocked_clients"))
k="fusion:transforms:stream:conn-e2e"
res=r.xreadgroup("transform-workers","probe",{k:">"},count=1)
print("probe read ->", [(i, len(v.get("task",""))) for s,m in res for i,v in m] if res else res)
PY
  pkill -QUIT -x cdc-sink; sleep 2
  echo "dump: $(cat /tmp/sink_last_tmp)/sink.log"; exit 0
done
echo "no stall in 10 runs"
