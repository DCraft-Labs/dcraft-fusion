"""What a change of a table does to its copy, judged on made-up answers of the preview."""
import pytest

from app.services.platform.capture_columns import EVERYTHING, Choice
from app.services.platform.transform_judge import Side, judge, keys, narrower, readable
from app.services.platform.transform_judge import _less_exact as less_exact

COLUMNS = [("id", "long"), ("email", "string"), ("amount", "decimal(12, 2)")]
PERSONAL = {"email": {"personal"}}


def mask(column, strategy, **more):
    return {"type": "mask", "column": column, "strategy": strategy, **more}


def side(*steps, keys=(), choice=EVERYTHING):
    return Side(list(steps), list(keys), choice)


def answer(rows, types, before=None, findings=(), misfits=None):
    first = before or rows
    return {"refused": None, "keys": ["id"], "counts": {"read": len(rows)}, "findings": [dict(kind=k, count=n, text=t) for k, n, t in findings],
            "columns": [{"name": n, "type_before": "string", "type_after": t} for n, t in types.items()],
            "rows": [{"before": b, "after": r, "error": None if r else "x", "misfits": (misfits or {}).get(i, [])} for i, (b, r) in enumerate(zip(first, rows))]}


def kinds(found, asks=True):
    return [(f.kind, f.column, f.rows) for f in found if f.asks is asks]


def test_nothing_that_needs_a_person():
    types = {"id": "long", "name": "string"}
    old = answer([{"id": 1, "name": "ann"}, {"id": 2, "name": None}], types)
    new = answer([{"id": 1, "name": "ANN", "n": 1}, {"id": 2, "name": None, "n": 1}], {**types, "n": "int"})
    found = judge(old, new, fresh=False)
    assert kinds(found) == [] and kinds(found, asks=False) == [("new_column", None, 0), ("other_values", None, 1)]
    assert judge(old, old, fresh=False) == []


def test_lost_repeated_and_multiplied_rows():
    types = {"id": "long"}
    old = answer([{"id": 1}, {"id": 2}, {"id": 3}], types, findings=[("child_table", 2, "2 rows would go into the table a_items.")])
    new = answer([{"id": 1}, None, {"id": 3}], types, before=[{"id": 1}, {"id": 2}, {"id": 3}],
                 findings=[("duplicate_keys", 1, ""), ("keys_changed", 1, ""), ("child_table", 7, "7 rows would go into the table b.items.")])
    found = judge(old, new, fresh=False)
    assert kinds(found) == [("lost_rows", None, 1), ("duplicate_keys", None, 1), ("duplicate_keys", None, 1), ("lost_rows", None, 2), ("more_rows", None, 7)]
    assert "a_items" in found[3].text and "3 rows become 7 rows in the table b.items" in found[4].text
    nothing = answer([None, None, None], {}, before=[{"id": 1}, {"id": 2}, {"id": 3}])
    assert [f.kind for f in judge(old, nothing, fresh=False)] == ["lost_rows", "lost_rows"]  # and not that every column is gone
    # What was so before the change is no news
    assert judge(new, new, fresh=False) == []


def test_types_digits_and_empty_values():
    old = answer([{"id": 1, "a": "12.34", "b": "x", "c": "long text"}, {"id": 2, "a": "5.00", "b": "y", "c": "t"}],
                 {"id": "long", "a": "decimal(12, 2)", "b": "string", "c": "string", "gone": "string"})
    new = answer([{"id": 1, "a": 12, "b": None, "c": "long"}, {"id": 2, "a": 5, "b": "y", "c": "t"}], {"id": "long", "a": "int", "b": "string", "c": "string"})
    found = judge(old, new, fresh=False)
    assert kinds(found) == [("empty_values", None, 0), ("changed_type", "a", 0), ("empty_values", "b", 1), ("precision", "a", 1), ("precision", "c", 1)]
    assert "gone" in found[0].text and not any("12.34" in f.text or "long text" in f.text for f in found)
    assert "loses digits" in found[3].text and "is cut short" in found[4].text
    # A table that is not copied yet has no columns whose type could change
    assert [f.kind for f in judge(None, new | {"rows": old["rows"]}, fresh=True)] == []


def test_a_value_that_does_not_fit():
    old = answer([{"id": 1, "a": "x"}], {"a": "string"})
    new = answer([{"id": 1, "a": "x", "n": None}], {"a": "string", "n": "int"}, misfits={0: ["a", "n"]})
    assert kinds(judge(old, new, fresh=False)) == [("empty_values", "a", 1), ("empty_values", "n", 1)]


def test_settings_of_today_that_cannot_run_are_no_measure():
    new = answer([{"id": 1, "a": None}], {"a": "string"}, before=[{"id": 1, "a": "x"}])
    assert kinds(judge({"refused": "no"}, new, fresh=False)) == [("empty_values", "a", 1)] == kinds(judge(None, new, fresh=False))


@pytest.mark.parametrize("a, b, less", [
    ("12.34", 12, True), ("12.50", 12.5, False), (1, 1.0, False), ("0.125", "0.13", True), (9007199254740993, 9007199254740992.0, True), (16777217, 16777216.0, True),
    (100, 1, False), ("5", "500", False), (12.5, "7.5", False), (True, 1, False), ("NaN", "NaN", False), ("abc", "ab", True), ("abc  ", "abc", False), ("abc", "ABC", False),
    ("2026-01-02T03:04:05.000000Z", "2026-01-02", True), ("2026-01-02T00:00:00.000000Z", "2026-01-02", False), ("2026-01-02T03:04:05.120000Z", "2026-01-02T03:04:05Z", True),
    ("2026-01-02T03:04:05.000000Z", "2026-01-02T03:04:05Z", False), ("abc", "", False), ("secret", "****", False)])
def test_less_exact(a, b, less):
    assert less_exact(a, b) is less


@pytest.mark.parametrize("a, b, less", [
    ("decimal(12, 2)", "decimal(12, 1)", True), ("decimal(12, 2)", "decimal(14, 3)", False), ("decimal(12, 2)", "decimal(12, 4)", True), ("decimal(12, 2)", "double", True),
    ("long", "double", True), ("int", "double", False), ("int", "long", False), ("long", "decimal(38, 0)", False), ("long", "decimal(10, 0)", True),
    ("timestamptz", "date", True), ("date", "timestamp", False), ("string", "int", False), (None, "int", False), ("numeric(12,2)", "bigint", True), ("numeric(12,2)", "double precision", True), ("numeric(12,2)", "numeric", False),
    ("numeric", "numeric(12,2)", True), ("bigint", "double precision", True), ("integer", "bigint", False), ("bigint", "numeric", False), ("double precision", "real", True)])
def test_narrower(a, b, less):
    assert narrower(a, b) is less


def test_keys():
    assert keys(side(keys=["id"]), side(), ["id"]) == []
    changed = keys(side(), side(keys=["email"]), ["id"])
    assert [f.kind for f in changed] == ["duplicate_keys"] * 2 and "email" in changed[0].text and "does not promise" in changed[1].text
    assert len(keys(side(), side(keys=["id", "email"]), ["id"])) == 1  # still different in every row
    assert keys(None, side(keys=["id"]), ["id"]) == [] and len(keys(None, side(keys=["email"]), ["id"])) == 1
    renamed = Choice(None, {"id": "number"})
    assert len(keys(side(keys=["id"]), side(keys=["number"], choice=renamed), ["id"])) == 1


def names(found):
    return [(f.column, f.kind) for f in found]


def test_a_tagged_column_that_becomes_readable():
    hashed, short = side(mask("email", "hash")), side(mask("email", "last4"))
    look = lambda a, b, columns=COLUMNS, tags=PERSONAL: readable(a, b, columns, tags)  # noqa: E731
    assert names(look(hashed, side())) == [("email", "readable")] and "(personal)" in look(hashed, side())[0].text
    assert look(hashed, short)[0].text.startswith("Parts of the column email") and names(look(short, side())) == [("email", "readable")]
    assert look(side(), hashed) == look(short, hashed) == look(side(), side()) == look(hashed, hashed) == []
    # It can be read under another name: the text says what it is
    copy = {"type": "string_op", "column": "email", "operation": "lower", "output_column": "mail2"}
    found = look(hashed, side(copy, mask("email", "hash")))
    assert names(found) == [("mail2", "readable")] and "It holds email." in found[0].text
    assert look(hashed, side(mask("email", "hash"), {**copy})) == []  # made from the hash
    assert look(hashed, side(), tags={}) == [] and look(hashed, side(mask("email", "redact"))) == []


def test_readable_through_other_ways():
    udf = {"type": "udf", "column": "id", "output_column": "u"}
    found = readable(side(mask("email", "hash")), side(mask("email", "hash"), udf), COLUMNS, PERSONAL)
    assert names(found) == [("u", "readable")] and found[0].text.startswith("It is not known")
    assert readable(side(mask("email", "hash"), udf), side(udf, mask("email", "hash")), COLUMNS, PERSONAL) == []  # not new
    left_out = side(choice=Choice(["id"], {}))
    assert names(readable(left_out, side(), COLUMNS, PERSONAL)) == [("email", "readable")]
    renamed = side(choice=Choice(None, {"email": "contact"}))
    assert names(readable(side(mask("email", "hash")), renamed, COLUMNS, PERSONAL)) == [("contact", "readable")]
    child = {"type": "json_flatten_child", "column": "email", "child_table": "mails", "parent_pk": "id"}
    assert ("mails.item", "readable") in names(readable(side(mask("email", "hash")), side(child, mask("email", "hash")), COLUMNS, PERSONAL))
    assert names(readable(None, side(), COLUMNS, PERSONAL)) == [("email", "readable")] and readable(None, side(mask("email", "hash")), COLUMNS, PERSONAL) == []
