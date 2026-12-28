"""A lake destination cannot reach into this installation, use its identity, or show what a server answered."""
import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest

from app.config import settings
from app.services.platform.upkeep_catalogs import Unsupported
from app.services.platform.upkeep_destinations import settings_from
from app.utils import iceberg_catalog, iceberg_tester

CANARY = "canary-of-an-internal-service"
KEY = json.dumps({"type": "service_account", "token_uri": "https://oauth2.googleapis.com/token", "client_email": "x@y"})
BIGLAKE = {"catalog_type": "biglake", "warehouse": "gs://lake", "gcp_project_id": "p1", "gcp_credentials_json": KEY}
GLUE = {"catalog_type": "glue", "warehouse": "s3://lake/x", "aws_region": "us-east-1"}
REST = {"catalog_type": "rest", "catalog_uri": "https://lake.example.com/iceberg", "warehouse": "w"}


@pytest.fixture(autouse=True)
def rules(monkeypatch):
    for name, value in {"ALLOWED_INTERNAL_HOSTS": "", "INTERNAL_NETWORKS": "", "CATALOG_URI": "", "S3_ENDPOINT": "",
                        "LAKE_OWN_IDENTITY": False}.items():
        monkeypatch.setattr(settings, name, value, raising=False)
    return monkeypatch


@pytest.fixture
def server():
    """Answers every request with ``answers[path]``, or with an error that holds the canary."""
    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.server.asked.append((self.path, dict(self.headers)))
            status, body = self.server.answers.get(self.path.split("?")[0], (500, CANARY))
            self.send_response(status)
            if status == 302:
                self.send_header("Location", body)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body.encode())

        do_POST = do_HEAD = do_PUT = do_GET

        def log_message(self, *_):
            pass

    found = HTTPServer(("127.0.0.1", 0), Handler)
    found.asked, found.answers, found.url = [], {}, f"http://127.0.0.1:{found.server_port}"
    threading.Thread(target=found.serve_forever, daemon=True).start()
    yield found
    found.shutdown()


# ---- H5


@pytest.mark.parametrize("uri", ["https://evil.example.com", "http://biglake.googleapis.com/x", "https://biglake.googleapis.com.evil.com/",
                                 "https://biglake.googleapis.com:8443/", "https://biglake.googleapis.com@evil.example.com/",
                                 "https://evilbiglake.googleapis.com/", "http://127.0.0.1:8080"])
def test_our_google_token_goes_only_to_google(rules, uri):
    rules.setattr(settings, "LAKE_OWN_IDENTITY", True)
    with pytest.raises(Unsupported):
        settings_from({**BIGLAKE, "catalog_uri": uri, "gcp_credentials_json": None})


@pytest.mark.parametrize("uri", [None, "https://biglake.googleapis.com/iceberg/v1/restcatalog", "https://biglake.europe-west3.rep.googleapis.com/iceberg"])
def test_googles_addresses(uri):
    assert settings_from({**BIGLAKE, "catalog_uri": uri})["uri"].startswith("https://biglake.")


@pytest.mark.parametrize("cfg", [
    {**BIGLAKE, "gcp_credentials_json": ""}, {**GLUE, "auth_mode": "irsa"}, {**GLUE, "auth_mode": "irsa", "service_account_role_arn": "arn:aws:iam::1:role/x"},
    {**GLUE, "auth_mode": "sts_assume", "target_role_arn": "arn:aws:iam::1:role/x"}, GLUE,
    {**REST, "rest_sigv4": True}, {"catalog_type": "s3tables", "warehouse": "arn:aws:s3tables:eu-west-1:123456789012:bucket/lake"}])
def test_our_own_identity_needs_the_operator(rules, cfg):
    with pytest.raises(Unsupported, match="LAKE_OWN_IDENTITY"):
        iceberg_catalog.properties(settings_from(cfg))
    rules.setattr(settings, "LAKE_OWN_IDENTITY", True)
    assert settings_from(cfg)["own_identity"] is True


# ---- H6


@pytest.mark.parametrize("cfg", [
    {**REST, "catalog_uri": "http://127.0.0.1:8000/latest/meta-data/x?"}, {**REST, "catalog_uri": "http://169.254.169.254/latest"},
    {**REST, "catalog_uri": "http://[::1]:6379"}, {**REST, "catalog_uri": "https://h/#x"}, {**REST, "catalog_uri": "file:///etc/passwd"},
    {**REST, "catalog_oauth_uri": "http://169.254.169.254/x"}, {**REST, "s3_endpoint": "http://127.0.0.1:9000"},
    {**REST, "s3_proxy_uri": "http://127.0.0.1:3128"}, {**GLUE, "glue_endpoint": "http://localhost.?x"}, {**GLUE, "aws_region": "x.evil.com/"},
    {"catalog_type": "nessie", "nessie_uri": "http://127.0.0.1:19120"}, {"catalog_type": "nessie", "nessie_uri": "http://n:19120", "nessie_ref": "a?b"},
    {"catalog_type": "unity", "catalog_uri": "https://127.0.0.1", "warehouse": "w"},
    {"catalog_type": "sql", "sql_catalog_uri": "postgresql://u:p4ss@127.0.0.1/db", "warehouse": "s3://l"},
    {"catalog_type": "sql", "sql_catalog_uri": "postgresql://u:p4ss@db/db?host=127.0.0.1", "warehouse": "s3://l"},
    {"catalog_type": "sql", "sql_catalog_uri": "postgresql://u:p4ss@db/db?passfile=/etc/passwd", "warehouse": "s3://l"},
    {"catalog_type": "sql", "sql_catalog_uri": "mysql://u:p4ss@db:x/db", "warehouse": "s3://l"}])
def test_addresses_are_refused(cfg):
    with pytest.raises(Unsupported) as exc:
        settings_from(cfg)
    assert "p4ss" not in str(exc.value)


def test_private_networks_stay_possible():
    assert settings_from({**REST, "catalog_uri": "http://10.1.2.3:8181/catalog", "s3_endpoint": "http://192.168.1.4:9000"})["uri"]


def shown(result):
    return json.dumps(result)


@pytest.mark.parametrize("check", [iceberg_tester.test_iceberg_connection, iceberg_tester.test_iceberg_write])
def test_internal_servers_are_not_asked(server, check):
    for host in ("127.0.0.1", "localhost"):  # the name passes the check of the form
        got = check({**REST, "catalog_uri": f"http://{host}:{server.server_port}"})
        assert not got["ok"] and "belongs to this installation" in got["error"]
    assert server.asked == []


@pytest.mark.parametrize("check", [iceberg_tester.test_iceberg_connection, iceberg_tester.test_iceberg_write])
@pytest.mark.parametrize("answer", [(500, CANARY), (200, CANARY), (401, CANARY), (302, "http://169.254.169.254/" + CANARY),
                                    (400, json.dumps({"error": {"message": CANARY, "type": "x", "code": 400}}))])
def test_answers_are_not_shown(rules, server, check, answer):
    rules.setattr(settings, "ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
    server.answers["/v1/config"] = answer
    got = check({**REST, "catalog_uri": server.url})
    assert not got["ok"] and got["error"].startswith("The catalog ") and CANARY not in shown(got)
    assert len(server.asked) == 1


def test_a_catalog_cannot_choose_our_identity_or_programs(rules, server):
    rules.setattr(settings, "ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
    rules.setenv("AWS_ACCESS_KEY_ID", CANARY)
    rules.setenv("AWS_SECRET_ACCESS_KEY", CANARY)
    more = {"rest.sigv4-enabled": "true", "py-io-impl": "os.path.join", "ssl": "x", "s3.signer": "S3V4RestSigner", "s3.endpoint": "http://127.0.0.1:1"}
    server.answers["/v1/config"] = (200, json.dumps({"defaults": more, "overrides": more}))
    server.answers["/v1/namespaces"] = (200, json.dumps({"namespaces": []}))
    catalog = iceberg_catalog.load_catalog({**REST, "catalog_uri": server.url})
    assert catalog.list_namespaces() == [] and CANARY not in str(server.asked)
    files = catalog._load_file_io({"py-io-impl": "os.path.join"}, "s3://b/x")
    assert type(files).__name__ == "LakeFiles"
    for location, text in (("s3://b/x", "no keys"), ("gs://b/x", "no keys"), ("abfss://c@a.dfs.core.windows.net/x", "no keys"), ("file:///etc/passwd", "can be used here")):
        with pytest.raises(ValueError, match=text):
            files.new_input(location).open()


def test_storage_named_by_the_catalog_is_checked(rules, server):
    from app.utils.iceberg_files import LakeFiles

    files = LakeFiles({"s3.endpoint": server.url, "s3.access-key-id": "k", "s3.secret-access-key": "s"})
    with pytest.raises(Exception) as exc:
        files.new_input("s3://b/x").open()
    assert "belongs to this installation" in iceberg_tester.reason(exc.value) and server.asked == []


