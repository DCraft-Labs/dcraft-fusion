"""Which columns an expression of a transform step reads.

Only plain expressions on one row are understood. Whatever goes further (a query inside, a lambda,
``*``, a name the table does not have) is answered with ``sure=False`` and the reason, never guessed.
"""
from __future__ import annotations

import re
from dataclasses import dataclass, field
from typing import Dict, Iterable, List, NamedTuple, Optional

SAME, CHANGED, HASHED = "same", "changed", "hashed"
HASHES = frozenset({"sha256", "sha1", "md5", "md5_number", "hash"})

_TOKEN = re.compile(r"""
    (?P<space>\s+|--[^\n]*|/\*.*?\*/)
  | (?P<text>[eE]?'(?:[^']|'')*')
  | (?P<quoted>"(?:[^"]|"")*")
  | (?P<number>(?:\d[\d_]*\.?\d*|\.\d+)(?:[eE][+-]?\d+)?)
  | (?P<name>[^\W\d]\w*)
  | (?P<sign>::|->>|->|:=|=>|\|\||<=|>=|<>|!=|==|\*\*|[-+*/%<>=(),.\[\]&|^~!@{}:?$\#;])
""", re.X | re.S)

# Words that cannot be the name of a column unless they are quoted.
_RESERVED = frozenset("""all and any as asc between both case cast collate desc distinct else end escape exists false glob
    ilike in is isnull leading like not notnull null on or similar some then to trailing true try_cast using when""".split())
_QUERY = frozenset("select from where group having order union intersect except join lambda with limit over partition window qualify".split())
_CONSTANTS = frozenset("current_date current_time current_timestamp localtime localtimestamp".split())
_UNITS = frozenset("""year years month months day days hour hours minute minutes second seconds week weeks quarter quarters
    millisecond milliseconds microsecond microseconds decade decades century centuries epoch dow doy isodow isoyear""".split())
_TYPES = frozenset("""bigint int8 long binary blob bytea bit bitstring boolean bool logical date decimal numeric double precision
    float float4 float8 real hugeint uhugeint integer int int4 signed interval json smallint int2 short time timestamp timestamptz
    datetime tinyint int1 ubigint uinteger usmallint utinyint uuid varchar char bpchar text string zone""".split())


class Token(NamedTuple):
    kind: str
    text: str


@dataclass
class Reads:
    columns: Dict[str, str] = field(default_factory=dict)  # column as the table writes it: same | changed | hashed
    sure: bool = True
    why: str = ""

    def doubt(self, why: str) -> None:
        self.sure, self.why = False, self.why or why


def tokens(expression: str) -> Optional[List[Token]]:
    out, at = [], 0
    while at < len(expression):
        m = _TOKEN.match(expression, at)
        if m is None:
            return None
        at = m.end()
        if m.lastgroup != "space":
            out.append(Token(m.lastgroup, m.group()))
    return out


def reads(expression: str, table: Iterable[str]) -> Reads:
    """``table``: the names of the columns before the step. Names compare without case, as DuckDB does."""
    known, out = {c.lower(): c for c in table}, Reads()
    found = tokens(expression)
    if found is None:
        out.doubt("the expression cannot be read")
        return out
    while len(found) > 2 and _wrapped(found):
        found = found[1:-1]
    if len(found) == 1 and (column := _column(found[0], known)):
        out.columns[column] = SAME
        return out
    calls: List[str] = []  # what each open bracket belongs to
    for i, t in enumerate(found):
        before, after = found[i - 1] if i else None, found[i + 1] if i + 1 < len(found) else None
        if t.kind == "sign":
            _sign(t, before, after, calls, out)
        elif t.kind in ("name", "quoted"):
            _name(i, t, found, calls, known, out)
    if calls:
        out.doubt("its brackets do not match")
    return out


def _wrapped(found: List[Token]) -> bool:
    """Whether the first bracket closes at the end."""
    if found[0].text != "(" or found[-1].text != ")":
        return False
    depth = 0
    for i, t in enumerate(found):
        depth += (t.kind == "sign") * ((t.text == "(") - (t.text == ")"))
        if depth == 0:
            return i == len(found) - 1
    return False


def _column(t: Token, known: Dict[str, str]) -> Optional[str]:
    if t.kind == "quoted":
        return known.get(t.text[1:-1].replace('""', '"').lower())
    return known.get(t.text.lower()) if t.kind == "name" and t.text.lower() not in _RESERVED else None


def _sign(t: Token, before: Optional[Token], after: Optional[Token], calls: List[str], out: Reads) -> None:
    if t.text in "([{":
        calls.append(before.text.lower() if t.text == "(" and before and before.kind == "name" else "")
    elif t.text in ")]}":
        if not calls:
            out.doubt("its brackets do not match")
        else:
            calls.pop()
    elif t.text == "*" and (before is None or before.text in ("(", ",") or after is None or after.text in (")", ",")):
        out.doubt("it reads all columns with *")
    elif t.text in ("->", ":=", "=>") and after is not None and after.kind != "text":
        out.doubt("it uses a small function of its own")
    elif t.text in ("$", "?", ";", "#", "@"):
        out.doubt(f"it uses {t.text}, which is not known here")


def _name(i: int, t: Token, found: List[Token], calls: List[str], known: Dict[str, str], out: Reads) -> None:
    before, after = found[i - 1] if i else None, found[i + 1] if i + 1 < len(found) else None
    word = t.text.lower()
    if t.kind == "name":
        if after is not None and after.text == "(":
            if word in ("select", "columns", "query", "query_table", "getvariable", "udf"):
                out.doubt(f"it uses {word}, whose columns are not visible")
            return  # a function, or a word such as IN
        if word == "from" and calls and calls[-1] in ("extract", "substring", "trim", "overlay"):
            return
        if _is_type(i, found, calls) or (after is not None and (after.kind == "text" and word in _TYPES
                                                               or after.kind in ("text", "number") and word == "interval")):
            return
        if word in _QUERY and word not in known:
            out.doubt("it contains a query")
            return
        if word in _RESERVED or (word in _CONSTANTS and word not in known):
            return
        if word in _UNITS and _is_unit(i, found, calls):
            return
    if before is not None and before.text == ".":
        # person.email: a field of the column that was noted already. Any other table name is not possible here.
        return
    column = _column(t, known)
    if column is None:
        out.doubt(f"the table has no column {t.text}" if known else "the columns of the table are not known yet")
        return
    how = HASHED if any(c in HASHES for c in calls) else CHANGED
    out.columns[column] = CHANGED if out.columns.get(column) == CHANGED else how


def _is_type(i: int, found: List[Token], calls: List[str]) -> bool:
    """After ``::``, or after AS inside a cast. A type can have several words: TIMESTAMP WITH TIME ZONE."""
    j = i
    while j > 0 and found[j - 1].kind == "name" and found[j - 1].text.lower() in _TYPES | {"with", "without", "varying"}:
        j -= 1
    if j == 0:
        return False
    start = found[j - 1]
    return start.text == "::" or (start.text.lower() == "as" and bool(calls) and calls[-1] in ("cast", "try_cast"))


def _is_unit(i: int, found: List[Token], calls: List[str]) -> bool:
    if calls and calls[-1] == "extract" and found[i - 1].text == "(":
        return True
    return any(t.kind == "name" and t.text.lower() == "interval" for t in found[max(0, i - 4):i]) and found[i - 1].text not in ("(", ",", ".")
