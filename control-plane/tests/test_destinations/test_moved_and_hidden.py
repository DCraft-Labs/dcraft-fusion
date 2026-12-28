"""The edit form of a lake sends back everything it was shown."""
import pytest

from app.models.source_destination import Destination

STORED = {"catalog_type": "rest", "catalog_uri": "https://lake.example", "warehouse": "w", "s3_proxy_uri": "http://p:canary@proxy:3128",
          "aws_secret_access_key": "canary-key", "own_token": "canary-token"}


@pytest.fixture
def lake(db_session, sample_destination):
    sample_destination.connection_config = STORED
    db_session.commit()
    return f"/api/v1/destinations/{sample_destination.destination_id}", sample_destination.destination_id


def test_saving_what_was_shown_keeps_every_secret(client, admin_headers, lake, db_session):
    url, key = lake
    shown = client.get(url, headers=admin_headers).json()["connection_config"]
    assert "canary" not in str(shown)
    saved = client.patch(url, headers=admin_headers, json={"config": {**shown, "aws_secret_access_key": "", "warehouse": "other"}})
    assert saved.status_code == 200, saved.json()
    assert "canary" not in saved.text
    db_session.expire_all()
    assert db_session.get(Destination, key).connection_config == {**STORED, "warehouse": "other"}
