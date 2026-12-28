"""Which alert explains which, and how severe an alert is."""
import uuid
from datetime import datetime, timedelta, timezone

import pytest

from app.models.system import Alert
from app.services.alerts import buffer, severity
from app.services.alerts.group import GRACE, Item, Place, arrange

NOW = datetime(2026, 12, 25, 12, 0, tzinfo=timezone.utc)
BANK = (uuid.uuid4(), uuid.uuid4())
SOURCE, OTHER_SOURCE, DEST, OTHER_DEST = (uuid.uuid4() for _ in range(4))
LAG = "replication_lag_seconds"


def ago(minutes):
    return NOW - timedelta(minutes=minutes)


class Scene:
    def __init__(self):
        self.places, self.items = {}, []

    def connection(self, source=SOURCE, dest=DEST, writer="lake", worker="w-0"):
        key = uuid.uuid4()
        self.places[key] = Place(source, dest, writer, worker)
        return key

    def alert(self, kind, connection=None, minutes=10, level="critical", owner=BANK, **more):
        item = Item(uuid.uuid4(), kind, owner, connection, ago(minutes), severity.RANK[level], **more)
        self.items.append(item)
        return item.id

    def causes(self):
        return arrange(self.items, self.places, NOW)


@pytest.fixture
def scene():
    return Scene()


def test_a_stopped_source_is_one_alert_for_all_its_connections(scene):
    connections = [scene.connection() for _ in range(25)]
    first = scene.alert("capture_stopped", connections[0], 30)
    rest = [scene.alert("capture_stopped", c, 29) for c in connections[1:]]
    late = [scene.alert(LAG, c, 10, "error") for c in connections]
    found = scene.causes()
    assert found[first] is None
    assert {found[i] for i in rest + late} == {first}


def test_another_source_and_another_customer_stand_for_themselves(scene):
    stopped = scene.alert("capture_stopped", scene.connection(), 30)
    elsewhere = scene.alert(LAG, scene.connection(source=OTHER_SOURCE), 10)
    foreign = scene.alert(LAG, scene.connection(), 10, owner=(BANK[0], uuid.uuid4()))
    assert scene.causes() == {stopped: None, elsewhere: None, foreign: None}


def test_a_full_buffer_explains_everything_that_stops_because_of_it(scene):
    a, b = scene.connection(), scene.connection(source=OTHER_SOURCE, dest=OTHER_DEST)
    stopped, lag = scene.alert("capture_stopped", a, 9), scene.alert(LAG, b, 5)
    held, personal = scene.alert("connection_not_served", b, 4), scene.alert("erased_person_returned", a, 3)
    full = scene.alert("buffer_unavailable", None, 8, owner=(BANK[0], None))
    found = scene.causes()
    assert found == {full: None, stopped: full, lag: full, held: full, personal: None}


def test_a_cause_with_a_cause_leads_to_the_first_one(scene):
    one, two = scene.connection(), scene.connection()
    silent = scene.alert("minutes_since_worker_reported", one, 20)
    stopped = scene.alert("capture_stopped", two, 15)
    lag = scene.alert(LAG, two, 5)
    assert scene.causes() == {silent: None, stopped: silent, lag: silent}


def test_a_dead_writer_is_one_alert_but_does_not_hide_a_connection_it_still_serves(scene):
    down, also, fine = scene.connection(), scene.connection(source=OTHER_SOURCE), scene.connection(source=OTHER_SOURCE)
    first, second = scene.alert("connection_not_served", down, 20), scene.alert("connection_not_served", also, 19)
    lag_down, lag_fine = scene.alert(LAG, also, 5), scene.alert(LAG, fine, 5)
    assert scene.causes() == {first: None, second: first, lag_down: first, lag_fine: None}


def test_an_old_problem_is_not_explained_by_a_new_cause(scene):
    c = scene.connection()
    old, stopped = scene.alert(LAG, c, 300), scene.alert("capture_stopped", c, 5)
    assert scene.causes() == {old: None, stopped: None}


@pytest.mark.parametrize("minutes, still", [(5, True), (GRACE.total_seconds() / 60 + 1, False)])
def test_what_waited_has_time_to_catch_up_after_the_cause_ended(scene, minutes, still):
    c = scene.connection()
    stopped = scene.alert("capture_stopped", c, 90, resolved_at=ago(minutes))
    lag = scene.alert(LAG, c, 60)
    assert scene.causes() == {lag: stopped if still else None}


def test_a_rule_with_its_own_channels_never_hides_what_other_people_watch(scene):
    c = scene.connection()
    silent = scene.alert("minutes_since_worker_reported", c, 20, audience="rule-1")
    lag = scene.alert(LAG, c, 5)
    assert scene.causes() == {silent: None, lag: None}


def test_the_same_trouble_in_many_tables_is_one_message_an_hour(scene):
    c = scene.connection()
    first = scene.alert("sink_misfit", c, 200, "warning")
    soon = [scene.alert("sink_misfit", c, m, "warning") for m in (190, 150)]
    later, worse = scene.alert("sink_misfit", c, 30, "warning"), scene.alert("sink_misfit", c, 20, "critical")
    found = scene.causes()
    assert found == {first: None, soon[0]: first, soon[1]: first, later: None, worse: None}


# ---------------------------------------------------------------- severity


@pytest.mark.parametrize("kind, raised, context, level", [
    ("capture_stopped", "warning", {}, "critical"),
    ("erased_person_returned", "high", {}, "error"),
    ("cost_team_budget", "critical", {}, "error"),
    ("replication_slot_holds_log", "critical", {}, "critical"),
    ("replication_slot_holds_log", "warning", {}, "warning"),
    ("something_new", "high", {}, "error"),
    ("something_new", None, None, "warning"),
    ("capture_stopped", "info", {"rule_id": "x"}, "info"),  # a person chose it
])
def test_severity_follows_the_written_rule(kind, raised, context, level):
    assert severity.of(kind, raised, context) == level
    alert = Alert(alert_type=kind, severity=raised, alert_context=context)
    severity._follow_the_rule(None, None, alert)
    assert alert.severity == level


def test_the_rule_explains_every_kind_that_depends_on_the_case():
    assert all(kind.level in severity.LEVELS or kind.why for kind in severity.KINDS.values())


@pytest.mark.parametrize("used, most, waits, level", [(50, 100, 60, None), (61, 100, 60, "error"), (95, 100, 60, "critical"),
                                                      (99, 0, 60, None), (99, 100, 0, None)])
def test_the_buffer_is_full_where_capture_waits(used, most, waits, level):
    assert buffer.judge(used, most, waits) == level
