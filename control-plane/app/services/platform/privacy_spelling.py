"""The ways one person's ID can be written.

A person is kept as a keyed hash of ``normalize(what somebody typed)``. A stored value belongs to them when one of its
spellings gives that hash. The same rules are in ``platform-go/internal/person``, ``cdc-sink-go/spellings.go`` and
``transform-worker/person_spelling.py``. All four are tested with
``platform-go/internal/person/testdata/spellings.json``: change them together.
"""
from __future__ import annotations

import base64
import binascii
import re
import unicodedata
from typing import List, Optional

# The same characters Go's strings.TrimSpace removes. str.strip() removes a few more.
SPACE = "\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
_UUID = re.compile(r"(?:urn:uuid:)?([0-9a-f]{8})-([0-9a-f]{4})-([0-9a-f]{4})-([0-9a-f]{4})-([0-9a-f]{12})|\{([0-9a-f]{8})-([0-9a-f]{4})-([0-9a-f]{4})-([0-9a-f]{4})-([0-9a-f]{12})\}|([0-9a-f]{32})")
_NUMBER = re.compile(r"([+-]?)([0-9]+)(?:\.([0-9]*))?(?:[eE]([+-]?[0-9]{1,6}))?")


def plain(value: str) -> str:
    """Trimmed and lower-case, letter by letter, so that Go gives the same text."""
    return "".join(c.lower()[0] for c in value.strip(SPACE))


def normalize(value: str) -> str:
    """The text a person is hashed by. Outer spaces, letter case and the Unicode form do not count, and a UUID is
    always written with dashes. A text without a rule stays as it is: 7 and 7.0 are two IDs."""
    raw = _uuid(value)
    return _dashed(raw) if raw else unicodedata.normalize("NFC", plain(value))


def of_text(value: str) -> List[str]:
    """The spellings of a value in a column of text, or of no known type. The first one is ``normalize``."""
    raw = value.strip(SPACE)
    if len(raw) == 24 and raw.endswith("=="):
        found = _base64(raw)
        if found:
            return of_bytes(found)
    return _distinct(normalize(value), plain(value))


def of_number(value: str) -> List[str]:
    """The spellings of a value in a column of numbers. There 7, 7.0, 007 and 7e0 are the same."""
    old = plain(value)
    number = plain_number(old)
    if number is None:
        return _distinct(normalize(value), old)
    return _distinct(number, normalize(number), old)  # 32 digits are also a UUID


def of_bytes(b: bytes) -> List[str]:
    """The spellings of a binary value."""
    if not b:
        return []
    out = []
    if len(b) == 16:
        out = [_dashed(b),
               _dashed(b[4:8] + b[2:4] + b[:2] + b[8:]),  # MySQL's UUID_TO_BIN(id, 1)
               _dashed(b[3::-1] + b[5:3:-1] + b[7:5:-1] + b[8:]),  # .NET
               _dashed(b[7::-1] + b[:7:-1])]  # old MongoDB drivers for Java
    out += [b.hex(), base64.b64encode(b).decode().lower()]
    try:
        text = b.rstrip(b"\0").decode()
    except UnicodeDecodeError:
        text = ""
    return _distinct(*out, *([normalize(text), plain(text)] if text else []))


def of_base64(value: str) -> List[str]:
    """The spellings of a binary value as the sources send it. Anything else is only text."""
    raw = _base64(value)
    return of_text(value) if raw is None else of_bytes(raw)


def written(normal: str) -> List[str]:
    """How a person, whose ``normalize`` is known, may stand in a text."""
    raw = _uuid(normal)
    return _distinct(normal, unicodedata.normalize("NFD", normal), *(["{%s}" % normal, "urn:uuid:" + normal, *of_bytes(raw)] if raw else []))


KINDS = {"decimal": "number", "int": "number", "long": "number", "float": "number", "double": "number", "binary": "bytes"}


def spellings(value: str, kind: str = "text") -> List[str]:
    """``kind`` is what the column holds: "text", "number", "bytes" (as base64), or "any" when that is not known."""
    if kind == "any":
        return _distinct(*of_text(value), *of_number(value), *of_base64(value))
    return {"number": of_number, "bytes": of_base64}.get(kind, of_text)(value)


def plain_number(value: str) -> Optional[str]:
    """A decimal number without an exponent and without zeros that mean nothing. No digit is lost."""
    found = _NUMBER.fullmatch(value)
    if not found or abs(int(found[4] or 0)) > 400:
        return None
    whole, part = found[2], found[3] or ""
    digits, point = whole + part, len(whole) + int(found[4] or 0)
    if point < 0:
        digits, point = "0" * -point + digits, 0
    digits = digits.ljust(point, "0")
    whole, part = digits[:point].lstrip("0") or "0", digits[point:].rstrip("0")
    if whole == "0" and not part:
        return "0"
    return ("-" if found[1] == "-" else "") + whole + ("." + part if part else "")


def _base64(value: str) -> Optional[bytes]:
    try:
        raw = base64.b64decode(value, validate=True)
    except (binascii.Error, ValueError):
        return None
    return raw


def _uuid(value: str) -> Optional[bytes]:
    """Reads a UUID in any of its usual spellings: with or without dashes, in braces, as urn, in base64."""
    value = value.strip(SPACE)
    if len(value) == 24:
        raw = _base64(value)
        return raw if raw is not None and len(raw) == 16 and base64.b64encode(raw).decode() == value else None
    if len(value) not in (32, 36, 38, 45):
        return None
    found = _UUID.fullmatch(value.lower())
    return bytes.fromhex("".join(g for g in found.groups() if g)) if found else None


def _dashed(b: bytes) -> str:
    h = b.hex()
    return f"{h[:8]}-{h[8:12]}-{h[12:16]}-{h[16:20]}-{h[20:]}"


def _distinct(*values: str) -> List[str]:
    return list(dict.fromkeys(values))
