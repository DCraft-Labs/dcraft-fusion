"""Raises an alert while the service that reads pictures or recordings of a source does not answer."""
from __future__ import annotations

from typing import Dict, Tuple

from sqlalchemy.orm import Session

from app.connectors import file_services
from app.models.capture import ConnectorState
from app.models.source_destination import Source
from app.models.system import Alert
from app.services.platform import access_alerts, connect_settings

FAILS = "file_service_fails"
STATE = "service_failed"  # doctext.ServiceFailed


def _waiting(db: Session) -> Dict[str, Tuple[Source, int]]:
    """The sources that use a service, with files that it did not answer for."""
    count = ConnectorState.state["source"]["texts"][STATE].astext
    rows = (db.query(Source, count).join(ConnectorState, ConnectorState.source_id == Source.source_id)
            .filter(Source.is_deleted.is_(False), count.isnot(None), count != "0"))
    return {str(s.source_id): (s, int(n)) for s, n in rows if file_services.addresses(connect_settings.of(s.config or {}) or {})}


def tick(db: Session) -> None:
    waiting = _waiting(db)
    for key, (source, n) in waiting.items():
        access_alerts.raise_(db, FAILS, key, bank_id=source.bank_id, severity="warning",
                             title=f"{n} file{'s' * (n != 1)} of {source.source_name} wait{'s' * (n == 1)} for a service",
                             message="The service that reads pictures or recordings does not answer, so the text of these files is missing. "
                                     "Each file says why in its column text_note. They are tried again by themselves, about every 30 minutes.",
                             context={"source_id": key, "waiting": n})
    for alert in db.query(Alert).filter(Alert.alert_type == FAILS, Alert.resolved.is_(False)).all():
        key = (alert.alert_context or {}).get("key")
        if key not in waiting:
            access_alerts.close(db, FAILS, key, "No file waits for a service any more")
    db.commit()
