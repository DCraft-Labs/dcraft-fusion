// Checks and prepares the database: settings, tables, publication and replication slot.
//
// The slot is never dropped here. It makes the server keep the log this worker has not read
// yet, and without it those changes would be gone.
use super::catalog::quoted;
use super::client::Client;
use crate::position::SourceError;
use postgres_protocol::escape::escape_literal;
use sha2::{Digest, Sha256};
use std::collections::HashSet;

pub type TableName = (String, String);

const MIN_VERSION: u32 = 130_000;

/// The name of a source's slot and publication: at most 63 of a-z, 0-9 and _. The control plane
/// drops them by this name: keep `slots_of` in services/platform/capture_server.py the same.
pub fn object_name(source_id: &str) -> String {
    let plain: String = source_id.to_lowercase().chars().map(|c| if c.is_ascii_alphanumeric() { c } else { '_' }).collect();
    let name = format!("fusion_rs_{plain}");
    if name.len() <= 63 { name } else { format!("fusion_rs_{}", &hex::encode(Sha256::digest(source_id.as_bytes()))[..40]) }
}

/// A log position as PostgreSQL writes it: `16/B374D848`.
pub fn parse_lsn(text: &str) -> Option<u64> {
    let (high, low) = text.split_once('/')?;
    Some(u64::from(u32::from_str_radix(high, 16).ok()?) << 32 | u64::from(u32::from_str_radix(low, 16).ok()?))
}

pub fn format_lsn(lsn: u64) -> String {
    format!("{:X}/{:X}", lsn >> 32, lsn & 0xFFFF_FFFF)
}

pub fn check_server(client: &mut Client) -> Result<(), SourceError> {
    let what = "read the server's settings";
    let version: u32 = client.value(what, "SHOW server_version_num")?.parse().unwrap_or(0);
    if version < MIN_VERSION {
        return Err(SourceError::Stop(format!("PostgreSQL {} is too old: version 13 or later is needed", version / 10_000)));
    }
    let level = client.value(what, "SHOW wal_level")?;
    if level != "logical" {
        return Err(SourceError::Stop(format!("the server has wal_level='{level}', but copying changes needs wal_level='logical' (and a restart of the server)")));
    }
    if client.value(what, "SELECT pg_catalog.pg_is_in_recovery()")? == "t" {
        return Err(SourceError::Stop("this server is a read-only standby. Point the source to the primary server".to_string()));
    }
    Ok(())
}

/// The server's identity, its timeline and the end of its log.
pub fn identify(client: &mut Client) -> Result<(String, String, u64), SourceError> {
    let row = client.rows("identify the server", "IDENTIFY_SYSTEM")?.into_iter().next().unwrap_or_default();
    match (row.first().cloned().flatten(), row.get(1).cloned().flatten(), row.get(2).cloned().flatten().and_then(|l| parse_lsn(&l))) {
        (Some(system), Some(timeline), Some(end)) => Ok((system, timeline, end)),
        _ => Err(SourceError::Retry("identify the server: the server gave no answer".to_string())),
    }
}

fn name_list(tables: &[TableName]) -> String {
    let names: Vec<String> = tables.iter().map(|(s, t)| format!("({}, {})", escape_literal(s), escape_literal(t))).collect();
    names.join(", ")
}

/// Refuses tables whose changes would not hold complete rows. Returns the partitioned ones.
pub fn check_tables(client: &mut Client, tables: &[TableName]) -> Result<HashSet<TableName>, SourceError> {
    // For a partitioned table the setting of the table and of each partition matter.
    let sql = format!(
        "SELECT n.nspname, c.relname, c.relkind, c.relpersistence, \
           (SELECT string_agg(l.oid::regclass::text, ', ') \
            FROM (SELECT c.oid AS id UNION SELECT p.relid::oid FROM pg_catalog.pg_partition_tree(c.oid) p) part \
            JOIN pg_catalog.pg_class l ON l.oid = part.id WHERE l.relreplident <> 'f') \
         FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace \
         WHERE (n.nspname, c.relname) IN ({})",
        name_list(tables)
    );
    let rows = client.rows("check the tables", &sql)?;
    let (mut found, mut partitioned, mut not_full, mut unfit) = (HashSet::new(), HashSet::new(), Vec::new(), Vec::new());
    for row in rows {
        let text = |i: usize| row.get(i).cloned().flatten().unwrap_or_default();
        let name = (text(0), text(1));
        match (text(2).as_str(), text(3).as_str()) {
            ("r", "p") => {}
            ("p", "p") => {
                partitioned.insert(name.clone());
            }
            _ => unfit.push(format!("{}.{}", name.0, name.1)),
        }
        not_full.extend(row.get(4).cloned().flatten());
        found.insert(name);
    }
    let missing: Vec<String> = tables.iter().filter(|t| !found.contains(*t)).map(|(s, t)| format!("{s}.{t}")).collect();
    if !missing.is_empty() {
        return Err(SourceError::Stop(format!("these tables do not exist: {}", missing.join(", "))));
    }
    if !unfit.is_empty() {
        return Err(SourceError::Stop(format!("only ordinary logged tables can be copied, not views, foreign or unlogged tables: {}", unfit.join(", "))));
    }
    if !not_full.is_empty() {
        return Err(SourceError::Stop(format!(
            "the log of these tables leaves values out of updates and deletes: {}. Run ALTER TABLE <name> REPLICA IDENTITY FULL for each of them",
            not_full.join(", ")
        )));
    }
    Ok(partitioned)
}

/// Makes sure the publication holds exactly these tables. Returns those it did not hold before.
pub fn publish(client: &mut Client, name: &str, tables: &[TableName], partitioned: &HashSet<TableName>) -> Result<Vec<TableName>, SourceError> {
    const OPTIONS: &str = "(publish = 'insert, update, delete, truncate', publish_via_partition_root = true)";
    let clause = |tables: &[TableName]| {
        let names = tables.iter().map(|t| format!("{}{}", if partitioned.contains(t) { "" } else { "ONLY " }, quoted(&t.0, &t.1)));
        names.collect::<Vec<_>>().join(", ")
    };
    let explain = |e: SourceError| match e {
        SourceError::Stop(e) => SourceError::Stop(format!(
            "{e}. The user of this source must own the tables and may need the right to create in the database; or an owner prepares it with: CREATE PUBLICATION {name} FOR TABLE {} WITH {OPTIONS}",
            clause(tables)
        )),
        retry => retry,
    };
    let sql = format!("SELECT puballtables, pubinsert AND pubupdate AND pubdelete AND pubtruncate AND pubviaroot FROM pg_catalog.pg_publication WHERE pubname = '{name}'");
    let Some(row) = client.rows("read the publication", &sql)?.into_iter().next() else {
        client.run("create the publication", &format!("CREATE PUBLICATION {name} FOR TABLE {} WITH {OPTIONS}", clause(tables))).map_err(explain)?;
        return Ok(tables.to_vec());
    };
    let is = |i: usize| row.get(i).cloned().flatten().as_deref() == Some("t");
    if !is(1) {
        client.run("change the publication", &format!("ALTER PUBLICATION {name} SET {OPTIONS}")).map_err(explain)?;
    }
    if is(0) {
        return Ok(Vec::new());
    }
    let sql = format!(
        "SELECT n.nspname, c.relname FROM pg_catalog.pg_publication p JOIN pg_catalog.pg_publication_rel r ON r.prpubid = p.oid \
         JOIN pg_catalog.pg_class c ON c.oid = r.prrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE p.pubname = '{name}'"
    );
    let rows = client.rows("read the publication", &sql)?;
    let held: HashSet<TableName> = rows.into_iter().filter_map(|row| Some((row.first()?.clone()?, row.get(1)?.clone()?))).collect();
    let added: Vec<TableName> = tables.iter().filter(|t| !held.contains(*t)).cloned().collect();
    if !added.is_empty() {
        client.run("add tables to the publication", &format!("ALTER PUBLICATION {name} ADD TABLE {}", clause(&added))).map_err(explain)?;
    }
    let wanted: HashSet<&TableName> = tables.iter().collect();
    let extra: Vec<String> = held.iter().filter(|t| !wanted.contains(t)).map(|(s, t)| quoted(s, t)).collect();
    if !extra.is_empty() {
        // Only saves traffic: the reader ignores tables that are not assigned.
        if let Err(e) = client.run("remove tables from the publication", &format!("ALTER PUBLICATION {name} DROP TABLE {}", extra.join(", "))) {
            log::warn!("publication {name}: {e}");
        }
    }
    Ok(added)
}

/// Where the slot begins, if there is one: everything before was confirmed as stored.
pub fn find_slot(client: &mut Client, name: &str) -> Result<Option<u64>, SourceError> {
    let sql = format!("SELECT plugin, database = pg_catalog.current_database(), wal_status, confirmed_flush_lsn FROM pg_catalog.pg_replication_slots WHERE slot_name = '{name}'");
    let Some(row) = client.rows("read the replication slot", &sql)?.into_iter().next() else {
        return Ok(None);
    };
    let text = |i: usize| row.get(i).cloned().flatten();
    if text(0).as_deref() != Some("pgoutput") || text(1).as_deref() != Some("t") {
        return Err(SourceError::Stop(format!("the replication slot {name} belongs to another database or another program")));
    }
    match text(2).as_deref() {
        Some("lost") => {
            return Err(SourceError::Unreadable(format!(
                "the server has deleted log that the replication slot {name} still needed (max_slot_wal_keep_size), so changes are lost. Start over with CDC_RELOAD_SOURCES"
            )));
        }
        Some("unreserved") => log::warn!("replication slot {name} is about to lose log it still needs: the reader is too far behind for max_slot_wal_keep_size"),
        _ => {}
    }
    match text(3).as_deref().and_then(parse_lsn) {
        Some(confirmed) => Ok(Some(confirmed)),
        None => Err(SourceError::Retry(format!("the replication slot {name} is still being created"))),
    }
}

/// Drops the slot if there is one. `find_slot` tells first whether it is ours.
pub fn drop_slot(client: &mut Client, name: &str) -> Result<(), SourceError> {
    let sql = format!(
        "SELECT pg_catalog.pg_drop_replication_slot(slot_name) FROM pg_catalog.pg_replication_slots WHERE slot_name = '{name}' AND plugin = 'pgoutput' AND database = pg_catalog.current_database()"
    );
    client.rows("drop the old replication slot", &sql).map(|_| ())
}

/// Creates the slot. Waits for the transactions that are open now. With `export`, also returns
/// a snapshot of the data at exactly the slot's first position; it lasts until the next command
/// on this connection.
pub fn create_slot(client: &mut Client, name: &str, export: bool) -> Result<(u64, Option<String>), SourceError> {
    let snapshot = if export { "EXPORT_SNAPSHOT" } else { "NOEXPORT_SNAPSHOT" };
    log::info!("creating the replication slot {name}; this waits until the transactions that are open now have ended");
    let sql = format!("CREATE_REPLICATION_SLOT {name} LOGICAL pgoutput {snapshot}");
    let row = client.rows("create the replication slot", &sql)?.into_iter().next().unwrap_or_default();
    let start = row.get(1).cloned().flatten().and_then(|l| parse_lsn(&l));
    let start = start.ok_or_else(|| SourceError::Retry("create the replication slot: the server gave no position".to_string()))?;
    Ok((start, row.get(2).cloned().flatten()))
}
