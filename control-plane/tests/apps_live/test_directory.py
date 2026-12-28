"""Okta decides who is in which group, for the access rules. Measured from the change in Okta to the policy service's next answer."""
from .conftest import until
from .okta import Okta


def groups(world, email="ann@x.com"):
    from app.services.platform import policy_bundle

    world.db.rollback()
    held = policy_bundle.build(world.db, None)["directory"]
    return "off" if held is None else held["people"].get(email)


def test_who_leaves_a_group_loses_it_within_a_minute(world, vendor, connect, record_property):
    okta = Okta(vendor)
    source = world.source("okta", url=vendor.url, auth="api token", api_token="made-up", poll_seconds=10)
    assert groups(world) == "off"
    world.call("PUT", f"/connect/directories/{source}", {"used": True})
    assert groups(world) is None  # switched on, but nobody read yet: nobody is in a group
    until(lambda: "g1" in (groups(world) or []), lambda: f"the first reading ({connect.log()[-1500:]})")
    assert {"finance", "everyone"} <= set(groups(world))  # rules may use the name

    okta.leave("ann", "g1")
    took = until(lambda: "g1" not in groups(world), "the end of the membership", 60)
    record_property("left a group, seconds", round(took, 1))
    okta.deactivate("bob")
    record_property("deactivated, seconds", round(until(lambda: not groups(world, "bob@x.com"), "the end of the account", 60), 1))

    # The service starts anew and still knows the truth.
    connect.stop()
    okta.groups["g1"][2].add("ann")
    connect.start()
    until(lambda: "g1" in groups(world), "the reading after a restart")
    assert not vendor.missed and "ann@x.com" not in connect.log()
    print(world.call("GET", "/connect/directories"))


def test_a_directory_that_cannot_be_read_is_reported(world, vendor, connect):
    Okta(vendor)
    source = world.source("okta", url=vendor.url, auth="api token", api_token="wrong", poll_seconds=10)
    world.call("PUT", f"/connect/directories/{source}", {"used": True})
    until(lambda: any("directory_unreadable" in a for a in world.alerts()), lambda: f"the alert ({connect.log()[-1500:]})")
    assert groups(world) is None and "wrong" not in " ".join(world.alerts())
