"""Copies the latest number and hash of a customer's ledger to a bucket that the customer chose.

Somebody who can change our database could rewrite the whole ledger so that it checks out again.
They cannot change what is in that bucket, least of all when it keeps objects locked. Each copy is a
new object: ``<prefix>/<chain>/<seq, 12 digits>-<time>.json``.
"""
from __future__ import annotations

import json
import logging
import re
from datetime import timedelta
from typing import Any, Dict, Iterator, List, Optional
from uuid import UUID

import boto3
from botocore.config import Config
from botocore.exceptions import BotoCoreError, ClientError
from cryptography.fernet import InvalidToken
from sqlalchemy import or_
from sqlalchemy.orm import Session

from app.models.platform import Evidence, EvidenceHead
from app.services.platform import evidence, privacy_sign
from app.services.platform.privacy import now, owned
from app.services.platform.privacy_alerts import tell
from app.services.platform.privacy_models import EvidenceAnchor
from app.utils.crypto import decrypt_secret

log = logging.getLogger(__name__)

ALERT, ALERT_CHANGED = "evidence_copy_failed", "evidence_changed"
UNREAD = "The copy was written, but this login may not list and read the bucket, so nobody compares the ledger with the copies"
FORMAT = "evidence-anchor/1"
MOST_COPIES = 1000  # read in one check, the newest. One is enough to notice a change before it; more say where


class Failed(Exception):
    """The text is safe to show."""


class Changed(Failed):
    """The ledger is not the one that was copied before."""


def of(db: Session, bank_id: Optional[UUID]) -> Optional[EvidenceAnchor]:
    return owned(db.query(EvidenceAnchor), EvidenceAnchor, bank_id).first()


def client(a: EvidenceAnchor):
    try:
        secret = decrypt_secret(a.secret_encrypted) if a.secret_encrypted else None
    except InvalidToken:
        raise Failed("The secret key of the bucket cannot be decrypted. Enter it again") from None
    login = {"aws_access_key_id": a.access_key, "aws_secret_access_key": secret} if a.access_key and secret else {}
    return boto3.client("s3", region_name=a.region or "us-east-1", endpoint_url=a.endpoint or None, **login,
                        config=Config(connect_timeout=4, read_timeout=8, retries={"max_attempts": 1},
                                      s3={"addressing_style": "path"} if a.endpoint else {}))


def _why(exc: Exception) -> Failed:
    if isinstance(exc, ClientError):
        return Failed(f"The bucket refused it: {exc.response.get('Error', {}).get('Code', 'unknown error')}")
    return Failed(f"The bucket cannot be reached ({type(exc).__name__})")


def _folder(a: EvidenceAnchor) -> str:
    return "/".join(p for p in (a.prefix.strip("/"), str(evidence.chain_of(a.bank_id))) if p) + "/"


def can_lock(a: EvidenceAnchor) -> bool:
    try:
        found = client(a).get_object_lock_configuration(Bucket=a.bucket)
        return found.get("ObjectLockConfiguration", {}).get("ObjectLockEnabled") == "Enabled"
    except ClientError as exc:
        code = exc.response.get("Error", {}).get("Code")
        if code in ("ObjectLockConfigurationNotFoundError", "NotImplemented", "MethodNotAllowed", "InvalidRequest"):
            return False
        raise _why(exc) from None
    except BotoCoreError as exc:
        raise _why(exc) from None


def _newest(a: EvidenceAnchor) -> Optional[Dict[str, Any]]:
    """The copy with the highest number. The names of the objects sort by it. Raises PermissionError if we may not look."""
    s3 = client(a)
    try:
        last = None
        for page in s3.get_paginator("list_objects_v2").paginate(
                Bucket=a.bucket, Prefix=_folder(a), StartAfter=f"{_folder(a)}{max(a.written_seq, 0):012d}"):
            ours = [o["Key"] for o in page.get("Contents", []) if re.match(r"\d{12}-", o["Key"][len(_folder(a)):])]
            last = max(ours + ([last] if last else []), default=None)
        return last and {"key": last, "copy": _read(s3, a, last)}
    except ClientError as exc:
        if exc.response.get("Error", {}).get("Code") in ("AccessDenied", "Forbidden", "403"):
            raise PermissionError from None
        raise _why(exc) from None
    except BotoCoreError as exc:
        raise _why(exc) from None


def still_true(db: Session, a: EvidenceAnchor) -> None:
    """Compares the ledger with the newest copy, and what was added since then with itself. A ledger that was cut or
    rewritten must not get a new copy: the new one would look right."""
    newest = _newest(a)
    if newest is None:
        if a.written_seq:
            raise Changed(f"The copy of entry {a.written_seq} is missing in the bucket")
        return
    copy, chain = newest["copy"], evidence.chain_of(a.bank_id)
    reason = _wrong(db, chain, newest["key"], copy)
    if reason is None and copy["seq"] < a.written_seq:
        reason = f"The copy of entry {a.written_seq} is missing in the bucket"
    if reason is None and copy.get("separate_owner") and not evidence.separate_owner(db):
        reason = "The ledger had an owner of its own in the database, and the application's login can change it now"
    if reason is None:
        found = evidence.verify(db, a.bank_id, after=(copy["seq"], copy["hash"]))
        reason = None if found["ok"] else f"Entry {found['first_bad_seq']} was changed, or is missing"
    if reason:
        raise Changed(reason)


def write(db: Session, a: EvidenceAnchor) -> int:
    """Copy the latest number, which is also the number of entries, and its hash. Returns it. Joins the caller's transaction."""
    unread = None
    try:
        still_true(db, a)
    except PermissionError:
        unread = UNREAD
    head = db.query(EvidenceHead).filter(EvidenceHead.chain_id == evidence.chain_of(a.bank_id)).populate_existing().first()
    if head is None or head.seq == 0:
        return 0
    at = now()
    body = evidence.canonical(privacy_sign.signed(db, {
        "format": FORMAT, "chain_id": str(head.chain_id), "seq": head.seq, "hash": head.hash, "written_at": at,
        "separate_owner": evidence.separate_owner(db)}))
    locked = {"ObjectLockMode": "COMPLIANCE", "ObjectLockRetainUntilDate": at + timedelta(days=a.lock_days)} if a.lock_days else {}
    try:
        client(a).put_object(Bucket=a.bucket, Key=f"{_folder(a)}{head.seq:012d}-{at:%Y%m%dT%H%M%S%fZ}.json", Body=body.encode(),
                             ContentType="application/json", ChecksumAlgorithm="SHA256", **locked)
    except (ClientError, BotoCoreError) as exc:
        raise _why(exc) from None
    a.written_seq, a.written_at, a.tried_at, a.error = head.seq, at, at, unread
    return head.seq


def _alert(db: Session, a: EvidenceAnchor, changed: bool) -> None:
    if changed:
        tell(db, bank_id=a.bank_id, kind=ALERT_CHANGED, title="The evidence ledger was changed",
             message=f"The ledger does not match its copy in the bucket {a.bucket}. {a.error}. No new copies are written until this is cleared up. "
                     "Keep the bucket and the database as they are.", context={"bucket": a.bucket, "written_seq": a.written_seq})
        return
    tell(db, bank_id=a.bank_id, kind=ALERT, title="The hash of the evidence ledger was not copied",
         message=f"The copy to the bucket {a.bucket} failed: {a.error}. Until it works, a change of the ledger in our "
                 "database could not be noticed from outside.", context={"bucket": a.bucket, "written_seq": a.written_seq})


def write_due(db: Session) -> int:
    """Copies for every customer whose turn it is. Commits after each, so one bad bucket stops nobody else."""
    at, count = now(), 0
    ids = [i for i, every, tried in db.query(EvidenceAnchor.evidence_anchor_id, EvidenceAnchor.every_minutes, EvidenceAnchor.tried_at)
           .filter(EvidenceAnchor.enabled.is_(True)) if tried is None or tried <= at - timedelta(minutes=every)]
    db.commit()
    for anchor_id in ids[:5]:  # the rest at the next call, some seconds later
        a = (db.query(EvidenceAnchor).filter(EvidenceAnchor.evidence_anchor_id == anchor_id, or_(
            EvidenceAnchor.tried_at.is_(None), EvidenceAnchor.tried_at <= at)).populate_existing().with_for_update(skip_locked=True).first())
        if a is not None:
            before, changed = a.error, False
            try:
                count += bool(write(db, a))
                a.tried_at = now()
            except Failed as exc:
                a.tried_at, a.error, changed = now(), str(exc), isinstance(exc, Changed)
            if a.error and before != a.error and (before is None or changed):  # one alert, until it has worked again
                _alert(db, a, changed)
        db.commit()
    return count


def _read(s3: Any, a: EvidenceAnchor, key: str) -> Dict[str, Any]:
    try:
        found = json.loads(s3.get_object(Bucket=a.bucket, Key=key)["Body"].read(20000))
    except ValueError:
        found = None
    return found if isinstance(found, dict) else {}


def _wrong(db: Session, chain: UUID, key: str, copy: Dict[str, Any]) -> Optional[str]:
    """Why a copy does not fit the ledger."""
    seq = copy.get("seq")
    if copy.get("format") != FORMAT or not isinstance(seq, int) or copy.get("chain_id") != str(chain):
        return f"The object {key} is not a copy that this product wrote"
    if not privacy_sign.check(db, copy)["valid"]:
        return f"The signature of the copy of entry {seq} is not valid"
    have = db.query(Evidence.hash).filter(Evidence.chain_id == chain, Evidence.seq == seq).scalar()
    if have is None:
        return f"Entry {seq} was copied to the bucket, but is missing in the ledger"
    return None if have == copy.get("hash") else f"Entry {seq} has another hash in the bucket than in the ledger"


def _copies(a: EvidenceAnchor) -> Iterator[Dict[str, Any]]:
    s3 = client(a)
    try:
        keys = [o["Key"] for page in s3.get_paginator("list_objects_v2").paginate(Bucket=a.bucket, Prefix=_folder(a))
                for o in page.get("Contents", [])]
        for key in sorted(keys)[-MOST_COPIES:]:
            yield {"key": key, "copy": _read(s3, a, key)}
    except (ClientError, BotoCoreError) as exc:
        raise _why(exc) from None


def compare(db: Session, a: EvidenceAnchor) -> Dict[str, Any]:
    """Checks the ledger itself, and then against every copy. Names the first entry that does not match."""
    chain = evidence.chain_of(a.bank_id)
    own = evidence.verify(db, a.bank_id)
    copies: List[Dict[str, Any]] = list(_copies(a))
    out = {"ok": own["ok"], "entries": own["entries"], "copies": len(copies), "first_bad_seq": own["first_bad_seq"], "reason": None}
    if not own["ok"]:
        out["reason"] = "The ledger does not check out by itself"
    newest = 0
    for one in copies:
        seq, reason = one["copy"].get("seq"), _wrong(db, chain, one["key"], one["copy"])
        if reason is None:
            newest = max(newest, seq)
        elif not isinstance(seq, int):
            seq = None
        if reason:
            out.update(ok=False, reason=reason, first_bad_seq=min(filter(None, (out["first_bad_seq"], seq)), default=None))
            break
    if out["ok"] and newest < a.written_seq:
        out.update(ok=False, reason=f"The copy of entry {a.written_seq} is missing in the bucket")
    return out


def export(db: Session, bank_id: Optional[UUID]) -> Iterator[str]:
    """The whole ledger as lines of JSON. ``check_ledger.py`` says how anybody can check it."""
    chain = evidence.chain_of(bank_id)
    head = db.query(EvidenceHead).filter(EvidenceHead.chain_id == chain).first()
    seq, last = (head.seq, head.hash) if head else (0, evidence.GENESIS)
    # "format" comes first: the check knows the file by it.
    yield json.dumps({"format": "evidence-ledger/1", "chain_id": str(chain), "entries": seq, "hash": last},
                     separators=(",", ":")) + "\n"
    for row in (db.query(Evidence).filter(Evidence.chain_id == chain, Evidence.seq <= seq).order_by(Evidence.seq).yield_per(1000)):
        yield evidence.canonical({"seq": row.seq, "at": evidence.stamp(row.at), "actor": row.actor, "kind": row.kind, "subject": row.subject,
                                  "body": row.body, "prev_hash": row.prev_hash, "hash": row.hash}) + "\n"
