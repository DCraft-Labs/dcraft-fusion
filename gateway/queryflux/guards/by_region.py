"""QueryFlux router: sends a query to the engine in the region where its tables are stored.

policyd knows the regions and says which engine fits. This only helps to find the right engine; it
stops nothing. When it finds none, the usual engine gets the query and policyd refuses the tables
that this engine must not read, so an error here cannot carry data out of a region.
"""
import http.client
import json
import logging
import os
from urllib.parse import urlsplit

import sqlglot
from sqlglot import exp

logging.getLogger("sqlglot").setLevel(logging.CRITICAL)  # its warnings quote the query

HOME = "trino"  # the engine that everything else goes to
ANSWER_SECONDS = 1.0


def tables(sql):
    trees = [t for t in sqlglot.parse(sql, read="trino") if t is not None]
    return sorted({f"{t.db}.{t.name}".lower() for tree in trees for t in tree.find_all(exp.Table) if t.db and t.name})


def ask(engines, names):
    to = urlsplit(os.environ["POLICYD_URL"])
    kind = http.client.HTTPSConnection if to.scheme == "https" else http.client.HTTPConnection
    link = kind(to.hostname, to.port, timeout=ANSWER_SECONDS)
    try:
        link.request("POST", to.path.rstrip("/") + "/v1/queryflux/route", json.dumps({"engines": engines, "tables": names}), {
            "Authorization": "Bearer " + os.environ["POLICYD_TOKEN"], "Content-Type": "application/json"})
        reply = link.getresponse()
        return json.loads(reply.read()).get("engine") if reply.status == 200 else None
    finally:
        link.close()


def route(query, ctx):
    try:
        regional = [HOME + "-" + part.split("=", 1)[0].strip() for part in os.environ["SQL_REGIONS"].split(",") if "=" in part]
        names = tables(query)
        engine = ask([HOME, *regional], names) if names else None
        return engine if engine in regional else None  # for HOME the routers after this one decide
    except Exception:
        return None
