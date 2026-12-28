-- The first start downloads these signed extensions; the volume keeps them.
INSTALL httpfs; LOAD httpfs;
INSTALL avro; LOAD avro;
INSTALL iceberg; LOAD iceberg;
INSTALL httpserver FROM community; LOAD httpserver;

-- Secrets come from files, never from the environment: any query could read that with getenv().
SET VARIABLE s3_key = (SELECT rtrim(content, chr(10)) FROM read_text('/run/secrets/s3_access_key'));
SET VARIABLE s3_secret = (SELECT rtrim(content, chr(10)) FROM read_text('/run/secrets/s3_secret_key'));
SET VARIABLE door = (SELECT rtrim(content, chr(10)) FROM read_text('/run/secrets/duckdb_password'));

CREATE SECRET lake (TYPE s3, KEY_ID getvariable('s3_key'), SECRET getvariable('s3_secret'),
    REGION getenv('S3_REGION'), ENDPOINT regexp_replace(getenv('S3_ENDPOINT'), '^https?://', ''),
    URL_STYLE 'path', USE_SSL starts_with(getenv('S3_ENDPOINT'), 'https'));
RESET VARIABLE s3_key;
RESET VARIABLE s3_secret;
.read /config/attach.sql
SET memory_limit = '2GB';
-- No query reaches a file of this container from here on, the ones above included. A query that
-- needs more than the memory fails, because it cannot use the disk either.
SET disabled_filesystems = 'LocalFileSystem';
SET lock_configuration = true;

-- DuckDB goes on after an error in this file. So the last line starts the server only when the
-- lines above did their work; otherwise DuckDB ends and the container starts again.
SELECT httpserve_start('0.0.0.0', 4321, 'queryflux:' || CASE
    WHEN length(getvariable('door')) >= 16 AND getvariable('s3_key') IS NULL AND getvariable('s3_secret') IS NULL
        AND current_setting('lock_configuration')
    THEN getvariable('door') ELSE error('not started: a secret or a setting is missing') END);
