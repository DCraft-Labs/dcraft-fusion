"""cost: watched logins, stopped queries, idle hours, teams

Revision ID: o1a000000003
Revises: o1a000000002
Create Date: 2026-12-25
"""
from alembic import op

revision = "o1a000000003"
down_revision = "o1a000000002"
branch_labels = None
depends_on = None

NO_BANK = "00000000-0000-0000-0000-000000000000"


def upgrade() -> None:
    op.execute("""ALTER TABLE warehouse_queries
        ADD COLUMN IF NOT EXISTS role_name VARCHAR(255),
        ADD COLUMN IF NOT EXISTS query_tag VARCHAR(255),
        ADD COLUMN IF NOT EXISTS place VARCHAR(255),
        ADD COLUMN IF NOT EXISTS bytes_billed BIGINT""")
    op.execute("""CREATE TABLE IF NOT EXISTS cost_logins (
        destination_id UUID NOT NULL PRIMARY KEY,
        bank_id UUID,
        engine VARCHAR(30) NOT NULL,
        import_every_minutes INTEGER,
        import_due_at TIMESTAMP WITH TIME ZONE,
        imported_at TIMESTAMP WITH TIME ZONE,
        import_failed_at TIMESTAMP WITH TIME ZONE,
        guard_mode VARCHAR(20) DEFAULT 'off' NOT NULL,
        guard_every_seconds INTEGER DEFAULT 30 NOT NULL,
        guard_limits JSONB DEFAULT '{}'::jsonb NOT NULL,
        look_at TIMESTAMP WITH TIME ZONE,
        looked_at TIMESTAMP WITH TIME ZONE,
        look_error TEXT,
        look_failed_since TIMESTAMP WITH TIME ZONE,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        CONSTRAINT ck_cost_logins_mode CHECK (guard_mode in ('off','watch','enforce'))
    )""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_cost_logins_bank_id ON cost_logins (bank_id)")
    op.execute("""CREATE TABLE IF NOT EXISTS cost_stops (
        cost_stop_id UUID DEFAULT uuid_generate_v4() NOT NULL PRIMARY KEY,
        bank_id UUID,
        destination_id UUID NOT NULL,
        engine VARCHAR(30) NOT NULL,
        external_id VARCHAR(255) NOT NULL,
        subject VARCHAR(255),
        place VARCHAR(255),
        sql_shape TEXT,
        mode VARCHAR(20) NOT NULL,
        state VARCHAR(20) NOT NULL,
        reason TEXT NOT NULL,
        error TEXT,
        started_at TIMESTAMP WITH TIME ZONE NOT NULL,
        found_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        asked_at TIMESTAMP WITH TIME ZONE,
        ended_at TIMESTAMP WITH TIME ZONE,
        running_ms BIGINT NOT NULL,
        bytes_scanned BIGINT,
        estimated_usd DOUBLE PRECISION,
        CONSTRAINT ck_cost_stops_state CHECK (state in ('over','asked','stopped','not_stopped','ended')),
        CONSTRAINT uq_cost_stops UNIQUE (destination_id, external_id)
    )""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_cost_stops_bank_found ON cost_stops (bank_id, found_at)")
    op.execute("""CREATE TABLE IF NOT EXISTS cost_places (
        destination_id UUID NOT NULL,
        place VARCHAR(255) NOT NULL,
        bank_id UUID,
        engine VARCHAR(30) NOT NULL,
        name VARCHAR(255) NOT NULL,
        size VARCHAR(50),
        auto_stop_seconds INTEGER,
        seen_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        PRIMARY KEY (destination_id, place)
    )""")
    op.execute("""CREATE TABLE IF NOT EXISTS cost_place_hours (
        destination_id UUID NOT NULL,
        place VARCHAR(255) NOT NULL,
        hour TIMESTAMP WITH TIME ZONE NOT NULL,
        bank_id UUID,
        engine VARCHAR(30) NOT NULL,
        units DOUBLE PRECISION NOT NULL,
        idle_units DOUBLE PRECISION,
        PRIMARY KEY (destination_id, place, hour)
    )""")
    op.execute("CREATE INDEX IF NOT EXISTS ix_cost_place_hours_bank_hour ON cost_place_hours (bank_id, hour)")
    op.execute("""CREATE TABLE IF NOT EXISTS cost_teams (
        cost_team_id UUID DEFAULT uuid_generate_v4() NOT NULL PRIMARY KEY,
        bank_id UUID,
        name VARCHAR(255) NOT NULL,
        members JSONB DEFAULT '[]'::jsonb NOT NULL,
        daily_usd DOUBLE PRECISION,
        monthly_usd DOUBLE PRECISION,
        warn_percent INTEGER DEFAULT 80 NOT NULL,
        jump_factor DOUBLE PRECISION,
        created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
        updated_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL
    )""")
    op.execute(f"""CREATE UNIQUE INDEX IF NOT EXISTS uq_cost_teams
        ON cost_teams (coalesce(bank_id, '{NO_BANK}'::uuid), lower(name))""")


def downgrade() -> None:
    for table in ("cost_teams", "cost_place_hours", "cost_places", "cost_stops", "cost_logins"):
        op.execute(f"DROP TABLE IF EXISTS {table}")
    op.execute("""ALTER TABLE warehouse_queries DROP COLUMN IF EXISTS role_name, DROP COLUMN IF EXISTS query_tag,
        DROP COLUMN IF EXISTS place, DROP COLUMN IF EXISTS bytes_billed""")
