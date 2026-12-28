"""Which settings the lake writers get for each kind of catalog."""
import json
from unittest.mock import patch

import pytest

from app.services.platform.upkeep_catalogs import CATALOGS, Unsupported, kind_of, refusal
from app.services.platform.upkeep_destinations import settings_from
from app.utils.config_merge import redact_destination_config
from app.utils.iceberg_catalog import properties

ARN = "arn:aws:s3tables:eu-west-1:123456789012:bucket/lake"
KEY = {"type": "service_account", "token_uri": "https://oauth2.googleapis.com/token", "client_email": "x@y"}
UNITY = {"catalog_type": "unity", "catalog_uri": "https://dbc-1.cloud.databricks.com", "warehouse": "main"}
BIGLAKE = {"catalog_type": "biglake", "warehouse": "gs://lake", "gcp_project_id": "p1", "gcp_credentials_json": json.dumps(KEY)}


@pytest.mark.parametrize("cfg, kind", [
    ({"catalog_type": "rest", "catalog_uri": "http://nessie:19120/iceberg"}, "nessie"),
    ({"catalog_uri": "https://x.databricks.com/api/2.1/unity-catalog/iceberg-rest"}, "unity"),
    ({"catalog_uri": "https://s3tables.us-east-1.amazonaws.com/iceberg"}, "s3tables"),
    ({"catalog_uri": "https://biglake.googleapis.com/iceberg/v1/restcatalog"}, "biglake"),
    ({"catalog_uri": "https://example.com"}, "rest"),
    ({"catalog_type": "Glue"}, "glue"),
])
def test_kind(cfg, kind):
    assert kind_of(cfg) == kind


def test_unknown_kind():
    with pytest.raises(Unsupported):
        kind_of({"catalog_type": "hive"})


@pytest.mark.parametrize("cfg, new, limit", [
    ({"catalog_type": "nessie", "nessie_uri": "http://n:19120", "format_version": 3}, 2, 2),
    ({"catalog_type": "polaris", "catalog_uri": "http://p", "warehouse": "w"}, 3, 3),
    ({"catalog_type": "polaris", "catalog_uri": "http://p", "warehouse": "w", "format_version": 2}, 2, 3),
    ({"catalog_type": "polaris", "catalog_uri": "http://p", "warehouse": "w", "readers": ["athena"]}, 2, 2),
    ({"catalog_type": "rest", "catalog_uri": "http://p"}, 2, 3),
    ({"catalog_type": "glue"}, 2, 3),
    ({"catalog_type": "glue", "readers": []}, 3, 3),
    ({"catalog_type": "glue", "readers": ["athena"], "format_version": 3}, 2, 2),
    ({"catalog_type": "s3tables", "warehouse": ARN}, 2, 3),
    ({"catalog_type": "s3tables", "warehouse": ARN, "readers": ["bigquery"]}, 2, 3),
    (UNITY, 3, 3),
    (BIGLAKE, 2, 3),
])
def test_format(cfg, new, limit):
    got = settings_from(cfg)
    assert (got["format_version"], got["max_format_version"]) == (new, limit)


@pytest.mark.parametrize("cfg", [
    {**UNITY, "format_version": 2},
    {**UNITY, "readers": ["athena"]},
    {**UNITY, "catalog_uri": "http://plain.example.com"},
    {"catalog_type": "glue", "readers": ["excel"]},
    {"catalog_type": "s3tables", "warehouse": "s3://bucket"},
    {"catalog_type": "polaris", "catalog_uri": "http://p"},
    {**BIGLAKE, "gcp_project_id": ""},
    {**BIGLAKE, "gcp_credentials_json": json.dumps({**KEY, "type": "external_account"})},
    {**BIGLAKE, "gcp_credentials_json": json.dumps({**KEY, "token_uri": "https://evil.example.com"})},
    {**BIGLAKE, "gcp_credentials_json": "not json"},
])
def test_refused(cfg):
    with pytest.raises(Unsupported):
        settings_from(cfg)


def test_unity_signs_in_with_a_client_and_never_uses_our_storage():
    got = settings_from({**UNITY, "catalog_credential": "id:secret", "s3_endpoint": "http://minio:9000",
                         "aws_access_key_id": "a", "aws_secret_access_key": "b"})
    assert got["uri"] == "https://dbc-1.cloud.databricks.com/api/2.1/unity-catalog/iceberg-rest"
    assert got["properties"] == {"credential": "id:secret", "scope": "all-apis",
                                 "oauth2-server-uri": "https://dbc-1.cloud.databricks.com/oidc/v1/token"}
    assert got["aws"] == {} and got["own_storage"] is True
    assert "oauth2-server-uri" not in settings_from({**UNITY, "catalog_credential": "dapi1"})["properties"]


def test_s3tables_signs_for_its_own_region():
    got = settings_from({"catalog_type": "s3tables", "warehouse": ARN, "aws_region": "us-east-1",
                         "aws_access_key_id": "a", "aws_secret_access_key": "b"})
    assert got["uri"] == "https://s3tables.eu-west-1.amazonaws.com/iceberg"
    assert got["aws"]["region"] == "eu-west-1" and got["properties"]["rest.signing-name"] == "s3tables"
    seen = properties(got)
    assert seen["client.access-key-id"] == "a" and seen["s3.region"] == "eu-west-1" and seen["type"] == "rest"


def test_biglake():
    got = settings_from({**BIGLAKE, "gcp_credentials_json": json.dumps(KEY)})
    assert got["properties"]["header.x-goog-user-project"] == "p1"
    assert json.loads(got["properties"]["gcs.jsonkey"]) == KEY


def test_who_does_upkeep():
    for kind in ("s3tables", "unity"):
        assert all(refusal(kind, job) for job in ("compact", "expire", "remove_orphans"))
        assert refusal(kind, "measure") is None
    assert refusal("nessie", "expire") is None and refusal("nessie", "compact") is None
    assert "Remove" not in refusal("nessie", "remove_orphans") and "old versions" in refusal("nessie", "remove_orphans")
    assert refusal("unity", "upgrade_v3") and refusal("s3tables", "upgrade_v3") is None
    assert not CATALOGS["polaris"].refuses and not CATALOGS["glue"].refuses


def test_secrets_are_not_shown():
    shown = redact_destination_config({"catalog_oauth_token": "t", "catalog_credential": "a:b",
                                       "gcp_credentials_json": "{}", "warehouse": "w"})
    assert shown == {"warehouse": "w"}


def test_role_is_assumed_for_the_check():
    got = settings_from({"catalog_type": "glue", "auth_mode": "sts_assume", "aws_access_key_id": "a",
                         "aws_secret_access_key": "b", "target_role_arn": "arn:aws:iam::1:role/r", "external_id": "e"})
    with patch("boto3.client") as client:
        client.return_value.assume_role.return_value = {
            "Credentials": {"AccessKeyId": "x", "SecretAccessKey": "y", "SessionToken": "z"}}
        seen = properties(got)
    assert seen["s3.session-token"] == "z" and seen["type"] == "glue"
    assert client.return_value.assume_role.call_args.kwargs["ExternalId"] == "e"
