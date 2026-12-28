"""The database after ``alembic upgrade head`` and the first start of the application."""
from pathlib import Path

import pytest
from alembic.config import Config
from alembic.script import ScriptDirectory
from sqlalchemy import inspect, text

import app.models  # noqa: F401  (registers the tables)
from app import seed
from app.config import settings
from app.database import Base
from app.models.auth import User
from app.models.connector import ConnectorDefinition
from app.services.supported_connectors import QUERY_HISTORY, SUPPORTED

from .api_fixtures import db_session, pg_engine, session_factory  # noqa: F401

ROOT = Path(__file__).resolve().parents[2]


@pytest.fixture
def inspector(pg_engine):  # noqa: F811
    return inspect(pg_engine)


def test_migrations_are_at_the_newest_version(db_session):  # noqa: F811
    config = Config()
    config.set_main_option("script_location", str(ROOT / "migrations"))
    newest = ScriptDirectory.from_config(config).get_heads()

    assert len(newest) == 1, "two migrations claim to be the newest"
    assert db_session.execute(text("SELECT version_num FROM alembic_version")).scalars().all() == newest


def test_every_table_of_the_models_exists(inspector):
    assert set(Base.metadata.tables) - set(inspector.get_table_names()) == set()


def test_every_column_of_the_models_exists(inspector):
    missing = [f"{name}.{column.name}" for name, table in Base.metadata.tables.items()
               for found in [{c["name"] for c in inspector.get_columns(name)}]
               for column in table.columns if column.name not in found]
    assert missing == []


def test_foreign_keys(inspector):
    referred = {fk["referred_table"] for fk in inspector.get_foreign_keys("connections")}
    assert {"sources", "destinations"} <= referred


def test_defaults_and_types(inspector):
    columns = {c["name"]: c for c in inspector.get_columns("connector_definitions")}

    assert "uuid" in columns["connector_id"]["default"]
    assert "now()" in columns["created_at"]["default"].lower()
    for name in ("default_config", "required_fields", "optional_fields", "default_resource_limits"):
        assert str(columns[name]["type"]) == "JSONB"


class TestFirstStart:
    @pytest.fixture(autouse=True)
    def administrator(self, monkeypatch):
        monkeypatch.setattr(seed, "_status", "not_run")
        monkeypatch.setattr(settings, "ADMIN_USERNAME", "first")
        monkeypatch.setattr(settings, "ADMIN_EMAIL", "first@example.com")
        monkeypatch.setattr(settings, "ADMIN_PASSWORD", "Correct-horse-9")

    def test_connector_types(self, db_session):  # noqa: F811
        seed.run_seed(db_session)

        assert seed.get_seed_status() == "applied"
        rows = db_session.query(ConnectorDefinition).all()
        for category, supported in SUPPORTED.items():
            offered = {r.connector_type for r in rows if r.category == category}
            assert offered <= set(supported) | set(QUERY_HISTORY)
            # "postgres" and "postgresql" name the same system; one of them is offered.
            assert set(supported) - offered <= {"postgres", "postgresql"}
        mysql = next(r for r in rows if r.connector_type == "mysql")
        assert mysql.supports_cdc and mysql.supports_full_refresh

    def test_administrator(self, db_session):  # noqa: F811
        seed.run_seed(db_session)

        user = db_session.query(User).one()
        assert (user.username, user.is_superuser, user.sub_tenant_id) == ("first", True, None)

    def test_second_start_changes_nothing(self, db_session):  # noqa: F811
        seed.run_seed(db_session)
        count = db_session.query(ConnectorDefinition).count()
        seed.run_seed(db_session)

        assert seed.get_seed_status() == "skipped"
        assert db_session.query(ConnectorDefinition).count() == count
        assert db_session.query(User).count() == 1
