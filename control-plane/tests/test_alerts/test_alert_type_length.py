"""A kind of alert that is too long for its column is refused at the door, not lost when it is stored."""
from uuid import uuid4

import pytest
from pydantic import ValidationError

from app.api.platform.lake_internal import AlertIn
from app.models.system import Alert


def test_the_route_takes_what_the_column_holds():
    fields = {"connection_id": uuid4(), "severity": "warning", "title": "t", "message": "m"}
    longest = Alert.alert_type.type.length
    assert AlertIn(alert_type="a" * longest, **fields).alert_type
    with pytest.raises(ValidationError):
        AlertIn(alert_type="a" * (longest + 1), **fields)
