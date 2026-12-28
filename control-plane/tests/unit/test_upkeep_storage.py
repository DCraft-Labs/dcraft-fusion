"""Encryption, table defaults and the SQL catalog in the settings of the lake writers."""
from types import SimpleNamespace

import pytest

from app.services.platform.upkeep_catalogs import Unsupported
from app.services.platform.upkeep_destinations import settings_from
from app.utils import iceberg_tester
from app.utils.config_merge import redact_destination_config
from app.utils.iceberg_catalog import properties

GLUE = {"catalog_type": "glue", "warehouse": "s3://lake/x"}
SQL = {"catalog_type": "sql", "sql_catalog_uri": "postgresql+psycopg2://u:p@db:5432/cat", "warehouse": "s3a://lake/x"}


def test_encryption_reaches_the_writers():
    assert settings_from(GLUE)["encryption"] == {} == settings_from({**GLUE, "sse_type": "none"})["encryption"]
    assert settings_from({**GLUE, "sse_type": "sse-s3", "sse_kms_key_id": "old"})["encryption"] == {"type": "sse-s3"}
    assert settings_from({**GLUE, "sse_type": "sse-kms", "sse_kms_key_id": "k"})["encryption"] == {
        "type": "sse-kms", "kms_key_id": "k"}


@pytest.mark.parametrize("cfg, text", [
    ({**GLUE, "sse_type": "sse-kms"}, "needs the id of a KMS key"),
    ({**GLUE, "sse_type": "rot13"}, "is not known"),
    ({"catalog_type": "s3tables", "warehouse": "arn:aws:s3tables:eu-west-1:123456789012:bucket/lake", "sse_type": "sse-s3"},
     "decides itself"),
    ({"catalog_type": "dynamodb", "dynamodb_table": "t"}, "Use AWS Glue"),
    ({"catalog_type": "hive", "hive_uri": "thrift://h"}, "Use a REST catalog"),
    ({"catalog_type": "sql", "warehouse": "s3://lake"}, "address of the catalog's database is missing"),
    ({**SQL, "sql_catalog_uri": "sqlite:////tmp/x"}, "must be in PostgreSQL"),
    ({**SQL, "warehouse": "lake"}, "place of its tables"),
])
def test_refused_with_a_reason(cfg, text):
    with pytest.raises(Unsupported, match=text) as exc:
        settings_from(cfg)
    assert ":p@" not in str(exc.value)


def test_table_defaults():
    assert settings_from(GLUE)["table_properties"] == {}
    assert settings_from({**GLUE, "object_storage_enabled": True, "partitioned_paths": False})["table_properties"] == {
        "write.object-storage.enabled": "true", "write.object-storage.partitioned-paths": "false"}


def test_sql_catalog():
    got = settings_from({**SQL, "catalog_name": "prod"})
    assert (got["catalog"], got["name"], got["uri"], got["warehouse"]) == ("sql", "prod", SQL["sql_catalog_uri"], "s3://lake/x")
    assert properties(got)["type"] == "sql" and properties(got)["uri"] == SQL["sql_catalog_uri"]
    assert "sql_catalog_uri" not in redact_destination_config(SQL)


class FakeS3:
    def __init__(self, confirms):
        self.confirms, self.put, self.deleted = confirms, None, None

    def put_object(self, **kw):
        self.put = kw
        return {"ServerSideEncryption": kw["ServerSideEncryption"]} if self.confirms else {}

    def delete_object(self, **kw):
        self.deleted = kw


@pytest.mark.parametrize("confirms", [True, False])
def test_the_check_asks_for_the_encryption(monkeypatch, confirms):
    s3 = FakeS3(confirms)
    monkeypatch.setattr(iceberg_tester, "_s3_client", lambda _: s3)
    chosen = {"type": "sse-kms", "kms_key_id": "k"}
    if confirms:
        iceberg_tester._check_encryption({}, "s3://lake/a/b", chosen)
    else:
        with pytest.raises(iceberg_tester.CheckFailed, match="did not confirm"):
            iceberg_tester._check_encryption({}, "s3://lake/a/b", chosen)
    assert s3.put["SSEKMSKeyId"] == "k" and s3.put["Key"].startswith("a/b/") and s3.deleted["Key"] == s3.put["Key"]


@pytest.mark.parametrize("more, ours", [
    ({}, True), ({"warehouse": "s3://lake/"}, True), ({"s3_endpoint": "http://store:9000/"}, True),
    ({"s3_endpoint": "http://other:9000"}, False), ({"nessie_uri": "http://theirs:19120/iceberg/"}, False),
    ({"aws_access_key_id": "k", "aws_secret_access_key": "s"}, False),
])
def test_our_keys_stay_with_the_writers(monkeypatch, more, ours):
    """The control plane has no storage keys, so it must not call our own lake broken. Everything else is tested as before."""
    from app.config import settings
    monkeypatch.setattr(settings, "CATALOG_URI", "http://nessie:19120/iceberg/")
    monkeypatch.setattr(settings, "S3_ENDPOINT", "http://store:9000")
    cfg = {"catalog_type": "nessie", "nessie_uri": "http://nessie:19120/iceberg/", "warehouse": "lake", **more}
    assert not iceberg_tester.uses_installation_keys(cfg), "the writers have none"
    monkeypatch.setattr(settings, "LAKE_KEYS", True)
    assert iceberg_tester.uses_installation_keys(cfg) is ours

    class Catalog:
        def list_namespaces(self):
            return []

    monkeypatch.setattr(iceberg_tester, "load_catalog", lambda _: Catalog())
    asked = []
    monkeypatch.setattr(iceberg_tester, "_s3_client", lambda _: asked.append(1) or SimpleNamespace(head_bucket=lambda Bucket: None))
    result = iceberg_tester.test_iceberg_connection(cfg)
    assert result["ok"] and bool(asked) is not ours
    assert any("only the lake writers have" in c["message"] for c in result["checks"]) is ours
