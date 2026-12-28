-- Gives the evidence ledger an owner of its own, so that the login of the application can add entries and read
-- them, but not change, cut or empty the ledger, nor switch off what guards it.
--
-- Run it once, after the migrations, as an administrator of the database (not as the application):
--     psql "<administrator's address>" -v app=<login of the application> -f migrations/ledger_owner.sql
-- It can run again. If the application has several logins, run it once for each.
--
-- What stays possible: an administrator of the database can still change everything. Whoever owns the database or
-- the schema can drop the tables and make new ones, but these then have another owner, which the check of the
-- ledger reports. Only the copies of the hash in a bucket of the customer show a change that an administrator made.
\set ON_ERROR_STOP on
BEGIN;
SELECT set_config('ledger.app', :'app', true);
DO $$
DECLARE
    app text := current_setting('ledger.app');
    f text;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = app) THEN
        RAISE EXCEPTION 'There is no login %', app;
    END IF;
    IF app = current_user THEN
        RAISE EXCEPTION 'Run this as an administrator, not with the login of the application';
    END IF;
    IF (SELECT rolsuper FROM pg_roles WHERE rolname = app) THEN
        RAISE EXCEPTION 'The login % is a superuser, so nothing can be kept from it. Give the application a login of its own first', app;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fusion_ledger') THEN
        CREATE ROLE fusion_ledger NOLOGIN;
    END IF;
    IF pg_has_role(app, 'fusion_ledger', 'MEMBER') THEN
        EXECUTE format('REVOKE fusion_ledger FROM %I', app);
    END IF;
    IF NOT (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) THEN  -- managed databases
        EXECUTE format('GRANT fusion_ledger TO %I', current_user);
        EXECUTE format('GRANT %I TO %I', app, current_user);
    END IF;
    GRANT USAGE, CREATE ON SCHEMA public TO fusion_ledger;  -- a new owner must be allowed to have things there
    ALTER TABLE evidence OWNER TO fusion_ledger;
    ALTER TABLE evidence_heads OWNER TO fusion_ledger;
    REVOKE ALL ON evidence, evidence_heads FROM PUBLIC;
    EXECUTE format('REVOKE ALL ON evidence, evidence_heads FROM %I', app);
    EXECUTE format('GRANT SELECT ON evidence, evidence_heads TO %I', app);
    FOREACH f IN ARRAY ARRAY['evidence_last(uuid)', 'evidence_is_append_only()', 'evidence_head_moves_on()',
            'evidence_add(uuid, bigint, timestamptz, varchar, varchar, varchar, text, varchar, varchar)'] LOOP
        EXECUTE format('ALTER FUNCTION %s OWNER TO fusion_ledger', f);
        EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
        EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO %I', f, app);
    END LOOP;
    REVOKE CREATE ON SCHEMA public FROM fusion_ledger;
END;
$$;
COMMIT;
