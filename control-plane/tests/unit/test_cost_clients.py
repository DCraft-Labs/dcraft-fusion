"""The warehouse clients against answers shaped as the vendors document them. No real account."""
import json
from datetime import datetime, timedelta, timezone

import httpx
import pytest

from app.services.platform import cost_snowflake, cost_sources
from app.services.platform.cost_client import RunningQuery, SourceError
from app.utils.crypto import encrypt_secret

SINCE = datetime(2026, 12, 1, tzinfo=timezone.utc)
T0 = 1_796_100_000_000
SNOW = {"account": "Org-Acct", "warehouse": "FINOPS_WH", "role": "FINOPS", "username": "u"}
BRICKS = {"host": "https://dbc-1.cloud.databricks.com", "http_path": "/sql/1.0/warehouses/abc"}
TRINO = {"host": "trino", "username": "ops", "port": 8080}


class Fake:
    """Keeps what was asked, and answers with the function it is given."""

    def __init__(self, answer):
        self.answer, self.asked = answer, []

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.asked.append(request)
        got = self.answer(request)
        return got if isinstance(got, httpx.Response) else httpx.Response(200, json=got)


def client(engine, config, answer, secret="token"):
    fake = Fake(answer)
    config = {**config, **({"password_encrypted": encrypt_secret(secret)} if secret else {})}
    return cost_sources.CLIENTS[engine](config, transport=httpx.MockTransport(fake)), fake


def running(external_id="q1", **more):
    return RunningQuery(external_id=external_id, started_at=SINCE, running_ms=1, subject="ana", sql="", reads=True, **more)


# ── Snowflake ───────────────────────────────────────────────────────────────
def snow(rows, columns=(), parts=1):
    return {"statementHandle": "h1", "data": rows, "resultSetMetaData": {
        "rowType": [{"name": c} for c in columns], "partitionInfo": [{}] * parts}}


SHOW = ("name", "state", "size", "running", "queued", "auto_suspend")


def snow_answer(warehouses, rows=()):
    def answer(request):
        sql = json.loads(request.content)["statement"]
        return snow(warehouses, SHOW) if sql.startswith("SHOW") else snow(list(rows))
    return answer


def test_snowflake_reads_running_queries():
    row = ["01b-1", str(T0), "ana", "select 1", "90000", "5000", "BI_WH", "X-Large", "SELECT"]
    write = ["01b-2", str(T0), "etl", "insert into t select 1", "1", None, "BI_WH", "Small", "INSERT"]
    c, fake = client("snowflake", SNOW, snow_answer([["BI_WH", "STARTED", "X-Large", "2", "0", "600"]], [row, write]))
    first, second = c.running()
    assert (first.external_id, first.subject, first.running_ms, first.bytes_scanned) == ("01b-1", "ana", 90000, 5000)
    assert first.units_per_hour == 16 and first.reads and not second.reads
    assert "CURRENT_USER()" in json.loads(fake.asked[1].content)["statement"]  # never our own question
    assert fake.asked[0].headers["X-Snowflake-Authorization-Token-Type"] == "PROGRAMMATIC_ACCESS_TOKEN"


def test_snowflake_leaves_a_sleeping_warehouse_alone():
    c, fake = client("snowflake", SNOW, snow_answer([["BI_WH", "SUSPENDED", "Small", "0", "0", "600"]]))
    assert c.running() == [] and len(fake.asked) == 1


@pytest.mark.parametrize("size, credits", [
    ("X-Small", 1), ("XSMALL", 1), ("Medium", 4), ("X-Large", 16), ("XLARGE", 16), ("2X-Large", 32), ("XXLARGE", 32),
    ("3X-Large", 64), ("XXXLARGE", 64), ("X2LARGE", None), ("6X-Large", 512), ("Adaptive", None), (None, None)])
def test_snowflake_sizes(size, credits):
    assert cost_snowflake.credits_per_hour(size) == credits


@pytest.mark.parametrize("bad", ["x'); DROP TABLE t; --", "", "a" * 65])
def test_a_query_id_cannot_carry_sql(bad):
    for engine, config in (("snowflake", SNOW), ("databricks", BRICKS), ("trino", TRINO)):
        c, fake = client(engine, config, lambda r: {}, secret=None if engine == "trino" else "token")
        with pytest.raises(SourceError):
            c.cancel(running(bad), "why")
        assert fake.asked == []


def test_snowflake_auto_suspend_zero_means_never():
    c, _ = client("snowflake", SNOW, snow_answer([["A", "x", "Small", "0", "0", "0"], ["B", "x", "Small", "0", "0", None],
                                                  ["C", "x", "Small", "0", "0", "300"]]))
    assert [p.auto_stop_seconds for p in c.places()] == [None, None, 300]


def test_snowflake_idle_is_unknown_when_not_reported():
    c, _ = client("snowflake", SNOW, lambda r: snow([["A", str(T0), "2.0", "0.5"], ["ADAPTIVE", str(T0), "2.0", None],
                                                     ["A", str(T0), "1.0", "-0.000001"]]))
    assert [h.idle_units for h in c.hours(SINCE)] == [0.5, None, 0.0]


def test_snowflake_history_keeps_role_tag_and_warehouse():
    row = ["1", str(T0), "ana", "select 1", "10", "20", "0.5", "false", "analyst", "marketing", "BI_WH", None]
    c, _ = client("snowflake", SNOW, lambda r: snow([row]))
    [[q]] = list(c.history(SINCE))
    assert (q.role, q.tag, q.place, q.units, q.failed) == ("analyst", "marketing", "BI_WH", 0.5, False)


def test_refused_login_is_not_tried_again():
    c, _ = client("snowflake", SNOW, lambda r: httpx.Response(403, json={"message": "select secret_name from t"}))
    with pytest.raises(SourceError) as e:
        c.running()
    assert not e.value.retry and "secret_name" not in str(e.value)


# ── Databricks ──────────────────────────────────────────────────────────────
def brick(**more):
    return {"query_id": "01f", "status": "RUNNING", "query_start_time_ms": T0, "user_name": "Ana@x.org", "query_text": "select 1",
            "statement_type": "SELECT", "warehouse_id": "abc", "metrics": {"read_bytes": 7}, **more}


def test_databricks_reads_all_pages_of_running_queries():
    def answer(request):
        if request.url.params.get("page_token"):
            return {"res": [brick(query_id="02f", statement_type="MERGE", metrics=None)], "has_next_page": False}
        return {"res": [brick(), brick(query_id="old", status="FINISHED")], "has_next_page": True, "next_page_token": "n"}

    c, fake = client("databricks", BRICKS, answer)
    first, second = c.running()
    assert (first.external_id, first.subject, first.place, first.bytes_scanned, first.reads) == ("01f", "ana@x.org", "abc", 7, True)
    assert second.bytes_scanned is None and not second.reads
    assert fake.asked[0].url.params["filter_by.statuses"] == "RUNNING"
    c.cancel(first, "why")
    assert (fake.asked[-1].method, fake.asked[-1].url.path) == ("POST", "/api/2.0/sql/statements/01f/cancel")


def test_databricks_idle_time():
    rows = [["abc", str(T0), "10", "60", "15"], ["abc", str(T0 + 3_600_000), "10", None, "0"], ["abc", str(T0), "10", "30", "40"]]
    c, _ = client("databricks", BRICKS, lambda r: {"statement_id": "s", "status": {"state": "SUCCEEDED"}, "result": {"data_array": rows}})
    assert [h.idle_units for h in c.hours(SINCE)] == [7.5, None, 0.0]


# ── BigQuery ────────────────────────────────────────────────────────────────
@pytest.fixture(scope="module")
def google_key():
    from cryptography.hazmat.primitives import serialization
    from cryptography.hazmat.primitives.asymmetric import rsa

    made = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    pem = made.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()).decode()
    return json.dumps({"client_email": "f@p1.iam.gserviceaccount.com", "private_key": pem, "project_id": "p1",
                       "token_uri": "https://evil.example/token"})


def job(job_id="j1", kind="SELECT", **stats):
    return {"jobReference": {"projectId": "p1", "jobId": job_id, "location": "EU"}, "user_email": "Ana@x.org", "status": {"state": "RUNNING"},
            "configuration": {"query": {"query": "select 1"}},
            "statistics": {"startTime": str(T0), "query": {"statementType": kind}, **stats}}


def google(jobs=(), rows=()):
    def answer(request):
        if request.url.host == "oauth2.googleapis.com":
            return {"access_token": "t", "expires_in": 3600}
        if request.url.path.endswith("/queries"):
            return {"jobReference": {"jobId": "x", "location": "EU"}, "jobComplete": True,
                    "rows": [{"f": [{"v": v} for v in r]} for r in rows]}
        return {"jobs": list(jobs)}
    return answer


def test_bigquery_running_and_cancel(google_key):
    c, fake = client("bigquery", {"location": "EU"}, google([
        job(totalBytesProcessed="123"), job("j2", reservation_id="p:EU.r", totalSlotMs="7200000"), job("j3", "SCRIPT"),
        {**job("load"), "configuration": {"load": {}}}]), google_key)
    first, second = c.running()
    assert (first.external_id, first.bytes_scanned, first.units, first.subject) == ("j1", 123, None, "ana@x.org")
    assert second.units == 2.0
    c.cancel(first, "why")
    assert fake.asked[-1].url.path.endswith("/projects/p1/jobs/j1/cancel") and fake.asked[-1].url.params["location"] == "EU"
    assert {r.url.host for r in fake.asked} == {"oauth2.googleapis.com", "bigquery.googleapis.com"}  # never token_uri


def test_bigquery_history_limits_its_own_cost(google_key):
    row = ["j1", str(T0), "ana@x.org", "select 1", "10", "2000", "0.5", "false", None, "team:bi", "p1", "10485760"]
    c, fake = client("bigquery", {"location": "EU"}, google(rows=[row]), google_key)
    [[q]] = list(c.history(SINCE))
    assert (q.bytes_scanned, q.bytes_billed, q.tag, q.units) == (2000, 10485760, "team:bi", 0.5)
    asked = json.loads(fake.asked[1].content)
    assert int(asked["maximumBytesBilled"]) > 0 and "region-eu" in asked["query"]


@pytest.mark.parametrize("config, key", [({}, "not json"), ({}, '{"client_email": "a"}'), ({"location": "EU`; x"}, None),
                                         ({"project": "p`1"}, None)])
def test_bigquery_refuses_bad_settings(config, key, google_key):
    with pytest.raises(SourceError) as e:
        client("bigquery", config, google(), key or google_key)
    assert "PRIVATE" not in str(e.value)


# ── Trino ───────────────────────────────────────────────────────────────────
def trino_query(query_id, state, minutes_ago=1, kind="SELECT", **more):
    at = (datetime.now(timezone.utc) - timedelta(minutes=minutes_ago)).strftime("%Y-%m-%dT%H:%M:%S.123456789Z")
    return {"queryId": query_id, "state": state, "queryType": kind, "query": "select 1", "session": {"user": "Ana", "clientTags": ["bi"]},
            "queryStats": {"createTime": at, "executionTime": "1.50m", "elapsedTime": "2.00m", "physicalInputDataSize": "2.00GB"}, **more}


def test_trino_running_history_and_cancel():
    def answer(request):
        if request.method == "GET" and request.url.path == "/v1/query":
            return [trino_query("a", "RUNNING"), trino_query("b", "QUEUED"), trino_query("c", "FINISHED"),
                    trino_query("d", "FINISHED", minutes_ago=99999), trino_query("e", "RUNNING", kind="INSERT")]
        if request.method == "POST":
            return {"nextUri": "http://evil.example/v1/statement/executing/1"}
        return {}

    c, fake = client("trino", TRINO, answer, secret=None)
    first, second = c.running()
    assert (first.external_id, first.running_ms, first.bytes_scanned, first.subject, first.reads) == ("a", 90000, 2 << 30, "ana", True)
    assert not second.reads
    [[past]] = list(c.history(SINCE))
    assert (past.external_id, past.tag, past.duration_ms) == ("c", "bi", 120000)
    c.cancel(first, "It's over the limit")
    assert b"message => 'It''s over the limit'" in fake.asked[-2].content
    assert fake.asked[-1].url.host == "trino"  # a nextUri cannot lead us, and the password, elsewhere


def test_trino_password_needs_https():
    with pytest.raises(SourceError):
        client("trino", TRINO, lambda r: {}, secret="p")


@pytest.mark.parametrize("code, fails", [("INVALID_PROCEDURE_ARGUMENT", False), ("NOT_SUPPORTED", False), ("PERMISSION_DENIED", True)])
def test_trino_cancel_answers(code, fails):
    c, _ = client("trino", TRINO, lambda r: {"error": {"errorName": code}}, secret=None)
    if fails:
        with pytest.raises(SourceError) as e:
            c.cancel(running(), "why")
        assert not e.value.retry
    else:
        c.cancel(running(), "why")


# ── The limits a warehouse has itself ───────────────────────────────────────
def test_snowflake_own_limits():
    def answer(request):
        sql = json.loads(request.content)["statement"]
        if sql.startswith("SHOW WAREHOUSES"):
            return snow([["BI", "MONTHLY"], ["ETL", "null"]], ("name", "resource_monitor"))
        return snow([["STATEMENT_TIMEOUT_IN_SECONDS", "600" if '"BI"' in sql else "172800", "172800"]], ("key", "value", "default"))
    c, _ = client("snowflake", SNOW, answer)
    assert [(l.title, l.on) for l in c.own_limits()] == [
        ("BI: credits", True), ("BI: longest time", True), ("ETL: credits", False), ("ETL: longest time", False)]


@pytest.mark.parametrize("answer, on", [
    ({"sql_configuration_parameters": {"configuration_pairs": [{"key": "STATEMENT_TIMEOUT", "value": "600"}]}}, True),
    ({}, False), (httpx.Response(403), None)])
def test_databricks_own_limits(answer, on):
    c, _ = client("databricks", BRICKS, lambda r: answer)
    assert [l.on for l in c.own_limits()] == [on]


def test_bigquery_own_limits(google_key):
    row = {"f": [{"v": "default_query_job_timeout_ms"}, {"v": "300000"}]}
    c, fake = client("bigquery", {}, lambda r: {"access_token": "t"} if "oauth2" in r.url.host else {
        "jobComplete": True, "jobReference": {"jobId": "j"}, "rows": [row]}, google_key)
    first, second = c.own_limits()
    assert first.on is True and first.detail.startswith("5 minutes") and second.on is None


def test_trino_own_limits():
    def answer(request):
        time_limit = b"execution_time" in request.content
        return {"id": "q", "data": [["x", "10.00m" if time_limit else "", "", "", ""]]}
    c, _ = client("trino", TRINO, answer, secret=None)
    assert [l.on for l in c.own_limits()] == [True, False]
