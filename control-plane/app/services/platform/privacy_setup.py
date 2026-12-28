"""How a place outside is reached: what is stored, what is refused, and what the worker gets."""
from __future__ import annotations

import hashlib
import json
import secrets
from typing import Any, Dict, List, Optional
from uuid import UUID

from cryptography.fernet import InvalidToken
from fastapi import HTTPException, status
from sqlalchemy.orm import Session

from app.models.platform import ErasureRequest, PlatformJob
from app.models.source_destination import Source
from app.services.platform import connect_settings, jobs, privacy, privacy_apps, privacy_outside
from app.services.platform.privacy_models import PrivacyConfirmation, PrivacyPlace, RequestFacts
from app.services.platform.privacy_proof import ENGINES, source_kind
from app.services.platform.privacy_webhook import login
from app.utils import public_http
from app.utils.crypto import decrypt_secret, encrypt_secret

DATABASES = {**ENGINES, "sqlserver": "sqlserver", "oracle": "oracle"}
KIND_OF = {"database": "source", "task": "source", "kafka": "topic", "redis": "cache", "feast": "feature_store", "webhook": None}
SSH = {"host": "ssh_host", "port": "ssh_port", "username": "ssh_username", "password": "ssh_password", "private_key": "ssh_private_key",
       "passphrase": "ssh_passphrase", "host_key": "ssh_host_key"}
REDIS = ("host", "port", "database", "username", "password", "tls", "ca_certificate", "cluster", "project")
SECRET = ("password", "secret")


class Refused(Exception):
    """The text is safe to show."""


def _source(db: Session, bank_id: Optional[UUID], source_id: Any) -> Source:
    source = db.get(Source, UUID(str(source_id)))
    if source is None or source.is_deleted or source.bank_id != bank_id:
        raise Refused("This source does not exist")
    return source


def _address(source: Source) -> str:
    """Changes when the login of a place would go to another server, or when the server is checked in another way."""
    settings = connect_settings.of(source.config) or {}
    facts = [source.host, source.port, source.database_name, source.ssl_enabled, source.ssl_config or {}, (source.ssh_config or {}).get("tunnel_host"),
             {k: v for k, v in settings.items() if not (isinstance(v, str) and v.startswith(connect_settings.SEALED))},
             {k: (source.config or {}).get(k) for k in ("extra_hosts", "extra_uri_params", "replica_set")}]
    return hashlib.sha256(json.dumps(facts, sort_keys=True, default=str).encode()).hexdigest()


def _own_user(source: Source) -> str:
    return str((connect_settings.of(source.config) or {}).get("username") or source.username or "")


def save(db: Session, place: PrivacyPlace, way: str, given: Dict[str, Any]) -> Optional[str]:
    """Stores the setup. Returns the secret of a webhook once, when it is new. Joins the caller's transaction."""
    before, old = place.setup or {}, login(place) if place.way == way else {}
    items: List[Dict[str, Any]] = [{k: v for k, v in i.items() if v not in (None, "", False)} for i in given.get("items") or []]
    setup: Dict[str, Any] = {"items": items, "deadline_days": given.get("deadline_days")}
    secret: Dict[str, Any] = {}
    shown = None
    if way == "ask":
        setup = {}
    elif way in ("database", "task", "kafka"):
        if way == "task" and not given.get("source_id"):
            pass  # nothing to look at afterwards
        else:
            if not given.get("source_id"):
                raise Refused("Choose the source")
            source = _source(db, place.bank_id, given["source_id"])
            kind = source_kind(source)
            if way == "kafka" and kind != "kafka":
                raise Refused("Choose a source of the type Kafka")
            if way != "kafka" and kind not in DATABASES:
                raise Refused("Rows can be deleted and checked in PostgreSQL, MySQL, MariaDB, MongoDB, SQL Server and Oracle. For this source choose a signed "
                              "task without a source, or a webhook")
            if not items:
                raise Refused("Name at least one topic" if way == "kafka" else "Name at least one table")
            setup.update(source_id=str(source.source_id), address=_address(source), username=given.get("username"))
            password = given.get("password") or (old.get("password") if before.get("address") == setup["address"] and before.get("username") == setup["username"] else None)
            if way == "database":
                if not setup["username"] or not password:
                    raise Refused("Enter the user name and password of an account with the right to delete")
                if setup["username"].lower() == _own_user(source).lower():
                    raise Refused("Use an account of its own for deleting. The one that reads this source must not be able to delete")
            if password:
                secret["password"] = password
            if way == "kafka" and bool(setup["username"]) != bool(password):
                raise Refused("Enter both the user name and the password, or neither to use the login of the source")
        for i in items:
            if way != "kafka" and "." in i["name"] and not i.get("schema") and "mongo" not in kind:
                raise Refused(f"{i['name']}: write the schema in its own field")
    elif way in ("redis", "feast"):
        unknown = set(given.get("settings") or {}) - set(REDIS)
        if unknown:
            raise Refused(f"unknown settings: {', '.join(sorted(unknown))}")
        settings = {k: v for k, v in (given.get("settings") or {}).items() if v not in (None, "")}
        if not settings.get("host"):
            raise Refused("The host is missing")
        if way == "feast" and not settings.get("project"):
            raise Refused("The name of the Feast project is missing")
        if not items:
            raise Refused("Name at least one entity (join key)" if way == "feast" else "Name at least one key, hash or set")
        password = settings.pop("password", None)
        same = {k: v for k, v in (before.get("settings") or {}).items() if k != "project"} == {k: v for k, v in settings.items() if k != "project"}
        if password or (same and old.get("password")):
            secret["password"] = password or old["password"]
        setup["settings"] = settings
    elif way == "webhook":
        try:
            public_http.parse(given.get("url") or "")
        except public_http.BlockedAddress as exc:
            raise Refused(str(exc))
        setup["url"] = given["url"].strip()
        secret["secret"] = old.get("secret") if before.get("url") == setup["url"] and not given.get("new_secret") else None
        if not secret["secret"]:
            secret["secret"] = shown = f"wh_{secrets.token_urlsafe(32)}"
    elif way in privacy_apps.APPS:
        more, secret = privacy_apps.save(db, place, way, given, before if place.way == way else {}, old)
        setup.update(more)
    if len(items) > 200:
        raise Refused("At most 200 entries in one place")
    place.way, place.setup = way, {k: v for k, v in setup.items() if v is not None}
    place.login_encrypted = encrypt_secret(json.dumps(secret)) if secret else None
    place.state = place.reason = place.checked_at = None
    if KIND_OF.get(way):
        place.kind = KIND_OF[way]
    if way in ("database", "kafka", "redis", "feast", *privacy_apps.APPS):
        check(db, place)
    return shown


def check(db: Session, place: PrivacyPlace) -> None:
    db.flush()
    key = f"{privacy_outside.CHECK}:{place.privacy_place_id}"
    db.query(PlatformJob).filter(PlatformJob.dedupe_key == key, PlatformJob.status == "queued").update(
        {"status": "failed", "error": "The place was changed", "finished_at": privacy.now()}, synchronize_session=False)
    job = jobs.enqueue(db, module="privacy", kind=privacy_outside.CHECK, bank_id=place.bank_id, exclusive=False, max_attempts=2,
                       payload={"privacy_place_id": str(place.privacy_place_id)})
    place.state, place.reason, place.setup = "checking", None, {**{k: v for k, v in place.setup.items() if k != "notes"}, "job_id": str(job.job_id)}


def out(place: PrivacyPlace) -> Dict[str, Any]:
    """Without anything secret."""
    setup = {k: v for k, v in (place.setup or {}).items() if k not in ("job_id", "address")}
    return {"way": place.way, "setup": setup, "has_login": bool(place.login_encrypted), "state": place.state, "reason": place.reason, "checked_at": place.checked_at}


# ── For the worker ──────────────────────────────────────────────────────────
def _gone(text: str) -> HTTPException:
    return HTTPException(status.HTTP_410_GONE, detail=text)


def _task(db: Session, job: PlatformJob) -> PrivacyConfirmation:
    row = db.get(PrivacyConfirmation, UUID(job.payload["privacy_confirmation_id"]))
    if row is None or row.bank_id != job.bank_id or row.confirmed_at is not None or row.state not in ("looking", "erasing", "checking") or row.facts.get("job_id") != str(job.job_id):
        raise _gone("This task is no longer open")
    return row


def person_for(db: Session, job: PlatformJob) -> Dict[str, Any]:
    row = _task(db, job)
    req, facts = db.get(ErasureRequest, row.erasure_request_id), db.get(RequestFacts, row.erasure_request_id)
    if job.kind == privacy_outside.ERASE and privacy_outside.held(db, req):
        raise HTTPException(status.HTTP_423_LOCKED, detail="A legal hold now forbids this erasure")
    if facts is None or not facts.person_for_places:
        raise _gone("The person's value was wiped")
    try:
        person = decrypt_secret(facts.person_for_places)
    except InvalidToken:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="ENCRYPTION_KEY changed since this request was made")
    return {"people": [{"erasure_request_id": str(req.erasure_request_id), "person": person, "person_hash": req.person_hash}], "person_key": "person",
            "key_check": privacy.person_hash("key check"), "may_remove_refs": False, "column_may_be_missing": False}


def place_for(db: Session, job: PlatformJob) -> Dict[str, Any]:
    row = None if job.kind == privacy_outside.CHECK else _task(db, job)
    place = db.get(PrivacyPlace, row.privacy_place_id if row else UUID(job.payload["privacy_place_id"]))
    if place is None or place.bank_id != job.bank_id:
        raise _gone("The place does not exist any more")
    if row is None and place.setup.get("job_id") != str(job.job_id):
        raise _gone("The place was changed")
    if row is not None and place.way != row.way:
        raise _gone("The place is set up in another way now. Look again to start this task anew")
    if job.kind == privacy_outside.ERASE and row.way in ("database", *privacy_apps.APPS) and not (row.approved_by and row.facts.get("approved")):
        raise _gone("Nobody has approved these rows")
    try:
        own = login(place)
        found = {"way": "database" if place.way == "task" else place.way, "items": place.setup.get("items", []), "read_only": place.way == "task",
                 "approved": row.facts.get("approved") if row else None, "settings": {**place.setup.get("settings", {}), **{k: v for k, v in own.items() if k in SECRET}}}
        if place.setup.get("source_id"):
            found.update(_reach(db, place, own))
        if row is not None and row.way in privacy_apps.APPS:
            found.update(kept=row.facts.get("kept"), approved_ids=row.facts.get("approved_ids"))
        return found
    except InvalidToken:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The login of this place cannot be decrypted")
    except Refused as exc:
        raise _gone(str(exc))


def _reach(db: Session, place: PrivacyPlace, own: Dict[str, Any]) -> Dict[str, Any]:
    source = _source(db, place.bank_id, place.setup["source_id"])
    if own.get("password") and _address(source) != place.setup.get("address"):
        raise Refused("The address of the source, or how it is checked, has changed. Enter the login of this place again")
    account = {"username": place.setup["username"], "password": own["password"]} if own.get("password") else {}
    kind = source_kind(source)
    if connect_settings.of(source.config) is not None:
        settings = connect_settings.unseal(connect_settings.of(source.config))
        if account and kind == "kafka":
            settings["sign_in"] = "user name and password"
        return {"kind": DATABASES.get(kind, kind), "settings": {**settings, **account}}
    ssh, settings = source.ssh_config or {}, {}
    if ssh.get("tunnel_host"):
        settings = {"ssh": True, "ssh_auth": "Private key" if ssh.get("tunnel_auth_method") == "key" else "Password",
                    **{to: ssh[f"tunnel_{name}"] for name, to in SSH.items() if ssh.get(f"tunnel_{name}")}}
    return {"kind": DATABASES[kind], "settings": settings, "login": {
        "engine": DATABASES[kind], "host": source.host, "port": source.port, "database": source.database_name, "username": source.username,
        "password": decrypt_secret(source.password_encrypted) if source.password_encrypted else "", "ssl_enabled": source.ssl_enabled, "ssl_config": source.ssl_config or {},
        "ssh_tunnel": bool(ssh.get("tunnel_host")), "config": source.config or {}, **account}}


