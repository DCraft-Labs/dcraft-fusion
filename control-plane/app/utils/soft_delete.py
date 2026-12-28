"""Soft-deleted rows keep their unique name unless it is changed."""


def released_name(name: str, row_id) -> str:
    """Rename a row being soft-deleted so its name can be used again (column is 255 chars)."""
    return f"{name[:230]} (deleted {str(row_id)[:8]})"
