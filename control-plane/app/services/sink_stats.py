"""What the sinks last reported to Redis. None always means "not reported", never zero."""
import json
import logging
from datetime import datetime
from typing import Iterable, Optional, Tuple

import redis

from app.config import settings

log = logging.getLogger(__name__)


def totals(connection_ids: Iterable) -> Tuple[Optional[int], Optional[datetime]]:
    """Changes applied since each sink started, summed, and the latest commit of any of them."""
    keys = [f"fusion:sink:stats:{cid}" for cid in connection_ids]
    if not keys:
        return None, None
    try:
        client = redis.from_url(settings.REDIS_URL, decode_responses=True, socket_timeout=5)
        reports = [json.loads(raw) for raw in client.mget(keys) if raw]
    except (redis.RedisError, ValueError):
        log.exception("could not read the sink statistics")
        return None, None
    if not reports:
        return None, None
    commits = [datetime.fromisoformat(r["last_commit_at"].replace("Z", "+00:00"))
               for r in reports if r.get("last_commit_at")]
    return sum(int(r.get("events_applied") or 0) for r in reports), max(commits, default=None)
