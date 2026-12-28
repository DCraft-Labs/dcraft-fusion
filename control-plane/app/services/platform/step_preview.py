"""What the transform steps of a connection do with a few rows of the source. Nothing is written.

The rows go through the program that writes the destination: the ``connect`` service answers over
HTTP, the PostgreSQL writer (``transform-worker/postgres_preview.py``) and the lake writer
(``cdc-sink-go/preview.go``) over a Redis list. This module reads the sample and says what changed.
"""
from __future__ import annotations

import json
import time
import uuid
from typing import Any, Dict, List, Mapping, NamedTuple, Optional, Sequence

import redis

from app import connectors
from app.config import settings
from app.models.source_destination import Destination, Source
from app.services.platform import connect_settings, sample_rows
from app.services.platform.connect_tables import POSTGRES, kind_of
from app.services.platform.upkeep_destinations import is_lake

MOST_ROWS = 100
WAIT = 28  # the writers give up after 20 seconds
SHOWN = 20  # places of rows that a finding lists


class NoPreview(Exception):
    """Why there is none, for the person who asked."""


class Unavailable(NoPreview):
    """The program that has to run the steps did not answer."""


class Table(NamedTuple):
    schema: str
    name: str
    keys: Sequence[str] = ()  # empty: those of the source
    cursor: Optional[str] = None
    columns: Optional[Sequence[str]] = None  # those that are copied, as the source names them; None: all
    renames: Mapping[str, str] = {}


def run(source: Source, dest: Destination, table: Table, steps: List[Dict[str, Any]], limit: int = 20) -> Dict[str, Any]:
    """Raises NoPreview. The answer holds values of the source: never store or log it."""
    return try_on(dest, table, read(source, table, limit), steps)


def read(source: Source, table: Table, limit: int) -> sample_rows.Sample:
    """Rows as the source has them: a check of a change tries the steps from before and after on the same ones."""
    try:
        return sample_rows.read(source, table.schema, table.name, min(limit, MOST_ROWS), list(table.keys), table.cursor)
    except connect_settings.Unavailable as exc:
        raise Unavailable(str(exc)) from exc
    except (sample_rows.NoSample, connect_settings.Invalid) as exc:
        raise NoPreview(str(exc)) from exc


def try_on(dest: Destination, table: Table, sample: sample_rows.Sample, steps: List[Dict[str, Any]]) -> Dict[str, Any]:
    keys = list(table.keys) or sample.keys
    sample = _as_sent(sample, table)
    if not keys:
        raise NoPreview("This table has no primary key. Choose its key columns first.")
    if sample.rows and (gone := [k for k in keys if k not in {c["name"] for c in sample.columns}]):
        raise NoPreview(f"The table has no column {', '.join(gone)}, or it is not copied, but it is chosen as its key.")
    if not sample.rows:
        return {**_EMPTY, "keys": keys, "complete": sample.complete}
    answer = _through_the_writer(dest, {"columns": sample.columns, "keys": keys, "steps": steps, "rows": sample.rows})
    if answer.get("error"):
        raise NoPreview(answer["error"])
    return {**compare(answer, sample, keys), "keys": keys, "complete": sample.complete}


def _as_sent(sample: sample_rows.Sample, table: Table) -> sample_rows.Sample:
    """The steps get the rows as the worker sends them: without the columns left out, and under their new names."""
    if table.columns is None and not table.renames:
        return sample
    name = {c["name"]: table.renames.get(c["name"], c["name"]) for c in sample.columns if table.columns is None or c["name"] in table.columns}
    return sample._replace(columns=[{**c, "name": name[c["name"]]} for c in sample.columns if c["name"] in name],
                           rows=[{name[k]: v for k, v in row.items() if k in name} for row in sample.rows])


_EMPTY: Dict[str, Any] = {"refused": None, "columns": [], "rows": [], "findings": [], "counts": {"read": 0, "stored": 0, "set_aside": 0, "changed": 0}}


def _through_the_writer(dest: Destination, question: Dict[str, Any]) -> Dict[str, Any]:
    kind = kind_of(dest)
    if connectors.find("destination", kind):
        try:
            return connect_settings.ask("/v1/preview", question)
        except connect_settings.Unavailable as exc:
            raise Unavailable(str(exc)) from exc
        except connect_settings.Invalid as exc:
            raise NoPreview(str(exc)) from exc
    if is_lake(dest):
        return _over_redis("iceberg", "lake writer", question)
    if kind in POSTGRES:
        return _over_redis("postgres", "PostgreSQL writer", question)
    raise NoPreview("There is no preview for this kind of destination.")


def _over_redis(engine: str, name: str, question: Dict[str, Any]) -> Dict[str, Any]:
    me = uuid.uuid4().hex
    text = json.dumps({"id": me, "until": time.time() + WAIT, **question})
    client = redis.from_url(settings.REDIS_URL, decode_responses=True, socket_connect_timeout=2, socket_timeout=WAIT + 5)
    try:
        client.rpush(f"fusion:preview:{engine}", text)
        found = client.blpop([f"fusion:preview:answer:{me}"], timeout=WAIT)
        if found is None:
            client.lrem(f"fusion:preview:{engine}", 1, text)  # the rows must not stay there
            raise Unavailable(f"The {name} did not answer. Check that it is running and has the same version as this console.")
        return json.loads(found[1])
    except redis.RedisError as exc:
        raise Unavailable("Redis does not answer. Try again.") from exc
    finally:
        client.close()


def compare(answer: Dict[str, Any], sample: sample_rows.Sample, keys: List[str]) -> Dict[str, Any]:
    if answer.get("refused"):
        rows = [{"before": r, "after": None, "error": None, "changed": [], "misfits": []} for r in sample.rows]
        return {"refused": answer["refused"], "columns": [{"name": c["name"], "type_before": c["type"], "type_after": None, "change": "same"} for c in sample.columns],
                "rows": rows, "findings": [], "counts": {"read": len(rows), "stored": 0, "set_aside": 0, "changed": 0}}
    before, after = ({c["name"]: c["type"] for c in answer.get(k) or []} for k in ("columns_in", "columns"))
    columns = [{"name": n, "type_before": before.get(n), "type_after": after.get(n),
                "change": "added" if n not in before else "removed" if n not in after else "same" if before[n] == after[n] else "type"}
               for n in [*before, *(n for n in after if n not in before)]]
    rows, last, replaced, moved = [], {}, [], []
    for at, (one, raw) in enumerate(zip(answer["rows"], sample.rows)):
        old, new = one.get("before") or raw, one.get("after")
        changed = [n for n in new if new[n] != old.get(n)] if new is not None else []
        rows.append({"before": old, "after": new, "error": one.get("error") or None, "changed": changed, "misfits": sorted(one.get("misfits") or [])})
        if new is None:
            continue
        if any(str(old.get(k)) != str(new.get(k)) for k in keys):
            moved.append(at)
        key = json.dumps([str(old.get(k)) for k in keys])
        if key in last:
            replaced.append(last[key])
        last[key] = at
    aside, misfits = [i for i, r in enumerate(rows) if r["error"]], [i for i, r in enumerate(rows) if r["misfits"]]
    findings = [_finding(*f) for f in (
        ("set_aside", aside, "would not be written. They are set aside with the reason, and you can send them again after a change of the steps."),
        ("duplicate_keys", replaced, f"have the same key ({', '.join(keys)}) as a later one, which replaces them. Choose key columns that are different in every row."),
        ("keys_changed", moved, f"get another key from the steps ({', '.join(keys)}), so later changes and deletes would not find them."),
        ("misfits", misfits, "have a value that does not fit the type of its column. The column stays empty, and the value is kept beside the row."),
    ) if f[1]]
    findings += [{"kind": "child_table", "count": n, "rows": [], "text": f"{n} rows would go into the table {name}."} for name, n in (answer.get("children") or {}).items()]
    return {"refused": None, "columns": columns, "rows": rows, "findings": findings,
            "counts": {"read": len(rows), "stored": len(last), "set_aside": len(aside), "changed": sum(bool(r["changed"]) for r in rows)}}


def _finding(kind: str, places: List[int], text: str) -> Dict[str, Any]:
    return {"kind": kind, "count": len(places), "rows": places[:SHOWN], "text": f"{len(places)} {'row' if len(places) == 1 else 'rows'}: {text}"}
