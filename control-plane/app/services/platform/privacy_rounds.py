"""What the privacy module does by itself. ``lakeops`` calls it every few seconds."""
from __future__ import annotations

import logging
from typing import Dict

from sqlalchemy.orm import Session

from app.services.keys import rounds as key_rounds
from app.services.platform import privacy_again, privacy_anchor, privacy_erasure, privacy_known, privacy_outside, privacy_requests

log = logging.getLogger(__name__)


def run(db: Session) -> Dict[str, int]:
    """Each part commits by itself. One that fails must not stop the others."""
    out: Dict[str, int] = {}
    for name, part in (("keys_checked", key_rounds.run), ("known_copies", privacy_known.remember_due), ("open", privacy_erasure.advance_all), ("again", privacy_again.advance_all), ("outside", privacy_outside.advance_all), ("warned", privacy_requests.warn_due),
                       ("answered", privacy_requests.answer_due), ("ledger_copies", privacy_anchor.write_due)):
        try:
            out[name] = part(db)
        except Exception as exc:  # its text could hold personal data
            db.rollback()
            log.error("privacy: %s failed: %s", name, type(exc).__name__)
    return out
