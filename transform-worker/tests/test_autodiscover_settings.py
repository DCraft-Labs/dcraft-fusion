"""The dev stack's committer reads destinations from the database, where the control plane encrypts the secrets."""
import base64
import hashlib
import json

import pytest
from cryptography.fernet import Fernet

import committer_autodiscover


def test_the_keys_of_the_storage_are_opened(monkeypatch):
    stored = "secret:" + Fernet(base64.urlsafe_b64encode(hashlib.sha256(b"k").digest())).encrypt(json.dumps("canary").encode()).decode()
    monkeypatch.delenv("ENCRYPTION_KEY", raising=False)
    with pytest.raises(RuntimeError, match="ENCRYPTION_KEY"):
        committer_autodiscover._opened({"aws_secret_access_key": stored})
    monkeypatch.setenv("ENCRYPTION_KEY", "k")
    assert committer_autodiscover._opened({"aws_secret_access_key": stored, "warehouse": "s3://w"}) == {"aws_secret_access_key": "canary", "warehouse": "s3://w"}
