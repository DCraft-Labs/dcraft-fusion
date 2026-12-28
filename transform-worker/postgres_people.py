"""Keeps erased people out of PostgreSQL destinations: the "do not load again" list of one connection.

Owned by the privacy module (contract/README.md, section 3). The same rules are in
``cdc-sink-go/suppress.go`` and ``platform-go/internal/connect/people.go``. The list holds keyed
hashes, never people. While it cannot be loaded, nothing may be written.
"""
from __future__ import annotations

import hashlib
import hmac
import json
import os
import socket
import time
from collections import Counter
from decimal import Decimal
from typing import Any, Callable, Dict, List, Mapping, Optional, Tuple
from urllib.parse import urlencode

import person_spelling

ASK_AGAIN = 10.0
ASK_IN_IDLE = 30.0
MARGIN = 60.0  # a transaction that starts now must end before the list runs out
MIN_KEY_BYTES = 32

Key = Tuple[str, ...]
Rows = Dict[Key, Optional[Dict[str, Any]]]


class CannotKeepOut(RuntimeError):
    """Nothing may be written. The text names no person."""


def person_texts(value: Any, column_type: str = "text") -> List[str]:
    """The ways a value can be written as a person's ID. ``column_type`` is the type in PostgreSQL."""
    if value is None or isinstance(value, (dict, list)):
        return []
    if isinstance(value, bool):
        return ["true" if value else "false"]
    if isinstance(value, (int, float, Decimal)):
        return person_spelling.of_number(repr(value) if isinstance(value, float) else str(value))
    if column_type.startswith(("numeric", "real", "double", "integer", "bigint")):
        return person_spelling.of_number(str(value))
    return person_spelling.of_base64(str(value)) if column_type == "bytea" else person_spelling.of_text(str(value))


class ErasedPeople:
    def __init__(self, cp: Any, connection_id: str, clock: Callable[[], float] = time.monotonic):
        """``cp`` has get(path) and post(path, body), like ControlPlane in ``postgres_events.py``."""
        self._cp, self._id, self._clock = cp, connection_id, clock
        self._tables: Dict[str, dict] = {}
        self._encrypted: set = set()  # tables with columns that must be stored encrypted, which this destination cannot do
        self._writes: Optional[set] = None  # what this connection writes, as the control plane knows it; None: nobody is on the list
        self._met: set = set()  # tables that the list was loaded for after their name was first seen
        self._asked = self._until = self._looked = float("-inf")
        self._key = os.getenv("PERSON_HASH_KEY", "").encode()

    def keep_out(self, message: Dict[str, Any], rows: Rows, columns: Mapping[str, str]) -> Rows:
        """The rows to write. The row of an erased person becomes a delete (None), or is left out when
        the person is its key: then there is no older row to delete.

        Call it inside the transaction, after the lock of the connection was taken and before the
        transform steps: the list names the column as the source has it. ``columns`` gives their types.
        """
        ref = self._ready(message)
        if ref in self._encrypted:
            raise CannotKeepOut(f"columns of {ref} must be stored encrypted, which the PostgreSQL destination cannot do. Write this table to another "
                                "destination or under another name, or switch the encryption of its columns off")
        entry = self._tables.get(ref)
        if not entry or not entry["people"]:
            return rows
        if len(self._key) < MIN_KEY_BYTES:
            raise CannotKeepOut(f"people were erased from {ref}, but PERSON_HASH_KEY is not set to at least {MIN_KEY_BYTES} characters")
        field, gone = entry.get("person_field"), set(entry["people"])
        if not field:
            raise CannotKeepOut(f"people were erased from {ref}, but its person column is not known any more")
        names = {c.lower(): t for c, t in columns.items()}
        if field.lower() not in names and field.split(".")[0].lower() not in names:
            raise CannotKeepOut(f"people were erased from {ref}, but their column is not in the rows")
        in_key = field.lower() in {k.lower() for k in message.get("primary_keys") or []}
        kind = names.get(field.lower(), "text")
        held: Counter = Counter()
        out: Rows = {}
        for key, row in rows.items():
            found, left = self._without(row, field.split("."), gone, kind) if row is not None else ([], row)
            if row is not None and not found and "." in field:  # a column whose own name has a dot
                found, left = self._without(row, [field], gone, kind)
            held.update(found)
            if left is not None or row is None or not in_key:
                out[key] = left
        if held:
            self._cp.post("/privacy/held", {"connection_id": self._id, "held": [
                {"table_ref": ref, "person_hash": h, "count": n} for h, n in held.items()]})
        return out

    def nobody(self, message: Dict[str, Any]) -> bool:
        """Whether nobody was erased from this table, so that its rows need no look. Call it like ``keep_out``."""
        ref = self._ready(message)
        return ref not in self._encrypted and not (self._tables.get(ref) or {}).get("people")

    def _ready(self, message: Dict[str, Any]) -> str:
        self._refresh()
        ref = f"{message['dest_schema']}.{message['dest_table']}".lower()
        if self._writes is not None and ref not in self._writes and ref not in self._tables and ref not in self._met:
            # The table got its name after the list was made. The control plane carries people over when it is asked.
            self._load(old_will_do=False)
            self._met.add(ref)
        return ref

    def look(self) -> None:
        """Loads the list again when it is old. Call it all the time, also when there is nothing to write, but only
        for a destination that ``keep_out`` protects: an erasure waits until every active connection has loaded the
        list that names the person. A failure does not matter here: ``keep_out`` asks again before anything is written.
        """
        now = self._clock()
        if now - self._asked < ASK_IN_IDLE or now - self._looked < ASK_AGAIN:
            return
        self._looked = now
        try:
            self._refresh()
        except CannotKeepOut:
            pass

    def _refresh(self) -> None:
        now = self._clock()
        if now - self._asked >= ASK_AGAIN:
            self._load(old_will_do=now + MARGIN < self._until)

    def _load(self, old_will_do: bool) -> None:
        now = self._clock()
        query = urlencode({"connection_id": self._id, "reader": f"postgres/{socket.gethostname()}"})
        try:
            answer = self._cp.get(f"/privacy/suppressed?{query}")
            tables, valid = answer["tables"], float(answer["valid_for_seconds"])
            writes = set(answer["writes"]) if answer.get("writes") is not None else None
            encrypted = {str(ref).lower() for ref in answer.get("sealed") or {}}
        except Exception as exc:
            if old_will_do:
                return  # the last list is still good
            raise CannotKeepOut(f"writing stopped to keep erased people out: the list did not load ({type(exc).__name__})") from None
        self._encrypted = encrypted
        self._tables, self._writes, self._asked, self._until = tables, writes, now, now + valid

    def _erased(self, value: Any, gone: set, kind: str) -> Optional[str]:
        for text in person_texts(value, kind):
            found = hmac.new(self._key, text.encode(), hashlib.sha256).hexdigest()
            if found in gone:
                return found
        return None

    def _without(self, row: Dict[str, Any], path: List[str], gone: set, kind: str) -> Tuple[List[str], Optional[Dict[str, Any]]]:
        """The erased people in the row, and what is left of it: nothing, unless the column is a list of people."""
        name = next((n for n in row if n.lower() == path[0].lower()), None)
        value = row.get(name) if name is not None else None
        if len(path) > 1 or isinstance(value, str) and value[:1] == "[":
            try:
                value = json.loads(value) if isinstance(value, str) else value
            except ValueError:
                pass
        if len(path) > 1:
            inner = value if isinstance(value, list) else [value]
            found = [h for one in inner if isinstance(one, dict) for h in self._without(one, path[1:], gone, "text")[0]]
            return found, None if found else row
        if isinstance(value, list):
            hits = [self._erased(v, gone, kind) for v in value]
            found = [h for h in hits if h]
            if not found:
                return [], row
            kept = [v for v, h in zip(value, hits) if not h]
            return found, {**row, name: json.dumps(kept, ensure_ascii=False) if isinstance(row[name], str) else kept}
        hit = self._erased(value, gone, kind)
        return ([hit], None) if hit else ([], row)
