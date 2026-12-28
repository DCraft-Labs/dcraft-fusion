"""PagerDuty and Teams over real HTTPS, against a stand-in on this computer that refuses what they would refuse.

It checks what their documents ask for: PagerDuty Events API v2, and an Adaptive Card for a Teams workflow.
No real account is used, so a rule they do not document would not be noticed here.
"""
import ipaddress
import json
import ssl
import threading
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

import httpx
import pytest

from app.config import settings
from app.services.alerts import channels, formats

KEY = "0123456789abcdef" * 2


def _certificate(folder):
    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import ec
    key, name, now = ec.generate_private_key(ec.SECP256R1()), x509.Name([x509.NameAttribute(x509.NameOID.COMMON_NAME, "localhost")]), datetime.now(timezone.utc)
    cert = (x509.CertificateBuilder().subject_name(name).issuer_name(name).public_key(key.public_key()).serial_number(1)
            .not_valid_before(now - timedelta(days=1)).not_valid_after(now + timedelta(days=1))
            .add_extension(x509.SubjectAlternativeName([x509.DNSName("localhost"), x509.IPAddress(ipaddress.ip_address("127.0.0.1"))]), False)
            .add_extension(x509.BasicConstraints(ca=True, path_length=None), True).sign(key, hashes.SHA256()))
    path = folder / "both.pem"
    path.write_bytes(cert.public_bytes(serialization.Encoding.PEM) + key.private_bytes(
        serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
    return str(path)


def pagerduty_refuses(body):
    if body.get("routing_key") != KEY:
        return "Invalid routing key"
    if body.get("event_action") not in ("trigger", "acknowledge", "resolve"):
        return "event_action is invalid"
    if not 0 < len(body.get("dedup_key") or "") <= 255:
        return "dedup_key is invalid"
    if body["event_action"] != "trigger":
        return None
    payload = body.get("payload") or {}
    if not 0 < len(payload.get("summary") or "") <= 1024:
        return "'payload.summary' is missing or too long"
    if not payload.get("source"):
        return "'payload.source' is missing or blank"
    if payload.get("severity") not in ("critical", "error", "warning", "info"):
        return "'payload.severity' is invalid"
    datetime.fromisoformat(payload["timestamp"].replace("Z", "+00:00"))
    return None if len(json.dumps(body)) < 512 * 1024 else "Event is too large"


def teams_refuses(body, size):
    cards = body.get("attachments") or []
    if body.get("type") != "message" or len(cards) != 1 or size > 28 * 1024:
        return "bad message"
    card = cards[0]
    content = card.get("content") or {}
    if card.get("contentType") != "application/vnd.microsoft.card.adaptive" or content.get("type") != "AdaptiveCard" or not content.get("body"):
        return "bad card"
    if [int(n) for n in content.get("version", "9.9").split(".")] > [1, 5]:
        return "Teams shows cards up to version 1.5"
    kinds = {"TextBlock", "RichTextBlock", "FactSet", "Container", "ColumnSet"}
    return None if all(b.get("type") in kinds for b in content["body"]) else "unknown block"


@pytest.fixture
def receiver(tmp_path, monkeypatch):
    """``receiver.got`` holds what was accepted: ``(path, body)``. ``receiver.answer`` overrides the reply."""
    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            body, server = json.loads(raw), self.server
            why = (pagerduty_refuses(body) if self.path == "/v2/enqueue" else teams_refuses(body, len(raw)))
            status, reply = server.answer or ((400, json.dumps({"status": "invalid event", "errors": [why]})) if why else (202, ""))
            if not why:
                server.got.append((self.path, body))
            self.send_response(status)
            self.end_headers()
            self.wfile.write(reply.encode())

        def log_message(self, *args):
            pass

    server = HTTPServer(("127.0.0.1", 0), Handler)
    server.got, server.answer = [], None
    pem = _certificate(tmp_path)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(pem)
    server.socket = context.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    server.url = f"https://127.0.0.1:{server.server_port}"
    monkeypatch.setattr("certifi.where", lambda: pem)
    old = getattr(httpx._config, "SSLConfig", None)
    if old is not None:  # this version of httpx reads the path of the certificates when it is imported
        monkeypatch.setattr(old, "DEFAULT_CA_BUNDLE_PATH", Path(pem))
    monkeypatch.setattr(settings, "ALERT_ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
    monkeypatch.setitem(channels.PAGERDUTY, "us", server.url + "/v2/enqueue")
    yield server
    server.shutdown()
    server.server_close()


def note(**more):
    return {"event": "alert", "alert_id": "a-1", "alert_type": "capture_stopped", "severity": "critical", "status": "active",
            "title": "Copying stopped", "message": "Line one\n*bold* [link](https://example.com) <b>x</b>", "connection_name": "Orders",
            "triggered_at": "2026-12-25T10:00:00+00:00", "url": None, **more}


def pagerduty(key=KEY):
    return channels.store("pagerduty", {"integration_key": key, "region": "us"})


def test_pagerduty_opens_confirms_and_closes_one_incident(receiver):
    for purpose in ("raised", "confirmed", "resolved"):
        assert channels.send("pagerduty", pagerduty(), note(purpose=purpose)).ok
    assert [b["event_action"] for _, b in receiver.got] == ["trigger", "acknowledge", "resolve"]
    assert len({b["dedup_key"] for _, b in receiver.got}) == 1


def test_a_test_message_leaves_no_incident_open(receiver):
    assert channels.send("pagerduty", pagerduty(), note(event="test", alert_id="test-1")).ok
    assert [b["event_action"] for _, b in receiver.got] == ["trigger", "resolve"]


def test_a_wrong_key_is_refused_and_not_shown(receiver):
    wrong = "f" * 32
    receiver.answer = (400, f"Invalid routing key {wrong}")
    result = channels.send("pagerduty", pagerduty(wrong), note())
    assert not result.ok and not result.retry and "Invalid routing key ***" in result.error and wrong not in result.error


@pytest.mark.parametrize("status, retry", [(429, True), (500, True), (400, False)])
def test_what_can_pass_is_tried_again(receiver, status, retry):
    receiver.answer = (status, "no")
    assert channels.send("pagerduty", pagerduty(), note()).retry is retry


def test_teams_gets_a_card_it_can_show(receiver):
    config = channels.store("teams", {"webhook_url": receiver.url + "/workflows/1?sig=s"})
    long = note(message="x" * 60_000, title="t" * 500, effects=[f"effect {n}" for n in range(formats.MOST_EFFECTS)], effects_total=48)
    for body in (note(), long, note(event="test"), note(purpose="escalated", escalation="Nobody has confirmed this alert for 20 minutes.")):
        result = channels.send("teams", config, body)
        assert result.ok, result.error
    assert "Nobody has confirmed" in json.dumps(receiver.got[-1][1])


def test_teams_says_yes_and_means_no(receiver):
    receiver.answer = (200, "Webhook message delivery failed with error: Microsoft Teams endpoint returned HTTP error 429")
    result = channels.send("teams", channels.store("teams", {"webhook_url": receiver.url + "/w"}), note())
    assert not result.ok and result.retry
