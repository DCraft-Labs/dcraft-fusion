"""Settings for TLS are refused where nothing honours them, and the partitioner uses them."""
import pytest

from app.config import settings
from app.services import partitioning
from app.services.platform import capture_tunnel
from app.utils import db_tls
from tests.unit.capture_db import needs_db, world  # noqa: F401
from tests.unit.pem import CERT

SECURE = {"ssl_enabled": True, "ssl_config": {"ssl_mode": "verify-full", "ssl_ca": CERT}}


@pytest.mark.parametrize("loads,refused", [("", True), ("mysql", False)])
def test_new_settings_are_refused_where_nothing_honours_them(monkeypatch, loads, refused):
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", loads)
    for kind in ("mysql", "mariadb"):
        reason = capture_tunnel.not_honoured(kind, {}, True, {"ssl_mode": "require"})
        assert ("CAPTURE_FIRST_LOAD" in (reason or "")) == refused
        assert capture_tunnel.not_honoured(kind, {}, True, {"ssl_mode": "prefer"}) is None
        assert capture_tunnel.not_honoured(kind, {}, False, {"ssl_mode": "require"}) is None


@pytest.mark.parametrize("kind,driver", [("mysql", "app.utils.db_tls.mysql_connect"), ("postgres", "psycopg2.connect")])
def test_the_partitioner_honours_tls(made_up_servers, monkeypatch, kind, driver):
    asked = []

    def connect(*args, **given):
        asked.append((args, given))
        raise OSError("asked")

    monkeypatch.setattr(driver, connect)
    source = {"host": "db", "port": 1, "database_name": "d", "username": "u", "password": "p", **SECURE}
    assert partitioning.partition_with_estimates(source, "s", "t", "id", kind, 4)[0]["rows_estimated"] is None
    args, given = asked[0]
    assert args == (True, SECURE["ssl_config"]) if kind == "mysql" else given["sslmode"] == "verify-full"
    assert partitioning._reach.get() == (False, None, False)


def test_which_modes_need_tls():
    assert [m for m in db_tls.MODES if db_tls.must_encrypt(True, {"ssl_mode": m})] == ["require", "verify-ca", "verify-full"]
    assert db_tls.must_encrypt(True, {}) and not db_tls.must_encrypt(False, {})


@needs_db
def test_a_name_with_a_slash_is_looked_up_as_a_name(world):  # noqa: F811
    source, name = world.source(), "../../other/public/orders"
    world.connection(source, world.destination(), source_table_name=name)
    found = world.http.get(f"/internal/workers/w/transform-route/{source}/_/_", params={"include_settings": "false", "schema": "app", "table": name})
    assert found.status_code == 200 and len(found.json()) == 1
    assert world.http.get(f"/internal/workers/w/transform-route/{source}/_/_", params={"schema": "app", "table": "x"}).json() == []
