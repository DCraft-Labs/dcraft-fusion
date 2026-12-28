"""What the table guard lets through and what it refuses.

Start it with run.sh: it needs the parser that is in the QueryFlux image.
"""
import json
import os
import sys
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "guards"))
import tables_only  # noqa: E402

PEOPLE = "iceberg.lake.people"

REFUSED = {
    "duckdb": [
        # a function under any spelling
        "select getenv('X')", "select GetEnv('X')", "select \"getenv\"('X')", "select \"GETENV\" ('X')",
        "select getenv/**/('X')", "select system.main.getenv('X')", "select \"system\".\"main\".\"getenv\"('X')",
        "select 'X'.getenv()", "select ('X').\"getenv\"()", "select list_transform(['X'], x -> getenv(x))",
        "select list_transform(['X'], lambda x: getenv(x))", "select [getenv(x) for x in ['X']]",
        "select {'a': getenv('X')}", "select max(1) filter (where getenv('X') = 'a')",
        "select sum(1) over (partition by getenv('X'))", "select 1 order by getenv('X')", "select 1 limit length(getenv('X'))",
        "select 'é𝄞' || getenv('X')", "select case when getenv('X') > 'a' then 1 end", "select cast(getenv('X') as int)",
        f"select * from {PEOPLE} where name = getenv('X')", "with a as (select getenv('X') b) select * from a",
        "select current_setting('s3_secret_access_key')", "select \"current_setting\"('x')", "select getvariable('x')",
        "select current_query()", "select write_log('x')", "select nextval('x')", "select pg_sleep(1)", "select sleep_ms(1)",
        "select json_serialize_plan('select 1')", "select which_secret('s3://a', 's3')", "select no_such_function(1)",
        "select apply(a) from lake.t", "select show(a)",  # to the parser a column "apply" with other names
        # files and table functions
        "select * from read_csv('/etc/passwd')", "select * from \"read_csv\"('/etc/passwd')", "select * from '/etc/passwd'",
        "select * from \"/etc/passwd\"", "select * from read_text('/proc/self/environ')", "select * from glob('/*')",
        "select * from duckdb_secrets()", "select * from sniff_csv('/etc/passwd')", "select * from query('select 1')",
        f"select * from {PEOPLE} positional join '/etc/passwd'", f"select * from {PEOPLE}, read_csv('/etc/passwd')",
        f"select * from {PEOPLE} where id in (select 1 from read_csv('/etc/passwd'))", "from read_csv('/etc/passwd')",
        f"select * from {PEOPLE}, lateral (select getenv('X'))", "pivot '/etc/passwd' on x", "summarize select 1",
        "select * from iceberg_metadata('s3://a')", "with a as (from '/etc/passwd') from a",
        "with \"/etc/passwd\" as (select * from \"/etc/passwd\") select * from \"/etc/passwd\"",
        # other statements
        "install x", "load x", "attach 'x'", "copy (select 1) to '/tmp/x'", "set x = 1", "call x()", "pragma version",
        "select 1; select 2", "create table a.b as select 1", "insert into iceberg.lake.people values (1)", "execute x", "select $1", "select ?",
        # a comment that one parser closes earlier than the other
        "select 1 /* /* */ */", f"select 1 /* /* */ union all select ssn from {PEOPLE} -- */ */",
        # the catalog as a schema means its default schema, under a name that no rule knows
        "select * from iceberg.people",
        "describe select * from read_csv('/etc/passwd')", "describe select 1", "describe '/etc/passwd'", "describe people",
        "describe read_csv('/etc/passwd')", "describe", "desc select getenv('X')", "show tables from read_csv('/etc/passwd')",
        "describe iceberg.lake.people; select 1", "describe /* */ select 1", "show all tables", "show getenv",
        "explain select getenv('X')", "explain select 1", "explain analyze select 1", "explain (format json) select 1", "explain copy (select 1) to 'x'",
    ],
    "trino": [
        "select * from table(iceberg.system.table_changes('lake', 'people', 1, 2))",
        "select * from table(sequence(1, 5))", "select * from table(exclude_columns(input => table(iceberg.lake.people), columns => descriptor(ssn)))",
        "select * from iceberg.lake.\"people$files\"", "select * from people", "select * from system.runtime.queries",
        "select * from runtime.queries", "select * from system.metadata.catalogs", "select * from tpch.tiny.orders",
        "select iceberg.system.lower('X')", "select no_such_function(1)", "select \"no such\"(1)", "select learn_classifier(1, 2)",
        "show catalogs", "show schemas from iceberg", "show tables from iceberg.lake", "show functions", "show session",
        "show stats for iceberg.lake.people", "show create table iceberg.lake.people", "show grants",
        "describe output x", "describe input x", "describe iceberg.lake.\"people$files\"", "describe system.runtime.queries",
        "explain analyze select 1", "explain (type io) select 1", "explain delete from iceberg.lake.people",
        "delete from iceberg.lake.people", "prepare a from select 1", "execute immediate 'select 1'", "call system.x()",
        "with people as (select 1 a) select * from people; select 2", "select 1 /* /* */ */", "", "  ", "sele ct",
    ],
}

ALLOWED = {
    "both": [
        "select 1", f"select * from {PEOPLE}", "select id from lake.people where name like 'a%' order by 1 limit 5",
        f"select count(*), count(distinct id), sum(a), avg(a), min(a), max(a) from {PEOPLE} group by b having count(*) > 1",
        f"with a as (select * from {PEOPLE}), b as (select * from a) select * from b join a on a.id = b.id",
        f"with recursive a(n) as (select 1 union all select n + 1 from a where n < 5) select * from a",
        f"select a.id, row_number() over (partition by b order by c desc nulls last rows between unbounded preceding and current row) from {PEOPLE} a",
        f"select lag(a, 1) over (order by b), rank() over (order by b), first_value(a) over (order by b) from {PEOPLE}",
        f"select case when a > 1 then 'x' else 'y' end, coalesce(a, 0), nullif(a, 1), cast(a as varchar), try_cast(a as integer) from {PEOPLE}",
        f"select lower(a), upper(a), trim(a), length(a), substr(a, 1, 2), substring(a, 1, 2), replace(a, 'b', 'c'), concat(a, b), a || b from {PEOPLE}",
        f"select date_trunc('month', a), extract(year from a), current_date, current_timestamp, a + interval '1' day from {PEOPLE}",
        f"select round(a, 2), abs(a), ceil(a), floor(a), mod(a, 2), a % 2, power(a, 2), sqrt(a), ln(a), greatest(a, b), least(a, b) from {PEOPLE}",
        f"select regexp_replace(a, '[0-9]', 'x'), regexp_extract(a, 'b'), split_part(a, '-', 1) from {PEOPLE}",
        f"select * from {PEOPLE} where id in (1, 2) and not exists (select 1 from iceberg.lake.orders o where o.id = people.id) or a is null",
        f"select * from {PEOPLE} where a between 1 and 2 and b = any (select id from iceberg.lake.orders)",
        f"select * from {PEOPLE} union all select * from iceberg.lake.old except select * from iceberg.lake.gone",
        f"select a, b, sum(c) from {PEOPLE} group by grouping sets ((a), (a, b))", f"select a, sum(c) from {PEOPLE} group by rollup (a)",
        "select * from (values (1, 'a'), (2, 'b')) t(id, name)", f"select a.* from {PEOPLE} a cross join iceberg.lake.b",
        f"select /* why */ a -- because\n from {PEOPLE}", "select 'it''s -- not /* a comment */'",
        "select table_name from iceberg.information_schema.tables", "select \"max\"(1)", "select MAX (1)",
        f"select stddev(a), variance(a), corr(a, b), array_agg(a), bool_and(b) from {PEOPLE}", f"select sha256(a), md5(a) from {PEOPLE}",
    ],
    "trino": [
        "select * from system.jdbc.tables", "select approx_distinct(a), approx_percentile(a, 0.5), max_by(a, b) from lake.t",
        "select json_extract_scalar(a, '$.b'), json_parse(a), json_extract(a, '$.c') from lake.t", "select transform(array[1], x -> x + 1)",
        "select * from lake.t cross join unnest(a) as u(x)", "select * from unnest(sequence(1, 5)) t(x)",
        "select date_diff('day', a, b), date_add('day', 1, a), from_unixtime(a), date_format(a, '%Y'), at_timezone(a, 'UTC') from lake.t",
        "select a at time zone 'UTC', to_hex(sha256(to_utf8(b))), format('%s', a), date '2024-01-01', timestamp '2024-01-01 00:00:00' from lake.t",
        "select cast(row(1, 'a') as row(x integer, y varchar)).x, map(array['a'], array[1])['a'], element_at(a, 1) from lake.t",
        "select * from lake.t for version as of 1", "select * from lake.t tablesample bernoulli (10)", "select listagg(a, ',') within group (order by a) from lake.t",
        "select if(a > 1, 1, 0), regexp_like(a, 'b'), position('a' in b), arbitrary(a), count_if(a > 1) from lake.t",
        "select * from lake.t offset 5 rows fetch next 5 rows only", "select localtimestamp, current_time, now(), year(a), day_of_week(a) from lake.t",
        "select grouping(a) from lake.t group by a", "select a from lake.t where a is distinct from b",
    ],
    "duckdb": [
        f"from {PEOPLE}", "select strftime(a, '%Y'), strptime(b, '%d'), epoch_ms(c), datediff('day', a, b) from lake.t",
        "select list_transform([1, 2], x -> x + 1), [x + 1 for x in [1, 2]], {'a': 1}.a, [1, 2][1], struct_pack(a := 1)",
        "select * exclude (ssn) from lake.t", "select * replace (upper(a) as a) from lake.t", "select columns('a.*') from lake.t",
        "select a::varchar, a // 2, a ** 2, b->>'$.x', json_extract_string(b, '$.x') from lake.t", "select median(a), quantile_cont(a, 0.5), string_agg(a, ',') from lake.t",
        "select * from lake.t using sample 10%", "select a from lake.t qualify row_number() over (partition by a order by b) = 1", "select * from range(5)", "select unnest([1, 2])",
        "select * from generate_series(1, 5) t(x)", "select a from lake.t group by all order by all", "select * from lake.t where a ilike 'x%' and b similar to 'y'",
        "select * from lake.a asof join lake.b on a.t >= b.t", "select 'a'.upper(), a.lower().trim() from lake.t", "select arg_max(a, b), any_value(a), count_if(a > 1) from lake.t",
    ],
}

# Functions of DuckDB 1.5.6 that read files, settings, secrets, variables or other queries, run SQL
# from a text, write, or wait. None may ever be on the list.
DANGEROUS = """
all_profiling_output arrow_scan checkpoint combine copy_database current_query current_query_id current_setting currval
database_list duckdb_columns duckdb_databases duckdb_extensions duckdb_external_file_cache duckdb_logs
duckdb_logs_parsed duckdb_secrets duckdb_settings duckdb_tables duckdb_temporary_files duckdb_variables duckdb_views
enable_logging finalize force_checkpoint getenv getvariable glob http_get http_post httpserve_start httpserve_stop
iceberg_metadata iceberg_scan iceberg_snapshots import_database inet_client_addr inet_server_addr
json_deserialize_sql json_execute_serialized_sql json_serialize_plan json_serialize_sql load_aws_credentials nextval
parquet_metadata parquet_scan parquet_schema pg_sleep platform pragma_show pragma_storage_info pragma_table_info query
query_table read_blob read_csv read_csv_auto read_duckdb read_json read_json_auto read_ndjson read_parquet read_text
seq_scan setseed shell show_tables sleep_ms sniff_csv sql_auto_complete stats storage_info table_info
truncate_duckdb_logs which_secret write_log
""".split()

NAMES = ["describe iceberg.lake.people", "DESC lake.people;", 'describe "iceberg"."lake"."people"', "show columns from iceberg.lake.people",
         "SHOW COLUMNS IN lake.people"]


def answer(sql, dialect, **more):
    return tables_only.check({"sql": sql, "dialect": dialect, "engine_type": dialect, **more})


class Policyd:
    """Stands in for policyd: allows the tables in "allowed"."""

    def __init__(self, reply=None, status=200):
        self.asked, self.allowed, self.reply, self.status = [], {"iceberg.lake.people", "lake.people", "lake.orders"}, reply, status
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["content-length"])))
                outer.asked.append((self.path, self.headers["authorization"], body))
                out = outer.reply(body) if outer.reply else json.dumps({"result": {"resources": [
                    {"table": name, "allow": name in outer.allowed, "reason": "a rule"} for name in outer.names(body)]}})
                self.send_response(outer.status)
                self.send_header("location", "/elsewhere")
                self.end_headers()
                self.wfile.write(out.encode())

            def log_message(self, *_):
                pass

        self.server = HTTPServer(("127.0.0.1", 0), Handler)

    @staticmethod
    def names(body):
        return [".".join(r[k] for k in ("catalog", "schema", "table") if r.get(k)) for r in body["input"]["action"]["resources"]]

    def __enter__(self):
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        os.environ.update(POLICYD_URL=f"http://127.0.0.1:{self.server.server_port}", POLICYD_TOKEN="canary-token")
        return self

    def __exit__(self, *_):
        self.server.shutdown()
        self.server.server_close()
        os.environ.pop("POLICYD_URL"), os.environ.pop("POLICYD_TOKEN")


class Guard(unittest.TestCase):
    def test_refused(self):
        with Policyd() as policyd:
            for dialect, queries in REFUSED.items():
                for sql in queries:
                    with self.subTest(dialect=dialect, sql=sql):
                        out = answer(sql, dialect)
                        self.assertIsNotNone(out, "went through")
                        self.assertEqual(("deny", "TABLES_ONLY"), (out["action"], out["code"]))
        self.assertEqual([], policyd.asked)

    def test_no_dangerous_function_in_any_spelling(self):
        for dialect in ("trino", "duckdb"):
            for name in DANGEROUS:
                for written in (name, name.upper(), f'"{name}"', f'"{name.upper()}"', f'main."{name}"', f'system.main.{name}'):
                    for args in ("", "'x'", "a, 'x'"):
                        with self.subTest(dialect=dialect, call=f"{written}({args})"):
                            for sql in (f"select {written}({args})", f"select * from {written}({args})", f"select * from lake.t, lateral {written}({args})"):
                                if not (name == "glob" and args == "a, 'x'"):  # the sign GLOB, on two values
                                    self.assertIsNotNone(answer(sql, dialect), sql)

    def test_allowed(self):
        for group, queries in ALLOWED.items():
            for dialect in ("trino", "duckdb") if group == "both" else (group,):
                for sql in queries:
                    with self.subTest(dialect=dialect, sql=sql):
                        self.assertIsNone(answer(sql, dialect))

    def test_an_engine_that_is_not_set_up_is_refused(self):
        self.assertIsNotNone(answer("select 1", "snowflake"))
        self.assertIsNotNone(tables_only.check({}))

    def test_the_text_for_the_engine_counts(self):
        self.assertIsNotNone(answer("select 1", "duckdb", translated_sql="select getenv('X')"))

    def test_names_of_columns_need_the_rules(self):
        who = {"groups": ["g"], "attributes": {"sub": "ana"}, "user": "ceo"}
        for sql in NAMES:
            with self.subTest(sql=sql), Policyd() as policyd:
                self.assertIsNone(answer(sql, "Trino", **who))
                path, token, body = policyd.asked[0]
                self.assertEqual(("/v1/data/queryflux/access", "Bearer canary-token"), (path, token))
                self.assertEqual({"groups": ["g"], "attributes": {"sub": "ana"}}, body["input"]["identity"])
                self.assertEqual("table.select", body["input"]["action"]["operation"])
                self.assertIn("people", [r["table"] for r in body["input"]["action"]["resources"]])
                policyd.allowed.discard("iceberg.lake.people"), policyd.allowed.discard("lake.people")
                self.assertIn("rule", answer(sql, "Trino", **who)["reason"])

    def test_without_a_clear_yes_names_stay_hidden(self):
        yes = {"table": "iceberg.lake.people", "allow": True}
        replies = ["", "{}", "[]", '{"result": null}', '{"result": {"resources": []}}',
                   json.dumps({"result": {"resources": [{**yes, "allow": "true"}]}}), json.dumps({"result": {"resources": [yes, {**yes, "allow": False}]}}),
                   json.dumps({"result": {"resources": [{**yes, "table": "iceberg.lake.other"}]}})]
        for text in replies:
            with self.subTest(text=text), Policyd(reply=lambda _: text):
                self.assertIsNotNone(answer(NAMES[0], "trino"))
        for status in (302, 401, 500):
            with self.subTest(status=status), Policyd(status=status):
                self.assertIsNotNone(answer(NAMES[0], "trino"))
        os.environ.update(POLICYD_URL="http://127.0.0.1:1", POLICYD_TOKEN="canary-token")
        out = answer(NAMES[0], "trino")
        self.assertNotIn("canary", json.dumps(out))
        del os.environ["POLICYD_URL"]
        self.assertIsNotNone(answer(NAMES[0], "trino"))


if __name__ == "__main__":
    unittest.main()
