package main

// Connectors for warehouses and Delta Lake. Add one blank import per connector.
import (
	_ "dcraft/platform/internal/connect/bigquery"
	_ "dcraft/platform/internal/connect/clickhouse"
	_ "dcraft/platform/internal/connect/delta"
	_ "dcraft/platform/internal/connect/motherduck"
	_ "dcraft/platform/internal/connect/redshift"
	_ "dcraft/platform/internal/connect/snowflake"
)
