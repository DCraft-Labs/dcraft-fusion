"""Reads columns that are stored encrypted with a key per person, in DuckDB with Python.

    import duckdb, dcraft_reader
    con = duckdb.connect()
    dcraft_reader.add_to(con, "https://the-address-of-this-product", token)   # the token of an approved reader
    con.sql("SELECT dcraft_open(mail) FROM people WHERE mail_hash = dcraft_hash('anna@example.test')")

``dcraft_open`` gives NULL for a value whose key was destroyed, and leaves alone what is not encrypted. The values are
sent to the product in groups and opened there; the keys never leave it. Each use is written to its ledger.
Filter by the hash column first: only what is left has to be opened. This file needs duckdb and pyarrow, nothing else.
"""
import json
import urllib.error
import urllib.request

GROUP = 5000


class NotAllowed(Exception):
    pass


def _ask(address, token, what, values):
    request = urllib.request.Request(
        f"{address.rstrip('/')}/api/v1/public/keys/{what}", data=json.dumps({"values": values}).encode(), method="POST",
        headers={"Content-Type": "application/json", "Authorization": f"Bearer {token}"})
    try:
        with urllib.request.urlopen(request, timeout=60) as answer:  # noqa: S310  (the caller's own address)
            return json.load(answer)["values"]
    except urllib.error.HTTPError as exc:
        try:
            detail = json.load(exc).get("detail")
        except ValueError:
            detail = None
        raise NotAllowed(detail or f"The product answered {exc.code}") from None


def _each(address, token, what, values):
    """One question per group of different values, however often each of them stands there."""
    wanted = list(dict.fromkeys(v for v in values if v is not None and (what == "hash" or v.startswith("dk1."))))
    known = {}
    for start in range(0, len(wanted), GROUP):
        part = wanted[start:start + GROUP]
        known.update(zip(part, _ask(address, token, what, part)))
    return [known.get(v, v) for v in values]


def add_to(con, address, token):
    import pyarrow

    def function(what):
        def run(column):
            return pyarrow.array(_each(address, token, what, column.to_pylist()), type=pyarrow.string())
        return run

    for name, what in (("dcraft_open", "read"), ("dcraft_hash", "hash")):
        con.create_function(name, function(what), ["VARCHAR"], "VARCHAR", type="arrow", null_handling="special", side_effects=what == "read")
