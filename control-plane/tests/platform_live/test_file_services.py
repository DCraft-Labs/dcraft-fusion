"""Services that read pictures and recordings: where files may be sent, and the alert when one does not answer."""
import pytest

from app.models.capture import ConnectorState
from app.models.system import Alert
from app.services.platform import file_service_watch, residency_regions

LAKE = {"catalog_type": "rest", "catalog_uri": "http://catalog", "warehouse": "s3://lake", "aws_region": "eu-central-1", "namespace": "lake"}
READS = {"connect": {"client_id": "a", "client_secret": "b", "enterprise_id": "1", "read_pictures": True, "pictures_by": "OpenAI-compatible model",
                     "pictures_url": "https://eyes.example.com/v1", "pictures_model": "m"}}
COLUMNS = {("box", "files"): ["item_id", "name", "text"], ("box", "principals"): ["principal_id", "text"]}


@pytest.fixture(autouse=True)
def offline(monkeypatch):
    monkeypatch.setattr(residency_regions, "_bucket", lambda name: None)
    monkeypatch.setattr(residency_regions, "_alias", lambda host: None)


def test_files_go_to_no_service_in_a_forbidden_region(world):
    world.module("residency")
    lake = world.system("destination", "iceberg", dict(LAKE))
    source = world.system("source", "box", READS, COLUMNS)
    off = world.system("source", "box", {"connect": {**READS["connect"], "read_pictures": False}}, COLUMNS, name="box without a service")
    world.policy("residency", {"allowed_regions": ["area:eea"]})
    assert world.connect(off, lake, "files").status_code == 201
    refused = world.connect(source, lake, "files")
    assert refused.status_code == 409 and "the service for pictures eyes.example.com" in refused.json()["detail"]
    assert world.connect(source, lake, "principals").status_code == 201  # no file is in it
    places = {p["place"]: p for p in world.api.get("/residency/places").json()}
    assert places["host:eyes.example.com"]["label"] == "the service for pictures eyes.example.com"
    assert world.api.put("/residency/places", json={"place": "host:eyes.example.com", "region": "de"}).status_code == 200
    assert world.connect(source, lake, "files").status_code == 201


def test_an_alert_while_the_service_does_not_answer(world):
    source = world.system("source", "box", READS, COLUMNS)

    def state(**texts):
        world.db.merge(ConnectorState(source_id=source.source_id, state={"source": {"texts": texts}}))
        world.db.commit()
        file_service_watch.tick(world.db)
        return [(a.title, a.resolved) for a in world.db.query(Alert).filter(Alert.alert_type == file_service_watch.FAILS)]

    assert state(files=9, no_text_found=2) == []
    assert [(t.split(" ")[0], done) for t, done in state(files=9, service_failed=3)] == [("3", False)]
    assert [(t.split(" ")[0], done) for t, done in state(files=9, service_failed=1)] == [("1", False)]
    assert [done for _, done in state(files=9)] == [True]
