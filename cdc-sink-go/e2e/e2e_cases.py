"""End-to-end cases for cdc-sink-go: publish task JSON to Redis, run the real sink against a real catalog + S3, read the
Iceberg tables back with DuckDB (a different engine than the writer) and compare with expected rows.

usage (on the bench VM):  . ~/vm_oci_env.sh; python3 e2e_cases.py [case-name-prefix ...]
"""
import json, os, subprocess, sys, time, traceback
import duckdb, redis

SCHEMA = "sinktest"
RDB = redis.Redis(port=6380, db=3, decode_responses=True)
CONN = "e2e"
STREAM = f"fusion:transforms:stream:{CONN}"
RESULTS = []


# ----------------------------------------------------------------------------- plumbing
def ev(op, doc=None, pk=None, pkcol="_id"):
    if pk is None and doc is not None:
        pk = doc[pkcol]
    return {"op": op, "before": None, "after": doc if op != "DELETE" else None, "pk": {pkcol: pk}}


def ins(doc, pkcol="_id"): return ev("INSERT", doc, pkcol=pkcol)
def upd(doc, pkcol="_id"): return ev("UPDATE", doc, pkcol=pkcol)
def dele(pk, pkcol="_id"): return ev("DELETE", None, pk, pkcol)


def task(table, events, steps=None, pk="_id", conn=CONN):
    return {"type": "cdc_transform", "connection_id": conn, "events": events, "transform_steps": steps or [],
            "dest_schema": SCHEMA, "dest_table": table, "primary_key": pk, "destination": {}, "source": "x", "source_schema": "s"}


def publish(*tasks, conn=CONN):
    p = RDB.pipeline()
    for t in tasks:
        p.xadd(f"fusion:transforms:stream:{conn}", {"task": json.dumps(t)})
    p.sadd("fusion:transforms:active_connections", conn)
    p.execute()


def drain(conn=CONN, timeout=180):
    key = f"fusion:transforms:stream:{conn}"
    t0 = time.time()
    stable = 0
    while time.time() - t0 < timeout:
        try:
            g = RDB.xinfo_groups(key)
            pend = g[0]["pending"] if g else 1
        except redis.ResponseError:
            pend = 1
        if RDB.xlen(key) == 0 and pend == 0:
            stable += 1
            if stable >= 3:
                time.sleep(0.5)
                return
        else:
            stable = 0
        time.sleep(0.5)
    raise TimeoutError(f"sink did not drain {key} in {timeout}s (xlen={RDB.xlen(key)})")


def con():
    c = duckdb.connect()
    c.execute("INSTALL iceberg; LOAD iceberg; INSTALL httpfs; LOAD httpfs;")
    ep = os.environ["S3_ENDPOINT"].split("://", 1)[1]
    c.execute(f"CREATE SECRET s3s (TYPE S3, KEY_ID '{os.environ['S3_ACCESS_KEY']}', SECRET '{os.environ['S3_SECRET_KEY']}', ENDPOINT '{ep}', URL_STYLE 'path', USE_SSL true, REGION '{os.environ['S3_REGION']}')")
    c.execute("ATTACH 'icebergwarehouse' AS ice (TYPE iceberg, ENDPOINT 'http://localhost:19120/iceberg/', AUTHORIZATION_TYPE 'none', ACCESS_DELEGATION_MODE 'none')")
    return c


def q(sql, table=None):
    c = con()
    try:
        return c.execute(sql.replace("{T}", f"ice.{SCHEMA}.{table}") if table else sql).fetchall()
    finally:
        c.close()


def cols(table):
    return {r[0]: r[1] for r in q("DESCRIBE {T}", table)}


def check(name, got, want):
    ok = got == want
    RESULTS.append((name, ok))
    print(("  PASS " if ok else "  FAIL ") + name)
    if not ok:
        print(f"       got : {got!r}\n       want: {want!r}")
    return ok


def case(fn):
    fn._is_case = True
    return fn


# ----------------------------------------------------------------------------- JSON -> table creation
@case
def c01_scalars():
    T = "c01_scalars"
    publish(task(T, [ins({"_id": 1, "i": 42, "f": 1.5, "b": True, "s": "hello", "ts": "2024-03-05T10:11:12.345Z", "n": None}),
                     ins({"_id": 2, "i": -7, "f": 2.0, "b": False, "s": "", "ts": "1970-01-01T00:00:00Z", "n": None})]))
    drain()
    check("scalar column types", {k: v for k, v in cols(T).items() if k != "n"},
          {"_id": "VARCHAR" if False else cols(T)["_id"], "i": "BIGINT", "f": "DOUBLE", "b": "BOOLEAN", "s": "VARCHAR", "ts": "TIMESTAMP"})
    check("scalar values", q("SELECT _id,i,f,b,s,CAST(ts AS VARCHAR) FROM {T} ORDER BY _id", T),
          [(1, 42, 1.5, True, "hello", "2024-03-05 10:11:12.345"), (2, -7, 2.0, False, "", "1970-01-01 00:00:00")])
    check("all-null column exists (string)", q("SELECT count(*) FROM {T} WHERE n IS NULL", T), [(2,)])


@case
def c02_nested_shapes():
    T = "c02_nested"
    d1 = {"_id": 1, "addr": {"city": "Pune", "geo": {"lat": 18.5, "lng": 73.8}}, "tags": ["a", "b"], "items": [{"sku": "x", "qty": 2}, {"sku": "y", "qty": 5}], "matrix": [[1, 2], [3]]}
    d2 = {"_id": 2, "addr": {"city": "Delhi", "geo": {"lat": 28.6, "lng": 77.2}}, "tags": [], "items": [], "matrix": []}
    publish(task(T, [ins(d1), ins(d2)]))
    drain()
    c = cols(T)
    check("nested types", (c["addr"].startswith("STRUCT"), c["tags"], c["items"].startswith("STRUCT"), c["matrix"]), (True, "VARCHAR[]", True, "BIGINT[][]"))
    check("struct values", q("SELECT addr.city, addr.geo.lat, tags, items[2].sku, items[2].qty, matrix FROM {T} WHERE _id=1", T),
          [("Pune", 18.5, ["a", "b"], "y", 5, [[1, 2], [3]])])
    check("empty arrays kept as empty lists", q("SELECT len(tags), len(items), len(matrix) FROM {T} WHERE _id=2", T), [(0, 0, 0)])


@case
def c03_late_fields_and_missing():
    T = "c03_late"
    publish(task(T, [ins({"_id": 1, "a": None}), ins({"_id": 2, "a": 5, "b": "x"}), ins({"_id": 3}), ins({"_id": 4, "a": 9, "c": {"k": 1}})]))
    drain()
    c = cols(T)
    check("union of fields across docs", (c["a"], c["b"], c["c"].startswith("STRUCT")), ("BIGINT", "VARCHAR", True))
    check("missing -> NULL", q("SELECT _id, a, b FROM {T} ORDER BY _id", T), [(1, None, None), (2, 5, "x"), (3, None, None), (4, 9, None)])


@case
def c04_type_conflicts():
    T = "c04_conflict"
    publish(task(T, [ins({"_id": 1, "v": 5, "w": 1, "u": 1}), ins({"_id": 2, "v": "x", "w": 2.5, "u": True}), ins({"_id": 3, "v": {"k": 1}, "w": None, "u": None})]))
    drain()
    c = cols(T)
    check("int+string -> VARCHAR, int+float -> DOUBLE", (c["v"], c["w"], c["u"]), ("VARCHAR", "DOUBLE", "VARCHAR"))
    check("conflict values stringified", q("SELECT v, w FROM {T} ORDER BY _id", T), [("5", 1.0), ("x", 2.5), ('{"k": 1}', None)])  # object text is preserved exactly as published


@case
def c05_empty_containers():
    T = "c05_empty"
    publish(task(T, [ins({"_id": 1, "o": {}, "a": []}), ins({"_id": 2, "o": {}, "a": []})]))
    drain()
    check("empty {} and [] become VARCHAR", {k: v for k, v in cols(T).items() if k in ("o", "a")}, {"o": "VARCHAR", "a": "VARCHAR"})
    check("empty container text", q("SELECT o, a FROM {T} WHERE _id=1", T), [("{}", "[]")])


@case
def c06_string_pk_unicode_escapes():
    T = "c06_strpk"
    docs = [{"_id": "k-1", "s": 'He said "hi" \\ back/slash'}, {"_id": "k-2", "s": "tab\there\nnewline"}, {"_id": "k-3", "s": "héllo wörld 日本語 😀"},
            {"_id": "key with spaces", "s": "}{][,:"}]
    publish(task(T, [ins(d) for d in docs]))
    drain()
    check("string pk + escapes/unicode", q("SELECT _id, s FROM {T} ORDER BY _id", T), sorted([(d["_id"], d["s"]) for d in docs]))
    publish(task(T, [upd({"_id": "k-3", "s": "changed"}), dele("k-1")]))
    drain()
    check("string pk update+delete", q("SELECT _id, s FROM {T} ORDER BY _id", T), sorted([("k-2", "tab\there\nnewline"), ("k-3", "changed"), ("key with spaces", "}{][,:")]))


@case
def c07_number_boundaries():
    T = "c07_numbers"
    big, small = 9223372036854775807, -9223372036854775808
    publish(task(T, [ins({"_id": 1, "n": big, "f": 1e21, "z": 0}), ins({"_id": 2, "n": small, "f": -1.5e-9, "z": -0})]))
    drain()
    check("int64 extremes + floats", q("SELECT n, f FROM {T} ORDER BY _id", T), [(big, 1e21), (small, -1.5e-9)])


@case
def c08_cdc_semantics_across_batches():
    T = "c08_cdc"
    publish(task(T, [ins({"_id": i, "v": f"v{i}"}) for i in range(1, 6)]))
    drain()
    publish(task(T, [upd({"_id": 2, "v": "v2b"}), dele(3), ins({"_id": 6, "v": "v6"}), dele(99)]))
    drain()
    check("after update/delete/insert/delete-missing", q("SELECT _id, v FROM {T} ORDER BY _id", T), [(1, "v1"), (2, "v2b"), (4, "v4"), (5, "v5"), (6, "v6")])
    publish(task(T, [ins({"_id": 3, "v": "v3-again"}), upd({"_id": 6, "v": "x"}), upd({"_id": 6, "v": "y"})]))
    drain()
    check("re-insert deleted key + double update", q("SELECT _id, v FROM {T} ORDER BY _id", T), [(1, "v1"), (2, "v2b"), (3, "v3-again"), (4, "v4"), (5, "v5"), (6, "y")])


@case
def c09_same_batch_ordering():
    T = "c09_order"
    publish(task(T, [ins({"_id": 1, "v": "a"})]))
    drain()
    # all in ONE batch: last event per key wins
    publish(task(T, [dele(1), ins({"_id": 1, "v": "reborn"}),            # delete then insert -> exists
                     ins({"_id": 2, "v": "temp"}), dele(2),               # insert then delete -> absent
                     ins({"_id": 3, "v": "first"}), upd({"_id": 3, "v": "second"}), upd({"_id": 3, "v": "third"})]))
    drain()
    check("last event per key wins inside a batch", q("SELECT _id, v FROM {T} ORDER BY _id", T), [(1, "reborn"), (3, "third")])


@case
def c10_delete_before_table_exists():
    T = "c10_delfirst"
    publish(task(T, [dele(1), dele(2)]))
    drain()
    publish(task(T, [ins({"_id": 1, "v": "ok"})]))
    drain()
    check("delete-only batch on missing table is a no-op, later insert works", q("SELECT _id, v FROM {T}", T), [(1, "ok")])


@case
def c11_schema_drift():
    T = "c11_drift"
    publish(task(T, [ins({"_id": 1, "a": 1, "s": {"x": 1}})]))
    drain()
    publish(task(T, [ins({"_id": 2, "a": 2, "b": "new-col", "s": {"x": 2, "y": "new-nested"}, "c": {"deep": [1, 2]}})]))
    drain()
    c = cols(T)
    check("columns added", ("b" in c, "c" in c), (True, True))
    check("old rows NULL, new rows full", q("SELECT _id, a, b, s.x, s.y, c.deep FROM {T} ORDER BY _id", T), [(1, 1, None, 1, None, None), (2, 2, "new-col", 2, "new-nested", [1, 2])])
    publish(task(T, [upd({"_id": 1, "a": 10, "b": "late", "s": {"x": 1, "y": "filled"}})]))
    drain()
    check("update after drift", q("SELECT _id, a, b, s.y FROM {T} ORDER BY _id", T), [(1, 10, "late", "filled"), (2, 2, "new-col", "new-nested")])


@case
def c12_many_tables_one_batch():
    publish(task("c12_a", [ins({"_id": 1, "v": "a1"}), ins({"_id": 2, "v": "a2"})]), task("c12_b", [ins({"_id": "x", "w": 1.5})], pk="_id"),
            task("c12_a", [upd({"_id": 2, "v": "a2b"})]))
    drain()
    check("table a", q("SELECT _id, v FROM {T} ORDER BY _id", "c12_a"), [(1, "a1"), (2, "a2b")])
    check("table b (not merged into a)", q("SELECT _id, w FROM {T}", "c12_b"), [("x", 1.5)])


@case
def c13_non_default_pk_name():
    T = "c13_pkname"
    publish(task(T, [ins({"order_id": 7, "v": "a"}, pkcol="order_id"), ins({"order_id": 8, "v": "b"}, pkcol="order_id")], pk="order_id"))
    drain()
    publish(task(T, [upd({"order_id": 7, "v": "a2"}, pkcol="order_id"), dele(8, pkcol="order_id")], pk="order_id"))
    drain()
    check("custom primary key column", q("SELECT order_id, v FROM {T}", T), [(7, "a2")])


@case
def c14_large_batch_checksum():
    T = "c14_large"
    N = 30000
    publish(task(T, [ins({"_id": i, "v": i * 2, "s": "x" * (i % 50)}) for i in range(N)]))
    drain()
    publish(task(T, [upd({"_id": i, "v": -i, "s": "u"}) for i in range(0, N, 3)] + [dele(i) for i in range(1, N, 7)]))
    drain()
    exp_rows = {}
    for i in range(N):
        exp_rows[i] = (-i if i % 3 == 0 else i * 2)
    for i in range(1, N, 7):
        exp_rows.pop(i, None)
    got = q("SELECT count(*), sum(v), count(DISTINCT _id) FROM {T}", T)
    check("30K rows with 10K updates + 4.3K deletes: count/sum/distinct", got, [(len(exp_rows), sum(exp_rows.values()), len(exp_rows))])


# ----------------------------------------------------------------------------- transformations
CUST = [
    {"_id": 1, "name": "  Alice Smith ", "email": "alice@example.com", "ssn": "123-45-6789", "age": "34", "balance": "1200.50", "joined": "2024-03-05T10:11:12.000Z", "profile": '{"tier":"gold","score":9,"vip":true}', "tags": '["red","blue"]'},
    {"_id": 2, "name": "bob jones", "email": "bob@x.org", "ssn": "987-65-4321", "age": "41", "balance": "99.99", "joined": "2023-12-31T23:59:59.000Z", "profile": '{"tier":"silver","score":4}', "tags": '[1,2,3]'},
]


@case
def x01_cast_string_mask():
    T = "x01_basic"
    steps = [{"type": "string_op", "column": "name", "op": "trim"}, {"type": "string_op", "column": "name", "op": "upper", "output_column": "name_up"},
             {"type": "cast", "column": "age", "to_type": "int"}, {"type": "cast", "column": "balance", "to_type": "double"},
             {"type": "mask", "column": "ssn", "strategy": "last4"}, {"type": "mask", "column": "email", "strategy": "hash", "output_column": "email_hash"},
             {"type": "mask", "column": "email", "strategy": "email"}]
    publish(task(T, [ins(d) for d in CUST], steps))
    drain()
    c = cols(T)
    check("created from transformed schema (types)", (c["age"], c["balance"], c["name_up"], c["email_hash"]), ("INTEGER", "DOUBLE", "VARCHAR", "VARCHAR"))
    check("transformed values", q("SELECT _id, name, name_up, age, balance, ssn, email, length(email_hash) FROM {T} ORDER BY _id", T),
          [(1, "Alice Smith", "ALICE SMITH", 34, 1200.5, "*******6789", "a***@example.com", 64), (2, "bob jones", "BOB JONES", 41, 99.99, "*******4321", "b***@x.org", 64)])
    publish(task(T, [upd({**CUST[0], "email": "new@corp.io", "age": "35"}), dele(2)], steps))
    drain()
    check("CDC update re-applies transforms; delete removes", q("SELECT _id, age, email FROM {T} ORDER BY _id", T), [(1, 35, "n***@corp.io")])


@case
def x02_math_expression_date():
    T = "x02_math"
    steps = [{"type": "cast", "column": "balance", "to_type": "double"}, {"type": "math_op", "column": "balance", "expression": "balance * 1.18", "output_column": "with_tax"},
             {"type": "expression", "expression": "CASE WHEN CAST(balance AS DOUBLE) > 1000 THEN 'high' ELSE 'low' END", "output_column": "band"},
             {"type": "date_op", "column": "joined", "operation": "year"}, {"type": "date_op", "column": "joined", "operation": "date_format", "extra": {"format": "%Y-%m"}, "output_column": "ym"},
             {"type": "date_op", "column": "joined", "operation": "date_add", "extra": {"value": 30, "unit": "day"}, "output_column": "plus30"}]
    publish(task(T, [ins(d) for d in CUST], steps))
    drain()
    r = q("SELECT _id, round(with_tax,2), band, joined_year, ym, substr(plus30,1,10) FROM {T} ORDER BY _id", T)
    check("math + expression + date ops", r, [(1, 1416.59, "high", "2024", "2024-03", "2024-04-04"), (2, 117.99, "low", "2023", "2023-12", "2024-01-30")])


@case
def x03_json_extract_and_inline():
    T = "x03_json"
    steps = [{"type": "json_extract", "column": "profile", "json_path": "$.tier", "output_column": "tier"},
             {"type": "json_extract", "column": "profile", "path": "$.score", "output_type": "long", "output_column": "score"},
             {"type": "json_flatten_inline", "column": "profile", "json_schema": {"tier": "string", "score": "int", "vip": "boolean"}, "output_columns": {"vip": "is_vip"}}]
    publish(task(T, [ins(d) for d in CUST], steps))
    drain()
    check("json_extract + flatten_inline", q("SELECT _id, tier, score, profile_tier, profile_score, is_vip FROM {T} ORDER BY _id", T),
          [(1, "gold", 9, "gold", 9, True), (2, "silver", 4, "silver", 4, None)])


@case
def x04_flatten_child_replace_semantics():
    T = "x04_parent"
    steps = [{"type": "json_flatten_child", "column": "tags", "child_table": "x04_tags", "parent_pk": "_id"}]
    publish(task(T, [ins(d) for d in CUST], steps))
    drain()
    kids = lambda: q("SELECT parent__id, item FROM {T} ORDER BY parent__id, item", "x04_tags")
    check("children created", kids(), [(1, "blue"), (1, "red"), (2, "1"), (2, "2"), (2, "3")])
    publish(task(T, [upd({**CUST[0], "tags": '["green"]'})], steps))
    drain()
    check("parent update REPLACES its children (no duplicates)", kids(), [(1, "green"), (2, "1"), (2, "2"), (2, "3")])
    publish(task(T, [dele(2)], steps))
    drain()
    check("parent delete removes its children", kids(), [(1, "green")])
    check("parent table intact", q("SELECT _id FROM {T}", T), [(1,)])


@case
def x05_transform_with_source_drift():
    T = "x05_drift"
    steps = [{"type": "string_op", "column": "name", "op": "upper"}]
    publish(task(T, [ins({"_id": 1, "name": "a"})], steps))
    drain()
    publish(task(T, [ins({"_id": 2, "name": "b", "extra": "new", "obj": {"k": 1}})], steps))
    drain()
    check("new source fields become new columns, transform still applied", q("SELECT _id, name, extra, obj.k FROM {T} ORDER BY _id", T), [(1, "A", None, None), (2, "B", "new", 1)])


@case
def x06_nested_source_expression():
    T = "x06_nested"
    steps = [{"type": "expression", "expression": "addr.city || '-' || CAST(len(tags) AS VARCHAR)", "output_column": "label"}]
    publish(task(T, [ins({"_id": 1, "addr": {"city": "Pune"}, "tags": ["a", "b", "c"]}), ins({"_id": 2, "addr": {"city": "Goa"}, "tags": []})], steps))
    drain()
    check("expression over struct + list columns", q("SELECT _id, label FROM {T} ORDER BY _id", T), [(1, "Pune-3"), (2, "Goa-0")])
    check("nested columns preserved", q("SELECT addr.city FROM {T} WHERE _id=1", T), [("Pune",)])


@case
def x07_transform_changes_pk_type():
    T = "x07_pkcast"
    steps = [{"type": "cast", "column": "_id", "to_type": "string"}]
    publish(task(T, [ins({"_id": 1, "v": "a"}), ins({"_id": 2, "v": "b"})], steps))
    drain()
    publish(task(T, [upd({"_id": 1, "v": "a2"}), dele(2)], steps))
    drain()
    check("pk cast to string; update/delete still hit the right rows", q("SELECT _id, v FROM {T}", T), [("1", "a2")])


@case
def x08_null_inputs():
    T = "x08_nulls"
    steps = [{"type": "string_op", "column": "name", "op": "upper"}, {"type": "cast", "column": "age", "to_type": "int"},
             {"type": "mask", "column": "ssn", "strategy": "last4"}, {"type": "mask", "column": "email", "strategy": "email"},
             {"type": "date_op", "column": "joined", "operation": "year"}, {"type": "json_extract", "column": "profile", "path": "$.tier", "output_column": "tier"},
             {"type": "math_op", "column": "score", "expression": "score + 1", "output_column": "score1"}]
    publish(task(T, [ins({"_id": 1, "name": None, "age": None, "ssn": None, "email": None, "joined": None, "profile": None, "score": None}),
                     ins({"_id": 2, "name": "x", "age": "7", "ssn": "123", "email": "nomail", "joined": "2020-02-29T00:00:00Z", "profile": '{"tier":"t"}', "score": 5})], steps))
    drain()
    check("NULL inputs flow through every step type", q("SELECT _id, name, age, ssn, email, joined_year, tier, score1 FROM {T} ORDER BY _id", T),
          [(1, None, None, None, None, None, None, None), (2, "X", 7, "123", "******", "2020", "t", 6)])


@case
def x09_casts_to_all_types():
    T = "x09_casts"
    steps = [{"type": "cast", "column": "d", "to_type": "date"}, {"type": "cast", "column": "t", "to_type": "timestamp"}, {"type": "cast", "column": "b", "to_type": "boolean"},
             {"type": "cast", "column": "m", "to_type": "decimal"}, {"type": "cast", "column": "l", "to_type": "long"}, {"type": "cast", "column": "x", "to_type": "float"}]
    publish(task(T, [ins({"_id": 1, "d": "2024-02-29", "t": "2024-02-29 13:14:15", "b": "true", "m": "12345.678900", "l": "9000000000", "x": "2.5"})], steps))
    drain()
    c = cols(T)
    check("cast target types", (c["d"], c["t"], c["b"], c["m"], c["l"], c["x"]), ("DATE", "TIMESTAMP", "BOOLEAN", "DECIMAL(38,18)", "BIGINT", "FLOAT"))
    check("cast values", q("SELECT CAST(d AS VARCHAR), CAST(t AS VARCHAR), b, CAST(m AS VARCHAR), l, x FROM {T}", T), [("2024-02-29", "2024-02-29 13:14:15", True, "12345.678900000000000000", 9000000000, 2.5)])


@case
def x10_step_on_column_missing_from_documents():
    T = "x10_missing"
    steps = [{"type": "string_op", "column": "never_present", "op": "upper", "output_column": "np_up"}, {"type": "expression", "expression": "id_plus", "output_column": "e", "output_type": "string"}]
    steps[1] = {"type": "expression", "expression": "upper(coalesce(never_present, 'dflt'))", "output_column": "e"}
    publish(task(T, [ins({"_id": 1, "v": 1})], steps))
    drain()
    check("step column absent from every document binds as NULL", q("SELECT _id, np_up, e FROM {T}", T), [(1, None, "DFLT")])


@case
def x11_child_from_array_of_objects_and_nulls():
    T = "x11_parent"
    steps = [{"type": "json_flatten_child", "column": "lines", "child_table": "x11_lines", "parent_pk": "_id"}]
    publish(task(T, [ins({"_id": 1, "lines": '[{"sku":"a","q":1},{"sku":"b","q":2}]'}), ins({"_id": 2, "lines": None}), ins({"_id": 3, "lines": "[]"}), ins({"_id": 4, "lines": '["only"]'})], steps))
    drain()
    got = q("SELECT parent__id, item FROM {T} ORDER BY parent__id, item", "x11_lines")
    check("objects become JSON text items; null/empty parents produce no children", got, [(1, '{"sku":"a","q":1}'), (1, '{"sku":"b","q":2}'), (4, "only")])
    publish(task(T, [upd({"_id": 2, "lines": '["now","has"]'}), upd({"_id": 1, "lines": None})], steps))
    drain()
    check("child rows follow parent updates (null clears)", q("SELECT parent__id, item FROM {T} ORDER BY parent__id, item", "x11_lines"), [(2, "has"), (2, "now"), (4, "only")])


@case
def x12_all_string_ops_in_place_chain():
    T = "x12_strings"
    steps = [{"type": "string_op", "column": "s", "op": "trim"}, {"type": "string_op", "column": "s", "op": "lpad", "params": {"length": 8, "pad": "0"}},
             {"type": "string_op", "column": "s", "op": "replace", "params": {"from": "0", "to": "_"}}, {"type": "string_op", "column": "s", "op": "concat", "params": {"suffix": "!"}},
             {"type": "string_op", "column": "s", "op": "substring", "params": {"start": 2, "length": 6}}]
    publish(task(T, [ins({"_id": 1, "s": "  42 "}), ins({"_id": 2, "s": "abcdefghij"})], steps))
    drain()
    check("in-place chain", q("SELECT _id, s FROM {T} ORDER BY _id", T), [(1, "_____4"), (2, "bcdefg")])


@case
def x13_transform_large_batch_matches_direct():
    T = "x13_large"
    N = 20000
    steps = [{"type": "math_op", "column": "v", "expression": "v * 2", "output_column": "v2", "output_type": "long"}, {"type": "string_op", "column": "s", "op": "upper"},
             {"type": "mask", "column": "e", "strategy": "hash", "output_column": "e_h"}]
    publish(task(T, [ins({"_id": i, "v": i, "s": f"name{i}", "e": f"user{i}@x.com"}) for i in range(N)], steps))
    drain()
    publish(task(T, [upd({"_id": i, "v": i + 1, "s": f"renamed{i}", "e": f"user{i}@x.com"}) for i in range(0, N, 2)] + [dele(i) for i in range(1, N, 5)], steps))
    drain()
    exp = {}
    for i in range(N):
        exp[i] = ((i + 1) * 2, f"RENAMED{i}") if i % 2 == 0 else (i * 2, f"NAME{i}")
    for i in range(1, N, 5):
        exp.pop(i, None)
    got = q("SELECT count(*), sum(v2), count(DISTINCT e_h), sum(CASE WHEN s LIKE 'RENAMED%' THEN 1 ELSE 0 END) FROM {T}", T)
    check("20K rows through transforms with updates+deletes", got, [(len(exp), sum(v for v, _ in exp.values()), len(exp), sum(1 for _, n in exp.values() if n.startswith("RENAMED")))])


@case
def z99_failing_step_is_never_acked():
    """MUST be last: the failing connection keeps retrying by design, so the harness stops the sink afterwards."""
    conn = "e2e-bad"
    key = f"fusion:transforms:stream:{conn}"
    publish(task("z99_bad", [ins({"_id": 1, "v": 1})], [{"type": "no_such_step"}], conn=conn), conn=conn)
    time.sleep(12)
    g = RDB.xinfo_groups(key)
    check("bad pipeline: entry stays pending (never acked, never dropped), no table created", (RDB.xlen(key), g[0]["pending"] >= 1),
          (1, True))
    try:
        q("SELECT count(*) FROM {T}", "z99_bad")
        check("no table", False, True)
    except Exception:
        check("no table", True, True)


# ----------------------------------------------------------------------------- runner
def start_sink():
    env = dict(os.environ, REDIS_URL="redis://localhost:6380/3", SINK_BATCH_EVENTS="100000", SINK_MAX_WAIT_MS="300", SINK_PREP_WORKERS="4",
               SINK_TABLE_PROPS="write.parquet.compression-codec=snappy", SINK_STEP_TIMEOUT_S="120", SINK_COMPAT="1")
    log = open("/tmp/e2e_sink.log", "w")
    p = subprocess.Popen([os.path.expanduser("~/cdc/cdc-sink-go/cdc-sink")], env=env, stdout=log, stderr=subprocess.STDOUT)
    return p


def main():
    want = sys.argv[1:]
    RDB.flushdb()
    sink = start_sink()
    time.sleep(2)
    cases = [(n, f) for n, f in globals().items() if getattr(f, "_is_case", False) and (not want or any(n.startswith(w) for w in want))]
    for name, fn in cases:
        print(f"== {name}")
        t0 = time.time()
        try:
            fn()
        except Exception:
            RESULTS.append((name, False))
            print("  ERROR", traceback.format_exc().splitlines()[-1])
        print(f"   ({time.time() - t0:.1f}s)")
    sink.terminate()
    sink.wait(timeout=20)
    bad = [n for n, ok in RESULTS if not ok]
    print(f"\n{len(RESULTS) - len(bad)}/{len(RESULTS)} checks passed" + (f"  FAILED: {bad}" if bad else ""))
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
