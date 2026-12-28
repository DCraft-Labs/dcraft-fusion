"""How long it takes until a removed right is gone at the destinations: measured, and what the vendor adds.

The connect service measures it for every source with rights and keeps it with the position
(``platform-go/internal/connect/appkit/crowd.go``, type Pulses). Sources of documents also count there
what happened to the text of the files.
"""
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Dict, List, Optional
from uuid import UUID

from sqlalchemy.orm import Session

from app.models.capture import ConnectorState

PARTS = {"people": "People, groups and who is in them", "items": "Who may see each item"}

# What the vendors themselves say, read in December 2026. Nobody can make this part shorter.
VENDORS: Dict[str, Dict[str, str]] = {
    "google_drive": {
        "note": "Google announces changed files at once but no changed groups, so groups are read again and again: a group with "
                "another number of members first, up to 1,500 groups each time. Google says that members of a group inside a "
                "group can take up to 10 minutes to appear.",
        "link": "https://developers.google.com/workspace/admin/directory/v1/limits"},
    "sharepoint": {
        "note": "Microsoft Graph tells about changed files, people and groups when asked, and promises no time for it. "
                "Groups inside a site are not in that feed: all sites are read in turns.",
        "link": "https://learn.microsoft.com/en-us/graph/delta-query-overview"},
    "okta": {
        "note": "Okta writes changes to its System Log and says \"near real-time\" without a number. A change that Okta does not log is "
                "found by the complete comparison, every hour unless you change that.",
        "link": "https://developer.okta.com/docs/reference/system-log-query/"},
    "entra": {
        "note": "Microsoft Graph tells about changed people and groups when asked, and promises no time for it.",
        "link": "https://learn.microsoft.com/en-us/graph/delta-query-overview"},
    "jira": {
        "note": "Jira says that a changed issue appears in its search after \"a few seconds to minutes\". It does not announce deleted "
                "issues and comments: everything is compared, every minute on small sites and less often on large ones.",
        "link": "https://developer.atlassian.com/cloud/jira/platform/search-and-reconcile/"},
    "salesforce": {
        "note": "Salesforce does not announce removed shares. The number of shares is compared every time we look, and all sharing is read "
                "again every 6 hours unless you change that. When our part of the daily requests is used up, changes arrive later.",
        "link": "https://developer.salesforce.com/docs/atlas.en-us.object_reference.meta/object_reference/"},
    "confluence": {
        "note": "Atlassian does not announce changed restrictions of a page. All pages are compared all the time, so on a site with "
                "10,000 pages a changed restriction takes 2 to 3 minutes, and with 100,000 pages 10 minutes or more. Changed groups and "
                "spaces do not wait for that.",
        "link": "https://developer.atlassian.com/cloud/confluence/rate-limiting/"},
    "servicenow": {
        "note": "ServiceNow has no change feed for this, so changed rows are asked for by their date. An article that expires, and a change "
                "without a new date, are found by the complete comparison, every 30 minutes unless you change that.",
        "link": "https://www.servicenow.com/docs/r/api-reference/rest-api-explorer/inbound-REST-API-rate-limiting.html"},
    "box": {
        "note": "Box announces changes in its event stream and says \"near real time\" without a number.",
        "link": "https://developer.box.com/guides/events/enterprise-events/for-enterprise"},
    "dropbox": {
        "note": "Changed rights are taken from the activity log of Dropbox, which promises no time. What the log does not name is found "
                "when the members of all folders are read again, every 5 minutes or later with many folders.",
        "link": "https://www.dropbox.com/developers/documentation/http/teams"},
}


def _part(raw: Any, now: datetime) -> Optional[Dict[str, Any]]:
    try:
        at = datetime.fromisoformat(raw["from"])
        return {"as_of": at, "age_seconds": max(0.0, (now - at).total_seconds()),
                "worst_seconds": float(raw["worst_seconds"]), "rounds": int(raw["rounds"])}
    except (KeyError, TypeError, ValueError):
        return None


def of(db: Session, source_id: UUID, kind: str) -> Dict[str, Any]:
    saved = db.query(ConnectorState.state).filter(ConnectorState.source_id == source_id).scalar()
    source = saved.get("source") if isinstance(saved, dict) else None
    rights = (source.get("rights") if isinstance(source, dict) else None) or {}
    now = datetime.now(timezone.utc)
    parts: List[Dict[str, Any]] = []
    for key, label in PARTS.items():
        found = _part(rights.get(key), now)
        if found:
            parts.append({"part": key, "label": label, **found})
    texts = source.get("texts") if isinstance(source, dict) else None
    return {"texts": {str(k): int(v) for k, v in (texts or {}).items()}, "parts": parts, "folders_waiting": int(rights.get("waiting") or 0), "vendor": VENDORS.get(kind)}
