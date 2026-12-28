"""A source without rights of the new kind, end to end: the MCP tool source, the only one besides
SAP and REST whose address a person enters, so that the real services can be pointed at a fake."""
import json

from .conftest import until


def _server(vendor, items):
    """An MCP server of revision 2026-07-28."""
    def answer(request):
        ask = request.json
        if request.headers.get("Authorization") != "Bearer made-up-token":
            return 401, {}, {}
        if ask["method"] == "tools/list":
            result = {"tools": [{"name": "list_orders", "annotations": {"readOnlyHint": True}}]}
        else:
            result = {"resultType": "complete", "content": [], "structuredContent": {"results": list(items)}}
        return {"jsonrpc": "2.0", "id": ask["id"], "result": result}
    vendor.routes["/mcp"] = answer


def _tables():
    return json.dumps([{"name": "orders", "tool": "list_orders", "items": "results", "key": "id", "complete": True}])


def test_answers_of_a_tool_become_rows_and_stay_right_after_a_restart(world, vendor, connect):
    items = [{"id": 1, "title": "first"}, {"id": 2, "title": "second"}]
    _server(vendor, items)
    source = world.source("mcp_tool", url=vendor.url + "/mcp", token="made-up-token", tables=_tables(), poll_seconds=30)
    found = world.api.post(f"/sources/{source}/discover")
    assert found.status_code == 200 and "orders" in found.text, found.text
    world.connection(source, world.store(vendor, "title"), "mcp_tool", {"orders": ["id"]})
    failed = lambda what: lambda: f"{what} ({world.alerts()} {connect.log()[-1500:]})"  # noqa: E731
    until(lambda: len(world.rows("select 1 from search.orders")) == 2, failed("the copy"))
    # No rights came with the rows, so nobody may see them.
    assert world.rows("select count(*) from search.orders where _cdc_readers <> '{}'")[0][0] == 0

    connect.stop()
    items[0] = {"id": 1, "title": "changed"}
    del items[1]
    connect.start()
    def stored():
        return [(str(r[0].get("id")), "changed" in json.dumps(r[0])) for r in world.rows("select to_jsonb(o) from search.orders o")]

    until(lambda: stored() == [("1", True)],
          lambda: f"the change and the delete {world.rows('select to_jsonb(o) from search.orders o')} ({world.alerts()})", 90)
    assert "made-up-token" not in connect.log()


def test_a_refused_login_raises_an_alert(world, vendor, connect):
    _server(vendor, [])
    source = world.source("mcp_tool", url=vendor.url + "/mcp", token="wrong-token", tables=_tables())
    world.connection(source, world.store(vendor, "title"), "mcp_tool", {"orders": ["id"]})
    until(lambda: any("401" in a for a in world.alerts()), lambda: f"an alert ({world.alerts()} {connect.log()[-1500:]})", 60)
    assert not any("wrong-token" in a for a in world.alerts()) and "wrong-token" not in connect.log()
