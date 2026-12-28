"""How sealed values look. The same as ``platform-go/internal/keys``: its testdata/sealed.json is read by both tests."""
from __future__ import annotations

import base64
import binascii
import hashlib
import hmac
import os
from typing import Optional, Tuple

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

PREFIX, TOKEN_PREFIX = "dk1.", "tk1."
NOBODY = "0" * 64  # stands for the person of a row without one
_ID, _NONCE, _ABOUT = 16, 12, b"dcraft person value 1"


def hash_column(name: str) -> str:
    return f"{name}_hash"


def encode(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()


def decode(text: str) -> bytes:
    return base64.b64decode(text + "=" * (-len(text) % 4), altchars=b"-_", validate=True)


def box(key: bytes, about: bytes, plain: bytes) -> bytes:
    nonce = os.urandom(_NONCE)
    return nonce + AESGCM(key).encrypt(nonce, plain, about)


def unbox(key: bytes, about: bytes, raw: bytes) -> bytes:
    """Raises InvalidTag when the key is another one or something was changed."""
    return AESGCM(key).decrypt(raw[:_NONCE], raw[_NONCE:], about)


def _split(value: str) -> Optional[Tuple[bytes, bytes]]:
    if not value.startswith(PREFIX):
        return None
    try:
        raw = decode(value[len(PREFIX):])
    except (binascii.Error, ValueError):
        return None
    return (raw[:_ID], raw[_ID:]) if len(raw) >= _ID + _NONCE + 16 else None


def key_id(value: str) -> Optional[str]:
    """The key that a stored value needs, or None when it is not sealed."""
    found = _split(value)
    return found[0].hex() if found else None


def seal(ident: str, key: bytes, text: str) -> str:
    return PREFIX + encode(bytes.fromhex(ident) + box(key, _ABOUT, text.encode()))


def open_value(key: bytes, value: str) -> str:
    found = _split(value)
    if found is None:
        raise ValueError("this value is not sealed")
    try:
        return unbox(key, _ABOUT, found[1]).decode()
    except InvalidTag:
        raise ValueError("this value was changed after it was sealed, or has another key") from None


def value_hash(key: bytes, person_hash: str) -> str:
    """What the column ``<name>_hash`` holds for a value whose keyed hash is ``person_hash``."""
    return hmac.new(key, person_hash.encode(), hashlib.sha256).hexdigest()


class Fixed:
    """Tokens: the same value gives the same token, and it can be turned back. See keys/fixed.go."""

    def __init__(self, key: bytes) -> None:
        self._name, self._key = (hmac.new(key, b"dcraft token 1 " + use, hashlib.sha256).digest() for use in (b"name", b"encrypt"))

    def _nonce(self, plain: bytes) -> bytes:
        return hmac.new(self._name, plain, hashlib.sha256).digest()[:16]

    def _run(self, nonce: bytes, data: bytes) -> bytes:
        c = Cipher(algorithms.AES(self._key), modes.CTR(nonce)).encryptor()
        return c.update(data) + c.finalize()

    def token(self, text: str) -> str:
        nonce = self._nonce(text.encode())
        return TOKEN_PREFIX + encode(nonce + self._run(nonce, text.encode()))

    def open(self, token: str) -> str:
        try:
            raw = decode(token.removeprefix(TOKEN_PREFIX)) if token.startswith(TOKEN_PREFIX) else b""
        except (binascii.Error, ValueError):
            raw = b""
        plain = self._run(raw[:16], raw[16:]) if len(raw) >= 16 else b""
        if len(raw) < 16 or not hmac.compare_digest(self._nonce(plain), raw[:16]):
            raise ValueError("this is not a token of this customer")
        return plain.decode()
