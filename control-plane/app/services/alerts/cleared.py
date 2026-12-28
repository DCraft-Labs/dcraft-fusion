"""Closes the alert about changes set aside once none are waiting any more.

The writers raise it, but none of them hears that somebody sent the changes again or threw them away,
so the alert would go on saying that they wait.
"""
from datetime import timedelta

from sqlalchemy import or_
from sqlalchemy.orm import Session

from app.models.system import Alert
from app.services import load_dead_letters
from app.services.alerts.rules import now, resolve
from app.services.platform import connect_letters

# Only alerts about waiting messages. "Changes left out" has the same type but asks for a new load.
WAITING_TITLES = ("Changes are set aside", "Changes set aside")


def run(db: Session) -> None:
    at = now()
    found = db.query(Alert).filter(
        Alert.alert_type == "sink_dead_letter", Alert.resolved.is_(False), Alert.connection_id.isnot(None),
        Alert.triggered_at < at - timedelta(minutes=1),  # not while the writer is still setting aside
        or_(*[Alert.title.startswith(title) for title in WAITING_TITLES])).all()
    if not found:
        return
    with load_dead_letters.connect() as client:
        for alert in found:
            streams = (f"fusion:sink:dead:{alert.connection_id}", connect_letters.dead_key(alert.connection_id))
            if not any(client.xlen(stream) for stream in streams):
                resolve(db, alert, "Nothing is set aside any more", at)
    db.commit()
