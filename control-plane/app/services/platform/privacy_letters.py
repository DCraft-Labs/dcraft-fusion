"""Takes one person out of the letters that the writers set aside (dead letters).

The lake's sink keeps them in ``fusion:sink:dead:<connection>``; ``privacy_letters_other`` knows the
places of the other writers. A writer sets messages aside there that it could not use. They hold whole source rows, have no
length limit, and are sent again later. The sink keeps erased people out of new letters; this
file cleans the letters that exist already.

Rows are cut out of the message text by position, so the other rows keep every byte.
"""
from __future__ import annotations

import json
import re
import time
from functools import partial
from json.decoder import scanstring
from typing import Any, Callable, Dict, Iterator, List, Optional, Tuple
from uuid import UUID

import redis
from sqlalchemy.orm import Session

from app.config import settings
from app.models.connection import Connection
from app.models.platform import ErasureRequest, TableSchema
from app.services.platform import privacy, privacy_letters_other as other, privacy_spelling
from app.services.platform.privacy_tables import survey

PAGE = 20
STEP_SECONDS = 10.0  # per call: the request row is locked meanwhile
LISTED = 100
_WS = " \t\n\r"

# Replaces a letter only if it is still there. A replay may have taken it in between.
_REPLACE = """
if redis.call('XDEL', KEYS[1], ARGV[1]) == 0 then return 0 end
if #ARGV > 1 then redis.call('XADD', KEYS[1], '*', unpack(ARGV, 2)) end
return 1
"""


class _Number(str):
    """A JSON number as it was written."""


_decoder = json.JSONDecoder(parse_float=_Number, parse_int=_Number, strict=False)
NO, SURE, GUESS = 0, 1, 2  # GUESS: the value is there, but we do not know that its column is the person's
Match = Callable[[Any], int]
Kinds = Callable[[Any, str], str]


# ---------------------------------------------------------------- finding the person

def _is(value: Any, person: str, kind: str) -> bool:
    if isinstance(value, _Number):
        return person in privacy_spelling.of_number(value)
    return isinstance(value, str) and person in privacy_spelling.spellings(value, kind)


def _anywhere(value: Any, person: str) -> bool:
    if isinstance(value, dict):
        return any(_anywhere(v, person) for v in value.values())
    if isinstance(value, list):
        return any(_anywhere(v, person) for v in value)
    return _is(value, person, "any")


def _leaf(value: Any, person: str, kind: str) -> bool:
    if isinstance(value, list):
        return any(_leaf(v, person, kind) for v in value)
    return _is(value, person, kind)


def _at(value: Any, path: List[str], person: str, kind: str) -> bool:
    if isinstance(value, list):
        return any(_at(v, path, person, kind) for v in value)
    if not isinstance(value, dict):
        return False
    return any((_at(v, path[1:], person, kind) if len(path) > 1 else _leaf(v, person, kind))
               for k, v in value.items() if k.lower() == path[0].lower())


def matcher(person: str, field: Optional[str], kind: str = "text") -> Match:
    """Looks in one field of a row, or in every value when the field is not known. ``person`` is normalized."""
    def match(row: Any) -> int:
        if not field or not isinstance(row, dict):  # not a dict: a bare key value, whose column is not named
            return GUESS if _anywhere(row, person) else NO
        return SURE if _at(row, field.split("."), person, kind) or _at(row, [field], person, kind) else NO
    return match


def _kinds(db: Session) -> Kinds:
    """What a column of a message holds, by the ``schema_id`` the message names."""
    known: Dict[Any, Optional[Dict[str, str]]] = {}

    def kind_of(schema_id: Any, field: str) -> str:
        if not schema_id:
            return "text"  # its source declares no types
        if schema_id not in known:
            row = db.get(TableSchema, schema_id) if isinstance(schema_id, int) else None
            known[schema_id] = {str(c["name"]).lower(): str(c["type"]).lower() for c in row.columns} if row else None
        types = known[schema_id]
        return "any" if types is None else privacy_spelling.KINDS.get(types.get(field.lower(), ""), "text")
    return kind_of


def _in_text(text: str, person: str) -> bool:
    """For text that is not valid JSON. Finds the person as a whole word, also when written with escapes."""
    plain = re.sub(r"\\u([0-9a-fA-F]{4})", lambda m: chr(int(m.group(1), 16)), text).replace("\\/", "/")
    plain = plain.encode("utf-16", "surrogatepass").decode("utf-16", "replace")
    wanted = re.compile(r"(?<!\w)(?:" + "|".join(map(re.escape, privacy_spelling.written(person))) + r")(?!\w)")
    return any(wanted.search("".join(c.lower()[0] for c in t)) for t in (text, plain))


# ---------------------------------------------------------------- cutting rows out

def _skip(s: str, i: int) -> int:
    while i < len(s) and s[i] in _WS:
        i += 1
    return i


def _items(s: str, i: int, close: str) -> Iterator[int]:
    """Yields where each item of the object or list opened before ``i`` starts. The caller sends its end back."""
    i = _skip(s, i)
    if s[i:i + 1] == close:
        yield -i - 1
        return
    while True:
        end = yield i
        i = _skip(s, end)
        if s[i:i + 1] == close:
            yield -i - 1
            return
        if s[i:i + 1] != ",":
            raise ValueError("not JSON")
        i = _skip(s, i + 1)


def _members(s: str, i: int) -> Tuple[List[Tuple[str, Any, int, int, int]], int]:
    """The members of the object at ``i`` as (name, value, start, value start, end), and the object's end."""
    if s[i:i + 1] != "{":
        raise ValueError("not an object")
    out: List[Tuple[str, Any, int, int, int]] = []
    walk = _items(s, i + 1, "}")
    at = next(walk)
    while at >= 0:
        if s[at:at + 1] != '"':
            raise ValueError("not JSON")
        name, end = scanstring(s, at + 1, False)
        end = _skip(s, end)
        if s[end:end + 1] != ":":
            raise ValueError("not JSON")
        start = _skip(s, end + 1)
        value, end = _decoder.raw_decode(s, start)
        out.append((name, value, at, start, end))
        at = walk.send(end)
    return out, -at


def _event(s: str, start: int, end: int, event: Any, match: Match) -> Tuple[Optional[str], int]:
    """The event's text without the person, or None when the whole event has to go, and how sure that is."""
    if not isinstance(event, dict):
        hit = match(event)
        return (None if hit else s[start:end]), hit
    # Other members are searched too, but not bare ones: a position or a time could equal a short id.
    hits = [match(v) for k, v in event.items() if k in ("pk", "after") or (k != "before" and isinstance(v, dict))]
    if any(hits):
        return None, SURE if SURE in hits else GUESS
    hit = match(event.get("before"))
    if not hit:
        return s[start:end], NO
    members, _ = _members(s, start)
    return "{" + ",".join(s[a:z] for name, _, a, _, z in members if name != "before") + "}", SURE


def clean_message(text: str, person: str, field: Optional[str], stored: Optional[str] = None,
                  dropped: Optional[List[int]] = None, kinds: Optional[Kinds] = None) -> Tuple[Optional[str], int, bool]:
    """``(text, rows changed, sure)``. Text is None when nothing useful is left. Not sure: what was taken
    out may have belonged to somebody else. ``dropped`` receives which of the changes went."""
    try:
        members, end = _members(text, _skip(text, 0))
        if _skip(text, end) != len(text):
            raise ValueError("not JSON")
        lists = [m for m in members if m[0] == "events"]
        if len(lists) > 1 or (lists and not isinstance(lists[0][1], list)):
            raise ValueError("not a message")
        whole = {m[0]: m[1] for m in members}
        if not lists and other.row_letter(whole):
            hit = other.clean_row(whole, (field, stored), lambda *what: matcher(person, *what))
            return (None if hit else text), int(bool(hit)), hit != GUESS
        if not lists:
            hit = _anywhere(whole, person)
            return (None if hit else text), 0, not hit
        schema_id = str(whole.get("schema_id") or "")
        match = matcher(person, field, kinds(int(schema_id) if schema_id.isdigit() else schema_id, field) if kinds and field else "text")
        _, _, _, start, end = lists[0]
        kept, changed, sure, seen = [], 0, True, 0
        walk = _items(text, start + 1, "]")
        at = next(walk)
        while at >= 0:
            event, stop = _decoder.raw_decode(text, at)
            left, hit = _event(text, at, stop, event, match)
            changed += hit != NO
            sure = sure and hit != GUESS
            if left is not None:
                kept.append(left)
            elif dropped is not None:
                dropped.append(seen)
            seen += 1
            at = walk.send(stop)
    except (ValueError, RecursionError):
        return (None if _in_text(text, person) else text), 0, False
    if not changed:
        return text, 0, True
    return (text[:start] + "[" + ",".join(kept) + "]" + text[end:] if kept else None), changed, sure


# ---------------------------------------------------------------- the streams

def _after(entry_id: str) -> str:
    ms, seq = entry_id.split("-")
    return f"{ms}-{int(seq) + 1}"


def _key(connection_id: str) -> str:
    return f"fusion:sink:dead:{connection_id}"


def _clean_letter(client: Any, key: str, entry_id: bytes, letter: Dict[bytes, bytes], person: str,
                  fields: Dict[str, Optional[str]], stored: Dict[str, str], totals: Dict[str, Any], kinds: Kinds) -> None:
    def text(name: bytes) -> str:
        return letter.get(name, b"").decode("utf-8", "surrogateescape")

    table = text(b"table").strip().lower()
    if table and table not in fields:
        return  # not part of this erasure: the certificate lists it as not covered
    message = text(b"task")
    dropped: List[int] = []
    left, rows, sure = clean_message(message, person, fields.get(table), stored.get(table), dropped, kinds)
    fresh = dict(letter)
    if left is not None:
        fresh[b"task"] = left.encode("utf-8", "surrogateescape")
        if _in_text(text(b"reason"), person):
            fresh[b"reason"] = b"left out, because it named an erased person"
        if fresh == letter:
            return
    args: List[bytes] = [entry_id]
    if left is not None:
        for name, value in fresh.items():
            args += [name, value]
    if b"keys" in letter:
        if not other.replace_keyed(client, key, table, letter[b"keys"], args, dropped):
            return
    elif not client.eval(_REPLACE, 1, key, *args):
        return
    _count(totals, left is None, rows, sure or left == message, table, text(b"entry"))


def _count(totals: Dict[str, Any], deleted: bool, rows: int, sure: bool, table: str, entry: str) -> None:
    totals["letters_deleted" if deleted else "letters_changed"] += 1
    totals["rows"] += rows
    if not sure:
        # Other people's changes may be lost too, so the table has to be loaded again.
        totals["uncertain"] += 1
        name = table or "unknown table"
        if name not in totals["reload"]:
            totals["reload"].append(name)
        if len(totals["uncertain_entries"]) < LISTED:
            totals["uncertain_entries"].append(entry)


def new_totals() -> Dict[str, Any]:
    return {"letters_changed": 0, "letters_deleted": 0, "rows": 0, "uncertain": 0, "reload": [],
            "uncertain_entries": []}


def sweep(db: Session, req: ErasureRequest, plan: Dict[str, Any], person: str) -> bool:
    """Works through all streams of the customer for a few seconds. True when it reached the end.

    ``plan["sweep"]`` holds where to go on, ``plan["letters"]`` the totals. Neither holds the person.
    """
    person = privacy.normalize(person)
    totals = plan.setdefault("letters", new_totals())
    client = redis.from_url(settings.REDIS_URL, socket_connect_timeout=3, socket_timeout=15)
    until = time.monotonic() + STEP_SECONDS
    try:
        state = plan.get("sweep")
        if state is None:
            every = [str(c) for (c,) in privacy.owned(db.query(Connection.connection_id), Connection, req.bank_id)]
            keys = [k for c in every for k in (_key(c), other.CONNECT + c) if client.exists(k)]
            state = plan["sweep"] = {"todo": keys, "own": every, "from": "-", "to": None}
        fields = _person_fields(db, req.bank_id, plan)
        kinds = _kinds(db)
        stored = {e["table_ref"]: e["person_key"] for e in plan["tables"].values() if not e.get("by")}
        while state["todo"]:
            key = state["todo"][0]
            connection = key.rsplit(":", 1)[-1]
            if state["to"] is None:  # letters we write ourselves come after this one
                last = client.xrevrange(key, count=1)
                state["to"] = last[0][0].decode() if last else "0-1"
            page = client.xrange(key, min=state["from"], max=state["to"], count=PAGE)
            for entry_id, letter in page:
                _clean_letter(client, key, entry_id, letter, person, fields.get(connection, fields[""]), stored, totals, kinds)
                state["from"] = _after(entry_id.decode())
                if time.monotonic() > until:
                    return False
            if len(page) < PAGE:
                state["todo"].pop(0)
                state.update({"from": "-", "to": None})
        if not other.sweep_list(client, state, set(state["own"]), fields, person, partial(clean_message, kinds=kinds), _in_text,
                                lambda *what: _count(totals, *what), until):
            return False
        plan["sweep"] = None
        return True
    finally:
        client.close()


def _person_fields(db: Session, bank_id: Optional[UUID], plan: Dict[str, Any]) -> Dict[str, Dict[str, Optional[str]]]:
    """``{connection: {table: person field}}``. The entry "" serves connections that feed nothing any more."""
    refs = {e["table_ref"] for e in plan["tables"].values()}
    unknown: Dict[str, Optional[str]] = {ref: None for ref in refs}
    out: Dict[str, Dict[str, Optional[str]]] = {"": unknown}
    for ref, table in survey(db, bank_id).items():
        if ref in refs:
            for feed in table.feeds:
                out.setdefault(str(feed.connection_id), dict(unknown))[ref] = feed.person_field
    return out
