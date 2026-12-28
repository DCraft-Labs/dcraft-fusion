"""What of the running system a person may see.

A superuser sees everything. Everybody else sees only what serves connections of their own customer,
and nothing of the others: the same rule as for the connections themselves.
"""
from __future__ import annotations

import hashlib
from typing import Any, Dict, List, Optional, Set

from fastapi import Depends
from fastapi.security import HTTPAuthorizationCredentials, HTTPBearer
from sqlalchemy.orm import Session

from app.auth.dependencies import CurrentUser, get_current_user
from app.auth.scope import in_reach
from app.database import get_db
from app.models.connection import Connection

_token = HTTPBearer(auto_error=False)


async def signed_in(credentials: Optional[HTTPAuthorizationCredentials] = Depends(_token),
                    db: Session = Depends(get_db)) -> Optional[CurrentUser]:
    """Who asks, or nobody: for a route that also answers without a sign-in, such as the health check."""
    if credentials is None:
        return None
    try:
        return await get_current_user(credentials, db)
    except Exception:  # a token that no longer works is the same as none: less is shown, never more
        return None


def own_connections(db: Session, user: Any) -> Optional[Set[str]]:
    """The connections of the person's customer. None: a superuser, for whom nothing is hidden."""
    if getattr(user, "is_superuser", False):
        return None
    rows = db.query(Connection.connection_id).filter(in_reach(Connection, user), Connection.is_deleted == False)  # noqa: E712
    return {str(connection_id) for (connection_id,) in rows}


def worker(found: Dict[str, Any], own: Optional[Set[str]]) -> Optional[Dict[str, Any]]:
    """One heartbeat as the person may see it. None: not at all."""
    if own is None or found["connection_id"] in own:
        return found
    if found["connection_id"] is not None or not own:
        return None
    # A worker that serves many connections: that it runs concerns everybody it serves. Its machine,
    # its counts and its last error can tell of other customers.
    return {**found, "worker_id": "Shared worker", "hostname": None, "pod_name": None, "last_error": None,
            "events_processed": 0, "errors_count": 0}


def pods(found: List[Dict[str, Any]], own: Optional[Set[str]]) -> List[Dict[str, Any]]:
    """Only a committer belongs to one connection, and is named after it (committer_provisioner)."""
    if own is None:
        return found
    marks = [f"-committer-{hashlib.sha256(connection_id.encode()).hexdigest()[:10]}" for connection_id in own]
    return [pod for pod in found if any(mark in (pod["name"] or "") for mark in marks)]
