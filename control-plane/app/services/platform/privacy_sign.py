"""Signs certificates and copies of the ledger's hash with a key of this installation (Ed25519).

What is signed is the canonical JSON text (``evidence.canonical``) of the document without its
``signature``. The private key is encrypted with ENCRYPTION_KEY; retired keys keep their public half,
so old signatures can still be checked.
"""
from __future__ import annotations

import base64
import hashlib
from typing import Any, Dict, List

from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey, Ed25519PublicKey
from cryptography.hazmat.primitives.serialization import Encoding, NoEncryption, PrivateFormat, PublicFormat
from fastapi.encoders import jsonable_encoder
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.orm import Session

from app.services.platform.evidence import canonical
from app.services.platform.privacy_models import InstallationKey
from app.utils.crypto import decrypt_secret, encrypt_secret

PURPOSE = "certificate"


def _current(db: Session) -> InstallationKey:
    found = lambda: (db.query(InstallationKey).filter(InstallationKey.purpose == PURPOSE,  # noqa: E731
                                                      InstallationKey.retired_at.is_(None)).first())
    row = found()
    if row is None:
        made = Ed25519PrivateKey.generate()
        public = made.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)
        private = made.private_bytes(Encoding.Raw, PrivateFormat.Raw, NoEncryption())
        # Two processes may do this at once: only one row wins, and both use it.
        db.execute(insert(InstallationKey).values(
            installation_key_id=hashlib.sha256(public).hexdigest()[:16], purpose=PURPOSE, public_key=base64.b64encode(public).decode(),
            private_encrypted=encrypt_secret(base64.b64encode(private).decode())).on_conflict_do_nothing())
        db.flush()
        row = found()
    return row


def signed(db: Session, document: Dict[str, Any]) -> Dict[str, Any]:
    """The document as plain JSON values, with its ``signature``. Joins the caller's transaction."""
    plain = jsonable_encoder({k: v for k, v in document.items() if k != "signature"})
    row = _current(db)
    key = Ed25519PrivateKey.from_private_bytes(base64.b64decode(decrypt_secret(row.private_encrypted)))
    made = base64.b64encode(key.sign(canonical(plain).encode("utf-8"))).decode()
    return {**plain, "signature": {"algorithm": "Ed25519", "key_id": row.installation_key_id, "value": made}}


def check(db: Session, document: Dict[str, Any]) -> Dict[str, Any]:
    """Whether this installation signed exactly this document."""
    signature = document.get("signature")
    if not isinstance(signature, dict) or signature.get("algorithm") != "Ed25519":
        return {"valid": False, "reason": "The document has no signature that can be checked here"}
    row = db.get(InstallationKey, str(signature.get("key_id"))[:32])
    if row is None:
        return {"valid": False, "reason": "It was signed with a key that this installation does not know"}
    try:
        text = canonical({k: v for k, v in document.items() if k != "signature"})
        Ed25519PublicKey.from_public_bytes(base64.b64decode(row.public_key)).verify(
            base64.b64decode(str(signature.get("value")), validate=True), text.encode("utf-8"))
    except (InvalidSignature, ValueError):
        return {"valid": False, "reason": "The document was changed after it was signed"}
    return {"valid": True, "key_id": row.installation_key_id, "reason": None}


def public_keys(db: Session) -> List[Dict[str, Any]]:
    return [{"key_id": r.installation_key_id, "algorithm": "Ed25519", "public_key": r.public_key, "since": r.created_at,
             "retired_at": r.retired_at} for r in db.query(InstallationKey).filter(InstallationKey.purpose == PURPOSE)
            .order_by(InstallationKey.created_at)]
