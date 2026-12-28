import { InlineAlert } from "@/components/ui/inline-alert";
import { isMysqlType, isPostgresType } from "@/pages/connectors/components/connector-meta";

/** What the capture worker checks on a database before it can copy from it. */
function needs(type: string): string | null {
  if (isPostgresType(type))
    return [
      "PostgreSQL 13 or later. Use the primary server, not a read-only copy.",
      "wal_level = logical. Changing it needs a restart of the database.",
      "A user with the REPLICATION right that can read the tables.",
      "The user owns the tables. Otherwise an owner creates the publication first; the error message shows the command.",
      "For each table: ALTER TABLE name REPLICA IDENTITY FULL",
    ].join("\n");
  if (isMysqlType(type))
    return [
      "The binary log is on, with binlog_format = ROW and binlog_row_image = FULL.",
      "Recommended: binlog_row_metadata = FULL, so that tables can change while copying is behind.",
      "A user that can read the tables, with REPLICATION SLAVE and REPLICATION CLIENT (MariaDB 10.5 and later: BINLOG MONITOR).",
      "Keep the binary log for several days, so that nothing is lost when copying stops for a while.",
    ].join("\n");
  if (type === "mongodb")
    return [
      "A replica set or a sharded cluster. A single server cannot report its changes.",
      "A user that can read the database.",
      "To get the whole document after an update, the collections need changeStreamPreAndPostImages (MongoDB 6 or later). It is switched on for you if the user may do that.",
    ].join("\n");
  return null;
}

export function PrepareSource({ type }: { type: string }) {
  const text = needs(type);
  return (
    text && (
      <InlineAlert title="Prepare this first">
        <p className="whitespace-pre-line">{text}</p>
      </InlineAlert>
    )
  );
}
