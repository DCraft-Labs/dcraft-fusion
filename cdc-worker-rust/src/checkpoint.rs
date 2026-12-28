// Mirrors cdc-workers/cdc_worker/checkpoint.py's LocalCheckpointManager
// exactly -- same table schema, same PK, same upsert semantics -- so the
// SQLite file this writes is schema-compatible with the Python version
// (a source can be cut over from the Python worker to this one and
// resume from the same checkpoint file).
use rusqlite::Connection;
use std::collections::HashMap;
use std::sync::Mutex;

const SCHEMA: &str = "
CREATE TABLE IF NOT EXISTS checkpoints (
    source_id   TEXT    NOT NULL,
    schema_name TEXT    NOT NULL,
    table_name  TEXT    NOT NULL,
    lsn         TEXT    NOT NULL,
    updated_at  INTEGER NOT NULL DEFAULT (strftime('%s','now')),
    PRIMARY KEY (source_id, schema_name, table_name)
);
";

pub struct LocalCheckpointManager {
    conn: Mutex<Connection>,
}

impl LocalCheckpointManager {
    pub fn new(db_path: &str) -> rusqlite::Result<Self> {
        let conn = Connection::open(db_path)?;
        conn.execute_batch(SCHEMA)?;
        Ok(Self { conn: Mutex::new(conn) })
    }

    pub fn get(&self, source_id: &str, schema_name: &str, table_name: &str) -> Option<String> {
        let conn = self.conn.lock().unwrap();
        conn.query_row(
            "SELECT lsn FROM checkpoints WHERE source_id=?1 AND schema_name=?2 AND table_name=?3",
            (source_id, schema_name, table_name),
            |row| row.get(0),
        )
        .ok()
    }

    pub fn set(&self, source_id: &str, schema_name: &str, table_name: &str, lsn: &str) {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO checkpoints (source_id, schema_name, table_name, lsn)
             VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT(source_id, schema_name, table_name)
             DO UPDATE SET lsn=excluded.lsn, updated_at=strftime('%s','now')",
            (source_id, schema_name, table_name, lsn),
        )
        .expect("checkpoint set failed");
    }

    pub fn remove(&self, source_id: &str, schema_name: &str, table_name: &str) {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "DELETE FROM checkpoints WHERE source_id=?1 AND schema_name=?2 AND table_name=?3",
            (source_id, schema_name, table_name),
        )
        .expect("checkpoint remove failed");
    }

    /// `prefix` must not hold the LIKE wildcards % and _.
    pub fn remove_schemas_starting_with(&self, source_id: &str, prefix: &str) {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "DELETE FROM checkpoints WHERE source_id=?1 AND schema_name LIKE ?2",
            (source_id, format!("{prefix}%")),
        )
        .expect("checkpoint remove failed");
    }

    // Matches set_batch_atomic(): one row per (schema, table), all in a
    // single transaction. Callers dedupe to the LATEST lsn per (schema,
    // table) before calling this -- same lesson learned tonight fixing
    // the Python worker's equivalent (was doing one commit per event).
    pub fn set_batch_atomic(&self, source_id: &str, updates: &[(String, String, String)]) {
        if updates.is_empty() {
            return;
        }
        let mut conn = self.conn.lock().unwrap();
        let tx = conn.transaction().expect("begin tx");
        for (schema_name, table_name, lsn) in updates {
            tx.execute(
                "INSERT INTO checkpoints (source_id, schema_name, table_name, lsn)
                 VALUES (?1, ?2, ?3, ?4)
                 ON CONFLICT(source_id, schema_name, table_name)
                 DO UPDATE SET lsn=excluded.lsn, updated_at=strftime('%s','now')",
                (source_id, schema_name.as_str(), table_name.as_str(), lsn.as_str()),
            )
            .expect("checkpoint batch set failed");
        }
        tx.commit().expect("commit tx");
    }

    pub fn get_all_for_source(&self, source_id: &str) -> HashMap<(String, String), String> {
        let conn = self.conn.lock().unwrap();
        let mut stmt = conn
            .prepare("SELECT schema_name, table_name, lsn FROM checkpoints WHERE source_id=?1")
            .unwrap();
        let rows = stmt
            .query_map([source_id], |row| {
                Ok((
                    (row.get::<_, String>(0)?, row.get::<_, String>(1)?),
                    row.get::<_, String>(2)?,
                ))
            })
            .unwrap();
        rows.filter_map(Result::ok).collect()
    }
}
