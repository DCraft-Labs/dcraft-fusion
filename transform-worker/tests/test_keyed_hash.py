"""The keyed mask: the same values as the lake sink and the connect service, and nothing without a key."""
import pytest

from engine import DuckDBTransformEngine

# The same value in cdc-sink-go/mask_test.go and platform-go/internal/connect/steps.
HASHED = "a2c9289aa11b8986347bc127ec7163f1c883f49ac94ca035bb4f2148b7bc7743"
STEPS = [{"type": "mask", "column": "phone", "strategy": "keyed_hash"}]


def run(rows, steps=STEPS):
    return DuckDBTransformEngine().execute_pipeline(rows, steps)[0]


def test_keyed_hash(monkeypatch):
    monkeypatch.setenv("PERSON_HASH_KEY", "k" * 32)
    assert [r["phone"] for r in run([{"phone": "+15551234567"}, {"phone": None}])] == [HASHED, None]


def test_without_a_key_nothing_is_stored(monkeypatch):
    monkeypatch.setenv("PERSON_HASH_KEY", "short")
    with pytest.raises(ValueError, match="PERSON_HASH_KEY"):
        run([{"phone": "+15551234567"}])


def test_an_expression_may_not_call_it(monkeypatch):
    """Otherwise a step could try out values, to find whose hash it is."""
    monkeypatch.setenv("PERSON_HASH_KEY", "k" * 32)
    with pytest.raises(ValueError, match="not allowed in a step"):
        run([{"phone": "+15551234567"}], [{"type": "expression", "expression": "dcraft_keyed_hash(phone)", "output_column": "h"}])
