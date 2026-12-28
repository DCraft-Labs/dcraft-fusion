"""The ledger belongs to another owner in the database: the application adds entries and can do nothing else."""
import importlib.util
import os
import pathlib
import shutil
import subprocess
import uuid

import pytest
from sqlalchemy import create_engine, text
from sqlalchemy.exc import DBAPIError
from sqlalchemy.orm import Session

from app.services.platform import evidence, evidence_sql
from tests.test_platform.conftest import a_database

ROOT = pathlib.Path(__file__).parents[3] / "migrations"


def migration(name):
    spec = importlib.util.spec_from_file_location(name, next((ROOT / "versions").glob(f"{name}*.py")))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_the_two_texts_are_the_same():
    assert migration("o1a000000014").LEDGER == evidence_sql.LEDGER


def refused(db, sql):
    with pytest.raises(DBAPIError):
        db.execute(text(sql))
    db.rollback()


@pytest.fixture
def installation():
    """A database whose application has a login of its own, which owns every table."""
    if not shutil.which("psql"):
        pytest.skip("psql is not here")
    app, secret, bank = f"app_{uuid.uuid4().hex[:8]}", uuid.uuid4().hex, uuid.uuid4()
    with a_database() as admin:
        with admin.begin() as c:
            for sql in (migration("i3c4d5e6f7a8").EVIDENCE_GUARD, migration("o1a000000014").HEAD_GUARD):
                c.execute(text(sql))
            c.execute(text(f"CREATE ROLE {app} LOGIN PASSWORD '{secret}'"))
            c.execute(text(f"GRANT ALL ON SCHEMA public TO {app}"))
            for table in ("evidence", "evidence_heads"):
                c.execute(text(f"ALTER TABLE {table} OWNER TO {app}"))
            for function in ("evidence_last", "evidence_add", "evidence_is_append_only", "evidence_head_moves_on"):
                c.execute(text(f"ALTER FUNCTION {function} OWNER TO {app}"))
        login = create_engine(admin.url.set(username=app, password=secret))
        yield admin, login, app, bank
        login.dispose()
        with admin.begin() as c:
            c.execute(text(f"DROP OWNED BY {app}"))
            c.execute(text(f"DROP ROLE {app}"))


def run_script(admin, app):
    url = admin.url
    return subprocess.run(["psql", "-h", url.host, "-p", str(url.port), "-U", url.username, "-d", url.database, "-X", "-q", "-v", f"app={app}", "-f",
                           str(ROOT / "ledger_owner.sql")], capture_output=True, text=True, env={**os.environ, "PGPASSWORD": url.password or ""})


def test_the_application_cannot_change_the_ledger(installation):
    admin, login, app, bank = installation
    with Session(login) as db:
        evidence.append(db, bank_id=bank, actor="user:1", kind="erasure", subject="r", body={"action": "x"})
        db.commit()
        assert not evidence.separate_owner(db)
        db.execute(text("ALTER TABLE evidence DISABLE TRIGGER USER"))  # the fault: the owner may do this
        db.rollback()
        for _ in range(2):
            done = run_script(admin, app)
            assert done.returncode == 0, "the script failed"
        assert evidence.separate_owner(db)
        evidence.append(db, bank_id=bank, actor="user:1", kind="erasure", subject="r", body={"action": "y"})
        db.commit()
        for sql in ("ALTER TABLE evidence DISABLE TRIGGER USER", "DELETE FROM evidence", "TRUNCATE evidence", "UPDATE evidence_heads SET seq = 1",
                    "INSERT INTO evidence_heads VALUES (uuid_generate_v4(), 9, 'x')", "DROP TABLE evidence", "SET ROLE fusion_ledger",
                    "DROP FUNCTION evidence_last(uuid)"):
            refused(db, sql)
        assert evidence.verify(db, bank)["entries"] == 2 and evidence.verify(db, bank)["ok"]


def test_the_script_refuses_a_superuser(installation):
    admin, *_ = installation
    done = run_script(admin, admin.url.username)
    assert done.returncode != 0 and "administrator" in done.stderr
