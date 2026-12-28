"""The command-line tool against the real API: settings go out as files, and come back into an empty installation."""
import json
import os
import shutil
import socket
import subprocess
import threading
import time
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[3] / "platform-go"
SECRET = "canary-9f3-secret"
pytestmark = pytest.mark.skipif(shutil.which("go") is None, reason="needs Go to build the tool")


@pytest.fixture(scope="module")
def binary(tmp_path_factory):
    out = tmp_path_factory.mktemp("bin") / "dcraft"
    subprocess.run(["go", "build", "-o", str(out), "./cmd/dcraft"], cwd=ROOT, check=True, timeout=600)
    return out


@pytest.fixture(scope="module")
def address(app):
    import uvicorn

    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
    server = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=port, log_level="warning", lifespan="off"))
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    while not server.started:
        time.sleep(0.05)
    yield f"http://127.0.0.1:{port}"
    server.should_exit = True
    thread.join(10)


@pytest.fixture
def dcraft(binary, address, world, db, tmp_path):
    from app.models.auth import User
    from app.auth.password import hash_password

    user = db.query(User).filter(User.is_superuser.is_(True)).first()
    user.password_hash = hash_password(SECRET + "-Login1")
    db.commit()

    def run(*args, code=0, **env):
        done = subprocess.run([str(binary), *args], capture_output=True, text=True, timeout=120, stdin=subprocess.DEVNULL, env={
            "HOME": str(tmp_path), "PATH": os.environ["PATH"], "DCRAFT_URL": address, "DCRAFT_USER": user.username,
            "DCRAFT_PASSWORD": SECRET + "-Login1", **env})
        assert SECRET not in done.stdout + done.stderr, "a secret was printed"
        assert done.returncode == code, done.stdout + done.stderr
        return done.stdout + done.stderr

    return run


def write(folder, files):
    for name, text in files.items():
        path = folder / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)


FILES = {
    "sources/shop.yaml": "name: shop\ntype: postgres\nsettings:\n  host: db.example.com\n  port: 5432\n  database_name: shop\n  username: reader\n  password: ${SHOP_PASSWORD}\n",
    "destinations/copy.yaml": "name: copy\ntype: postgresql\nsettings:\n  host: copy.example.com\n  port: 5432\n  database_name: copy\n  schema_name: public\n"
                              "  username: writer\n  password: ${COPY_PASSWORD}\n",
    "connections/shop.yaml": "name: shop to copy\nsource: shop\ndestination: copy\nstate: draft\ntables:\n"
                             "  - {schema: public, table: orders, to_schema: public, to_table: orders, keys: [id]}\n"
                             "  - {schema: public, table: people, to_schema: public, to_table: people, keys: [id]}\n",
    "column-tags.yaml": "- {table: public.people, column: email, tag: personal, kind: email}\n",
    "table-rules.yaml": "- {table: public.people, connection: shop to copy, person_key: id}\n",
    "modules.yaml": "- {module: cost, enabled: true}\n",
}


def test_files_become_an_installation_and_come_back(dcraft, tmp_path, db):
    from app.models.source_destination import Source

    folder = tmp_path / "in"
    write(folder, FILES)
    env = {"SHOP_PASSWORD": SECRET + "-a", "COPY_PASSWORD": SECRET + "-b"}
    assert "not set, or empty: COPY_PASSWORD, SHOP_PASSWORD" in dcraft("plan", str(folder), code=1)
    planned = dcraft("plan", str(folder), "--exit-code", code=3, **env)
    assert "+ source shop" in planned and "+ connection shop to copy" in planned
    assert "nobody is there" in dcraft("apply", str(folder), code=1, **env)
    dcraft("apply", str(folder), "--yes", **env)
    stored = db.query(Source).filter(Source.source_name == "shop").one()
    assert SECRET not in (stored.password_encrypted or "")
    assert "is like the files" in dcraft("plan", str(folder), "--exit-code")  # the secrets are not needed any more

    out = tmp_path / "out"
    assert "DCRAFT_SOURCE_SHOP_PASSWORD" in dcraft("export", str(out))
    text = "".join(p.read_text() for p in out.rglob("*.yaml"))
    assert SECRET not in text and "********" not in text and "${DCRAFT_SOURCE_SHOP_PASSWORD}" in text
    assert "is like the files" in dcraft("plan", str(out), "--exit-code")
    assert "is there already" in dcraft("export", str(out), code=1)
    dcraft("export", str(out), "--replace")


def test_changes_and_deletes_only_on_request(dcraft, tmp_path):
    folder = tmp_path / "in"
    write(folder, FILES)
    env = {"SHOP_PASSWORD": SECRET + "-a", "COPY_PASSWORD": SECRET + "-b"}
    dcraft("apply", str(folder), "--yes", **env)
    shop = folder / "sources/shop.yaml"
    shop.write_text(shop.read_text().replace("port: 5432", "port: 5433"))
    conn = folder / "connections/shop.yaml"
    conn.write_text("\n".join(conn.read_text().splitlines()[:-1]).replace("keys: [id]", "keys: [id], columns: [id, total], rename: {total: amount}") + "\n")
    planned = json.loads(dcraft("plan", str(folder), "--json"))
    assert [(c["kind"], c["action"]) for c in planned["changes"]] == [("source", "change"), ("connection", "change")]
    assert any("people" in n for n in planned["notes"])
    refused = dcraft("apply", str(folder), "--yes", code=1)  # the login must not go to another server unseen
    assert "again" in refused.lower() or "password" in refused.lower()
    dcraft("apply", str(folder), "--yes", "--secrets", **env)
    assert "is like the files" in dcraft("plan", str(folder))
    dcraft("apply", str(folder), "--yes", "--delete", **env)
    assert "people" not in dcraft("plan", str(folder), "--delete")

    for name in ("connections/shop.yaml", "sources/shop.yaml"):
        (folder / name).unlink()
    assert "It stays" in dcraft("plan", str(folder), "--exit-code")
    dcraft("apply", str(folder), "--yes", "--delete")
    assert "shop" not in dcraft("list", "sources") + dcraft("list", "connections")


def test_a_secret_in_a_file_is_refused(dcraft, tmp_path):
    write(tmp_path / "in", {"sources/s.yaml": f"name: s\ntype: postgres\nsettings: {{host: h, port: 1, database_name: d, username: u, password: {SECRET}}}\n"})
    assert "holds a secret in password" in dcraft("plan", str(tmp_path / "in"), code=1)


def test_running_and_pausing(dcraft, tmp_path):
    write(tmp_path / "in", {**FILES, "connections/shop.yaml": FILES["connections/shop.yaml"].replace("state: draft", "state: paused")})
    dcraft("apply", str(tmp_path / "in"), "--yes", SHOP_PASSWORD="a-" + SECRET, COPY_PASSWORD="b-" + SECRET)
    assert "draft" in dcraft("status")
    assert "no connection" in dcraft("start", "nothing", code=1)
    assert dcraft("list", "types").count("\n") > 20
    assert "postgres" in dcraft("list", "sources", "--json")


def test_a_session_is_kept_apart_and_ends(dcraft, address, tmp_path):
    env = {"DCRAFT_URL": ""}
    assert "not signed in" in dcraft("list", "sources", code=1, **env)
    assert "invalid credentials" in dcraft("login", address, code=1, DCRAFT_URL="", DCRAFT_PASSWORD="wrong-" + SECRET).lower()
    dcraft("login", address, **env)
    kept = next(tmp_path.rglob("session.json"))
    assert kept.stat().st_mode & 0o777 == 0o600
    dcraft("list", "sources", **env)
    dcraft("logout", **env)
    assert not kept.exists()


def test_a_change_of_a_running_table_is_checked_and_needs_a_person(dcraft, tmp_path, db):
    from app.models.connection import Connection

    folder = tmp_path / "in"
    write(folder, FILES)
    dcraft("apply", str(folder), "--yes", SHOP_PASSWORD="a-" + SECRET, COPY_PASSWORD="b-" + SECRET)
    db.query(Connection).update({"status": "active"})
    db.commit()
    conn = folder / "connections/shop.yaml"
    conn.write_text(conn.read_text().replace("state: draft", "state: running").replace("to_table: orders, keys: [id]", "to_table: orders, keys: [id, day]"))
    said = dcraft("check", str(folder), "--markdown")
    assert "| shop to copy | public.orders | a person has to agree |" in said and "The key becomes" in said
    dcraft("check", str(folder), "--strict", code=1)
    assert json.loads(dcraft("check", str(folder), "--json"))["checks"][0]["status"] == "needs_person"
    assert "a person has to agree" in dcraft("apply", str(folder), "--yes", code=1)
    assert "keys" in dcraft("plan", str(folder))  # nothing was saved
    (tmp_path / "none/connections").mkdir(parents=True)
    assert "Pause it before" in dcraft("plan", str(tmp_path / "none"), "--delete")


def test_a_system_with_its_own_form(dcraft, tmp_path):
    folder = tmp_path / "in"
    write(folder, {"sources/erp.yaml": "name: erp\ntype: sqlserver\nsettings: {host: erp.example.com, database: erp, username: reader, password: \"${ERP}\"}\n"})
    dcraft("apply", str(folder), "--yes", ERP=SECRET)
    assert "is like the files" in dcraft("plan", str(folder), "--exit-code")
    dcraft("export", str(tmp_path / "out"))
    assert "is like the files" in dcraft("plan", str(tmp_path / "out"), "--exit-code")
    text = (folder / "sources/erp.yaml").read_text()
    write(folder, {"sources/erp.yaml": text.replace("database: erp", "database: erp, nonsense: 1")})
    assert "unknown settings: nonsense" in dcraft("apply", str(folder), "--yes", code=1)
