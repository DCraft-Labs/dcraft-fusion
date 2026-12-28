"""The connector types offered on a new installation. Only types the engine really supports."""

_DATABASE = ["host", "port", "database_name", "username", "password"]
_SMALL = {"cpu": "500m", "memory": "512Mi"}

CONNECTORS = [
    {
        "connector_name": "PostgreSQL", "connector_type": "postgres", "category": "source",
        "default_config": {"replication_plugin": "pgoutput"},
        "required_fields": _DATABASE,
        "optional_fields": ["ssl_enabled", "replication_slot", "publication", "schema_name", "batch_size"],
        "supports_cdc": True, "supports_incremental": True, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "MySQL", "connector_type": "mysql", "category": "source",
        "default_config": {},
        "required_fields": _DATABASE,
        "optional_fields": ["ssl_enabled", "server_id"],
        "supports_cdc": True, "supports_incremental": True, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "MariaDB", "connector_type": "mariadb", "category": "source",
        "default_config": {},
        "required_fields": _DATABASE,
        "optional_fields": ["ssl_enabled", "server_id"],
        "supports_cdc": True, "supports_incremental": True, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "MongoDB", "connector_type": "mongodb", "category": "source",
        "default_config": {"auth_source": "admin"},
        "required_fields": ["host", "port", "database_name"],
        "optional_fields": ["username", "password", "replica_set", "auth_source"],
        "supports_cdc": True, "supports_incremental": False, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "PostgreSQL Destination", "connector_type": "postgresql", "category": "destination",
        "default_config": {"schema": "public"},
        "required_fields": _DATABASE,
        "optional_fields": ["ssl_enabled", "schema_name"],
        "supports_cdc": False, "supports_incremental": True, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "Apache Iceberg", "connector_type": "iceberg", "category": "destination",
        "default_config": {
            "catalog_type": "nessie", "catalog_name": "fusion_cdc", "namespace": "fusion", "auth_mode": "access_key",
            "parquet_compression": "zstd", "object_storage_enabled": True,
            "partitioned_paths": True, "cdc_apply_strategy": "upsert",
        },
        "required_fields": ["catalog_type", "catalog_name", "namespace", "warehouse", "auth_mode"],
        "optional_fields": [
            "nessie_uri", "nessie_ref", "nessie_warehouse", "catalog_uri", "catalog_oauth_token", "catalog_credential",
            "catalog_scope", "catalog_oauth_uri", "rest_sigv4", "rest_signing_name", "gcp_project_id",
            "gcp_credentials_json", "sql_catalog_uri", "storage_access", "readers", "glue_region",
            "glue_endpoint", "glue_account_id", "glue_skip_archive",
            "s3_endpoint", "s3_region", "s3_path_style", "s3_force_virtual_addressing", "s3_proxy_uri",
            "sse_type", "sse_kms_key_id", "aws_access_key_id", "aws_secret_access_key",
            "aws_session_token", "aws_region", "aws_profile", "parent_credential_mode", "parent_role_arn",
            "target_role_arn", "external_id", "role_session_name", "assume_role_timeout_sec", "sts_region",
            "service_account_role_arn", "same_creds_for_catalog_and_s3", "s3_access_key_id", "s3_secret_access_key",
            "s3_session_token", "format_version", "parquet_compression", "object_storage_enabled",
            "partitioned_paths", "cdc_apply_strategy", "write_metadata_delete_after_commit",
        ],
        "supports_cdc": True, "supports_incremental": True,
        "default_resource_limits": {"cpu": "1000m", "memory": "1024Mi"},
    },
    # Logins that only read query history, for the cost module.
    {
        "connector_name": "Snowflake (query history)", "connector_type": "snowflake", "category": "destination",
        "default_config": {}, "required_fields": ["account", "warehouse", "username", "password"], "optional_fields": ["role"],
        "supports_cdc": False, "supports_incremental": False, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "Databricks (query history)", "connector_type": "databricks", "category": "destination",
        "default_config": {}, "required_fields": ["host", "warehouse_id", "password"], "optional_fields": ["http_path"],
        "supports_cdc": False, "supports_incremental": False, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "Redshift cluster (query history)", "connector_type": "redshift", "category": "destination",
        "default_config": {}, "required_fields": ["host", "database", "username", "password"], "optional_fields": ["port", "ssl_ca"],
        "supports_cdc": False, "supports_incremental": False, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "Redshift Serverless (query history)", "connector_type": "redshift_serverless", "category": "destination",
        "default_config": {}, "required_fields": ["host", "database", "username", "password"], "optional_fields": ["port", "ssl_ca"],
        "supports_cdc": False, "supports_incremental": False, "default_resource_limits": _SMALL,
    },
    {
        "connector_name": "Trino (query history)", "connector_type": "trino", "category": "destination",
        "default_config": {}, "required_fields": ["host", "username"], "optional_fields": ["port", "password", "ssl_enabled"],
        "supports_cdc": False, "supports_incremental": False, "default_resource_limits": _SMALL,
    },
]
