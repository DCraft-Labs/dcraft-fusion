#!/bin/bash
# capacity: backlog drain through the transform pipeline into OCI Object Storage
. ~/vm_oci_env.sh
sudo pkill -x cdc-sink; pkill -x cdc_worker_rust; sleep 1
~/poc/venv/bin/python -c "import redis; redis.Redis(port=6380,db=0).flushdb()"
export SINK_BATCH_EVENTS=${BATCH:-60000} SINK_PREP_WORKERS=${WORKERS:-8} SINK_MEM_LIMIT_MB=10000 SINK_DUCKDB_MEMORY=512MB SINK_DUCKDB_THREADS=1 SINK_TABLE_PROPS=write.parquet.compression-codec=snappy SINK_STEP_TIMEOUT_S=180
CP=${CP:-http://127.0.0.1:18200}
~/venv/bin/python -u ~/vm_sink_test.py ${REPLAY:+replay=1} ops=${OPS:-1000000} sinkcpus=${SINKCPUS:-2-7} cp=$CP batch=$SINK_BATCH_EVENTS 2>&1 | grep -aE "PRODUCE|CPU:|SINK applied"
f=$(ls -dt /tmp/snk_* | head -1)/sink.log
python3 ~/rate.py $f 2>&1 | tail -1
grep -a "SINK" $f | grep -v " 0 events" | cut -c21-215 | sed -n "1,8p"
grep -a PHASE $f | tail -1 | cut -c21-260
~/poc/venv/bin/python ~/${VERIFY:-vm_sink_verify2.py} 2>&1 | tail -3
echo CAPDONE
