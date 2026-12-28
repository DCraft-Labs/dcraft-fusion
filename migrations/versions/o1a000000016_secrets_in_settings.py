"""encrypt the secrets inside the JSON settings of sources and destinations

Revision ID: o1a000000016
Revises: o1a000000011
Create Date: 2026-12-25

Both forms are readable, so it does not matter how far this came, and running it again changes nothing.
"""
import json

from alembic import op
from cryptography.fernet import InvalidToken
from sqlalchemy import text

from app.utils.crypto import decrypt_secret
from app.utils.stored_secrets import seal_rest, unseal

revision = "o1a000000016"
down_revision = "o1a000000014"
branch_labels = None
depends_on = None

PLACES = (("sources", "source_id", ("ssl_config", "ssh_config", "config")), ("destinations", "destination_id", ("connection_config",)))
PASSWORDS = """SELECT password_encrypted FROM sources WHERE password_encrypted <> ''
    UNION ALL SELECT connection_config->>'password_encrypted' FROM destinations WHERE connection_config->>'password_encrypted' <> ''"""


def _opens(stored: str) -> bool:
    try:
        decrypt_secret(stored)
        return True
    except InvalidToken:
        return False


def _right_key(db) -> None:
    """With another key than the one of the passwords, the settings would be lost with the next change of it."""
    stored = [row[0] for row in db.execute(text(PASSWORDS))]
    if stored and not any(_opens(value) for value in stored):
        raise RuntimeError("ENCRYPTION_KEY opens none of the stored passwords. Set the key that this installation used before and start again. "
                           "Nothing was changed.")


def _convert(change) -> None:
    db = op.get_bind()
    for table, key, columns in PLACES:
        for row in db.execute(text(f"SELECT {key}, {', '.join(columns)} FROM {table} FOR UPDATE")).fetchall():
            for column, before in zip(columns, row[1:]):
                after = change(before)
                if after != before:
                    db.execute(text(f"UPDATE {table} SET {column} = CAST(:value AS JSONB) WHERE {key} = :id"), {"value": json.dumps(after), "id": row[0]})


def upgrade() -> None:
    _right_key(op.get_bind())
    _convert(seal_rest)


def downgrade() -> None:
    _convert(unseal)
