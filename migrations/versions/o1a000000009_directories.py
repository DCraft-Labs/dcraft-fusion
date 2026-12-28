"""add directories and directory_people

Revision ID: o1a000000009
Revises: o1a000000006
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000009"
down_revision = "o1a000000006"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("""CREATE TABLE IF NOT EXISTS directories (
        source_id UUID PRIMARY KEY,
        bank_id UUID,
        created_by UUID,
        as_of TIMESTAMP WITH TIME ZONE,
        version BIGINT DEFAULT 0 NOT NULL,
        people INTEGER DEFAULT 0 NOT NULL,
        groups INTEGER DEFAULT 0 NOT NULL,
        groups_hidden INTEGER DEFAULT 0 NOT NULL,
        worst_seconds DOUBLE PRECISION,
        error TEXT,
        failed_at TIMESTAMP WITH TIME ZONE,
        reader VARCHAR(64),
        reader_at TIMESTAMP WITH TIME ZONE,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL)""")
    op.execute("""CREATE TABLE IF NOT EXISTS directory_people (
        source_id UUID NOT NULL REFERENCES directories (source_id) ON DELETE CASCADE,
        person_id VARCHAR(255) NOT NULL,
        email VARCHAR(320) NOT NULL,
        groups JSONB DEFAULT '[]'::jsonb NOT NULL,
        mark TIMESTAMP WITH TIME ZONE NOT NULL,
        PRIMARY KEY (source_id, person_id))""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_directory_people_email ON directory_people (source_id, email)")


def downgrade() -> None:
    op.execute("DROP TABLE IF EXISTS directory_people")
    op.execute("DROP TABLE IF EXISTS directories")
