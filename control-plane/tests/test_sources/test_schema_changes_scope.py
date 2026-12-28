"""A superuser sees and reviews the schema changes of every customer, the others only their own."""
from datetime import datetime, timezone

from app.models.schema_evolution import SchemaChangeEvent

from ..api_fixtures import *  # noqa: F401,F403


def test_who_sees_a_change(client, db_session, sample_source, admin_headers, stranger_headers, superuser_headers):
    db_session.query(SchemaChangeEvent).delete()  # other tests leave some
    event = SchemaChangeEvent(source_id=sample_source.source_id, table_name="orders", change_type="column_added",
                              status="pending", detected_by="system", new_schema={}, schema_diff={"added": ["channel"]}, is_breaking=False,
                              detected_at=datetime.now(timezone.utc))
    db_session.add(event)
    db_session.commit()

    def seen(headers):
        return client.get("/api/v1/schema-evolution/events", headers=headers).json()["total"]

    assert seen(admin_headers) == 1
    assert seen(stranger_headers) == 0
    assert seen(superuser_headers) == 1
    review = f"/api/v1/schema-evolution/events/{event.event_id}/review"
    assert client.post(review, json={}, headers=stranger_headers).status_code in (403, 404)
    assert client.post(review, json={}, headers=superuser_headers).status_code == 200
