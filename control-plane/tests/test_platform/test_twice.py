"""Saving the same thing a second time gets a clear answer and leaves nothing half written."""
import pytest

from app.models.platform import Evidence
from tests.test_platform.test_people import ask  # noqa: F401


@pytest.mark.parametrize("path, body, what", [
    ("/platform/agents", {"name": "bot", "external_subject": "bot-1"}, "agent"),
])
def test_a_second_one_is_refused(ask, db, path, body, what):  # noqa: F811
    first = ask("root", "POST", path, body)
    assert first.status_code == 201, first.text
    entries = db.query(Evidence).count()
    second = ask("root", "POST", path, body)
    assert (second.status_code, second.json()["detail"]) == (409, f"This {what} already exists")
    assert db.query(Evidence).count() == entries
    assert [a["name"] for a in ask("root", "GET", path).json()] == ["bot"]
