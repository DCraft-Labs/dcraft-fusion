"""Samples of real MySQL, MariaDB and MongoDB servers. Each needs its address; the database "sample_test" there is dropped:
SAMPLE_TEST_MYSQL='{"host":"127.0.0.1","port":3306,"username":"root","password":"..."}', the same for SAMPLE_TEST_MARIADB and SAMPLE_TEST_MONGODB.
"""
import datetime
import json
import os
from types import SimpleNamespace

import pytest

from app.services.platform import sample_rows


def server(kind):
    given = os.getenv(f"SAMPLE_TEST_{kind.upper()}")
    if not given:
        pytest.skip(f"SAMPLE_TEST_{kind.upper()} is not set")
    return json.loads(given)


def source(kind, at):
    from app.api.sources import _encrypt_password

    return SimpleNamespace(source_id="s", connector_definition=SimpleNamespace(connector_type=kind), host=at["host"], port=at["port"], database_name="sample_test",
                           username=at.get("username", ""), password_encrypted=_encrypt_password(at["password"]) if at.get("password") else "", ssl_enabled=False, ssl_config={},
                           ssh_config={}, config={})


@pytest.mark.parametrize("kind", ["mysql", "mariadb"])
def test_mysql(app, kind):
    import pymysql

    at = server(kind)
    conn = pymysql.connect(host=at["host"], port=at["port"], user=at["username"], password=at["password"], autocommit=True)
    with conn.cursor() as cur:
        for line in ("DROP DATABASE IF EXISTS sample_test", "CREATE DATABASE sample_test CHARACTER SET utf8mb4", "SET time_zone = '+05:30'", """CREATE TABLE sample_test.`a``b` (
            id bigint unsigned, part varchar(9), small tinyint, u int unsigned, f float, d double, m decimal(10,2), wide decimal(60,2), day date, t time(3), dt datetime(6), ts timestamp NULL,
            y year, one bit(1), bits bit(12), e enum('x','y'), s set('p','q'), raw varbinary(9), txt text CHARACTER SET latin1, doc json, PRIMARY KEY (part, id))""",
                     """INSERT INTO sample_test.`a``b` VALUES (18446744073709551615, 'ä', -5, 4000000000, 1.5, 0.1, 2.5, 3, '2026-01-02', '-101:02:03.5', '2026-01-02 03:04:05.5',
            '2026-01-02 05:30:00', 2026, 1, 5, 'y', 'p,q', x'00ff', 'é', '{"b": 1, "a": ["ü"]}')""", "INSERT INTO sample_test.`a``b` (id, part) VALUES (1, 'z')"):
            cur.execute(line)
        found = sample_rows.read(source(kind, at), "", "a`b", 10, [])
        kinds = {c["name"]: c["type"] for c in found.columns}
        assert found.keys == ["part", "id"] and found.columns[0] == {"name": "id", "type": "decimal", "precision": 20, "scale": 0}
        assert kinds == {"id": "decimal", "part": "string", "small": "int", "u": "long", "f": "float", "d": "double", "m": "decimal", "wide": "string", "day": "date", "t": "time",
                         "dt": "timestamp", "ts": "timestamptz", "y": "int", "one": "boolean", "bits": "long", "e": "string", "s": "string", "raw": "binary", "txt": "string", "doc": "string"}
        one = next(r for r in found.rows if r["part"] == "ä")
        if kind == "mariadb":  # keeps JSON as the text it was given
            one["doc"] = '{"a":["ü"],"b":1}' if json.loads(one["doc"]) == {"a": ["ü"], "b": 1} else one["doc"]
        assert one == {"id": "18446744073709551615", "part": "ä", "small": -5, "u": 4000000000, "f": 1.5, "d": 0.1, "m": "2.50", "wide": "3.00", "day": "2026-01-02",
                       "t": "-101:02:03.500000", "dt": "2026-01-02T03:04:05.500000", "ts": "2026-01-02T00:00:00.000000Z", "y": 2026, "one": True, "bits": 5, "e": "y", "s": "p,q",
                       "raw": "AP8=", "txt": "é", "doc": '{"a":["ü"],"b":1}'}
        assert next(r for r in found.rows if r["part"] == "z")["doc"] is None
        with pytest.raises(sample_rows.NoSample, match="no table"):
            sample_rows.read(source(kind, at), "sample_test", "gone", 10, [])
        cur.execute("DROP DATABASE sample_test")


def test_mongodb(app):
    from bson import Binary, Code, Decimal128, Int64, ObjectId, Regex, Timestamp
    from pymongo import MongoClient

    at = server("mongodb")
    client = MongoClient(at["host"], at["port"], directConnection=True)
    client.drop_database("sample_test")
    oid = ObjectId("0123456789abcdef01234567")
    client.sample_test.things.insert_many([
        {"_id": oid, "n": 1, "big": Int64(2**60), "x": 1.5, "inf": float("inf"), "ok": True, "when": datetime.datetime(2026, 1, 2, 3, 4, 5, 120000), "whole": datetime.datetime(2026, 1, 2),
         "raw": Binary(b"\x00\xff"), "price": Decimal128("1.50"), "doc": {"a": [oid, None]}, "tags": [1, "a"], "re": Regex("^a", "i"), "ts": Timestamp(5, 2), "js": Code("f()"), "later": None},
        {"_id": "two", "later": 7, "n": "text"}])
    found = sample_rows.read(source("mongodb", at), "", "things", 10, [])
    kinds = {c["name"]: c["type"] for c in found.columns}
    assert kinds == {"_id": "string", "n": "long", "big": "long", "x": "double", "inf": "double", "ok": "boolean", "when": "timestamptz", "whole": "timestamptz", "raw": "binary", "price": "string",
                     "doc": "struct", "tags": "list", "re": "string", "ts": "string", "js": "string", "later": "long"}
    assert found.keys == ["_id"] and json.loads(json.dumps(found.rows[0])) == {
        "_id": str(oid), "n": 1, "big": 2**60, "x": 1.5, "inf": None, "ok": True, "when": "2026-01-02T03:04:05.12Z", "whole": "2026-01-02T00:00:00Z", "raw": "AP8=", "price": "1.50",
        "doc": {"a": [str(oid), None]}, "tags": [1, "a"], "re": "^a", "ts": "5.2", "js": "f()", "later": None}
    with pytest.raises(sample_rows.NoSample, match="no collection"):
        sample_rows.read(source("mongodb", at), "sample_test", "gone", 10, [])
    client.drop_database("sample_test")
