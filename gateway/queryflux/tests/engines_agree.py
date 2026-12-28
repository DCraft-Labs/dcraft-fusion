"""Queries for a comparison of a real Trino with a real DuckDB, on values on which engines tend to differ.

Run it before the list in same_on_duckdb.py or the version of an engine changes. This prints them; the test
TestEnginesAgree in platform-go/internal/shortcut runs them:
    /opt/venv/bin/python3 engines_agree.py > queries.json    (in the QueryFlux image)
"""
import json
import sys
from pathlib import Path

VALUES = """(1, 10, 1.5e0, 'Straße', true, date '2026-01-31', timestamp '2026-01-31 23:59:59.999999', decimal '10.25'),
 (2, 20, nan(), 'ı İ ŉ', false, date '2024-02-29', timestamp '2024-02-29 00:00:00.000000', decimal '-3.35'),
 (3, null, infinity(), '', null, date '1969-12-31', timestamp '1969-12-31 12:00:00.000001', decimal '0.00'),
 (4, -40, -0.0e0, null, true, null, null, null),
 (5, 9000000000000000000, null, 'a%b_c\\d', false, date '0001-01-01', timestamp '0001-01-01 00:00:00.000000', decimal '99999.99'),
 (6, 20, 1e308, 'Z', true, date '9999-12-31', timestamp '9999-12-31 23:59:59.999999', decimal '3.35'),
 (7, 20, -1e-300, 'a', true, date '2026-12-26', timestamp '2026-12-26 08:00:00.000000', decimal '3.35'),
 (8, 0, 0.0e0, 'é ', true, date '2026-12-26', timestamp '2026-12-26 08:00:00.100000', decimal '1.00'),
 (9, 1, 2.5e0, 'e' || chr(769), null, date '2026-12-27', timestamp '2026-12-27 08:00:00.000000', decimal '2.00'),
 (10, 1, 0.1e0, '😀x', false, date '2026-12-27', timestamp '2026-12-27 08:00:00.000000', decimal '0.05')"""
COLUMNS = "id, n, d, s, b, day_, at_, m"
TRINO = ["create schema if not exists iceberg.lake", f"create table iceberg.lake.odd as select * from (values {VALUES}) as t ({COLUMNS})",
         "create table iceberg.lake.other as select * from (values (1, 'x'), (2, 'y'), (2, 'z'), (null, 'n')) as t (id, name)"]
DUCKDB = ["create schema lake",
          f"create table lake.odd as select id::integer id, n::bigint n, d::double d, s, b, day_, at_, m::decimal(7,2) m from (values {VALUES}) as t ({COLUMNS})"
          .replace("nan()", "'nan'::double").replace("infinity()", "'infinity'::double").replace("decimal '", "'"),
          "create table lake.other as select id::integer id, name from (values (1, 'x'), (2, 'y'), (2, 'z'), (null, 'n')) as t (id, name)"]

QUERIES = """
select * from lake.odd
select id, n, d, s, b, day_, at_, m from lake.odd order by id
select n as v from lake.odd order by n
select n as v from lake.odd order by n desc
select d as v from lake.odd order by d
select d as v from lake.odd order by d desc
select s as v from lake.odd order by s
select s as v from lake.odd order by s desc
select b as v from lake.odd order by b, id
select id as v from lake.odd order by day_ desc, id
select id as v from lake.odd order by m, id limit 3
select n as v from lake.odd order by n limit 2
select count(*) as c, count(n) as k, count(distinct n) as u, count(distinct s) as w, count(distinct d) as x from lake.odd
select min(n) as a, max(n) as z, min(s) as sa, max(s) as sz, min(b) as ba, max(b) as bz from lake.odd
select min(d) as a, max(d) as z from lake.odd
select min(d) as a, max(d) as z from lake.odd where id in (1, 4, 6, 7, 8)
select sum(d) as v from lake.odd where id in (1, 8, 9, 10)
select sum(d) as v from lake.odd
select sum(d) as v from lake.odd where id < 0
select avg(d) as v from lake.odd where id in (1, 8, 9, 10)
select avg(id) as v from lake.odd
select avg(n) as v from lake.odd where id <> 5
select avg(m) as v from lake.odd
select sum(m) as v from lake.odd
select sum(id) as v from lake.odd
select sum(n) as v from lake.odd where id <> 5
select count(*) as c, id as v from lake.odd group by id having sum(n) > 5
select b as v, count(*) as c from lake.odd group by b
select s as v, count(*) as c from lake.odd group by s
select d as v, count(*) as c from lake.odd group by d
select n as v, count(*) as c from lake.odd group by 1 order by 2 desc, 1
select n as v, count(*) as c from lake.odd group by n having count(*) > 1
select distinct n as v from lake.odd
select distinct d as v from lake.odd
select id as v from lake.odd where d > 1
select upper(s) as v from lake.odd
select id as v from (select id, d + 1 as e from lake.odd) t where e > 1
select count(*) as c from lake.odd a join lake.odd b on a.d = b.d
select id as v from lake.odd where d = d
select id as v from lake.odd where d <> d
select id as v from lake.odd where d < 1e400
select id as v from lake.odd where d = 0
select id as v from lake.odd where d in (1.5, 2.5, 0)
select id as v from lake.odd where d between 0 and 2
select id as v from lake.odd where not (d > 1)
select id as v from lake.odd where n in (1, 20, null)
select id as v from lake.odd where n not in (1, 20)
select id as v from lake.odd where n not in (1, null)
select id as v from lake.odd where n is null or b
select id as v from lake.odd where b is not null and not b
select id as v from lake.odd where b = true
select id as v from lake.odd where m = 3.35
select id as v from lake.odd where m > 3.349
select id as v from lake.odd where m * 2 = 6.70
select id as v from lake.odd where m * m > 11.2224
select id as v from lake.odd where m + 0.005 > 3.354
select id as v from lake.odd where m > d
select id as v from lake.odd where d = 0.1
select id as v from lake.odd where n = 20.0
select id as v from lake.odd where n * 1.1 > 21.9
select id as v from lake.odd where s = 'a'
select id as v from lake.odd where s = 'é'
select id as v from lake.odd where s = 'é '
select id as v from lake.odd where s < 'a'
select id as v from lake.odd where s > 'Z'
select id as v from lake.odd where s like 'a%'
select id as v from lake.odd where s like '%_c\\d'
select id as v from lake.odd where s like '_x'
select id as v from lake.odd where s like ''
select id as v from lake.odd where s not like '%a%'
select id as v from lake.odd where day_ = date '2026-12-26'
select id as v from lake.odd where day_ >= date '2024-02-29' and day_ < date '2026-12-27'
select id as v from lake.odd where day_ < at_
select id as v from lake.odd where at_ >= timestamp '2026-01-31 23:59:59.999999'
select id as v from lake.odd where at_ > timestamp '2026-12-26 08:00:00'
select id as v from lake.odd where at_ >= date '2026-12-26'
select id as v from lake.odd where at_ between timestamp '1969-12-31 12:00:00' and timestamp '1969-12-31 12:00:00.00001'
select year(day_) as y, month(day_) as mo, day(day_) as d, count(*) as c from lake.odd group by year(day_), month(day_), day(day_)
select year(at_) as y, month(at_) as mo, day(at_) as dd, id as v from lake.odd
select lower(s) as l, length(s) as n1, id as v from lake.odd
select substr(s, 1, 1) as v, substr(s, 2) as w, substring(s, 2, 100) as x, substr(s, 1, 0) as y from lake.odd
select s || '-' || s as v from lake.odd
select coalesce(s, 'none') as v, coalesce(n, 0) as w, nullif(n, 20) as x from lake.odd
select case when n > 5 then 'big' when n is null then null else 'small' end as v from lake.odd
select case b when true then 1.5e0 else d end as v from lake.odd
select if(n > 5, 'x', 'y') as v from lake.odd
select abs(n) as v, abs(d) as w, -n as x, n + 1 as y, n - 1 as z from lake.odd where id <> 5
select n * n as v from lake.odd where id <> 5
select n * n as v from lake.odd
select n + n as v from lake.odd
select id * 1000000000 as v from lake.odd
select d * 10 as v, d + 1 as w, d - 1 as x from lake.odd
select a.id as v, b.name as w from lake.odd a join lake.other b on a.id = b.id
select a.id as v, b.name as w from lake.odd a left join lake.other b on a.id = b.id
select a.id as v, b.name as w from lake.odd a full join lake.other b on a.id = b.id
select a.id as v, b.name as w from lake.odd a right join lake.other b on a.id = b.id and a.n > 15
select count(*) as c from lake.odd a cross join lake.other b
select count(*) as c from lake.odd a, lake.other b where a.id = b.id
select id as v from lake.odd where id in (select id from lake.other)
select id as v from lake.odd where id not in (select id from lake.other)
select id as v from lake.odd where id not in (select id from lake.other where id is not null)
select id as v from lake.odd a where exists (select 1 from lake.other b where b.id = a.id)
select id as v from lake.odd where n = (select max(id) from lake.other)
select n as v from lake.odd union select id from lake.other
select n as v from lake.odd union all select id from lake.other
select s as v from lake.odd union select name from lake.other
with x as (select n, count(*) as c from lake.odd group by n) select n as v, c as w from x where c > 1
select v, w from (select n as v, d as w from lake.odd where id < 5) t where v > 0
select n as v, max(s) as w from lake.odd group by n order by max(id)
select 'a' as v, 1 as w, 2.5 as x, true as y, null as z from lake.odd where id = 1
select count(*) from lake.odd
select id from lake.odd where id / 2 = 1
select id as v from lake.odd where n % 3 = 1
select cast(d as bigint) as v from lake.odd where id = 1
select round(d) as v from lake.odd
select lower(s) as s from lake.odd group by s
select n as v from lake.odd group by n having avg(m) > 1
select sum(n) over (partition by b) as v from lake.odd
select concat(s, 'x') as v from lake.odd
""".strip().splitlines()


def write():
    sys.path.insert(0, str(Path(__file__).parent.parent))
    import same_on_duckdb as same

    out = []
    for sql in QUERIES:
        try:
            out.append({"trino": sql, "duckdb": same.for_duckdb(sql, ["d"])})
        except same.Stays as why:
            out.append({"trino": sql, "stays": str(why)})
    json.dump({"trino": TRINO, "duckdb": DUCKDB, "queries": out}, sys.stdout, indent=1, ensure_ascii=False)


if __name__ == "__main__":
    write()
