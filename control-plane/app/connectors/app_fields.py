"""What the descriptions of business applications share."""
from typing import Optional

from app.connectors.spec import Field


def every(key: str, label: str, default: int, help: str = "", show_if: Optional[dict] = None) -> Field:
    return Field(key=key, label=label, kind="number", default=default, help=help, show_if=show_if)
