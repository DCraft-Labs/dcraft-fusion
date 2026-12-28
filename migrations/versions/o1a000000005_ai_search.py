"""add search_collections, search_queries, search_questions, search_outside_stores and search_model_changes

Revision ID: o1a000000005
Revises: o1a000000004
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000005"
down_revision = "o1a000000004"
branch_labels = None
depends_on = None

NO_BANK = "coalesce(bank_id, '00000000-0000-0000-0000-000000000000'::uuid)"
WHOSE = """bank_id UUID, sub_tenant_id UUID, created_by UUID,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL"""
TABLES = {
    "search_collections": f"""(
        collection_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        name VARCHAR(100) NOT NULL,
        description TEXT DEFAULT '' NOT NULL,
        destination_id UUID NOT NULL REFERENCES destinations(destination_id) ON DELETE CASCADE,
        dest_schema VARCHAR(255) NOT NULL,
        dest_table VARCHAR(255) NOT NULL,
        enabled BOOLEAN DEFAULT true NOT NULL,
        log_questions BOOLEAN DEFAULT false NOT NULL,
        per_minute INTEGER DEFAULT 60 NOT NULL,
        {WHOSE})""",
    # Lines stay when their collection is removed: they say who saw what.
    "search_queries": """(
        search_query_id BIGSERIAL PRIMARY KEY,
        event_id UUID NOT NULL,
        collection_id UUID NOT NULL,
        collection_name VARCHAR(100) DEFAULT '' NOT NULL,
        asked_at TIMESTAMP WITH TIME ZONE NOT NULL,
        who VARCHAR(255) NOT NULL,
        on_behalf_of VARCHAR(255),
        outcome VARCHAR(20) NOT NULL,
        hits INTEGER DEFAULT 0 NOT NULL,
        held_back INTEGER DEFAULT 0 NOT NULL,
        hidden_values INTEGER DEFAULT 0 NOT NULL,
        words BOOLEAN DEFAULT false NOT NULL,
        ms INTEGER DEFAULT 0 NOT NULL,
        question TEXT,
        bank_id UUID, sub_tenant_id UUID, created_by UUID)""",
    "search_questions": f"""(
        question_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        collection_id UUID NOT NULL REFERENCES search_collections(collection_id) ON DELETE CASCADE,
        question TEXT NOT NULL,
        documents JSONB DEFAULT '[]'::jsonb NOT NULL,
        email VARCHAR(320),
        groups JSONB DEFAULT '[]'::jsonb NOT NULL,
        {WHOSE})""",
    "search_outside_stores": f"""(
        store_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        name VARCHAR(100) NOT NULL,
        connector_type VARCHAR(50) NOT NULL,
        settings JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        mapping JSONB DEFAULT '{{}}'::jsonb NOT NULL,
        most INTEGER DEFAULT 2000 NOT NULL,
        compare_id UUID REFERENCES search_collections(collection_id) ON DELETE SET NULL,
        {WHOSE})""",
    "search_model_changes": f"""(
        change_id UUID DEFAULT uuid_generate_v4() PRIMARY KEY,
        destination_id UUID NOT NULL REFERENCES destinations(destination_id) ON DELETE CASCADE,
        old_model VARCHAR(255) NOT NULL,
        new_model VARCHAR(255) NOT NULL,
        old_copy VARCHAR(16) DEFAULT '' NOT NULL,
        new_copy VARCHAR(16) NOT NULL,
        connections JSONB DEFAULT '[]'::jsonb NOT NULL,
        reloaded_at TIMESTAMP WITH TIME ZONE,
        switched_at TIMESTAMP WITH TIME ZONE,
        ended_at TIMESTAMP WITH TIME ZONE,
        {WHOSE})""",
}
INDEXES = [
    f"CREATE UNIQUE INDEX IF NOT EXISTS uq_search_collections_name ON search_collections ({NO_BANK}, lower(name))",
    "CREATE UNIQUE INDEX IF NOT EXISTS uq_search_collections_table ON search_collections (destination_id, dest_schema, dest_table)",
    "CREATE UNIQUE INDEX IF NOT EXISTS uq_search_queries_event ON search_queries (event_id)",
    "CREATE INDEX IF NOT EXISTS ix_search_queries_at ON search_queries (bank_id, asked_at)",
    "CREATE INDEX IF NOT EXISTS ix_search_queries_collection ON search_queries (collection_id, asked_at)",
    "CREATE INDEX IF NOT EXISTS ix_search_questions_collection ON search_questions (collection_id)",
    f"CREATE UNIQUE INDEX IF NOT EXISTS uq_search_outside_stores_name ON search_outside_stores ({NO_BANK}, lower(name))",
    "CREATE UNIQUE INDEX IF NOT EXISTS uq_search_model_changes_open ON search_model_changes (destination_id) WHERE ended_at IS NULL",
]


def upgrade() -> None:
    for name, columns in TABLES.items():
        op.execute(f"CREATE TABLE IF NOT EXISTS {name} {columns}")
    for index in INDEXES:
        op.execute(index)


def downgrade() -> None:
    for name in ("search_model_changes", "search_outside_stores", "search_questions", "search_queries", "search_collections"):
        op.execute(f"DROP TABLE IF EXISTS {name}")
