package main

// Sources and destinations that a comparison can read (internal/proof). lakeops never writes to
// them. Add one blank import per connector.
import (
	_ "dcraft/platform/internal/connect/bigquery"
	_ "dcraft/platform/internal/connect/clickhouse"
	_ "dcraft/platform/internal/connect/delta"
	_ "dcraft/platform/internal/connect/files"
	_ "dcraft/platform/internal/connect/kafka"
	_ "dcraft/platform/internal/connect/motherduck"
	_ "dcraft/platform/internal/connect/opensearch"
	_ "dcraft/platform/internal/connect/oracle"
	_ "dcraft/platform/internal/connect/pgvector"
	_ "dcraft/platform/internal/connect/pinecone"
	_ "dcraft/platform/internal/connect/qdrant"
	_ "dcraft/platform/internal/connect/redshift"
	_ "dcraft/platform/internal/connect/snowflake"
	_ "dcraft/platform/internal/connect/sqlserver"
)
