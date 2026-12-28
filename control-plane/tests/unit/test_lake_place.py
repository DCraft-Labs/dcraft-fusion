"""Which destinations lead to one lake catalog."""
import pytest

from app.config import settings
from app.services.platform import lake_place
from app.utils import addresses

KEYS = {"aws_access_key_id": "a", "aws_secret_access_key": "b", "aws_region": "eu-west-1"}


def nessie(uri="http://nessie.corp:19120", **more):
    return {"catalog_type": "nessie", "nessie_uri": uri, "warehouse": "lake", **KEYS, **more}


def rest(uri, warehouse="w", kind="rest", **more):
    return {"catalog_type": kind, "catalog_uri": uri, "warehouse": warehouse, **KEYS, **more}


def glue(**more):
    return {"catalog_type": "glue", "warehouse": "s3://x", **KEYS, **more}


def sql(uri, **more):
    return {"catalog_type": "sql", "sql_catalog_uri": uri, "warehouse": "s3://x", **KEYS, **more}


@pytest.fixture(autouse=True)
def names(monkeypatch):
    for name in ("ALLOWED_INTERNAL_HOSTS", "INTERNAL_NETWORKS", "CATALOG_URI", "S3_ENDPOINT"):
        monkeypatch.setattr(settings, name, "")
    lake_place._known.clear()
    known = {"nessie.corp": ["10.0.0.5"], "lake.corp": ["10.0.0.5"], "else.corp": ["10.0.0.6"], "a.cloud.com": ["8.8.8.8"], "b.cloud.com": ["8.8.8.8"]}

    def resolve(host, port):
        if host[0].isdigit():
            return [host]
        if host not in known:
            raise addresses.BlockedAddress(addresses.NOT_FOUND)
        return known[host]

    monkeypatch.setattr(addresses, "resolve", resolve)


@pytest.mark.parametrize("a, b, want", [
    (nessie(), nessie(), True),
    (nessie(), nessie("http://NESSIE.corp:19120/api/v2/", warehouse="s3://lake/", nessie_ref="main"), True),
    (nessie(), nessie(nessie_ref="dev"), False),
    (nessie(), nessie("http://nessie.corp:19121"), False),
    (nessie(), nessie("http://lake.corp:19120"), True),
    (nessie(), nessie("http://10.0.0.5:19120"), True),
    (nessie(), nessie("http://else.corp:19120"), False),
    (nessie(), nessie("http://gone.corp:19120"), False),
    (nessie(), rest("http://lake.corp:19120/iceberg/main/"), True),
    (nessie(), rest("http://lake.corp:19120/iceberg"), True),
    (nessie(), rest("http://lake.corp:19120/catalog"), False),
    (rest("https://a.cloud.com/api/catalog"), rest("https://a.cloud.com:443/api/catalog/", kind="polaris"), True),
    (rest("https://a.cloud.com/api/catalog"), rest("https://a.cloud.com/api/catalog", "v"), False),
    (rest("https://a.cloud.com/x"), rest("https://b.cloud.com/x"), False),
    (glue(), glue(warehouse="s3://y"), True),
    (glue(), glue(aws_region="us-east-1"), False),
    (glue(glue_account_id="123456789012"), glue(auth_mode="sts_assume", target_role_arn="arn:aws:iam::123456789012:role/x"), True),
    (glue(), nessie(), False),
    (sql("postgresql://u:p@nessie.corp/db"), sql("postgresql+psycopg2://v:q@lake.corp:5432/db?sslmode=require"), True),
    (sql("postgresql://u:p@nessie.corp/db"), sql("postgresql://u:p@nessie.corp/db", catalog_name="other"), False),
    (sql("postgresql://u:p@nessie.corp/db"), sql("postgresql://u:p@nessie.corp/db2"), False),
    ({"catalog_type": "nonsense"}, {"catalog_type": "nonsense"}, False),
])
def test_same_catalog(a, b, want):
    a, b = lake_place.of_config(a), lake_place.of_config(b)
    assert lake_place.same(a, b) is want and lake_place.same(b, a) is want, (a, b)


def test_account_of_an_access_key():
    # The example of AWS's own documents for get-access-key-info.
    assert lake_place._account({"access_key_id": "ASIAQNZGKIQY56JQ7WML"}) == "029608264753"
