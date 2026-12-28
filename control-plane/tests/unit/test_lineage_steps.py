"""Column lineage through expressions and transform steps."""
import pytest

from app.services.platform.lineage_sql import CHANGED, HASHED, SAME, reads
from app.services.platform.lineage_steps import PARTIAL, follow

TABLE = ["id", "Email", "phone", "amount", "currency", "year", "created", "doc", "first name"]


@pytest.mark.parametrize("expression,columns", [
    ("email", {"Email": SAME}),
    ('(("Email"))', {"Email": SAME}),
    ("lower(trim(email))", {"Email": CHANGED}),
    ("sha256(email)", {"Email": HASHED}),
    ("sha256(lower(email) || phone)", {"Email": HASHED, "phone": HASHED}),
    ("CASE WHEN length(email) > 3 THEN sha256(email) END", {"Email": CHANGED}),
    ("CASE WHEN amount > 0 THEN 'email' ELSE currency END", {"amount": CHANGED, "currency": CHANGED}),
    ("amount * 2 -- email\n + 1", {"amount": CHANGED}),
    ("CAST(amount AS DECIMAL(10,2))", {"amount": CHANGED}),
    ("amount::DOUBLE PRECISION + 1", {"amount": CHANGED}),
    ("CAST(created AS TIMESTAMP WITH TIME ZONE)", {"created": CHANGED}),
    ("extract(year FROM created)", {"created": CHANGED}),
    ("year + 1", {"year": CHANGED}),
    ("created + INTERVAL 3 DAY", {"created": CHANGED}),
    ("created > DATE '2026-01-01' AND currency IN ('EUR','it''s')", {"created": CHANGED, "currency": CHANGED}),
    ("doc.person.email", {"doc": CHANGED}),
    ("doc ->> '$.phone'", {"doc": CHANGED}),
    ('"first name" || \' x\'', {"first name": CHANGED}),
    ("'constant'", {}),
    ("now()", {}),
])
def test_an_expression_reads_these_columns(expression, columns):
    found = reads(expression, TABLE)
    assert (found.columns, found.sure) == (columns, True), found.why


@pytest.mark.parametrize("expression", [
    "(SELECT max(email) FROM staging)", "concat(COLUMNS(*))", "to_json(*)", "unknown_column + 1", "list_transform(doc, x -> x)",
    "amount + (1", "amount) + 1", "email § phone", '"Nobody"', "$1",
])
def test_it_says_when_it_is_not_sure(expression):
    found = reads(expression, TABLE)
    assert not found.sure and found.why


def one(steps, name, columns=TABLE):
    return next(c for c in follow([(c, "string") for c in columns], steps).columns if c.name == name)


def test_columns_without_a_step_stay_the_same():
    column = one([], "Email")
    assert (column.inputs, column.steps, column.type) == ({"Email": SAME}, [], "string")


def test_steps_follow_each_other():
    steps = [{"type": "string_op", "column": "email", "op": "lower", "output_column": "mail"},
             {"type": "expression", "expression": "mail || phone", "output_column": "contact"},
             {"type": "mask", "column": "contact", "strategy": "hash"},
             {"type": "mask", "column": "email", "strategy": "null"}]
    assert one(steps, "contact").inputs == {"Email": HASHED, "phone": HASHED}
    assert one(steps, "contact").steps == [1, 2, 3]
    assert one(steps, "mail").inputs == {"Email": CHANGED}
    assert one(steps, "Email").inputs == {}


def test_what_was_hidden_stays_hidden_and_the_most_readable_way_counts():
    steps = [{"type": "mask", "column": "email", "strategy": "hash", "output_column": "h"},
             {"type": "expression", "expression": "upper(h)", "output_column": "still"},
             {"type": "expression", "expression": "h || email", "output_column": "open"}]
    assert one(steps, "still").inputs == {"Email": HASHED}
    assert one(steps, "open").inputs == {"Email": CHANGED}
    assert one([{"type": "mask", "column": "phone"}], "phone").inputs == {"phone": PARTIAL}


def test_names_of_new_columns_are_those_of_the_writers():
    steps = [{"type": "date_op", "column": "created"}, {"type": "json_extract", "column": "doc", "json_path": "$.a"},
             {"type": "json_flatten_inline", "column": "doc", "json_schema": {"city": "string", "zip": "int"}, "output_columns": {"zip": "postcode"}},
             {"type": "expression", "expression": "amount * 2", "output_type": "double"}, {"type": "math_op", "column": "amount"}]
    found = {c.name: c for c in follow([(c, "string") for c in TABLE], steps).columns}
    assert {"created_year", "doc_extracted", "doc_city", "postcode", "expr_result"} <= found.keys()
    assert found["postcode"].type == "int" and found["amount"].type == "double"


def test_a_child_table():
    child, = follow([("id", "long"), ("items", "list")], [{"type": "json_flatten_child", "column": "items"}]).children
    assert child.table == "items_items"
    assert [(c.name, c.inputs) for c in child.columns] == [("parent_id", {"id": SAME}), ("item", {"items": CHANGED})]


def test_doubt_is_passed_on():
    steps = [{"type": "udf", "function": "f", "column": "email", "output_column": "x"}, {"type": "expression", "expression": "x || phone", "output_column": "y"}]
    assert not one(steps, "y").sure and one(steps, "y").inputs == {"Email": CHANGED, "phone": CHANGED}
    missing = one([{"type": "string_op", "column": "nobody", "output_column": "z"}], "z")
    assert not missing.sure and "no column nobody" in missing.why
    unknown = follow([], [{"type": "string_op", "column": "email", "op": "lower", "output_column": "mail"}]).columns
    assert [(c.name, c.inputs) for c in unknown] == [("mail", {"email": CHANGED})]
