"""What each kind of channel is sent for an alert. Only the named fields of a note are used, never the
context of an alert, which can hold details that must stay here."""
from __future__ import annotations

from email.message import EmailMessage
from typing import Any, Dict, List, Optional, Tuple

# PagerDuty knows exactly these four.
PAGERDUTY_SEVERITIES = ("critical", "error", "warning", "info")
PAGERDUTY_ACTIONS = {"raised": "trigger", "escalated": "trigger", "confirmed": "acknowledge", "resolved": "resolve"}
MOST_EFFECTS = 10


def summary(note: Dict[str, Any]) -> List[Tuple[str, str]]:
    rows = [("Severity", note.get("severity")), ("Connection", note.get("connection_name")),
            ("Rule", note.get("rule_name")), ("Raised", note.get("triggered_at"))]
    return [(label, str(value)) for label, value in rows if value]


def _effects(note: Dict[str, Any]) -> List[str]:
    """The alerts that the same cause explains, as lines."""
    titles = note.get("effects") or []
    if not titles:
        return []
    more = (note.get("effects_total") or len(titles)) - len(titles)
    return ["Also caused by this:"] + [f"- {t}" for t in titles] + ([f"- and {more} more"] if more > 0 else [])


def _lines(note: Dict[str, Any]) -> List[str]:
    return ([note["escalation"]] if note.get("escalation") else []) + [note["message"][:2500]] + _effects(note)


def slack_text(value: str) -> str:
    return value.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def slack_body(note: Dict[str, Any]) -> Dict[str, Any]:
    lines = [f"*{slack_text(note['title'])}*"] + [slack_text(line) for line in _lines(note)]
    lines += [f"{label}: {slack_text(value)}" for label, value in summary(note)]
    if note.get("url"):
        lines.append(f"<{note['url']}|Open in the console>")
    return {"text": "\n".join(lines)}


def teams_body(note: Dict[str, Any]) -> Dict[str, Any]:
    """A card for a Teams workflow. Text runs are shown as they are: a table name cannot become a link."""
    def text(value: str, **how: Any) -> Dict[str, Any]:
        return {"type": "RichTextBlock", "inlines": [{"type": "TextRun", "text": value, **how}]}

    colour = {"critical": "attention", "error": "attention", "warning": "warning"}.get(note.get("severity", ""), "default")
    body = [text(note["title"], size="medium", weight="bolder", color=colour)]
    body += [text(line) for line in _lines(note)]
    body += [text(f"{label}: {value}", isSubtle=True, size="small") for label, value in summary(note)]
    card = {"$schema": "http://adaptivecards.io/schemas/adaptive-card.json", "type": "AdaptiveCard", "version": "1.4",
            "msteams": {"width": "Full"}, "body": body}
    if note.get("url"):
        card["actions"] = [{"type": "Action.OpenUrl", "title": "Open in the console", "url": note["url"]}]
    return {"type": "message", "attachments": [
        {"contentType": "application/vnd.microsoft.card.adaptive", "contentUrl": None, "content": card}]}


def pagerduty_event(note: Dict[str, Any], routing_key: str, action: Optional[str] = None) -> Dict[str, Any]:
    """An event of the Events API v2. All events of one alert share a key, so they are one incident there."""
    action = action or PAGERDUTY_ACTIONS.get(note.get("purpose") or "raised", "trigger")
    event: Dict[str, Any] = {"routing_key": routing_key, "event_action": action,
                             "dedup_key": f"dcraft-{note['alert_id']}"[:255]}
    if action != "trigger":
        return event
    severity = note.get("severity")
    event["payload"] = {
        "summary": " ".join(note["title"].split())[:1024], "source": note.get("connection_name") or "Fusion",
        "severity": severity if severity in PAGERDUTY_SEVERITIES else "error", "timestamp": note["triggered_at"],
        "class": note.get("alert_type") or note.get("event"),
        "custom_details": {"message": "\n".join(_lines(note)), **{k.lower(): v for k, v in summary(note)}}}
    if note.get("url"):
        event["client"], event["client_url"] = "Fusion", note["url"]
    return event


def email_message(note: Dict[str, Any], recipients: List[str], sender: str) -> EmailMessage:
    message = EmailMessage()
    message["Subject"] = " ".join(f"[{note.get('severity', 'info')}] {note['title']}".split())[:200]
    message["From"] = sender
    message["To"] = ", ".join(recipients)
    lines = _lines(note) + [""] + [f"{label}: {value}" for label, value in summary(note)]
    if note.get("url"):
        lines += ["", note["url"]]
    message.set_content("\n".join(lines))
    return message
