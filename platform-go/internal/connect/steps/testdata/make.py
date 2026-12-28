"""Writes python.json: what transform-worker/engine.py gives for many steps and values.

Run it in the image of the transform worker, which has the DuckDB version that counts:
  docker run --rm -m 1500m -v "$PWD:/data" --entrypoint python <transform-worker image> /data/make.py
"""
import datetime as dt
import decimal
import json
import logging
import math
import sys

sys.path.insert(0, "/app")
import pyarrow as pa  # noqa: E402
import sandbox  # noqa: E402
from engine import DuckDBTransformEngine  # noqa: E402

logging.disable(logging.CRITICAL)
engine = DuckDBTransformEngine()

ARROW = {"boolean": pa.bool_(), "int": pa.int32(), "long": pa.int64(), "float": pa.float32(), "double": pa.float64(), "date": pa.date32(),
         "time": pa.time64("us"), "timestamp": pa.timestamp("us"), "timestamptz": pa.timestamp("us", tz="UTC"), "string": pa.string(),
         "struct": pa.string(), "list": pa.string()}


def arrow(col):
    if col["type"] == "decimal":
        return pa.decimal128(col["precision"], col["scale"])
    return ARROW[col["type"]]


def shown(v):
    if isinstance(v, float) and not math.isfinite(v):
        return str(v)
    if isinstance(v, dt.datetime):
        return v.replace(tzinfo=None).isoformat(sep=" ")
    if isinstance(v, (dt.date, dt.time)):
        return v.isoformat()
    if isinstance(v, decimal.Decimal):
        return format(v, "f")
    return v


def run(case):
    schema = pa.schema([(c["name"], arrow(c)) for c in case["columns"]])

    def go(rows):
        out, _, types = engine.execute_pipeline([dict(zip(schema.names, r)) for r in rows], case["steps"], schema=schema)
        return [f.name for f in types], [str(f.type) for f in types], [[shown(v) for v in r.values()] for r in out]

    try:
        case["names"], case["types"], case["out"] = go(case["rows"])
        return case
    except Exception:
        case["out"] = []
    for r in case["rows"]:
        try:
            case["names"], case["types"], one = go([r])
            case["out"].append(one[0])
        except Exception as e:
            case["out"].append(None)
            case["why"] = str(e)[:150]
    return case


COLS = {
    "b": {"type": "boolean"}, "i": {"type": "int"}, "l": {"type": "long"}, "f": {"type": "float"}, "d": {"type": "double"},
    "n": {"type": "decimal", "precision": 12, "scale": 2}, "w": {"type": "decimal", "precision": 38, "scale": 10},
    "day": {"type": "date"}, "tm": {"type": "time"}, "ts": {"type": "timestamp"}, "tz": {"type": "timestamptz"}, "s": {"type": "string"},
    "j": {"type": "struct"},
}
for name, c in COLS.items():
    c["name"] = name
PARSED = ["2026-12-24abc", "2026-12-2", "2026-12", "2026", "20261224", "2026-12/24", "2026 12 24", "2026.12.24", "12/24/2026", "2026-12-24\n", "2026-12-24T", "2026-12-24 10:15:30 ", "2026-12-24 10:15:30abc", "2026-12-24 10:15:30+5", "2026-12-24 10:15:30 +02:00", "2026-12-24 24:00:00", "2026-12-24 24:00:01", "2026-12-24 25:00:00", "2026-12-24 10:60:00", "2026-12-24 1:2:3", "\t2026-12-24", "2026-12-24\t10:15:30", "2026-12-24_10:15:30", "2026-12-24 10:15:30-02", "2026-12-24 10:15:30-02:30", "2026-12-24 10:15:30+02:3", "2026-12-24 10:15:30Z ", "2026-12-24 10:15:30z", "2026-12-24t10:15:30", "2026-12-24 10:15:30.5Z", "2026-12-24 10:15:30.123456789", "2026-1-5 1:2:3.5", "2026-12-24 10:15:30,5", "2026-012-24", "2026-12-024", "99-1-1", "2026-0-1", "2026-12-0", "2026-12-24 10:15:30+15:00", "2026-12-24 10:15:30 GMT", "2026-12-24 10:15:30 utc", "2026-12-24 10:15:30UTC", "2026-12-24 10:15:30 UTC ", "2026-12-24 10:15:30Z UTC", "2026-12-24 10:15:30+02 UTC", "2026-12-24 1000:15:30", "epoch", " epoch", "infinity", "2026-12-24  ", "2026--12-24", "2026-12-24 10:15:30.", "2026-12-24 010:15:30", "2024-2-29", "2023-2-29", "10000-1-1", "1__000", "_1", "1_", "1_.5", "1._5", "1_0.5_5", "0x1F", "0X1f", "0x1_F", "0b101", "0o17", "-0x10", " 0x10 ", "1_0e1", "1e1_0", "-nan", "+inf", "-inf", " inf ", "-1e400", "1 2", "1,5", "+", "+.5", "-.5", ".", "1e", "0x", "1.55e1", "\n3\t", "--1", "2147483647.4", "2147483647.5", "1e-400", "1e-5000", "00", "-0", "0.4999999999999999999999", "1e20", "99999999999999999999", "TRUE ", "True", " t", "1.0", "2", "tRuE", "T", "on"]
VALUES = {
    "b": [True, False, None],
    "i": [0, 1, -1, 7, 2147483647, -2147483648, None],
    "l": [0, 42, -5, 2147483648, 9223372036854775807, -9223372036854775808, 9007199254740993, None],
    "f": [0.0, 1.5, 2.5, -2.5, 3.4e38, 1e-7, 16777217.0, 0.1, 1234567.875, None],
    "d": [0.0, -0.0, 1.0, 0.5, 1.5, 2.5, -2.5, 0.1, 1e15, 1e16, 123456789012345680.0, 1e-4, 1e-5, 1.7976931348623157e308, 5e-324, 3e9,
          2147483647.4, 1e300, 1 / 3, 100.0, None],
    "n": ["0.00", "19.90", "-19.95", "0.05", "2.50", "-2.50", "1234567890.12", "7", None],
    "w": ["0", "1.0000000001", "12345678901234567890.1234567891", "-9999999999999999999999999999.9999999999", "0.5", "900719925474099.3", None],
    "day": ["2026-12-24", "1970-01-01", "1969-12-31", "2024-02-29", "0001-01-01", "9999-12-31", None],
    "tm": ["10:15:30.123456", "00:00:00", "23:59:59.5", None],
    "ts": ["2026-12-24T10:15:30.123456", "2024-01-31 23:59:59", "1969-12-31T23:59:59.5", "1970-01-01T00:00:00", "2024-02-29T12:00:00.100", None],
    "tz": ["2026-12-24T10:15:30.123456+00:00", "1969-12-31T23:59:59+00:00", None],
    "s": ["", "a", "abcd", "abcde", "Hello World", "  padded  ", "\ttab\t", "\u00a0nbsp\u00a0", "ann.lee@example.com", "@x", "no-at",
          "\u00e9\u00e0\u00fc\u00df\u0130\u0131", "\u65e5\u672c\u8a9e\u30c6\u30b9\u30c8", "\U0001f468\u200d\U0001f469\u200d\U0001f467 ok", "it's", "x%y_z", "a\nb",
          "1", "0", "42", " 42 ", "-7", "+7", "1.5", "2.5", "-2.5", "1.49", "1e3", "12e-1", "2147483648", "9223372036854775808", "0x10", "1_000",
          "abc1", "1.", ".5", "-", "true", "FALSE", "t", "F", "yes", "no", "nan", "inf", "Infinity", "1e400", "3.4e39", "0.1", "007",
          "2026-12-24", "2026-12-24 10:15:30", "2026-12-24T10:15:30.1234567", "2026-12-24T10:15:30Z", "2026-12-24 10:15:30+02:00", "2026-12-24 10:15:30+02",
          "2026-02-30", "2026-1-5", "24.12.2026", " 2026-12-24 ", "2026-12-24 10:15", None] + PARSED,
    "j": [{"a": 1, "b": "x", "c": [1, 2, {"d": None}], "n": 1.50, "t": True, "z": None, "big": 1e20, "u": "\u00e9\u0001\n\"q\"/<&>"}, {"a": "12", "b": {"c": 1.0}, "n": 1e16},
          {}, [1, 2, 3], None, {"a": 1.5, "n": 0.00001, "t": False}, {"a": "x", "n": 123456789012345678, "t": "true"}, {"n": 1e-7, "a": True}],
}
CASES = []


def add(cols, steps, rows=None, refused=False):
    cols = cols.split()
    if rows is None:
        rows = [[v] for v in VALUES[cols[0]]]
    steps = steps if isinstance(steps, list) else [steps]
    CASES.append({"columns": [COLS[c] for c in cols], "steps": steps, "rows": rows, "refused": refused})


# Casts of every type to every type, in place and to a new column.
for c in VALUES:
    for to in ("string", "int", "long", "double", "float", "boolean", "timestamp", "date"):
        bad = c == "tm" and to != "string"
        add(c, {"type": "cast", "column": c, "to_type": to}, refused=bad)
        add(c, {"type": "cast", "column": c, "to_type": to, "output_column": "o"}, refused=bad)
    for strategy in ("last4", "first4", "email", "hash", "null", "other"):
        text = c in ("s", "j")
        add(c, {"type": "mask", "column": c, "strategy": strategy}, refused=not text and strategy not in ("null", "other"))
        add(c, {"type": "mask", "column": c, "strategy": strategy, "output_column": "o"},
            refused=not text and strategy not in ("null", "other", "hash"))
    add(c, {"type": "string_op", "column": c, "op": "concat", "params": {"suffix": "'s"}, "output_column": "o"})
for typ in ("DECIMAL(12,2)", "DECIMAL(5,0)", "INTEGER", "DATE", "TIMESTAMP"):
    add("s", {"type": "expression", "expression": f"CAST(s AS {typ})", "output_column": "o", "output_type": "string"})
add("s", {"type": "mask", "column": "S"})
add("s", [{"type": "mask", "column": "s", "strategy": "hash"}, {"type": "string_op", "column": "s", "op": "upper"}])
add("i", [{"type": "cast", "column": "i", "to_type": "string"}, {"type": "mask", "column": "i", "strategy": "hash"}])

for op, params in [("upper", {}), ("lower", {}), ("trim", {}), ("ltrim", {}), ("rtrim", {}), ("substring", {}), ("substring", {"start": 0, "length": 3}),
                   ("substring", {"start": 2, "length": 3}), ("substring", {"start": "3", "length": "0"}), ("substring", {"start": -5, "length": 2}),
                   ("replace", {"from": "l", "to": "''"}), ("replace", {"from": "", "to": "x"}), ("replace", {}), ("replace", {"from": 1, "to": 2}),
                   ("concat", {"suffix": "_x"}), ("concat", {}), ("lpad", {"length": 6, "pad": "ab"}), ("rpad", {"length": 6, "pad": "ab"}), ("lpad", {}),
                   ("rpad", {"length": 0}), ("lpad", {"length": 30, "pad": ""}), ("rpad", {"length": 3, "pad": "\u65e5"})]:
    add("s", {"type": "string_op", "column": "s", "op": op, "params": params})
    add("s", {"type": "string_op", "column": "s", "operation": op, "extra": params, "output_column": "o"})
add("j", {"type": "string_op", "column": "j", "op": "trim"})
add("i", {"type": "string_op", "column": "i", "op": "upper"}, refused=True)

DATES = [("year", {}), ("month", {}), ("day", {}), ("hour", {}), ("minute", {}), ("epoch", {}), ("date_format", {}),
         ("date_format", {"format": "%Y/%m/%d %H:%M:%S.%f %y %b %B %a %A %j %I %p %% x"}), ("date_format", {"format": "%-d.%-m. %-H:%-M:%-S %-I"})]
DATES += [("date_add", {"value": v, "unit": u}) for v in (1, -13, "2") for u in ("DAY", "hour", "MINUTE", "seconds", "MONTH", "YEAR", "week")]
DATES += [("date_diff", {"unit": u, "other": "ts"}) for u in ("year", "month", "day", "hour", "minute", "second")]
pairs = [[a, b] for a in VALUES["ts"] for b in VALUES["ts"]]
for op, extra in DATES:
    add("ts", {"type": "date_op", "column": "ts", "operation": op, "extra": extra})
    if op == "date_diff":
        add("tz ts", {"type": "date_op", "column": "tz", "operation": op, "extra": extra}, [["2026-12-24T10:15:30+00:00", b] for b in VALUES["ts"]])
        add("day ts", {"type": "date_op", "column": "day", "operation": op, "extra": extra}, [["2025-03-01", b] for b in VALUES["ts"]])
    else:
        add("day", {"type": "date_op", "column": "day", "operation": op, "extra": extra, "output_column": "o"})
        add("tz", {"type": "date_op", "column": "tz", "operation": op, "extra": extra, "output_column": "o"})
        add("s", {"type": "date_op", "column": "s", "operation": op, "extra": extra, "output_column": "o"},
            [["2026-12-24"], ["2026-12-24 10:15:30"], ["2026-12-24T10:15:30Z"], ["x"], [None]])

for path in ("$", "$.a", "$.b", "$.c", "$.c[2].d", "$.c[1]", "$.c[9]", "$.b.c", "$.n", "$.t", "$.z", "$.big", "$.u", "$[1]", '$."a"', "$.none"):
    for as_type in ("string", "int", "long", "double", "float", "boolean", "date", "timestamp"):
        add("j", {"type": "json_extract", "column": "j", "json_path": path, "output_type": as_type, "output_column": "o"})
JTEXT = [['{"a": 1, "a": 2, "s": "\\u00e9 \\" \\/"}'], ["{"], [""], ["null"], ['"x"'], [" [1, 2.50, 1E2] "], [None], ['{"a": {"b" : [ 1 , 2 ]}}'], ['{"a": 01}']]
for path in ("$", "$.a", "$.s", "$[1]", "$[2]", "$.a.b"):
    add("s", {"type": "json_extract", "column": "s", "path": path}, JTEXT)
add("s", {"type": "json_extract", "column": "s", "json_path": "$.a[*]"}, JTEXT, refused=True)
add("j", {"type": "json_flatten_inline", "column": "j", "json_schema": {"a": "string", "n": "double", "t": "boolean", "none": "long"}, "output_columns": {"n": "amount"}},
    [[{"a": 1, "n": 2.5, "t": True}], [{"a": "x"}], [None], [{"a": None, "n": "7", "none": 12}]])

NUM = [["19.90", 3, 10, 2.5, "a", None], ["-7.35", -3, 9007199254740993, 0.0, "b", "x"], ["0.00", 0, 0, -1.25, "", ""], [None, None, None, None, None, None],
       ["9999999999.99", 2147483647, 9223372036854775807, 1e300, "Zed", "zed"]]
COLS["s2"] = {"type": "string", "name": "s2"}
MATH = ["n * 1.18", "n * 2", "n + 0.5", "n - i", "n / 3", "n + n", "n * n", "n * d", "n + d", "d / i", "d - l", "i * 1.18", "i + 1", "i * 2", "i - l", "l * 2", "l / 2",
        "i / 2", "i % 2", "l % 7", "i / 0", "d / 0", "i % 0", "-n", "-i", "-d + 1", "n * 0.1 * 0.1", "(n + 1) * (i - 2)", "1 + 2 * 3 - 4 / 2", "n * 1e2", "round(n * 1.18, 2)",
        "round(d, 1)", "round(d)", "round(n)", "round(n, 1)", "floor(n)", "ceil(n)", "floor(d)", "ceil(d)", "abs(n)", "abs(i)", "abs(d)", "abs(l)", "round(n / 3, 2)",
        "CAST(n AS DOUBLE) / 3", "n::DOUBLE * 100", "CAST(d AS INTEGER)", "CAST(s AS INTEGER)", "coalesce(n, 0)", "coalesce(n, i)", "ifnull(i, 5)", "nullif(i, 0)",
        "CASE WHEN n > 10 THEN n ELSE 0 END", "CASE WHEN i > 0 THEN i ELSE d END", "length(s) * 2", "n * 100000000000000000000", "CAST(n AS DECIMAL(5,1))", "CAST(d AS DECIMAL(12,3))",
        "CAST(i AS DECIMAL(4,2))", "1.10", ".5 + i", "i - 1 - 1", "- 2 + i", "2 * -i", "n - -1", "l + 1", "i * i", "CAST(s AS DOUBLE)"]
for e in MATH:
    cols = "n i l d s s2"
    for as_type in ("double", "string", "long"):
        add(cols, {"type": "math_op", "column": "n", "expression": e, "output_column": "o", "output_type": as_type}, NUM)
    add(cols, {"type": "math_op", "column": "n", "expression": e}, NUM)
EXPR = ["s", "upper(s)", "lower(s2)", "s || '-' || s2", "s || ' ' || upper(s2)", "concat(s, '-', s2, i)", "coalesce(s2, s, 'none')", "coalesce(s2, 'none')",
        "CASE WHEN s = 'a' THEN 'first' WHEN s < 'b' THEN 'early' ELSE 'late' END", "CASE s WHEN 'a' THEN 1 WHEN 'b' THEN 2 END", "CASE WHEN i > 0 AND d > 1 OR s = 'b' THEN 1 ELSE 0 END",
        "i > 0", "NOT i > 0", "n = 19.9", "n = 19.90", "n > i", "n <> 0", "i != 3", "i == 3", "l >= 10", "d <= 0", "d = 2.5", "n = d", "s = s2", "s IS NULL", "s2 IS NOT NULL",
        "i IN (3, 0)", "i NOT IN (3, 0)", "i IN (3, NULL)", "s IN ('a', 'b')", "n BETWEEN 0 AND 20", "i NOT BETWEEN 0 AND 5", "s LIKE 'Z%'", "s NOT LIKE '%e_'", "s LIKE '%'",
        "s = 'it''s'", "replace(s, 'e', 'E')", "substring(s, 1, 2)", "substr(s, 2)", "substring(s, 0, 2)", "left(s, 2)", "right(s, 2)", "right(s, 0)", "length(s)", "strlen(s)",
        "sha256(s)", "trim(s)", "CAST(i AS VARCHAR) || 'x'", "n::VARCHAR", "d::VARCHAR", "i::VARCHAR", "CAST(NULL AS VARCHAR)", "NULL", "'x'", "5", "1.50", "TRUE", "i IS NULL OR i > 0",
        "i > 0 AND s2 = 'x'", "nullif(s, '')", "CASE WHEN s IS NULL THEN 'none' ELSE s END", "NOT (s = 'a' AND i = 3)", "(i + 1) * 2 > 5", "i + 1 > 3 AND i < 100", "\"s\" || \"s2\"",
        "sha256(concat(s, s2))", "left(s, 1) || '***'", "CASE WHEN length(s) > 2 THEN '***' ELSE s END", "i = '3'", "'3' = i", "coalesce(i, 0) + 1", "l = i", "CAST(b_missing AS INT)"]
for e in EXPR:
    for as_type in ("string", "int", "boolean"):
        add("n i l d s s2", {"type": "expression", "column": "s", "expression": e, "output_column": "o", "output_type": as_type}, NUM, refused="b_missing" in e)
    add("n i l d s s2", {"type": "expression", "expression": e, "output_column": "s2"}, NUM, refused="b_missing" in e)
for e in ("year(ts)", "month(day)", "day(ts)", "hour(ts)", "ts > '2024-01-31'", "day = '2024-01-31'", "ts >= day", "CAST(ts AS DATE)", "ts::VARCHAR", "CAST('2026-01-01' AS DATE) > day",
          "CASE WHEN day IS NULL THEN ts ELSE CAST(day AS TIMESTAMP) END", "coalesce(day, CAST('2000-01-01' AS DATE))", "minute(ts) + 1"):
    for as_type in ("string", "timestamp", "date"):
        add("ts day", {"type": "expression", "expression": e, "output_column": "o", "output_type": as_type}, [[a, b] for a in VALUES["ts"] for b in VALUES["day"][:4] + [None]][:20])
for e in ("random()", "now()", "current_date", "s + 1", "i || s", "s > 5", "md5(s)", "s ILIKE 'a'", "(SELECT 1)", "1; DROP TABLE staging", "i +", "date '2026-01-01'", "count(*)", "s -- x",
          "1.5e", "i[1]", "CASE WHEN i THEN 1 END", "greatest(i, 2)", "x.y", "coalesce(i, 'x')"):
    add("n i l d s s2", {"type": "expression", "expression": e, "output_column": "o"}, NUM[:1], refused=True)
# Several steps after each other, and names that differ only in case.
add("n i l d s s2", [{"type": "math_op", "column": "n", "expression": "n * 1.18", "output_column": "gross"}, {"type": "expression", "expression": "round(gross, 2)", "output_column": "gross2", "output_type": "double"},
                     {"type": "mask", "column": "s", "strategy": "hash"}, {"type": "expression", "expression": "S || I::VARCHAR", "output_column": "Mix"}, {"type": "cast", "column": "i", "to_type": "string"},
                     {"type": "string_op", "column": "i", "op": "lpad", "params": {"length": 5, "pad": "0"}}, {"type": "expression", "expression": "'z'", "output_column": "MIX"}], NUM)

if __name__ == "__main__":
    with sandbox.engine(2, "1GB") as conn:
        every = pa.table({"c": [chr(i) for i in range(1, 0x110000) if not 0xD800 <= i <= 0xDFFF]})
        conn.register("every", every)
        letters = {name: [[ord(a), ord(b)] for a, b in conn.execute(f"SELECT c, {name}(c) FROM every WHERE {name}(c) != c").fetchall()]
                   for name in ("upper", "lower")}
        spaces = [ord(r[0]) for r in conn.execute("SELECT c FROM every WHERE trim(c) = ''").fetchall()]
    done = [run(c) for c in CASES]
    with open("/data/python.json", "w") as f:
        f.write('{"letters": ' + json.dumps(letters, separators=(",", ":")) + ',\n"spaces": ' + json.dumps(spaces) + ',\n"cases": [\n')
        f.write(",\n".join(json.dumps(c, separators=(",", ":")) for c in done) + "\n]}\n")
    print(len(done), "cases,", sum(o is None for c in done for o in c["out"]), "rows refused by Python")
