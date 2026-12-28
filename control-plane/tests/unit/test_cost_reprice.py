"""Saving prices works out the amounts of the queries that were read before."""
from app.api.platform import core
from app.services.platform import cost_waste

from cost_db import needs_db, world  # noqa: F401 - world is a fixture

pytestmark = needs_db


def test_saving_a_price_prices_the_history(world, monkeypatch):  # noqa: F811
    monkeypatch.setattr(cost_waste, "SessionLocal", world.maker)
    world.module()
    world.ran(None, engine="trino", bytes_scanned=2 * 10**12)
    world.http.app.include_router(core.router)
    got = world.http.put("/modules/cost", json={"enabled": True, "options": {"engines": {"trino": {"usd_per_tb": 5}}}})
    assert got.status_code == 200, got.text
    assert [tuple(r) for r in world.all("select cost_usd from warehouse_queries")] == [(10.0,)]
