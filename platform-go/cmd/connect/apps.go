package main

// Connectors for business applications and directories of people. Add one blank import per connector.
import (
	_ "dcraft/platform/internal/connect/box"
	_ "dcraft/platform/internal/connect/confluence"
	_ "dcraft/platform/internal/connect/dropbox"
	_ "dcraft/platform/internal/connect/entra"
	_ "dcraft/platform/internal/connect/google_drive"
	_ "dcraft/platform/internal/connect/hubspot"
	_ "dcraft/platform/internal/connect/jira"
	_ "dcraft/platform/internal/connect/mcp_tool"
	_ "dcraft/platform/internal/connect/netsuite"
	_ "dcraft/platform/internal/connect/notion"
	_ "dcraft/platform/internal/connect/okta"
	_ "dcraft/platform/internal/connect/rest"
	_ "dcraft/platform/internal/connect/salesforce"
	_ "dcraft/platform/internal/connect/sap"
	_ "dcraft/platform/internal/connect/servicenow"
	_ "dcraft/platform/internal/connect/sharepoint"
	_ "dcraft/platform/internal/connect/stripe"
	_ "dcraft/platform/internal/connect/webhook"
)
