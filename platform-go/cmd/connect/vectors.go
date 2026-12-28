package main

// Connectors for pgvector, Qdrant, OpenSearch and Pinecone. Add one blank import per connector.
import (
	_ "dcraft/platform/internal/connect/opensearch"
	_ "dcraft/platform/internal/connect/pgvector"
	_ "dcraft/platform/internal/connect/pinecone"
	_ "dcraft/platform/internal/connect/qdrant"
)
