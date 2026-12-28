package main

// Connectors for SQL Server and Oracle. Add one blank import per connector.
import (
	_ "dcraft/platform/internal/connect/oracle"
	_ "dcraft/platform/internal/connect/sqlserver"
)
