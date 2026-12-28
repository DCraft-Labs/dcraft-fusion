"""Verify a TRANSFORMED orders table against Mongo: id set + every transformed column recomputed in python."""
import duckdb, os, hashlib
from pymongo import MongoClient
con = duckdb.connect()
con.execute("INSTALL iceberg; LOAD iceberg; INSTALL httpfs; LOAD httpfs;")
ep = os.environ["S3_ENDPOINT"].split("://", 1)[1]
con.execute(f"CREATE SECRET s3s (TYPE S3, KEY_ID '{os.environ['S3_ACCESS_KEY']}', SECRET '{os.environ['S3_SECRET_KEY']}', ENDPOINT '{ep}', URL_STYLE 'path', USE_SSL true, REGION '{os.environ['S3_REGION']}')")
con.execute("ATTACH 'icebergwarehouse' AS ice (TYPE iceberg, ENDPOINT 'http://localhost:19120/iceberg/', AUTHORIZATION_TYPE 'none', ACCESS_DELEGATION_MODE 'none')")
rows = con.execute('SELECT "_id", status, total_calc, created_at_year, ym, order_hash, cust_name_up FROM ice.fusion_cdc.orders').fetchall()
T = {r[0]: r for r in rows}
coll = MongoClient("mongodb://localhost:27020/?directConnection=true")["e2e"]["orders"]
M = {}
for d in coll.find({}, {"status": 1, "totals": 1, "created_at": 1, "order_number": 1, "customer": 1}):
    M[str(d["_id"]) if not isinstance(d["_id"], int) else d["_id"]] = d
# expected-in-table: the table holds docs touched in this run (ids >= 1e9 or modified) + everything the oplog replay touched
extra = [k for k in T if k not in M]
missing = [k for k in M if k not in T] if os.environ.get("FULL") == "1" else []
bad = 0; checked = 0
for k, r in T.items():
    d = M.get(k)
    if d is None: continue
    checked += 1
    st = (d.get("status") or None); st = st.upper() if st else None
    tot = d["totals"]; calc = (tot["subtotal"] + tot["tax"]) if tot and "subtotal" in tot and "tax" in tot else None
    cn = (d.get("customer") or {}).get("name"); cn = cn.upper() if cn else None
    oh = hashlib.sha256(d["order_number"].encode()).hexdigest() if d.get("order_number") else None
    ca = d.get("created_at")
    ok = (r[1] == st and ((r[2] is None and calc is None) or (r[2] is not None and calc is not None and abs(r[2] - calc) < 1e-6))
          and r[5] == oh and r[6] == cn and (ca is None or (r[3] == str(ca.year) and r[4] == ca.strftime("%Y-%m"))))
    if not ok:
        bad += 1
        if bad <= 3: print("  MISMATCH", k, r, st, calc, cn)
print(f"TRANSFORMED TABLE rows={len(T)} | Mongo docs={len(M)} | rows not in Mongo (deleted)={len(extra)} | checked={checked} | wrong transformed values={bad}")
print(f"  missing from table (full-load check)={len(missing)}")
print("  VERIFY:", "PASS" if bad == 0 and not extra and not missing else "FAIL")
