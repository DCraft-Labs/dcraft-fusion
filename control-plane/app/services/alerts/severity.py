"""How severe an alert is. The one written rule for every module, shown in the console as it stands here.

An alert of a rule that a person made keeps the severity that person chose.
"""
from __future__ import annotations

from typing import Any, Dict, NamedTuple, Optional

from sqlalchemy import event

from app.models.system import Alert

LEVELS: Dict[str, str] = {
    "critical": "Nothing is copied, changes are lost, or a legal duty is broken. Act now.",
    "error": "The copy is incomplete or wrong, or a protection does not work. Nothing is lost yet. Act today.",
    "warning": "It works, but it needs a look before it becomes a problem.",
    "info": "Good to know. Nothing has to be done.",
}
RANK = {name: at for at, name in enumerate(LEVELS)}  # 0 is the worst
OTHER_NAMES = {"high": "error", "medium": "warning", "low": "info"}


class Kind(NamedTuple):
    label: str
    level: Optional[str]  # None: depends on the case, and `why` says on what
    why: str = ""


KINDS: Dict[str, Kind] = {
    # copying
    "buffer_unavailable": Kind("Buffer full or not reachable", None, "Critical when nothing can be copied any more, error when it is nearly full"),
    "capture_stopped": Kind("Copying stopped", "critical"),
    "connection_not_served": Kind("Nothing copies the changes", "critical"),
    "sink_stuck": Kind("Changes cannot be written to the lake", "critical"),
    "connect_write_failed": Kind("Changes cannot be written to the destination", "critical"),
    "sink_entries_lost": Kind("Changes were lost", "critical"),
    "connect_entries_lost": Kind("Changes were lost", "critical"),
    "sink_dead_letter": Kind("Changes set aside", "error"),
    "sink_reload_kept": Kind("Deleted rows may still be in the copy", "error"),
    "connect_rows_kept": Kind("Deleted rows may still be in the copy", "error"),
    "connect_not_emptied": Kind("A table was not emptied", "error"),
    "sink_misfit": Kind("Values that do not fit their column", "warning"),
    "sink_replay": Kind("Changes set aside were not sent again", "warning"),
    "sink_guard_lost": Kind("Loaded rows may have replaced newer changes", None, "Warning when it may have happened, info when nothing was loading"),
    "sink_storage_settings": Kind("Storage keys are missing", "warning"),
    "sink_one_step": Kind("Tables did not change in one step", "warning"),
    "connect_source_warning": Kind("Notice from the source", "warning"),
    "transform_without_effect": Kind("Step without effect", "warning"),
    "replication_slot_holds_log": Kind("A replication slot holds back log", None,
                                       "Critical when the source is about to delete log we still need or the limit is passed five times, else warning"),
    "replication_slot_not_dropped": Kind("A replication slot was not dropped", None, "Critical once the log it holds is over the limit, else warning"),
    # privacy, access and residency
    "erased_person_returned": Kind("Erased person returned", "error"),
    "erasure_deadline_near": Kind("Erasure deadline near", "error"),
    "erasure_overdue": Kind("Erasure overdue", "critical"),
    "erasure_answer_failed": Kind("Erasure answer not delivered", "error"),
    "erase_again_failed": Kind("Erasing again failed", "error"),
    "evidence_copy_failed": Kind("Evidence hash not copied", "error"),
    "personal_data_found": Kind("Personal data found", None, "Critical for the most sensitive kinds, else warning"),
    "personal_data_not_scanned": Kind("Tables not checked for personal data", "warning"),
    "access_log_lost": Kind("The access log has a gap", "critical"),
    "tool_changed": Kind("An AI tool changed its description", None, "Critical when the text gives orders to the model, warning for any other change"),
    "tool_answer_orders": Kind("Answers of an AI tool give orders to the model", None, "Critical when they are passed on, warning when they are held back"),
    "search_document_held": Kind("Documents wait for a person", "warning"),
    "file_service_fails": Kind("The service for pictures or speech does not answer", "warning"),
    "search_change_waits": Kind("A new search index is not in use", "warning"),
    "residency_breach": Kind("Data goes to a region that is not allowed", None, "Critical when the rule refuses the copy, warning when it only reports it"),
    "key_outside_region": Kind("An encryption key is in a region that is not allowed", None, "Critical when the rule refuses it, warning when it only reports it"),
    "transfer_assessment_due": Kind("Transfers of personal data need an assessment", None, "Error when a review date has passed, else warning"),
    "residency_unchecked": Kind("Connections not checked against the region rules", "error"),
    # cost
    "cost_query_stopped": Kind("Queries over a cost limit were stopped", "warning"),
    "cost_query_not_stopped": Kind("A query over a cost limit was not stopped", "error"),
    "cost_guard_blind": Kind("Running queries are not watched", "error"),
    "cost_import_missed": Kind("Query history not imported", "warning"),
    "cost_team_budget": Kind("Budget of a team", None, "Error when it is used up, warning before"),
    "cost_team_jump": Kind("Spending of a team jumped", "warning"),
    "cost_rule_budget": Kind("Budget of a cost rule", None, "Error when it is used up, warning before"),
    "cost_bill": Kind("Cloud bill not read", "warning"),
    "cost_shortcuts": Kind("Reuse or move of queries stopped", "warning"),
    "usage_not_counted": Kind("Usage of this product not counted", "warning"),
    "usage_report_missing": Kind("Usage report not made", "warning"),
}


def known(value: Optional[str]) -> str:
    value = (value or "").lower()
    return value if value in LEVELS else OTHER_NAMES.get(value, "warning")


def of(alert_type: str, raised: Optional[str], context: Optional[Dict[str, Any]] = None) -> str:
    if (context or {}).get("rule_id"):
        return known(raised)
    kind = KINDS.get(alert_type)
    level = known(raised)
    if kind is None:
        return level
    if kind.level:
        return kind.level
    return "error" if alert_type.startswith("cost_") and level == "critical" else level


@event.listens_for(Alert, "before_insert")
@event.listens_for(Alert, "before_update")
def _follow_the_rule(_mapper, _connection, alert: Alert) -> None:
    alert.severity = of(alert.alert_type, alert.severity, alert.alert_context)
