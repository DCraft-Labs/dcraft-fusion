"""Channel settings at rest, and sending a message through a channel."""
from __future__ import annotations

import smtplib
import ssl
import time
from dataclasses import dataclass
from typing import Any, Dict, Optional

import httpx
from cryptography.fernet import InvalidToken

from app.config import settings
from app.services.alerts import formats
from app.utils import public_http
from app.utils.crypto import decrypt_secret, encrypt_secret

CHANNEL_TYPES = ("email", "slack", "teams", "pagerduty", "webhook")
# Where PagerDuty takes events. An account lives in one of the two regions.
PAGERDUTY = {"us": "https://events.pagerduty.com/v2/enqueue", "eu": "https://events.eu.pagerduty.com/v2/enqueue"}
WEBHOOK_METHODS = ("POST", "PUT", "PATCH")
TIMEOUT_S = 10.0
RETRY_STATUS = {408, 425, 429}


@dataclass
class Result:
    ok: bool
    error: Optional[str] = None
    code: Optional[str] = None
    retry: bool = False
    took_ms: int = 0


def email_ready() -> bool:
    return bool(settings.SMTP_HOST and settings.SMTP_FROM)


# ---------------------------------------------------------------- settings


def store(channel_type: str, config: Dict[str, Any]) -> Dict[str, Any]:
    """What is saved. The address of a webhook works like a password, so it is encrypted."""
    if channel_type == "email":
        return {"recipients": [str(r) for r in config["recipients"]]}
    if channel_type == "pagerduty":
        return {"key_encrypted": encrypt_secret(config["integration_key"]), "region": config["region"]}
    url = str(config["webhook_url"] if channel_type in ("slack", "teams") else config["url"]).strip()
    saved = {"address_encrypted": encrypt_secret(url)}
    if channel_type == "webhook":
        saved["method"] = config.get("method", "POST")
    return saved


def address(config: Dict[str, Any]) -> str:
    """The full address. Channels made by earlier versions hold it in plain text."""
    if config.get("address_encrypted"):
        return decrypt_secret(config["address_encrypted"])
    return str(config.get("webhook_url") or config.get("url") or "")


def _pagerduty_url(config: Dict[str, Any]) -> str:
    return PAGERDUTY.get(config.get("region") or "us", PAGERDUTY["us"])


def public_config(channel_type: str, config: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    """What users may see: where messages go, without the secret part of the address."""
    config = config or {}
    if channel_type == "email":
        return {"recipients": config.get("recipients") or []}
    if channel_type == "pagerduty":
        return {"host": httpx.URL(_pagerduty_url(config)).host, "region": config.get("region") or "us"}
    try:
        host = httpx.URL(address(config)).host
    except (httpx.InvalidURL, InvalidToken):
        host = ""
    shown: Dict[str, Any] = {"host": host or None}
    if channel_type == "webhook":
        shown["method"] = config.get("method", "POST")
    return shown


# ---------------------------------------------------------------- sending


def _send_email(note: Dict[str, Any], config: Dict[str, Any]) -> Result:
    if not email_ready():
        return Result(False, "Email is not set up on this server. An administrator has to set SMTP_HOST and SMTP_FROM.")
    recipients = [str(r) for r in config.get("recipients") or []]
    if not recipients:
        return Result(False, "The channel has no recipients.")
    context = ssl.create_default_context()
    try:
        if settings.SMTP_SECURITY == "ssl":
            server = smtplib.SMTP_SSL(settings.SMTP_HOST, settings.SMTP_PORT, timeout=TIMEOUT_S, context=context)
        else:
            server = smtplib.SMTP(settings.SMTP_HOST, settings.SMTP_PORT, timeout=TIMEOUT_S)
        with server:
            if settings.SMTP_SECURITY == "starttls":
                server.starttls(context=context)
            if settings.SMTP_USERNAME:
                server.login(settings.SMTP_USERNAME, settings.SMTP_PASSWORD)
            refused = server.send_message(formats.email_message(note, recipients, settings.SMTP_FROM))
    except smtplib.SMTPAuthenticationError:
        return Result(False, "The mail server refused the user name or password.", retry=True)
    except smtplib.SMTPRecipientsRefused:
        return Result(False, "The mail server refused every recipient.")
    except smtplib.SMTPResponseException as exc:
        return Result(False, f"The mail server answered {exc.smtp_code}.", str(exc.smtp_code), retry=exc.smtp_code < 500)
    except (smtplib.SMTPException, OSError) as exc:
        return Result(False, f"The mail server could not be used ({type(exc).__name__}).", retry=True)
    if refused:  # the others have it, so sending again would repeat it for them
        return Result(True, f"The mail server refused {len(refused)} of {len(recipients)} recipients.")
    return Result(True)


def _send_web(url: str, body: Dict[str, Any], method: str) -> Result:
    try:
        status, reply = public_http.send_json(url, body, method, TIMEOUT_S)
    except public_http.BlockedAddress as exc:
        return Result(False, str(exc), retry="could not be found" in str(exc))
    except httpx.TimeoutException:
        return Result(False, f"No answer within {int(TIMEOUT_S)} seconds.", retry=True)
    except httpx.HTTPError as exc:
        return Result(False, f"The address could not be reached ({type(exc).__name__}).", retry=True)
    if 200 <= status < 300:
        if "message delivery failed" in reply.lower():  # Teams answers 200 also when it did not take the message
            return Result(False, f"Teams did not take the message: {' '.join(reply.split())[:200]}", str(status), retry=True)
        return Result(True, code=str(status))
    detail = " ".join(reply.split())[:200]
    return Result(False, f"The address answered {status}{f': {detail}' if detail else ''}", str(status),
                  retry=status >= 500 or status in RETRY_STATUS)


def _send_pagerduty(note: Dict[str, Any], config: Dict[str, Any]) -> Result:
    url, key = _pagerduty_url(config), decrypt_secret(config.get("key_encrypted") or "")
    result = _send_web(url, formats.pagerduty_event(note, key), "POST")
    if result.ok and note.get("event") == "test":  # a test must not leave an incident open
        closed = _send_web(url, formats.pagerduty_event(note, key, "resolve"), "POST")
        if not closed.ok:
            return Result(True, "PagerDuty opened the test incident but did not close it. Close it there.", closed.code)
    if result.error:
        result.error = result.error.replace(key, "***")
    return result


def send(channel_type: str, config: Dict[str, Any], note: Dict[str, Any]) -> Result:
    """Send one message. Never raises; the text of an error can be shown to the user."""
    started = time.monotonic()
    try:
        if channel_type == "email":
            result = _send_email(note, config)
        elif channel_type == "slack":
            result = _send_web(address(config), formats.slack_body(note), "POST")
        elif channel_type == "teams":
            result = _send_web(address(config), formats.teams_body(note), "POST")
        elif channel_type == "pagerduty":
            result = _send_pagerduty(note, config)
        elif channel_type == "webhook":
            method = config.get("method")
            result = _send_web(address(config), note, method if method in WEBHOOK_METHODS else "POST")
        else:
            result = Result(False, f"Channels of type {channel_type} are not supported.")
    except InvalidToken:
        result = Result(False, "The saved address cannot be read any more. Create the channel again.")
    result.took_ms = int((time.monotonic() - started) * 1000)
    return result
