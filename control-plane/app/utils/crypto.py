"""
Fernet symmetric encryption for database credentials stored at rest.

The ENCRYPTION_KEY setting is an arbitrary string; we derive a valid 32-byte
Fernet key from it via SHA-256 so operators aren't forced to pre-base64-encode
a 32-byte value.

Backward compatibility:
  - Ciphertext that starts with "encrypted_" (the old stub format) is still
    accepted by decrypt_secret() and the raw value is returned.

A customer can hold their own key (``app/services/keys``). Their secrets begin with "ck1." and are opened with a
data key that only the customer's key service can unwrap. New values are encrypted with ENCRYPTION_KEY here and
sealed with the customer's key when their row is saved (``app/services/keys/rewrap.py``).
"""

import base64
import hashlib

from cryptography.fernet import Fernet, InvalidToken

from app.config import settings


def _get_fernet() -> Fernet:
    """Derive a stable Fernet key from the configured ENCRYPTION_KEY."""
    key_bytes = hashlib.sha256(settings.ENCRYPTION_KEY.encode()).digest()
    return Fernet(base64.urlsafe_b64encode(key_bytes))


def encrypt_secret(plaintext: str) -> str:
    """Return Fernet-encrypted ciphertext (URL-safe base64 string)."""
    return _get_fernet().encrypt(plaintext.encode()).decode()


def decrypt_secret(ciphertext: str) -> str:
    """
    Decrypt a Fernet ciphertext.

    Raises:
        cryptography.fernet.InvalidToken: if the ciphertext is corrupt or was
            encrypted with a different key.
        app.services.keys.KeyUnavailable: if the customer's own key cannot be
            used now. Its text is safe to show.
    """
    if ciphertext.startswith("ck1."):
        from app.services.keys.store import open_secret
        return open_secret(ciphertext)
    # Backward-compat: legacy stub values stored as "encrypted_<plaintext>"
    if ciphertext.startswith("encrypted_"):
        return ciphertext[len("encrypted_"):]
    return platform_decrypt(ciphertext)


def platform_decrypt(ciphertext: str) -> str:
    """Only for what ENCRYPTION_KEY itself protects."""
    return _get_fernet().decrypt(ciphertext.encode()).decode()
