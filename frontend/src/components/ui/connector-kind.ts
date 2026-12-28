export type ConnectorKind = "mongodb" | "postgres" | "mysql" | "iceberg" | "s3" | "redis" | "generic";

/** Map a backend connector_type string (any case/alias) to a ConnectorKind. */
export function connectorKind(type?: string | null): ConnectorKind {
  const t = (type ?? "").toLowerCase().replace(/[\s_-]+/g, "");
  if (!t) return "generic";
  if (t.includes("mongo")) return "mongodb";
  if (t.includes("postgres") || t === "pg" || t.startsWith("pg") || t.includes("psql") || t.includes("timescale"))
    return "postgres";
  if (t.includes("mysql") || t.includes("mariadb")) return "mysql";
  if (t.includes("iceberg")) return "iceberg";
  if (t.includes("redis")) return "redis";
  if (t === "s3" || t.includes("s3") || t.includes("minio") || t.includes("objectstor") || t.includes("gcs") || t.includes("blob"))
    return "s3";
  return "generic";
}

export const CONNECTOR_LABEL: Record<ConnectorKind, string> = {
  mongodb: "MongoDB",
  postgres: "PostgreSQL",
  mysql: "MySQL",
  iceberg: "Apache Iceberg",
  s3: "Object storage",
  redis: "Redis",
  generic: "Database",
};
