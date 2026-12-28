"""The real control plane, a real PostgreSQL and the real policy service.

Needs an empty database with all migrations and a built policyd; without them the tests are skipped:

    PLATFORM_TEST_DATABASE=postgresql://... POLICYD_BIN=/path/policyd pytest control-plane/tests/platform_live
"""
import os
import re
import socket
import subprocess
import threading
import time
import uuid

import pytest

DATABASE, POLICYD = os.getenv("PLATFORM_TEST_DATABASE"), os.getenv("POLICYD_BIN")
ready = bool(DATABASE and POLICYD)
if not ready:
    collect_ignore_glob = ["test_*.py"]
else:
    os.environ.update(DATABASE_URL=DATABASE, POLICYD_TOKEN="test-token", WORKER_SHARED_SECRET="test-secret", APP_ENV="development",
                      REDIS_URL="redis://127.0.0.1:1/0", CAPTURE_FIRST_LOAD="postgres", ADMIN_PASSWORD="Test-" + uuid.uuid4().hex, ADMIN_EMAIL="admin@example.com")


def _port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def _wait(check, what: str, seconds: float = 20):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        try:
            if check():
                return
        except Exception:  # not up yet
            pass
        time.sleep(0.05)
    raise AssertionError(f"{what} did not happen in {seconds} seconds")


def _certificate(folder):
    """A certificate for policyd that signs itself: (file, key file)."""
    from datetime import datetime, timedelta, timezone
    from ipaddress import ip_address

    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import ec

    key, name = ec.generate_private_key(ec.SECP256R1()), x509.Name([x509.NameAttribute(x509.NameOID.COMMON_NAME, "policyd")])
    now = datetime.now(timezone.utc)
    names = [x509.DNSName("policyd"), x509.IPAddress(ip_address("127.0.0.1"))]
    cert = (x509.CertificateBuilder().subject_name(name).issuer_name(name).public_key(key.public_key()).serial_number(1)
            .not_valid_before(now - timedelta(hours=1)).not_valid_after(now + timedelta(days=1))
            .add_extension(x509.SubjectAlternativeName(names), False)
            .sign(key, hashes.SHA256()))
    (folder / "crt").write_bytes(cert.public_bytes(serialization.Encoding.PEM))
    (folder / "key").write_bytes(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
    return folder / "crt", folder / "key"


@pytest.fixture(scope="session")
def server(tmp_path_factory):
    import httpx
    import uvicorn

    from app import seed
    from app.config import settings
    from app.database import SessionLocal
    from app.main import app

    if not re.match(r"^postgresql://[^@]+@(127\.0\.0\.1|localhost):\d+/", DATABASE):
        raise RuntimeError("These tests empty tables, so they only run against a database on this computer")
    settings.POLICYD_TOKEN, settings.WORKER_SHARED_SECRET = "test-token", "test-secret"
    with SessionLocal() as db:
        seed.run_seed(db)
    port, policy_port, grpc_port, tls_port = _port(), _port(), _port(), _port()
    settings.POLICYD_URL = f"http://127.0.0.1:{policy_port}"
    api = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=port, log_level="warning", lifespan="off"))
    threading.Thread(target=api.run, daemon=True).start()
    base = f"http://127.0.0.1:{port}"
    _wait(lambda: api.started, "the start of the API")
    folder = tmp_path_factory.mktemp("policyd")
    log, (cert, key) = open(folder / "log", "w"), _certificate(folder)
    process = subprocess.Popen([POLICYD], stdout=log, stderr=log, env={
        "CONTROL_PLANE_URL": base, "WORKER_SHARED_SECRET": "test-secret", "POLICYD_TOKEN": "test-token",
        "LISTEN_ADDR": f"127.0.0.1:{policy_port}", "AGENTGATEWAY_ADDR": f"127.0.0.1:{grpc_port}",
        "POLICYD_TLS_ADDR": f"127.0.0.1:{tls_port}", "POLICYD_TLS_CERT": str(cert), "POLICYD_TLS_KEY": str(key),
        "POLICY_REFRESH": "100ms", "RECORD_EVERY": "200ms", "PATH": os.environ["PATH"]})
    try:
        _wait(lambda: httpx.get(settings.POLICYD_URL + "/readyz").status_code == 200, "the first load of the rules")
        app.state.policyd, app.state.policyd_tls = process, (tls_port, cert)
        yield base
    finally:
        process.terminate()
        process.wait(10)
        api.should_exit = True


@pytest.fixture
def policyd_process(server):
    from app.main import app

    return app.state.policyd


@pytest.fixture
def db(server):
    from app.database import SessionLocal

    with SessionLocal() as session:
        yield session


@pytest.fixture
def clean(db):
    """Every test starts without rules, connections and findings."""
    from sqlalchemy import text

    db.execute(text("truncate module_settings, policies, column_tags, table_rules, findings, agents, platform_jobs, streams, connections, "
                    "sources, destinations, table_schemas, lake_table_stats, data_places, transfer_notes, personal_scans, access_log, tool_pins, token_readers, token_openings, transfer_assessments, "
                    "alerts, query_decisions cascade"))
    db.commit()
    return db


@pytest.fixture
def api(server, clean):
    """A client signed in as the administrator."""
    import httpx

    from app.auth.jwt import create_access_token
    from app.models.auth import User

    user = clean.query(User).filter(User.is_superuser.is_(True)).first()
    token = create_access_token(user_id=user.user_id, username=user.username, is_superuser=True)
    with httpx.Client(base_url=server + "/api/v1", headers={"Authorization": f"Bearer {token}"}, timeout=30) as client:
        client.user_id = str(user.user_id)
        yield client


@pytest.fixture
def world(api, clean):
    return World(api, clean)


class World:
    """Short ways to set things up."""

    def __init__(self, api, db):
        self.api, self.db = api, db

    def module(self, name, **options):
        assert self.api.put(f"/platform/modules/{name}", json={"enabled": True, "options": options}).status_code == 200
        self.settle()

    def policy(self, module, rule, mode="enforce", **scope):
        out = self.api.post("/platform/policies", json={
            "module": module, "name": f"rule {uuid.uuid4().hex[:6]}", "mode": mode, "scope": scope, "rule": rule})
        assert out.status_code == 201, out.text
        self.settle()
        return out.json()

    def settle(self):
        """Wait until the policy service has the rules as they are now."""
        from app.services.platform import policy_bundle, policyd

        self.db.rollback()
        want = policy_bundle.build(self.db, None)["etag"]
        self.db.rollback()
        _wait(lambda: policyd.post("/v1/check/batch", {"bank_id": None, "questions": []}, 5)["etag"] == want, "the load of new rules")

    def tag(self, table, **columns):
        for column, tag in columns.items():
            out = self.api.put("/platform/tags", json={"table_ref": table, "column_name": column, "tag": tag})
            assert out.status_code in (200, 201), out.text
        self.settle()

    def system(self, category, kind, config, columns=None, name=None):
        from app.models.connector import ConnectorDefinition
        from app.models.source_destination import Destination, Source

        kinds = (kind, "postgres") if kind == "postgresql" else (kind,)
        definition = (self.db.query(ConnectorDefinition)
                      .filter(ConnectorDefinition.category == category, ConnectorDefinition.connector_type.in_(kinds)).first())
        assert definition is not None, (category, kind)
        name = name or f"{kind} {uuid.uuid4().hex[:6]}"
        if category == "source":
            row = Source(source_name=name, connector_definition_id=definition.connector_id, connector_version="1", host=config.pop("host", "db.example.com"),
                         port=5432, database_name="d", username="u", password_encrypted="x", status="active", config=config,
                         discovery_cache={"schemas": [{"schema_name": s, "tables": [
                             {"table_name": t, "schema_name": s, "columns": [{"column_name": c} for c in cs]}]}
                             for (s, t), cs in (columns or {}).items()]})
        else:
            row = Destination(destination_name=name, connector_definition_id=definition.connector_id, connector_version="1",
                              status="active", connection_config=config)
        self.db.add(row)
        self.db.commit()
        return row

    def connect(self, source, destination, *tables, status="draft", **more):
        return self.api.post("/connections", json={
            "connection_name": f"c {uuid.uuid4().hex[:6]}", "source_id": str(source.source_id), "sync_mode": "cdc", "sync_type": "CDC",
            "destination_id": str(destination.destination_id), "status": status,
            "streams": [self.stream(t) for t in tables], **more})

    @staticmethod
    def stream(table, **more):
        return {"stream_name": table, "source_table_name": table, "source_schema_name": "public", "destination_table_name": table,
                "destination_schema_name": "lake", "primary_keys": ["id"], **more}
