"""The mask keyed_hash: a hash that nobody can guess from a list of phone numbers or mail addresses without the
key of this installation. cdc-sink-go/mask.go and platform-go/internal/connect/steps give the same values.
The key stays in this function. A step's own SQL (expression) can neither read it nor call the function."""
import hashlib
import hmac
import os

NAME = "dcraft_keyed_hash"
MISSING = "the mask keyed_hash needs PERSON_HASH_KEY with at least 32 characters"


def _key() -> bytes:
    """Derived from the key that keeps erased people out, so that neither hash can be used for the other."""
    key = os.getenv("PERSON_HASH_KEY", "").encode()
    return hmac.new(key, b"dcraft column mask v1", hashlib.sha256).digest() if len(key) >= 32 else b""


def register(conn) -> None:
    """Adds the function to a DuckDB connection. Without a key there is none, and ``expression`` says why."""
    key = _key()
    if key:
        def hashed(value):
            return None if value is None else hmac.new(key, value.encode(), hashlib.sha256).hexdigest()

        conn.create_function(NAME, hashed, ["VARCHAR"], "VARCHAR", null_handling="special")


def expression(column: str) -> str:
    if not _key():
        raise ValueError(MISSING)
    return f"{NAME}({column}::VARCHAR)"
