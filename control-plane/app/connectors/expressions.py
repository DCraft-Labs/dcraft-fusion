"""Reads the expression of a transform step, and says why it is refused.

A step may hold one expression on one row, built from the functions in ``expression_functions.json``.
Whatever this parser does not know is refused. The writers check again with DuckDB's own parser and the
same list (``transform-worker/sandbox.py``, ``cdc-sink-go/sandbox.go``); a test compares the lists.
"""
from __future__ import annotations

import json
import re
from pathlib import Path
from typing import List, NamedTuple, Optional

_LIST = json.loads((Path(__file__).parent / "expression_functions.json").read_text())
FUNCTIONS, OPERATORS, WINDOWS = (frozenset(_LIST[k]) for k in ("functions", "operators", "windows"))
LONGEST = 20_000

_TOKEN = re.compile(r"""
    (?P<space>\s+|--[^\r\n]*|/\*(?:(?!/\*).)*?\*/)
  | (?P<text>[eE]'(?:[^'\\]|\\.|'')*'|[xXbB]?'(?:[^']|'')*')
  | (?P<quoted>"(?:[^"]|"")+")
  | (?P<number>(?:\d[\d_]*(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?)
  | (?P<name>[^\W\d]\w*)
  | (?P<sign>::|:=|=>|<=>|<->|!~~\*|!~~|!~\*|!~|~~\*|~~~|~~|~\*|->>|->|\|\||<=|>=|<>|<<|<@|<|>>|>|!=|!|==|=|\*\*|\*|//|/|\^@|\^|@>|@|&&|[-+%&|~(),.\[\]{}:?])
""", re.X | re.S)

# Words that are not a column unless they are quoted.
_RESERVED = frozenset("""all analyse analyze and any as asc asymmetric at between both by case cast check collate column constraint create cross default
    deferrable desc describe distinct do else end except exists fetch for foreign from full glob grant group having ilike in initially inner intersect
    into is isnull join lambda lateral leading like limit natural not notnull offset on only or order outer pivot placing primary qualify references
    returning select show similar some summarize symmetric table tablesample then to trailing try_cast union unique unpack unpivot using variadic when where
    window with""".split())
_TESTS = frozenset("is isnull notnull not in like ilike glob similar between escape at collate".split())
_UNITS = frozenset(u + s for u in "year month day hour minute second week quarter millisecond microsecond decade century millennium".split() for s in ("", "s")) | {
    "centuries", "millennia"}
_TYPES = frozenset("""bigint int8 long binary blob bytea varbinary bit bitstring boolean bool logical date dec decimal numeric double float float4 float8
    real hugeint uhugeint int128 integer int int4 signed interval json smallint int2 int16 int32 int64 short time timetz timestamp timestamptz timestamp_s
    timestamp_ms timestamp_ns timestamp_us datetime tinyint int1 ubigint uinteger usmallint utinyint uint8 uint16 uint32 uint64 uuid guid varchar char
    bpchar text string nvarchar""".split())


class Refused(ValueError):
    """The reason, for the person who wrote the step."""


class Token(NamedTuple):
    kind: str  # text, quoted, number, name, sign or end
    text: str


class Read(NamedTuple):
    functions: List[str]
    windows: List[str]


def _tokens(sql: str) -> List[Token]:
    out, at = [], 0
    while at < len(sql):
        m = _TOKEN.match(sql, at)
        if m is None:
            if sql[at] == ";":
                raise Refused("it holds several statements. A step is one expression")
            raise Refused(f"it has {sql[at]!r} in a place where that is not allowed")
        if m.lastgroup != "space":
            out.append(Token(m.lastgroup, m.group()))
        at = m.end()
    return out + [Token("end", "")]


def read(sql: str) -> Read:
    """The functions that the expression calls. Raises ``Refused``."""
    if len(sql) > LONGEST:
        raise Refused(f"it is longer than {LONGEST} characters")
    try:
        parser = _Parser(_tokens(sql))
        parser.expression()
        parser.need(parser.now.kind == "end")
    except RecursionError:
        raise Refused("it is nested too deeply") from None
    return Read(parser.functions, parser.windows)


def refused(sql: str) -> Optional[str]:
    """Why a step with this expression is refused, or ``None``."""
    try:
        read(sql)
    except Refused as exc:
        return str(exc)
    return None


class _Parser:
    """Only what is called matters here, not how tightly the operators bind."""

    def __init__(self, tokens: List[Token]):
        self._tokens, self._at = tokens, 0
        self.functions: List[str] = []
        self.windows: List[str] = []

    @property
    def now(self) -> Token:
        return self._tokens[self._at]

    @property
    def low(self) -> str:
        return self.now.text.lower() if self.now.kind == "name" else ""

    def need(self, ok: bool) -> None:
        if not ok:
            raise Refused(self._unexpected())

    def _unexpected(self) -> str:
        if self.now.kind == "end":
            return "it ends too early"
        if self.low in ("select", "from", "with", "exists"):
            return "it holds a query. A step works on the columns of one row"
        return f"it has {self.now.text[:30]!r} in a place where that is not allowed"

    def word(self, *words: str) -> bool:
        if self.low and self.low in words:
            self._at += 1
            return True
        return False

    def sign(self, *signs: str) -> bool:
        if self.now.kind == "sign" and self.now.text in signs:
            self._at += 1
            return True
        return False

    def must(self, what: str) -> None:
        self.need(self.sign(what) or self.word(what))

    def expression(self, joined: bool = True) -> None:
        """``joined``: also AND and OR, which end the lower limit of BETWEEN."""
        self._operand()
        while True:
            if self.now.kind == "sign" and self.now.text in OPERATORS:
                postfix = self.sign("!")
                if not postfix:
                    self._at += 1
                    if self.low in ("any", "all", "some"):
                        raise Refused(self._unexpected())
                    self._operand()
            elif joined and self.word("and", "or"):
                self._operand()
            elif self.low in _TESTS:
                self._test()
            else:
                return

    def _test(self) -> None:
        if self.word("isnull", "notnull"):
            return
        if self.word("collate"):
            return self._name()
        if self.word("at"):
            self.must("time")
            self.must("zone")
            return self._operand()
        if self.word("escape"):
            return self._operand()
        if self.word("is"):
            self.word("not")
            if self.word("distinct"):
                self.must("from")
                return self._operand()
            return self.need(self.word("null", "true", "false", "unknown"))
        self.word("not")
        if self.word("in"):
            return self._operand()  # a list in brackets, or a column that is a list
        if self.word("between"):
            self.word("symmetric", "asymmetric")
            self.expression(joined=False)
            self.must("and")
            return self._operand()
        if self.word("similar"):
            self.must("to")
            return self._operand()
        self.need(self.word("like", "ilike", "glob"))
        self._operand()

    def _operand(self) -> None:
        while self.sign("-", "+", "~", "@", "!") or self.word("not"):
            pass
        self._first()
        while True:
            if self.sign("::"):
                self._type()
            elif self.sign("."):
                name = self.now
                self._name()
                if self.sign("("):
                    self._call(name)
            elif self.sign("["):
                self._places()
            else:
                return

    def _name(self) -> None:
        self.need(self.now.kind in ("name", "quoted"))
        self._at += 1

    def _places(self) -> None:
        """x[1], x[1:2], x[:], x[1:-:2]"""
        while not self.sign("]"):
            if not self.sign(":"):
                self.expression()
                self.need(self.now.text in (":", "]"))

    def _first(self) -> None:
        token = self.now
        if token.kind in ("number", "text", "quoted"):
            self._at += 1
            if token.kind == "quoted":
                if self.now.text == "(" and self.now.kind == "sign":
                    raise Refused(f"the function {token.text[:60]} is written in quotes. Write the name of a function without them")
            return
        if self.sign("("):
            return self._several(")")
        if self.sign("["):
            if self.sign("]"):
                return
            self.expression()
            if self.word("for"):  # [x + 1 for x in list if x > 0]
                self._name()
                while self.sign(","):
                    self._name()
                self.must("in")
                self.expression()
                if self.word("if"):
                    self.expression()
                return self.must("]")
            return self.must("]") if not self.sign(",") else self._several("]")
        if self.sign("{"):
            return self._pairs()
        self.need(token.kind == "name")
        self._word(token)

    def _several(self, end: str) -> None:
        while True:
            self.expression()
            if self.sign(end):
                return
            self.need(self.sign(","))

    def _pairs(self) -> None:
        if self.sign("}"):
            return
        while True:
            self.expression(joined=False)
            self.must(":")
            self.expression()
            if self.sign("}"):
                return
            self.need(self.sign(","))

    def _word(self, token: Token) -> None:
        word = token.text.lower()
        if word == "case":
            self._at += 1
            return self._case()
        if word in ("cast", "try_cast"):
            self._at += 1
            self.must("(")
            self.expression()
            self.must("as")
            self._type()
            return self.must(")")
        if word == "lambda":
            self._at += 1
            self._name()
            while self.sign(","):
                self._name()
            self.must(":")
            return self.expression()
        self.need(word not in _RESERVED)
        self._at += 1
        if word == "interval" and (self.now.kind in ("text", "number") or self.now == Token("sign", "(")):
            self._first()
            self.word(*_UNITS)
            return
        if self.sign("("):
            return self._call(token)
        if word == "array" and self.sign("["):
            return None if self.sign("]") else self._several("]")
        if word == "map" and self.sign("{"):
            return self._pairs()
        if word in _TYPES:
            if word in ("time", "timestamp") and self.word("with", "without"):
                self.must("time")
                self.must("zone")
            if self.now.kind == "text":  # DATE '2026-01-01'
                self._at += 1

    def _call(self, token: Token) -> None:
        """After the opening bracket."""
        name = token.text.lower()
        if token.kind == "quoted":
            raise Refused(f"the function {token.text[:60]} is written in quotes. Write the name of a function without them")
        if name not in FUNCTIONS and name not in WINDOWS:
            raise Refused(f"the function {token.text[:60]} is not allowed in a step")
        if name == "extract":  # extract(year from x)
            self.need(self.now.kind in ("name", "text"))
            self._at += 1
            self.must("from")
        if name == "trim":
            self.word("both", "leading", "trailing")
        if name in WINDOWS and self.sign("*"):
            self.must(")")
        elif not self.sign(")"):
            if name in WINDOWS:
                self.word("distinct")
            while True:
                if self.now.kind == "name" and self._tokens[self._at + 1].text in (":=", "=>"):
                    self._at += 2  # struct_pack(a := 1)
                self.expression()
                if self.sign(")"):
                    break
                self.need(self.sign(",") or name in _WORDY and self.word("from", "for"))
        if self.word("over"):
            if name not in WINDOWS:
                raise Refused(f"the function {token.text[:60]} is not allowed before OVER")
            self.windows.append(name)
            return self._window()
        if name not in FUNCTIONS:
            raise Refused(f"the function {token.text[:60]} works on several rows. A step works on one row")
        self.functions.append(name)

    def _window(self) -> None:
        self.must("(")
        if self.word("partition"):
            self.must("by")
            self.expression()
            while self.sign(","):
                self.expression()
        if self.word("order"):
            self.must("by")
            while True:
                self.expression()
                self.word("asc", "desc")
                if self.word("nulls"):
                    self.need(self.word("first", "last"))
                if not self.sign(","):
                    break
        while self.now.kind == "number" or self.low in _FRAME:
            self._at += 1
        self.must(")")

    def _case(self) -> None:
        if self.low != "when":
            self.expression()
        self.need(self.low == "when")
        while self.word("when"):
            self.expression()
            self.must("then")
            self.expression()
        if self.word("else"):
            self.expression()
        self.must("end")

    def _type(self) -> None:
        word = self.low
        self.need(bool(word))
        self._at += 1
        if word in ("struct", "row", "map") and self.sign("("):
            while True:
                if word != "map":
                    self._name()
                self._type()
                if self.sign(")"):
                    break
                self.need(self.sign(","))
        elif word not in _TYPES:
            raise Refused(f"the type {word[:60]} is not known")
        else:
            if word == "double":
                self.word("precision")
            if self.sign("("):
                self.need(self.now.kind == "number")
                self._at += 1
                if self.sign(","):
                    self.need(self.now.kind == "number")
                    self._at += 1
                self.must(")")
            if word in ("time", "timestamp") and self.word("with", "without"):
                self.must("time")
                self.must("zone")
        while self.sign("["):
            if self.now.kind == "number":
                self._at += 1
            self.must("]")


_WORDY = frozenset({"trim", "substring", "substr", "position"})  # substring(x from 1 for 2)
_FRAME = frozenset("rows range groups between and unbounded preceding following current row".split())
