"""Data transfer cost from cloud bills. The files imitate those that the vendors describe; no real bill was read."""
import gzip
import io
import json
import re
import uuid
from datetime import date, datetime, timedelta, timezone

import httpx
import pytest
from cost_db import needs_db, world  # noqa: F401 - world is a fixture
from sqlalchemy import text

from app.services.platform import cost_bills, cost_transfers
from app.services.platform.cost_bills import aws_kind, aws_route, charges, words_kind
from app.services.platform.cost_client import SourceError

TODAY = datetime.now(timezone.utc).date()
MONTH = TODAY.replace(day=1)
CUR = ("line_item_usage_start_date,line_item_usage_type,line_item_line_item_type,line_item_product_code,line_item_resource_id,"
       "line_item_usage_amount,pricing_unit,line_item_unblended_cost,line_item_currency_code,resource_tags\n")


def line(usage, resource, gb, cost, tags="", day=TODAY, kind="Usage"):
    quoted = '"' + json.dumps(tags).replace('"', '""') + '"' if tags else ""
    return f"{day}T00:00:00.000Z,{usage},{kind},AmazonEC2,{resource},{gb},GB,{cost},USD,{quoted}\n"


def test_kinds():
    for usage, kind in {"DataTransfer-Regional-Bytes": "zones", "USE2-DataTransfer-Regional-Bytes": "zones", "APS3-DataTransfer-Out-Bytes": "internet",
                        "USE1-USW2-AWS-Out-Bytes": "regions", "APS3-AWS-In-Bytes": "regions", "APS3-NatGateway-Bytes": "gateway",
                        "APS3-NatGateway-Hours": None, "APS3-BoxUsage:m6i.large": None, "TimedStorage-ByteHrs": None}.items():
        assert aws_kind(usage) == kind, usage
    for words, kind in {"Bandwidth Rtn Preference: MGN Standard Inter-Availability Zone Data Transfer Out": "zones",
                        "Bandwidth Rtn Preference: MGN Standard Inter-Region Data Transfer": "regions",
                        "Bandwidth Rtn Preference: MGN Standard Data Transfer Out": "internet",
                        "Bandwidth Bandwidth - Routing Preference: Internet Standard Data Transfer Out": "internet",
                        "Networking Cloud NAT data processing": "gateway", "Networking Cloud NAT gateway uptime": None,
                        "Network Inter Zone Data Transfer Out": "zones", "N1 Predefined Instance Core running in Mumbai": None,
                        "Network Inter Region Data Transfer Out from Mumbai to EMEA": "regions",
                        "Network Internet Data Transfer Out from Mumbai to Americas": "internet"}.items():
        assert words_kind(words) == kind, words
    assert aws_route("USE1-USW2-AWS-Out-Bytes") == "USE1 to USW2" and aws_route("USE1-USW2-AWS-In-Bytes") == "USW2 to USE1"


def test_azure_focus_file():
    file = ("ChargePeriodStart,ChargeCategory,BilledCost,BillingCurrency,ConsumedQuantity,ConsumedUnit,ResourceId,ServiceName,RegionName,Tags,"
            "x_SkuMeterCategory,x_SkuMeterSubcategory,x_SkuMeterName\n"
            f'{TODAY}T00:00Z,Usage,2.5,EUR,125,GB,/subscriptions/1/storageAccounts/lakehouse,Bandwidth,West Europe,"{{""Fusion-Connection"":""orders""}}",'
            "Bandwidth,Rtn Preference: MGN,Standard Inter-Region Data Transfer\n"
            f"{TODAY}T00:00Z,Usage,9,EUR,1,Hours,/subscriptions/1/vm,Virtual Machines,West Europe,,Virtual Machines,Dsv5,D2s v5\n"
            f"{TODAY}T00:00Z,Credit,-9,EUR,1,GB,,Bandwidth,,,Bandwidth,Rtn Preference: MGN,Standard Data Transfer Out\n")
    [found] = charges(io.StringIO(file), "azure", "fusion-connection")
    assert (found.kind, found.route, found.gb, found.amount, found.currency, found.tag) == ("regions", "West Europe", 125.0, 2.5, "EUR", "orders")


def test_files_that_cannot_be_used_say_why():
    assert list(charges(io.StringIO(""), "aws", "t")) == []
    with pytest.raises(SourceError, match="Choose CUR 2.0 or FOCUS 1.0"):
        list(charges(io.StringIO("ChargePeriodStart,BilledCost\n1,2\n"), "aws", "t"))
    with pytest.raises(SourceError, match="not a FOCUS export of Azure"):
        list(charges(io.StringIO("Date,Cost\n1,2\n"), "azure", "t"))


class S3:
    """The layout that AWS describes for "create new": the newest list of files is next to the older ones."""

    def __init__(self, files):
        folder, at = "exports/transfer", f"BILLING_PERIOD={MONTH:%Y-%m}"
        self.files = {f"{folder}/metadata/{at}/Manifest.json": json.dumps({"dataFiles": [f"s3://bills/{folder}/data/{at}/{n}" for n in files]}).encode(),
                      f"{folder}/metadata/{at}/older/transfer-Manifest.json": b"{}", **{f"{folder}/data/{at}/{n}": b for n, b in files.items()}}

    def list_objects_v2(self, Bucket, Prefix, Delimiter):
        return {"Contents": [{"Key": k} for k in self.files if k.startswith(Prefix) and "/" not in k[len(Prefix):]]}

    def get_object(self, Bucket, Key):
        from botocore.response import StreamingBody
        data = self.files[Key]
        return {"Body": StreamingBody(io.BytesIO(data), len(data))}


def aws(w, name="AWS bill"):
    got = w.http.post("/cost/bills", json={"name": name, "cloud": "aws", "secret": "canary-secret-key", "config": {
        "bucket": "bills", "region": "ap-south-1", "prefix": "exports", "export": "transfer", "username": "AKIAEXAMPLE"}})
    assert got.status_code == 201, got.text
    assert "canary" not in got.text
    return got.json()["cost_bill_id"]


def connection(w, name, bucket, bank_id=None, part=None):
    source, target, key = w.login("trino"), w.login("trino", warehouse=f"s3://{bucket}/warehouse"), uuid.uuid4()
    w.db.execute(text("""INSERT INTO sources (source_id, source_name, connector_definition_id, connector_version, host, port, database_name,
        username, password_encrypted) SELECT :id, 's', connector_definition_id, '1', 'orders.abc123.ap-south-1.rds.amazonaws.com', 5432, 'd', 'u', 'x'
        FROM destinations WHERE destination_id = :id"""), {"id": source})
    w.db.execute(text("""INSERT INTO connections (connection_id, connection_name, source_id, destination_id, sync_mode, sync_type, sub_tenant_id)
        VALUES (:id, :n, :s, :t, 'cdc', 'REALTIME', :p)"""), {"id": key, "n": name, "s": source, "t": target, "p": part})
    w.db.commit()
    return str(key)


@needs_db
def test_aws_bill_from_the_export_to_the_connection(world, monkeypatch):
    world.module()
    world.db.execute(text("TRUNCATE sources, connections CASCADE"))
    orders, _, _ = connection(world, "Orders to lake", "lake"), connection(world, "A", "both"), connection(world, "B", "both")
    first = CUR + line("APS3-DataTransfer-Regional-Bytes", "arn:aws:s3:::lake", 100, 1.0) + line("APS3-BoxUsage", "i-1", 1, 50)
    second = CUR + (line("APS3-USE1-AWS-Out-Bytes", "i-2", 10, 0.9, {"user_fusion_connection": "orders-to-lake"})
                    + line("APS3-NatGateway-Bytes", "nat-1", 20, 0.8) + line("APS3-DataTransfer-Out-Bytes", "both", 5, 0.5)
                    + line("APS3-DataTransfer-Out-Bytes", "lake", 5, 7, kind="Credit"))
    s3 = S3({"transfer-00001.csv.gz": gzip.compress(first.encode()), "transfer-00002.csv": second.encode(), "transfer-00003.csv.gz": gzip.compress(b"")})
    asked = {}
    monkeypatch.setattr(cost_bills.addresses, "aws_client", lambda service, **options: asked.update(options) or s3)
    bill = aws(world)
    for _ in range(2):  # reading it again changes nothing
        assert cost_transfers.read_due() is True and cost_transfers.read_due() is False
        world.http.post(f"/cost/bills/{bill}/read")
    assert asked["aws_secret_access_key"] == "canary-secret-key"
    [shown] = world.http.get("/cost/bills").json()
    assert shown["error"] is None and shown["read_at"] and "password_encrypted" not in shown["config"]

    got = world.http.get("/cost/transfers").json()
    assert {t["kind"]: (t["gb"], t["amount"]) for t in got["totals"]} == {"zones": (100, 1.0), "regions": (10, 0.9), "gateway": (20, 0.8), "internet": (5, 0.5)}
    assert [(c["connection_id"], c["basis"], c["amount"]) for c in got["connections"]] == [(orders, "resource", 1.0), (orders, "tag", 0.9)]
    assert got["connections"][1]["kinds"][0]["route"] == "APS3 to USE1"
    assert [(o["resource"], o["shared_by"], o["amount"]) for o in got["others"]] == [("nat-1", 0, 0.8), ("both", 2, 0.5)]

    assert world.http.delete(f"/cost/bills/{bill}").status_code == 204
    assert world.http.get("/cost/transfers").json()["totals"] == []


@needs_db
def test_a_failure_is_shown_and_ends(world, monkeypatch):
    world.module()
    monkeypatch.setattr(cost_bills.addresses, "aws_client", lambda *_, **__: S3({"transfer-00001.snappy.parquet": b"PAR1"}))
    bill = aws(world)
    cost_transfers.read_due()
    [alert] = world.alerts()
    assert "Parquet is not read" in alert.message
    assert "Parquet is not read" in world.http.get("/cost/bills").json()[0]["error"]
    monkeypatch.setattr(cost_bills.addresses, "aws_client", lambda *_, **__: S3({"transfer-00001.csv": CUR.encode()}))
    assert world.http.put(f"/cost/bills/{bill}/secret", json={"secret": "canary-other"}).status_code == 200
    cost_transfers.read_due()
    assert world.alerts() == []


@needs_db
def test_another_customer_sees_nothing(world):
    world.module()
    bill = aws(world)
    world.user.bank_id = uuid.uuid4()
    world.module(bank_id=world.user.bank_id)
    assert world.http.get("/cost/bills").json() == [] and world.http.get("/cost/transfers").json()["totals"] == []
    for call in (world.http.delete, lambda u: world.http.post(u + "/read"), lambda u: world.http.put(u + "/secret", json={"secret": "x"})):
        assert call(f"/cost/bills/{bill}").status_code == 404


@needs_db
def test_the_smallest_charges_are_added_up(world, monkeypatch):
    world.module()
    monkeypatch.setattr(cost_transfers, "MOST", 3)
    rows = "".join(line("DataTransfer-Regional-Bytes", f"i-{n}", 1, n) for n in range(1, 21))
    monkeypatch.setattr(cost_bills.addresses, "aws_client", lambda *_, **__: S3({"transfer-00001.csv": (CUR + rows).encode()}))
    aws(world)
    cost_transfers.read_due()
    got = world.http.get("/cost/transfers").json()
    assert got["totals"][0]["amount"] == 210 and got["totals"][0]["gb"] == 20 and len(got["others"]) <= 4


SIGNATURE = "sv=2024-11-04&sp=rl&sig=canary%2Bsignature"


@pytest.fixture
def container(monkeypatch):
    period = f"{MONTH:%Y%m%d}-{(MONTH + timedelta(days=32)).replace(day=1) - timedelta(days=1):%Y%m%d}"
    head = "ChargePeriodStart,ChargeCategory,BilledCost,BillingCurrency,ConsumedQuantity,ConsumedUnit,x_SkuMeterCategory,x_SkuMeterName\n"
    charge = f"{TODAY}T00:00Z,Usage,%s,EUR,1,GB,Bandwidth,Standard Data Transfer Out\n"
    blobs = {}
    for run, submitted, cost in (("a", "2026-12-02T01:00:00Z", 1), ("b", "2026-12-03T01:00:00Z", 2)):
        at = f"cost/focus/{period}/{run}"
        blobs[f"{at}/part_0.csv.gz"] = gzip.compress((head + charge % cost).encode())
        blobs[f"{at}/manifest.json"] = json.dumps({"runInfo": {"submittedTime": submitted}, "blobs": [{"blobName": f" {at}/part_0.csv.gz"}]}).encode()

    def answer(request):
        assert request.url.host == "bills.blob.core.windows.net" and "sig=canary%2Bsignature" in str(request.url)
        if request.url.params.get("comp") == "list":
            names = sorted(blobs)
            first = request.url.params["marker"] == ""
            page = names[:2] if first else names[2:]
            return httpx.Response(200, text="<?xml version=\"1.0\"?><EnumerationResults><Blobs>" + "".join(
                f"<Blob><Name>{n}</Name></Blob>" for n in page) + f"</Blobs><NextMarker>{'more' if first else ''}</NextMarker></EnumerationResults>")
        found = blobs.get(request.url.path.removeprefix("/exports/"))
        return httpx.Response(200, stream=httpx.ByteStream(found)) if found else httpx.Response(403)

    real = httpx.Client
    monkeypatch.setattr(cost_bills.httpx, "Client", lambda **kw: real(transport=httpx.MockTransport(answer), **kw))
    return blobs


def read_azure(**config):
    from app.utils.crypto import encrypt_secret
    config = {"container": "https://bills.blob.core.windows.net/exports", "prefix": "cost", "export": "focus",
              "password_encrypted": encrypt_secret("?" + SIGNATURE), **config}
    return [(month, list(found)) for month, found in cost_bills.read("azure", config, "t", [MONTH, (MONTH - timedelta(days=1)).replace(day=1)])]


def test_azure_reads_the_newest_run(container):
    [(month, [charge])] = read_azure()
    assert month == MONTH and charge.amount == 2.0 and charge.kind == "internet"


def test_azure_errors_hold_no_signature(container):
    for name in [n for n in container if n.endswith(".gz")]:
        del container[name]
    with pytest.raises(SourceError) as failed:
        read_azure()
    assert "status 403" in str(failed.value) and "canary" not in str(failed.value) and not failed.value.retry


def test_the_signature_goes_to_azure_only():
    for url in ("https://bills.blob.core.windows.net.example.com/exports", "http://bills.blob.core.windows.net/exports", "https://10.0.0.1/exports",
                "https://x@bills.blob.core.windows.net/exports", "https://bills.blob.core.windows.net/exports?sig=1", "https://bills.blob.core.windows.net/"):
        with pytest.raises(ValueError):
            cost_bills.check_container(url)


@needs_db
def test_wrong_settings_are_refused(world):
    world.module()
    good = {"name": "x", "cloud": "gcp", "secret": '{"client_email": "a", "private_key": "b"}', "config": {"table": "p.billing.gcp_billing_export_resource_v1_0"}}
    assert world.http.post("/cost/bills", json=good).status_code == 201
    assert world.http.post("/cost/bills", json=good).status_code == 409
    for change in ({"config": {"table": "p.d.t` UNION ALL SELECT 1"}}, {"tag": "a' OR 'a"}, {"secret": "{}"}, {"cloud": "azure"}, {"cloud": "aws"}, {"config": {"endpoint": "http://x"}}):
        assert world.http.post("/cost/bills", json={**good, "name": "y", **change}).status_code == 422, change


def test_google_asks_for_the_detailed_table(monkeypatch):
    asked = []

    class Fake:
        def __init__(self, config): pass
        def __enter__(self): return self
        def __exit__(self, *_): pass
        def _ask(self, sql, since):
            asked.append((sql, since))
            return [[str(TODAY), "Network Inter Region Data Transfer Out from Mumbai to EMEA", "Compute Engine", "projects/_/buckets/lake", "asia-south1", None, "INR", "12.5", "3.5"]]

    monkeypatch.setattr(cost_bills, "BigQuery", Fake)
    months = [MONTH, (MONTH - timedelta(days=1)).replace(day=1)]
    found = {m: list(c) for m, c in cost_bills.read("gcp", {"table": "p.d.gcp_billing_export_resource_v1_0A"}, "fusion-connection", months)}
    [charge] = found[MONTH]
    assert (charge.kind, charge.route, charge.amount, charge.gb, charge.currency) == ("regions", "Mumbai to EMEA", 12.5, 3.5, "INR") and found[months[1]] == []
    assert "FROM `p.d.gcp_billing_export_resource_v1_0A`" in asked[0][0] and not re.search(r"\{\w+\}", asked[0][0])
    assert asked[0][1] == int(datetime(months[1].year, months[1].month, 1, tzinfo=timezone.utc).timestamp() * 1000)


def test_names_of_resources():
    assert cost_transfers._resources({"warehouse": "s3://Lake/w", "bucket": "raw", "host": "db1.x.eu-west-1.rds.amazonaws.com", "s3_secret_encrypted": "s3://no/",
                                      "uri": "abfss://c@acct.dfs.core.windows.net/w", "name": "just text", "port": 1}) == {"lake", "raw", "db1", "acct"}
    assert [cost_transfers._last(r) for r in ("arn:aws:s3:::lake", "projects/_/buckets/lake", "/subscriptions/1/storageAccounts/Lake", "lake")] == ["lake"] * 4
    assert cost_transfers._months(date(2026, 1, 15)) == [date(2026, 1, 1), date(2025, 12, 1)]
