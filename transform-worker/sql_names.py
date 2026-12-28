"""Names of schemas, tables and columns in SQL text. They come from the source, so anybody who may make a
table there chooses them. A name is quoted, and a quotation mark in it is doubled."""
import re

_PLAIN = re.compile(r"[A-Za-z_][A-Za-z0-9_$]*")


def pg_name(*parts) -> str:
    """For PostgreSQL. Empty parts, such as a schema that is not given, are left out."""
    return ".".join('"' + str(p).replace('"', '""') + '"' for p in parts if p)


def as_before(name) -> str:
    """The older writer did not quote names, and PostgreSQL then writes them small. The tables it made have such names."""
    return name.lower() if _PLAIN.fullmatch(name) else name
