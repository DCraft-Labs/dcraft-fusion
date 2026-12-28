"""Whether a statement that a worker found in the log of a source can break those who read the table."""
from __future__ import annotations

import re

_COMMANDS_IN_COMMENTS = re.compile(r"/\*!\d*(.*?)\*/", re.S)  # MySQL runs what is in these
_NOT_SQL = re.compile(r"/\*.*?\*/|--[^\n]*|#[^\n]*|'(?:[^'\\]|\\.|'')*'", re.S)
_NAME = r"(?:`(?:[^`]|``)*`|\"[^\"]*\"|[^\s,;()`\"]+)"
_BREAKS = re.compile(
    r"^\s*DROP\s+TABLES?\b"
    r"|^\s*RENAME\s+TABLES?\b"
    r"|\bRENAME\s+(?:COLUMN|TO|AS)\b"
    r"|\b(?:MODIFY|CHANGE)\s+\S"
    r"|\bALTER\s+(?:COLUMN\s+)?" + _NAME + r"\s+(?:SET\s+DATA\s+)?TYPE\b"
    r"|\b(?:DROP|ADD)\s+(?:CONSTRAINT\s+(?:" + _NAME + r"\s+)?)?PRIMARY\s+KEY\b"
    r"|\bDROP\s+(?!(?:INDEX|KEY|CONSTRAINT|CHECK|FOREIGN|PARTITION|PRIMARY|DEFAULT|NOT|SYSTEM|PERIOD|TABLES?|TEMPORARY)\b)(?:COLUMN\s+)?(?:IF\s+EXISTS\s+)?" + _NAME,
    re.I)


def breaks(statement: str) -> bool:
    """True when a column or the table goes away, or gets another name, type or key. A new type may
    turn out to hold all old values; that is for a person to see, so this rather says yes."""
    sql = _NOT_SQL.sub(" ", _COMMANDS_IN_COMMENTS.sub(r" \1 ", statement))
    return bool(_BREAKS.search(sql))
