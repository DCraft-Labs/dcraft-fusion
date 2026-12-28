"""Shows what the transform steps of a PostgreSQL destination do with a few rows. Nothing is written.

The control plane puts a question into a Redis list and waits for the answer in a key of its own.
The steps run through ``postgres_steps.py``, like those of the writer.
"""
from __future__ import annotations

import base64
import datetime
import decimal
import json
import logging
import math
import threading
import time
from typing import Any, Callable, Dict, List

import duckdb
import redis

import tokens
from postgres_steps import Steps, StepsWrong, key_in
from postgres_table import pg_type

log = logging.getLogger("transform-worker.postgres-preview")

QUESTIONS = "fusion:preview:postgres"
ANSWER = "fusion:preview:answer:"
KEEP_SECONDS = 60
MOST_ROWS = 100
LONGEST = 20.0


def plain(value: Any) -> Any:
    if isinstance(value, float) and not math.isfinite(value) or isinstance(value, (decimal.Decimal, datetime.timedelta)):
        return str(value)
    if isinstance(value, (datetime.date, datetime.time)):  # also a datetime
        return value.isoformat()
    if isinstance(value, (bytes, bytearray)):
        return base64.b64encode(value).decode()
    return json.dumps(value, default=plain) if isinstance(value, (dict, list)) else value


def preview(steps: Steps, question: Dict[str, Any]) -> Dict[str, Any]:
    wanted = {c["name"]: pg_type(c) for c in question["columns"]}
    listed: List[Dict[str, Any]] = [{} for _ in question["rows"][:MOST_ROWS]]
    rows, places = {}, {}
    for number, row in enumerate(question["rows"][:MOST_ROWS]):
        listed[number]["before"] = {c: plain(row.get(c)) for c in {**wanted, **row}}
        try:
            key = (*key_in(row, question["keys"]), str(number))  # rows with the same key are all shown
        except RuntimeError:
            listed[number]["error"] = "one of its key columns is empty"
            continue
        rows[key], places[key] = row, number
    types = wanted
    if any(s.get("type") == "json_flatten_child" for s in question["steps"]):
        return {"refused": "PostgreSQL destinations do not get child tables. Use json_flatten_inline, or keep the column as JSON"}
    if question["steps"] and rows:
        timer = threading.Timer(LONGEST, steps.interrupt)
        timer.start()
        try:
            done = steps.run(question["steps"], question["keys"], rows, wanted, tokens.example)
        except StepsWrong as exc:
            return {"refused": str(exc)}
        except duckdb.InterruptException:
            return {"refused": f"the steps did not finish within {LONGEST:.0f} seconds"}
        finally:
            timer.cancel()
        rows, types = done.rows, done.types or wanted
        for key, reason in done.refused.items():
            listed[places[key]]["error"] = reason
    for key, row in rows.items():
        listed[places[key]]["after"] = {c: plain(v) for c, v in row.items()}
    return {"columns_in": [{"name": n, "type": t} for n, t in wanted.items()], "columns": [{"name": n, "type": t} for n, t in types.items()], "rows": listed}


def serve(r: redis.Redis, handlers: Dict[str, Callable], should_stop: Callable[[], bool]) -> None:
    steps = Steps(handlers, threads=1, memory="256MB")  # beside the writer, not in its way
    while not should_stop():
        try:
            found = r.blpop(QUESTIONS, timeout=2)
            if not found:
                continue
            question = json.loads(found[1])
            if question["until"] < time.time():
                continue
            try:
                answer = preview(steps, question)
            except Exception as exc:  # without the text: it may hold values
                log.error("a preview failed (%s)", type(exc).__name__)
                answer = {"error": "The worker could not run the steps on these rows."}
            key = ANSWER + question["id"]
            with r.pipeline() as pipe:
                pipe.rpush(key, json.dumps(answer))
                pipe.expire(key, KEEP_SECONDS)
                pipe.execute()
        except redis.RedisError as exc:
            log.error("Redis does not answer (%s); trying again", type(exc).__name__)
            time.sleep(2)
        except Exception as exc:
            log.error("a question for a preview cannot be read (%s)", type(exc).__name__)
