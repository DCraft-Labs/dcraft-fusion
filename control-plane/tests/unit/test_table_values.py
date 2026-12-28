"""What is found in a sample of a copy, and that values of personal columns are not kept."""
from datetime import date, datetime, timezone
from decimal import Decimal

from app.services.table_watch import values


def found(column, data):
    return {(f["column"], f["kind"]): f for f in values.judge([{column: v} for v in data])}


def test_numbers_that_stand_for_nothing():
    assert found("age", [20 + i % 30 for i in range(60)] + [-1] * 4)[("age", "sentinel")]["rows"] == 4
    assert found("qty", [i % 40 for i in range(60)] + [999] * 3)[("qty", "sentinel")]["rule"] == {"forbidden": ["999"]}
    assert not found("balance", [i - 30 for i in range(60)] + [-1] * 4), "negative numbers belong to this column"
    assert not found("price", [Decimal(900 + i) for i in range(100)] + [Decimal(999)] * 3), "999 is one price among others"
    assert not found("age", list(range(60)) + [-1, -1]), "two rows are no pattern"
    assert not found("flag", [True, False] * 20)


def test_dates_nobody_meant():
    days = [date(2026, 1, 1 + i % 20) for i in range(40)]
    assert found("born", days + [date(1970, 1, 1)])[("born", "placeholder_date")]["rule"] == {"forbidden": ["1970-01-01"]}
    times = [datetime(2026, 1, 1, 10, i % 50, tzinfo=timezone.utc) for i in range(40)]
    assert found("at", times + [datetime(1970, 1, 1, tzinfo=timezone.utc)])[("at", "placeholder_date")]["rule"] == {"forbidden": ["1970-01-01T00:00:00Z"]}
    assert not found("at", times + [datetime(1970, 1, 1, 0, 0, 5, tzinfo=timezone.utc)])


def test_texts():
    assert found("amount", [str(i * 7) for i in range(30)])[("amount", "number_text")]["rows"] == 30
    assert not found("zip", ["00" + str(i) for i in range(30)]), "leading zeros are a code"
    got = found("state", ["new", "paid"] * 20 + ["", "N/A", " "])
    assert got[("state", "empty_text")]["rows"] == 3 and ("state", "spellings") not in got
    got = found("city", ["Pune"] * 20 + ["Delhi"] * 20 + ["delhi ", "PUNE"])[("city", "spellings")]
    assert got["rows"] == 2 and got["rule"] == {"allowed": ["Delhi", "Pune"]}
    assert not found("comment", [f"text number {i}" for i in range(40)] + ["Text number 1"]), "free text is not a set of names"


def test_values_of_personal_columns_are_not_kept():
    rows = [{"nickname": "Asha", "tier": "Gold", "reach": "a@example.com", "code": "Red"} for _ in range(20)]
    rows += [{"nickname": "asha", "tier": "gold", "reach": "A@example.com", "code": "red"}]
    got = {f["column"]: f for f in values.hide(values.judge(rows), {"code"})}
    assert got["tier"]["examples"] == [["Gold", "gold"]] and got["tier"]["rule"]
    for column in ("nickname", "reach", "code"):  # the name says it, the value looks like it, somebody tagged it
        assert got[column]["hidden"] and got[column]["examples"] == [] and got[column]["rule"] is None, column
