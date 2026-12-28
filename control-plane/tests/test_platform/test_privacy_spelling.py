"""One person, many spellings: what the control plane recognises, with the table that every writer is tested with."""
import json
import pathlib

import pytest

from app.models.platform import LegalHold, TableSchema
from app.services.platform import privacy, privacy_letters, privacy_requests, privacy_spelling

ROOT = pathlib.Path(__file__).resolve().parents[3]
SPELLINGS = json.loads((ROOT / "platform-go/internal/person/testdata/spellings.json").read_text())
UUID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"


@pytest.mark.parametrize("case", SPELLINGS, ids=lambda c: c["why"])
def test_letters_are_cleaned_in_every_spelling(case):
    person = privacy.normalize(case["person"])
    row = {"id": 1, "who": case["value"]}
    message = json.dumps({"schema_id": 5, "events": [{"op": "INSERT", "pk": {"id": 1}, "after": row}]})
    kinds = lambda schema_id, field: privacy_spelling.KINDS.get(case["type"], "text")  # noqa: E731
    left, rows, sure = privacy_letters.clean_message(message, person, "who", kinds=kinds)
    assert ((left is None), rows, sure) == ((True, 1, True) if case["same"] else (False, 0, True))
    old = json.dumps({"row": {"Key": [1], "Values": [1, case["value"]]}, "columns": [{"name": "id", "type": "long"}, {"name": "who", "type": case["type"]}]})
    assert (privacy_letters.clean_message(old, person, "who")[0] is None) == case["same"]
    if case["same"]:  # the column, or its type, is not known
        assert privacy_letters.clean_message(message, person, None)[0] is None
        assert privacy_letters.clean_message(message, person, "who", kinds=lambda *_: "any")[0] is None


def test_the_worker_has_the_same_rules():
    ours, theirs = ((ROOT / p).read_text() for p in ("control-plane/app/services/platform/privacy_spelling.py", "transform-worker/person_spelling.py"))
    start, end = "from __future__", "def written("
    assert ours[ours.index(start):ours.index(end)] == theirs[theirs.index(start):theirs.index("KINDS = ")]
    assert ours[ours.index("KINDS = "):] == theirs[theirs.index("KINDS = "):]


def test_the_type_comes_from_the_schema_of_the_message(db, world):
    dest = world.destination("iceberg", {"catalog_type": "rest"})
    conn = world.connect(dest)
    row = world.add(TableSchema(connection_id=conn.connection_id, source_schema="s", source_table="t", fingerprint="f", primary_keys=["id"],
                                columns=[{"name": "Who", "type": "binary"}, {"name": "n", "type": "decimal"}, {"name": "x", "type": "string"}]))
    kind_of = privacy_letters._kinds(db)
    assert [kind_of(row.schema_id, f) for f in ("who", "N", "x", "nested.who")] == ["bytes", "number", "text", "text"]
    assert (kind_of("", "who"), kind_of(row.schema_id + 1000, "who"), kind_of("abc", "who")) == ("text", "any", "any")


def test_free_text_and_directories():
    raw = UUID.replace("-", "")
    assert privacy.mentions(f"customer {raw.upper()} called", UUID) and privacy.mentions(f"customer {UUID}", raw)
    assert privacy.mentions("jose\u0301@x.io", "jos\u00e9@x.io") and not privacy.mentions("customer 7", "7")
    assert privacy.names_hash(f"see {raw}.", privacy.person_hash(UUID))
    assert privacy.is_person("{" + UUID + "}", privacy.person_hash(raw))


def test_a_hold_from_before_is_still_found(db, world):
    """It has the hash of the ID as it was typed then. The request takes the same one, so the hold blocks it."""
    world.connect(world.destination("iceberg", {"catalog_type": "rest"}))
    old = privacy.hash_of(UUID.replace("-", ""))
    assert old != privacy.person_hash(UUID)
    world.add(LegalHold(bank_id=world.bank, reason="court", person_hash=old, requested_by=world.user, starts_at=privacy.now()))
    ask = lambda person: privacy_requests.create(db, bank_id=world.bank, sub_tenant_id=None, person=person, reason="r", requested_by=world.user, actor="t")  # noqa: E731
    assert ask(UUID.replace("-", "")).person_hash == old
    with pytest.raises(privacy_requests.Refused, match="already has"):
        ask(UUID.replace("-", ""))
    assert ask("somebody else").person_hash == privacy.person_hash("somebody else")
