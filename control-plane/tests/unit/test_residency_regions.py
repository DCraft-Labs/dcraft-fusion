"""Regions are read only from names that belong to a cloud provider."""
import pytest

from app.services.platform import residency_regions as r


@pytest.mark.parametrize("host, region", [
    ("db.abc123.eu-central-1.rds.amazonaws.com", "eu-central-1"),
    ("lake.s3.eu-west-3.amazonaws.com", "eu-west-3"),
    ("s3.ap-south-1.amazonaws.com", "ap-south-1"),
    ("s3-eu-west-1.amazonaws.com", "eu-west-1"),
    ("x-1.eu-central-1.elb.amazonaws.com", "eu-central-1"),
    ("ec2-1-2-3-4.cn-north-1.compute.amazonaws.com.cn", "cn-north-1"),
    ("bedrock-runtime.us-east-1.amazonaws.com", "us-east-1"),
    ("xy12345.eu-central-1.snowflakecomputing.com", "eu-central-1"),
    ("xy12345.west-europe.azure.snowflakecomputing.com", "west-europe"),
    ("abc.eu-west-1.aws.clickhouse.cloud", "eu-west-1"),
    ("id.eu-central-1-0.aws.cloud.qdrant.io", "eu-central-1"),
    ("aws-0-ap-south-1.pooler.supabase.com", "ap-south-1"),
    ("europe-west3-aiplatform.googleapis.com", "europe-west3"),
    ("swedencentral.api.cognitive.microsoft.com", "swedencentral"),
    ("vm1.westeurope.cloudapp.azure.com", "westeurope"),
    ("adb.ap-mumbai-1.oraclecloud.com", "ap-mumbai-1"),
    ("eu-central-1.example.com", None),
    ("db.eu-central-1.rds.amazonaws.com.evil.example", None),
    ("evil-eu-central-1.rds.amazonaws.com.example.org", None),
    ("myorg-myaccount.snowflakecomputing.com", None),
    ("bucket.s3.amazonaws.com", None),
    ("s3.amazonaws.com", None),
    ("api.openai.com", None),
    ("localhost", None),
    ("10.0.0.1", None),
])
def test_host(host, region):
    assert r.from_host(host) == region


@pytest.mark.parametrize("kind, cfg, region", [
    ("iceberg", {"warehouse": "s3://lake/x", "aws_region": "EU-Central-1"}, "eu-central-1"),
    ("iceberg", {"warehouse": "s3://lake", "aws_region": "us-east-1", "s3_endpoint": "http://minio:9000"}, None),
    ("iceberg", {"warehouse": "s3://lake", "s3_endpoint": "https://s3.eu-west-1.amazonaws.com", "s3_region": "eu-west-1"}, "eu-west-1"),
    ("bigquery", {"location": "EU"}, "eu"),
    ("bigquery", {}, None),
    ("snowflake", {"account": "xy1.eu-west-1"}, "eu-west-1"),
    ("snowflake", {"account": "org-name"}, None),
    ("pinecone", {"region": "us-east-1"}, "us-east-1"),
    ("motherduck", {"region": "eu-central-1", "bucket": "b"}, "eu-central-1"),
    ("redshift", {"host": "x.abc.eu-west-1.redshift.amazonaws.com", "region": "us-east-1", "bucket": "b"}, "eu-west-1"),
    ("redshift", {"host": "g.123456789012.eu-west-1.redshift-serverless.amazonaws.com"}, "eu-west-1"),
    ("fabric", {"workspace": "w", "lakehouse": "l", "region": "WestEurope"}, "westeurope"),
    ("fabric", {"workspace": "w", "lakehouse": "l"}, None),
    ("redshift", {"host": "dw.example.com", "region": "eu-west-1"}, "eu-west-1"),
    ("postgres", {"host": "db.x.ap-south-1.rds.amazonaws.com"}, "ap-south-1"),
    ("kafka", {"bootstrap_servers": "10.0.0.1:9092, pkc-1.eu-central-1.aws.confluent.cloud:9092"}, "eu-central-1"),
    ("qdrant", {"url": "https://a.europe-west3-0.gcp.cloud.qdrant.io:6333"}, "europe-west3"),
])
def test_settings(kind, cfg, region):
    found = r.find(kind, cfg, online=False)
    assert (found.region if found else None) == region


def test_the_location_of_the_bucket_wins_over_the_setting(monkeypatch):
    monkeypatch.setattr(r, "_bucket", lambda name: r.Found("us-west-2", "AWS") if name == "lake" else None)
    assert r.find("iceberg", {"warehouse": "s3a://lake/p", "aws_region": "eu-central-1"}).region == "us-west-2"


def test_a_general_name_that_points_into_a_region(monkeypatch):
    monkeypatch.setattr(r.socket, "gethostbyname_ex", lambda host: ("x.eu-west-1.elb.amazonaws.com", [host], ["192.0.2.1"]))
    assert r.find("snowflake", {"account": "org-name"}).region == "eu-west-1"


def test_two_names_that_differ_must_both_be_allowed():
    assert r.both("AWS_EU_CENTRAL_1", "eu-central-1") == ["AWS_EU_CENTRAL_1"]
    assert r.both("eu-central-1", "us-east-1") == ["eu-central-1", "us-east-1"]
    assert r.both(None, "us-east-1") == ["us-east-1"] and r.both("in", None) == ["in"] and r.both(None, None) == []


@pytest.mark.parametrize("address, host", [
    ("https://User:pw@API.example.com:8443/v1", "api.example.com"), ("db.example.com:5432", "db.example.com"), ("", ""), (None, ""), ("http://[bad", "")])
def test_host_of(address, host):
    assert r.host_of(address) == host


@pytest.mark.parametrize("kind, cfg, name", [
    ("redshift", {"host": "dw.abc.eu-west-1.redshift.amazonaws.com", "database": "d"}, ("redshift://dw.eu-west-1:5439", "d.s.t")),
    ("redshift", {"host": "dw.example.com", "port": 5440, "database": "d"}, ("redshift://dw.example.com:5440", "d.s.t")),
    ("motherduck", {"region": "eu-west-1", "database": "d"}, ("motherduck://eu-west-1", "d.s.t")),
    ("fabric", {"workspace": "w", "lakehouse": "l"}, ("abfss://w@onelake.dfs.fabric.microsoft.com", "l.Lakehouse/Tables/s/t")),
])
def test_the_name_in_the_lineage(kind, cfg, name):
    from app.services.platform import lineage_places
    assert tuple(lineage_places._named(kind, cfg, "s", "t", "?")) == name
