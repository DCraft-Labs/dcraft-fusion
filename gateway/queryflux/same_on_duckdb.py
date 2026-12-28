"""Writes a query for Trino as DuckDB needs it, or says why it must stay on Trino.

It looks only at the text: what is not on the list below may mean something else on DuckDB. The
"shortcuts" service asks it for each query that could move, and compares results before one does.
"""
import json
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import sqlglot
from sqlglot import exp

LONGEST = 20_000  # characters
CATALOG = "iceberg"  # the name of the lake in both engines

# Checked on Trino 483 and DuckDB 1.5.6 with tests/engines_agree.py. Not here, because the two differ:
# "/" and "%", casts, round, trim, concat, upper (of ß), time zones, JSON, arrays, regular expressions, window functions.
# lower is here though DuckDB does not yet know 27 letters that came with Unicode 16.
SAME = {
    "Select", "Union", "Subquery", "With", "CTE", "From", "Join", "Where", "Group", "Having", "Order", "Ordered", "Limit",
    "Distinct", "Table", "TableAlias", "Alias", "Column", "Identifier", "Star", "Literal", "Boolean", "Null", "Paren",
    "And", "Or", "Not", "EQ", "NEQ", "GT", "GTE", "LT", "LTE", "In", "Is", "Between", "Like", "Exists", "Case", "If",
    "Coalesce", "Nullif", "Count", "Sum", "Avg", "Min", "Max", "Add", "Sub", "Mul", "Neg", "Abs", "Length", "Lower",
    "Substring", "Year", "Month", "Day", "DPipe", "Cast", "DataType",
}
NAMES = {"coalesce", "nullif", "count", "sum", "avg", "min", "max", "abs", "length", "lower", "substr", "substring",
         "year", "month", "day", "if"}
# On Trino a NaN is equal to nothing, on DuckDB it equals itself and is larger than any number.
COMPARE = (exp.EQ, exp.NEQ, exp.GT, exp.GTE, exp.LT, exp.LTE, exp.In, exp.Between, exp.Min, exp.Max, exp.Nullif, exp.Case)
MOMENT = re.compile(r"\d{4}-\d\d-\d\d( \d\d:\d\d:\d\d(\.\d{1,6})?)?")
DAY = re.compile(r"\d{4}-\d\d-\d\d")


class Stays(Exception):
    pass


def written_name(node, sql):
    if "start" not in node.meta:
        return ""
    return sql[node.meta["start"]:node.meta["end"] + 1].strip('"').lower()


def number(node, least):
    return isinstance(node, exp.Literal) and not node.is_string and node.name.isdigit() and int(node.name) >= least


def check(node, sql, outer):
    kind = type(node).__name__
    if kind not in SAME:
        raise Stays(f"{written_name(node, sql) or kind} may give something else on DuckDB")
    if isinstance(node, exp.Func) and written_name(node, sql) not in NAMES | {""}:
        raise Stays(f"{written_name(node, sql)} may give something else on DuckDB")
    if isinstance(node, exp.Cast):  # only DATE '2026-12-01' and TIMESTAMP '2026-12-01 10:00:00'
        form = {"DATE": DAY, "TIMESTAMP": MOMENT}.get(node.to.sql("trino"))
        if form is None or not (isinstance(node.this, exp.Literal) and node.this.is_string and form.fullmatch(node.this.name)):
            raise Stays("a cast may give something else on DuckDB")
    elif isinstance(node, exp.Substring):
        if not number(node.args.get("start"), 1) or not (node.args.get("length") is None or number(node.args["length"], 0)):
            raise Stays("substr with such a position may give something else on DuckDB")
    elif isinstance(node, exp.Avg):
        # Of decimals Trino rounds and DuckDB does not. In the result the type shows that, inside the query nothing does.
        above = node.parent.parent if isinstance(node.parent, exp.Alias) else node.parent
        if above is not outer:
            raise Stays("avg inside a query may give something else on DuckDB")
    elif isinstance(node, exp.Group) and any(v for k, v in node.args.items() if k != "expressions"):
        raise Stays("grouping sets may give something else on DuckDB")
    elif isinstance(node, exp.Join) and any(node.args.get(k) for k in ("method", "using", "match_condition", "hint")):
        raise Stays("this kind of join may give something else on DuckDB")
    elif isinstance(node, exp.Count) and len(node.expressions) > 0:
        raise Stays("count of several columns may give something else on DuckDB")
    elif isinstance(node, exp.Distinct) and node.args.get("on"):
        raise Stays("this DISTINCT may give something else on DuckDB")
    elif isinstance(node, exp.With) and node.args.get("recursive"):
        raise Stays("a recursive query may give something else on DuckDB")
    elif isinstance(node, exp.Like) and isinstance(node.parent, exp.Escape):
        raise Stays("LIKE with ESCAPE may give something else on DuckDB")


def check_names(select):
    """DuckDB lets more parts of a query use the names of its result than Trino does."""
    given = {c.alias.lower() for c in select.expressions
             if isinstance(c, exp.Alias) and not (isinstance(c.this, exp.Column) and c.this.name.lower() == c.alias.lower())}
    for part in ("joins", "where", "group", "having"):
        for node in [n for n in [select.args.get(part)] if n] if part != "joins" else select.args.get(part) or []:
            for column in node.find_all(exp.Column):
                if column.name.lower() in given and not column.table and column.parent_select is select:
                    raise Stays(f"the name {column.name} means a column and a result")


def check_careful(tree, careful):
    """careful: the columns, by name, whose type compares differently. A name given to one of them is another."""
    def uses(node):
        return any(c.name.lower() in careful for c in node.find_all(exp.Column))

    careful = {name.lower() for name in careful}
    if uses(tree) and (tree.find(exp.Union) or any(a.args.get("columns") for a in tree.find_all(exp.TableAlias))):
        raise Stays("a column of a type that compares differently on DuckDB is used in a UNION or gets another name")
    while more := {a.alias.lower() for a in tree.find_all(exp.Alias) if uses(a.this)} - careful:
        careful |= more
    for node in tree.find_all(*COMPARE):
        if not isinstance(node, exp.Case) and uses(node) or isinstance(node, exp.Case) and node.this and uses(node.this):
            raise Stays("a column of a type that compares differently on DuckDB, such as double, is compared")


def for_duckdb(sql, careful=()):
    """The text that DuckDB would get. Raises Stays when it may mean something else there."""
    if len(sql) > LONGEST:
        raise Stays("the query is too long")
    trees = sqlglot.parse(sql, read="trino")
    if len(trees) != 1 or not isinstance(trees[0], (exp.Select, exp.Union)):
        raise Stays("only SELECT can move")
    tree = trees[0]
    outer = tree
    while isinstance(outer, exp.Union):
        outer = outer.this
    if not isinstance(outer, exp.Select):
        raise Stays("this form of UNION may give something else on DuckDB")
    for node in tree.walk():
        check(node, sql, outer)
    for select in tree.find_all(exp.Select):
        check_names(select)
    check_careful(tree, careful)
    for table in tree.find_all(exp.Table):
        if table.db and not table.catalog:  # else DuckDB looks in its own database
            table.set("catalog", exp.to_identifier(CATALOG))
    return tree.sql("duckdb", unsupported_level=sqlglot.ErrorLevel.RAISE)


def answer(sql, careful):
    try:
        return {"duckdb_sql": for_duckdb(sql, careful)}
    except Stays as why:
        return {"stays": str(why)}
    except (sqlglot.errors.SqlglotError, RecursionError):
        return {"stays": "the query could not be read"}


class Door(BaseHTTPRequestHandler):
    timeout = 5  # seconds for a client that sends nothing

    def do_POST(self):
        size = int(self.headers.get("Content-Length") or 0)
        if not 0 < size <= 16 * LONGEST:
            found = {"stays": "the query is too long"}
        else:
            try:
                asked = json.loads(self.rfile.read(size))
                found = answer(asked["sql"], asked["careful"])
            except (ValueError, KeyError, TypeError):
                self.send_error(400)
                return
        body = json.dumps(found).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass  # queries can hold personal data


if __name__ == "__main__":
    ThreadingHTTPServer(("", 8090), Door).serve_forever()
