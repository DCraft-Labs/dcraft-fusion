"""A place in the queue for requests that wait for a server outside. Each holds a thread of the API,
so one person, and all of them together, get only a part of the threads."""
from __future__ import annotations

from collections import Counter
from typing import Any, AsyncIterator

from fastapi import Depends, HTTPException, status

from app.auth.dependencies import get_current_user

EACH = 3   # per person and API process
ALL = 20   # of the 40 threads of a process
_running: Counter = Counter()


async def one_of_few(user: Any = Depends(get_current_user)) -> AsyncIterator[None]:
    if _running[user.user_id] >= EACH:
        raise HTTPException(status.HTTP_429_TOO_MANY_REQUESTS, detail=f"{EACH} of your checks are still running. Wait until one of them is done.")
    if sum(_running.values()) >= ALL:
        raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail="Too many checks are running at the moment. Try again in a minute.")
    _running[user.user_id] += 1
    try:
        yield
    finally:
        _running[user.user_id] -= 1
        if not _running[user.user_id]:
            del _running[user.user_id]
