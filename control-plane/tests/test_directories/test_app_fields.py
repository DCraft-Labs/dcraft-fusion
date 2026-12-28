"""The settings that the Go code of an application reads are the ones that the console offers."""
import re
from pathlib import Path

import pytest

from app import connectors

CODE = Path(__file__).resolve().parents[3] / "platform-go" / "internal" / "connect"
FILES = {"google_drive", "sharepoint", "confluence", "box", "dropbox"}
ALSO = {"sharepoint": ["docstore", "docread", "entra"], "entra": ["directory"], "okta": ["directory"], "servicenow": ["docread"],
        **{k: ["docstore", "docread"] for k in FILES - {"sharepoint"}}}
ONLY_HERE = {"everyone_may_read", "own_address"}  # used by rights_gate.py and webhook_addresses.py
GIVEN = {"address", "customer", "short_address"}  # by webhook_addresses.py, not by a person

APPS = [c for c in connectors.ALL if c.group == "apps"]


@pytest.mark.parametrize("kind", APPS, ids=lambda c: c.connector_type)
def test_console_and_connector_know_the_same_settings(kind):
    text = "".join(f.read_text() for folder in [kind.connector_type, *ALSO.get(kind.connector_type, [])]
                   for f in (CODE / folder).glob("*.go") if not f.name.endswith("_test.go"))
    read = set(re.findall(r'\bs\.(?:Str|Int|Bool)\("([a-z_]+)"', text))
    for names in re.findall(r"\bs\.Need\(([^)]*)\)", text):
        read |= set(re.findall(r'"([a-z_]+)"', names))
    offered = {f.key for f in kind.fields}
    assert read - (GIVEN if kind.connector_type == "webhook" else set()) == offered - ONLY_HERE


def test_every_application_that_sends_rights_says_how_fast():
    from app.services.platform.rights_delay import VENDORS

    silent = {c.connector_type for c in APPS if any(f.key == "everyone_may_read" for f in c.fields)}  # send no rights
    assert {c.connector_type for c in APPS} - silent == set(VENDORS)
