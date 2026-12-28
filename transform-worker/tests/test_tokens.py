"""The mask token: the same tokens as the lake sink and the connect service, and nothing without the customer's key."""
import base64
import json
import pathlib

import pytest

pytest.importorskip("duckdb")
pytest.importorskip("pyarrow")

import engine  # noqa: E402
import tokens  # noqa: E402
from postgres_steps import Steps  # noqa: E402

CASES = json.loads((pathlib.Path(__file__).parents[2] / "cdc-sink-go/keys/testdata/sealed.json").read_text())
STEPS = [{"type": "mask", "column": "mail", "strategy": "token"}]


def run(token, *mails):
    rows = {(str(i),): {"id": i, "mail": m} for i, m in enumerate(mails)}
    return [r["mail"] for r in Steps(engine.DuckDBTransformEngine().STEP_HANDLERS, 1, "256MB").run(STEPS, ["id"], rows, {}, token).rows.values()]


def test_the_same_tokens_everywhere():
    for case in CASES:
        key = tokens.Key(lambda: {"key": case["key"], "valid_for_seconds": 60}).ready()
        assert run(key, case["text"], None, case["text"]) == [case["token"], None, case["token"]]


def test_without_the_key_nothing_is_stored():
    def gone():
        raise ConnectionError("no")
    with pytest.raises(RuntimeError, match="nothing is written"):
        tokens.Key(gone).ready()
    with pytest.raises(RuntimeError, match="nobody gives the key"):
        run(None, "a@b.c")
    with pytest.raises(ValueError, match="event format 2"):
        engine.DuckDBTransformEngine().execute_pipeline([{"mail": "a@b.c"}], STEPS)


def test_the_key_is_asked_for_again(monkeypatch):
    asked = []
    key = tokens.Key(lambda: asked.append(1) or {"key": base64.b64encode(bytes(32)).decode(), "valid_for_seconds": 60})
    key.ready(), key.ready()
    assert len(asked) == 1
    key._until = 0
    key.ready()
    assert len(asked) == 2
