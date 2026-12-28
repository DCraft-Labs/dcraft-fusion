"""Issues of Jira in a vector store: who loses a right no longer finds the issue."""
import json

from .conftest import until
from .jira import Site



def sees(world, who, issue):
    """What a search does: a person must match one of the readers, and one of those it is limited to."""
    found = world.readers("issues", "id", issue)
    mine = {name for row in world.rows("select _cdc_text from search.principals where _cdc_readers = array[:e]", e=f"{who}@x.com")
            for name in json.loads(row[0])}
    return bool(found and mine & set(found[0]) and (not found[1] or mine & set(found[1])))


def test_rights_of_issues(world, vendor, connect, record_property):
    site = Site(vendor)
    source = world.source("jira", url=vendor.url, auth="api token", email="a@x.com", api_token="made-up", poll_seconds=10, people_seconds=30)
    world.connection(source, world.store(vendor, "summary"), "jira", {"issues": ["id"], "access": ["item_table", "item_id"]})
    people = world.store(vendor, "matches", rights="column", rights_column="email")  # so that the test can read who matches what
    world.connection(source, people, "jira", {"principals": ["principal_id"]})

    def why():
        return f"{world.alerts()} {vendor.missed[-5:]} {connect.log()[-1500:]}"

    until(lambda: all(sees(world, who, n) for who in ("ann", "bob") for n in ("100", "101")), lambda: "the copy " + why())

    site.secret, site.fresh = {"100"}, {"100"}
    took = until(lambda: not sees(world, "bob", "100"), lambda: "the end of the right " + why(), 60)
    assert sees(world, "ann", "100") and sees(world, "bob", "101")
    record_property("issue restricted, seconds", round(took, 1))

    connect.stop()  # and what happens meanwhile is not lost
    site.group = ["ann"]
    connect.start()
    took = until(lambda: not sees(world, "bob", "101"), lambda: "the end of the membership " + why(), 90)
    assert sees(world, "ann", "101")
    record_property("person taken out of the group, seconds after a restart", round(took, 1))

    site.gone = {"101"}
    took = until(lambda: world.readers("issues", "id", "101") is None, lambda: "the delete " + why(), 100)
    record_property("issue deleted, seconds", round(took, 1))
