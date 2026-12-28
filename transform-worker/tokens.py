"""The mask token: each value is replaced by a token made with a key of the customer. The same value gives the same token,
so joins, counts and comparisons for equality work; sums, ranges and search inside a text do not.
The same tokens as ``Fixed`` in cdc-sink-go/keys/fixed.go. The key stays in this function, and no expression may call it."""
import base64
import hashlib
import hmac
import time
from typing import Any, Callable, Iterable, Optional

NAME = "dcraft_token"


def maker(key: bytes) -> Callable[[str], str]:
    from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

    if len(key) != 32:
        raise RuntimeError("the key of the tokens has the wrong length")
    name, secret = (hmac.new(key, b"dcraft token 1 " + use, hashlib.sha256).digest() for use in (b"name", b"encrypt"))

    def token(text: str) -> str:
        plain = text.encode()
        nonce = hmac.new(name, plain, hashlib.sha256).digest()[:16]
        run = Cipher(algorithms.AES(secret), modes.CTR(nonce)).encryptor()
        return "tk1." + base64.urlsafe_b64encode(nonce + run.update(plain) + run.finalize()).decode().rstrip("=")
    return token


def example(text: str) -> str:
    """For a preview: the form of a token, but not one of the customer."""
    return maker(bytes(32))(text)


class Key:
    """Asks the control plane, and again after the time that the answer names."""

    def __init__(self, ask: Callable[[], dict]):
        self._ask, self._make, self._until = ask, None, 0.0

    def __call__(self, text: str) -> str:
        return self._make(text)

    def ready(self) -> "Key":
        now = time.monotonic()
        if self._make is None or now >= self._until:
            self._make = None
            try:
                answer = self._ask()
                self._make, self._until = maker(base64.b64decode(answer["key"])), now + float(answer["valid_for_seconds"])
            except Exception as exc:
                raise RuntimeError(f"nothing is written, because the key for the tokens is missing ({type(exc).__name__})") from None
        return self


def needed(steps: Iterable[dict]) -> bool:
    return any(s.get("type") == "mask" and s.get("strategy") == "token" for s in steps)


def register(conn: Any, make: Optional[Callable[[str], str]]) -> None:
    if make is None:
        raise RuntimeError("a column is stored as tokens, but nobody gives the key")
    conn.create_function(NAME, lambda value: None if value is None else make(value), ["VARCHAR"], "VARCHAR", null_handling="special")


def expression(conn: Any, column: str) -> str:
    if not conn.execute("SELECT 1 FROM duckdb_functions() WHERE function_name = ? LIMIT 1", [NAME]).fetchall():
        raise ValueError("the mask token needs event format 2: set CDC_EVENT_FORMAT=2 on the workers")
    return f"{NAME}({column}::VARCHAR)"
