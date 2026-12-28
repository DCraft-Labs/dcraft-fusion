"""Turns messages into the text that PostgreSQL's COPY reads, in processes of their own.

Python runs one thread at a time, and reading 100,000 changes a second needs more than one. The helpers
get only the messages and the names and types of columns: no password and no connection.

What a helper cannot do exactly like ``postgres_events.py`` it refuses, and the caller goes the slower way.
"""
from __future__ import annotations

import json
import os
import pickle
import struct
import subprocess
import sys
import threading
from concurrent.futures import Future, ThreadPoolExecutor
from dataclasses import dataclass, field
from typing import Any, Dict, List, Optional, Sequence, Tuple

from postgres_table import as_text, key_hash, key_in

PROCESSES = max(1, int(os.getenv("POSTGRES_PREPARE_PROCESSES", "3")))
NOTHING_TO_DO = ("schema_change", "heartbeat")  # rows bring their own schema_id
HEADER = ("dest_schema", "dest_table", "schema_id", "primary_keys")
_LENGTH = struct.Struct(">Q")
_PLAIN = str.maketrans({"\\": "\\\\", "\t": "\\t", "\n": "\\n", "\r": "\\r"})

Shape = Tuple[List[str], List[str]]  # the columns, and their types in the destination


class Slower(Exception):
    """These messages need the way that can do everything."""


@dataclass
class Part:
    """The rows of one table in some neighbouring messages. The last change of a key wins."""

    message: dict  # without its events
    lines: List[bytes] = field(default_factory=list)
    gone: List[bytes] = field(default_factory=list)  # keys of deleted rows, each with "true"
    hashes: List[str] = field(default_factory=list)  # of lines and then of gone, when asked for
    new: bool = True  # only rows that the source inserted


@dataclass
class Done:
    parts: List[Part] = field(default_factory=list)
    unknown: Optional[dict] = None  # a message of a table whose columns the helper was not told
    changes: int = 0


def shape_key(message: dict) -> Tuple:
    return message["dest_schema"], message["dest_table"], message["schema_id"], tuple(message["primary_keys"])


def prepare(texts: Sequence[str], shapes: Dict[Tuple, Shape], hashes: bool) -> Done:
    done, rows = Done(), {}
    for text in texts:
        message = json.loads(text)
        kind = message.get("type")
        if message.get("format") != 2 or kind != "cdc_transform" and kind not in NOTHING_TO_DO or message.get("transform_steps"):
            raise Slower
        if kind in NOTHING_TO_DO or not message["events"]:
            continue
        key = shape_key(message)
        if key not in shapes:
            return Done(unknown={k: v for k, v in message.items() if k != "events"})
        loaded = bool(message.get("snapshot"))
        if (key, loaded) not in rows:
            rows[key, loaded] = Part({k: v for k, v in message.items() if k != "events"}), {}
        part, found = rows[key, loaded]
        done.changes += len(message["events"])
        _read(message["events"], message["primary_keys"], *shapes[key], part, found)
    for part, found in rows.values():
        part.lines = [line for line, gone in found.values() if not gone]
        part.gone = [line for line, gone in found.values() if gone]
        if hashes:
            part.hashes = [key_hash(k) for gone in (False, True) for k, (_, g) in found.items() if g == gone]
        done.parts.append(part)
    return done


def _read(events: List[dict], keys: List[str], columns: List[str], types: List[str], part: Part, found: Dict[Tuple, Tuple[bytes, bool]]) -> None:
    kinds, known = list(zip(columns, types)), frozenset(columns)
    places = [(i, columns.index(k)) for i, k in enumerate(keys)]
    if any(types[at] == "bytea" for _, at in places):
        raise Slower
    for event in events:
        key = key_in(event["pk"], keys)
        if event["op"] == "DELETE":
            part.new = False
            found[key] = _line((*key, "true")), True
            continue
        if event["op"] != "INSERT":
            part.new = False
        row = event["after"]
        if not row.keys() <= known:
            raise Slower
        values = [None if (v := row.get(c)) is None else v if type(v) is str and t != "bytea" else as_text(v, t) for c, t in kinds]
        for i, at in places:
            if values[at] != key[i]:
                raise Slower  # the row says another key than the change
        found[key] = _line(values), False


def _line(values: Sequence[Optional[str]]) -> bytes:
    text = "\t".join(["\\N" if v is None else v.translate(_PLAIN) if "\\" in v or "\t" in v or "\n" in v or "\r" in v else v for v in values])
    if "\x00" in text:
        raise Slower  # PostgreSQL cannot store it: the row has to be set aside
    return text.encode() + b"\n"


# ---------------------------------------------------------------------- the helpers
def _send(pipe, value: Any) -> None:
    data = pickle.dumps(value, protocol=5)
    pipe.write(_LENGTH.pack(len(data)))
    pipe.write(data)
    pipe.flush()


def _receive(pipe) -> Any:
    head = pipe.read(_LENGTH.size)
    if len(head) < _LENGTH.size:
        raise EOFError
    size, = _LENGTH.unpack(head)
    data = pipe.read(size)
    if len(data) < size:
        raise EOFError
    return pickle.loads(data)  # written by this same file, over a pipe that nobody else has


class Helpers:
    """Threads that each own one process. The processes start with the first work."""

    def __init__(self, processes: int = PROCESSES):
        self._pool = ThreadPoolExecutor(processes, thread_name_prefix="postgres-prepare")
        self._mine = threading.local()

    def submit(self, texts: List[str], shapes: Dict[Tuple, Shape], hashes: bool) -> "Future[Optional[Done]]":
        """The result is None when the slower way has to be taken."""
        return self._pool.submit(self._ask, texts, shapes, hashes)

    def _ask(self, *work) -> Optional[Done]:
        process = getattr(self._mine, "process", None)
        if process is None or process.poll() is not None:
            process = self._mine.process = _start()
        try:
            _send(process.stdin, work)
            return _receive(process.stdout)
        except (OSError, EOFError):
            process.kill()
            process.wait()
            self._mine.process = None
            return None


def _start() -> subprocess.Popen:
    from clean_environment import without_secrets
    return subprocess.Popen([sys.executable, os.path.abspath(__file__)], stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=without_secrets(os.environ))


def _serve() -> None:
    """Ends when the worker closes the pipe, also when the worker was killed."""
    source, answers = sys.stdin.buffer, sys.stdout.buffer
    while True:
        try:
            work = _receive(source)
        except EOFError:
            return
        try:
            done = prepare(*work)
        except (Slower, ValueError, KeyError, TypeError, AttributeError, RuntimeError):
            done = None  # the slower way finds out what is wrong, and tells it
        _send(answers, done)


if __name__ == "__main__":
    # The classes are pickled under the module's name, not as __main__.
    import postgres_prepare
    postgres_prepare._serve()
