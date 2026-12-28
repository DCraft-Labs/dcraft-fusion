# The shared contract

Every service follows this. Change it only together with the code that depends on it.
Code: `platform-go/internal/contract`, `control-plane/app/schemas/platform.py`, `control-plane/app/models/platform.py`.
Routes: [api.md](api.md) explains the main ones, [routes.md](routes.md) lists all of them. Who builds what: [../docs/platform/BUILD_PLAN.md](../docs/platform/BUILD_PLAN.md).

## Rules we chose

These are defaults, not yet confirmed by the owner. Each can still change.

| # | Case | Rule |
|---|---|---|
| 1 | A value does not fit its column | Keep the row, leave the field empty, store the original in `_cdc_misfits`, raise an alert |
| 2 | An erased person appears again in the source | A reload never restores them. A new live change is held and raises an alert until released |
| 3 | PostgreSQL leaves unchanged large fields out of an update | Require `REPLICA IDENTITY FULL` and refuse to start without it |
| 4 | Erasure approval, legal hold release | Two different people. The database enforces it |
| 5 | A log entry cannot be read | Stop that source and raise an alert. Never skip it |

---

## 1. Event format, version 2

### What is wrong today
| Problem | Where |
|---|---|
| Position, commit time and event ID are dropped before the sink | `cdc-worker-rust/src/bridge.rs:374` |
| No column types are sent, so the sink guesses them from samples | `cdc-sink-go/infer.go` |
| Several key columns are joined into one name, `"a,b"`, which no row contains | `control-plane/app/api/internal.py`, `cdc-sink-go/scan.go` |
| Source and destination passwords travel with every message | `internal.py`, `bridge.rs:185` |
| MySQL: a changed primary key sends only the new key, so the old row stays | `mysql_connector.rs`, `UpdateRowsEvent` |
| MySQL: binary columns are turned into text, which damages them | `mysql_connector.rs`, `value_to_json` |
| MySQL: a log entry it cannot read is skipped with a warning | `mysql_connector.rs`, "binlog decode error, skipping event" |
| The fast MongoDB path builds its messages separately and never uses `CDCEvent` | `mongo_oplog/mod.rs`, `write_event` |

Because of the last point, **the contract is the message in Redis, not the Rust struct.** Both paths must produce the same message.

### The message
One message holds many events of one table.

```json
{
  "format": 2,
  "type": "cdc_transform",
  "connection_id": "7c9e6679-...",
  "source_schema": "shop",
  "source_table": "order_items",
  "dest_schema": "lake",
  "dest_table": "order_items",
  "primary_keys": ["order_id", "line_no"],
  "schema_id": 42,
  "epoch": 1,
  "safe_pos": [123, 45100, 0],
  "snapshot": false,
  "transform_steps": [],
  "events": [
    {
      "op": "UPDATE",
      "pk": {"order_id": 1001, "line_no": 2},
      "pos": [123, 45678, 0],
      "ts": 1798131600000,
      "after": {"order_id": 1001, "line_no": 2, "price": "19.90"}
    }
  ]
}
```

| Field | Rule |
|---|---|
| `primary_keys` | Always a list, in key order. Replaces `primary_key` |
| `schema_id` | Points to the column list for this table version. Sent once per message, not per event |
| `pos` | Three numbers that sort in source order (see below) |
| `epoch` | Goes up when positions stop being comparable, such as after a database failover |
| `safe_pos` | Every event up to this position was already sent before this message. Needed because the MongoDB path sends events through parallel workers, so the newest position in a message does not mean older ones have arrived. The worker already tracks this (`mongo_oplog/tracker.rs`) |
| `ts` | Commit time at the source, in milliseconds |
| `before` | Not sent by default, because the sink does not use it. Can be switched on per table |
| `event_id` | Not sent. It can be worked out from source, table, key and position, which saves space on every event |
| passwords, hosts | Never sent. The reader asks the control plane, using `connection_id`, and keeps the answer in memory |

### Message types
| `type` | Meaning |
|---|---|
| `cdc_transform` | Rows, as above |
| `snapshot_begin` | Rows of a first load follow. From here on the reader notes which keys change, so a loaded row cannot replace a newer change. May be sent again after a restart. `reload: true`: the table was loaded before, so the copy may hold rows that the source no longer has; the load brings every row that it does have |
| `snapshot_complete` | The first load has finished. `loaded: [{schema, table}]`, if sent: the source tables that this load really brought. Only their copies may lose the rows that did not come again. Without it, every table that is switched on counts as loaded |
| `replay` | Only from the control plane to the lake writer: send a message that was set aside again (`letter`, `force`) |
| `schema_change` | New `schema_id`. Sent before the first row that uses it |
| `truncate` | The source table was emptied |
| `heartbeat` | No changes, but the position moved. Needed for freshness, and so PostgreSQL can discard old log |

### Positions
| Source | `pos` | Note |
|---|---|---|
| MySQL | file number, end position, row number | One log entry can hold many rows that share a position today, so the row number is needed |
| MongoDB oplog | seconds, counter, item number | One transaction can hold many changes under one timestamp |
| MongoDB change stream | cluster time (seconds, counter), item number | The resume token cannot be sorted. Keep it only for resuming |
| PostgreSQL | commit position, change position, item number | Confirm to the database only after Redis has stored the events |
| First load | position recorded before the load began | Loaded rows always lose to a live change for the same key. Exists today in the MongoDB path |

### Rules every source must follow
1. A changed primary key becomes two events: a DELETE of the old key, then an INSERT of the new one, with the same position and different item numbers.
2. A log entry that cannot be read is never skipped quietly. It stops the source with an error (rule 5).
3. A failed read is an error, never "no more rows".
4. The saved position moves only after Redis has stored the events.
5. An incomplete row is never sent as if it were complete.

### How values are written
| Type | In the message | In Iceberg |
|---|---|---|
| Whole numbers | number | int or long; unsigned 64-bit becomes decimal(20,0) |
| Decimal | text, `"19.90"` | decimal with the source's precision |
| Date | `"2026-12-24"`, four-digit year | date |
| Date and time without a zone | `"2026-12-24T10:15:30.123456"` | timestamp |
| Date and time with a zone | the same, ending in `Z` | timestamptz |
| Time of day | `"10:15:30.123456"` | time; MySQL values outside one day become text |
| Binary | base64 text | binary |
| Nested document, list | object, array | struct, list |
| MongoDB ObjectId | 24-character text | string |

MongoDB has no fixed schema. Its worker reports the types it sees, and `schema_id` changes when a new field appears.

### Moving from version 1
The Go sink ignores **fields** it does not know, but not **message types**. A new type without events is an error, and the sink then retries that batch forever. So the order is:
1. Teach the Go sink the new types and fields, and release it first.
2. Then let the workers send them, next to the old fields.
3. Remove `primary_key`, `source` and `destination` once no reader needs them.

---

## 2. What the lake records

Each commit stores its position in the Iceberg snapshot summary: `cdc.connection`, `cdc.epoch`, `cdc.safe_pos`, `cdc.ts`. The position is the latest `safe_pos` received, never the highest event position. The sink already writes one such entry (`cdc.sink`, in `icebergw.go`, `Commit`).

- **Proof** knows that every change up to this position is in the lake, so it compares only rows that have not changed since.
- **After a restart,** some events may be written twice. Because each key is replaced, the final rows are still correct.
- No extra column is added to customer tables.

---

## 3. Shared tables in the control plane

All tables carry `bank_id` and `sub_tenant_id`, as the existing ones do (`MultiTenancyMixin`).

| Table | Main fields | Notes |
|---|---|---|
| `table_schemas` | schema_id, source, table, columns (name, type, nullable, precision), key columns, valid from position | Source of `schema_id` |
| `column_tags` | stream, column, tag, kind (email, phone, ID, name...), set by (person or detector), confirmed | A detector may suggest a tag; a person confirms it |
| `table_rules` | stream, person key column, region, retention days | The person key may differ from the primary key |
| `agents` | agent, name, responsible user, status | AI agents. People stay in `users` |
| `policies` | policy, module, scope, rule, mode (off, watch, enforce), version | One table for cost, access and region rules. Shapes: `app/schemas/platform.py` |
| `legal_holds` | hold, scope, reason, starts, ends, requested by, approved by | Checked before every erasure |
| `erasure_requests` | request, person (encrypted), status, deadline, result | The person's ID is wiped when the request closes |
| `suppressed_people` | connection, person key hash, person column, sources (source, table, field), erased at position, release asked for by, released by | The "do not load again" list. Two people release an entry |
| `known_copies` | destination, table, connection, last seen, gone (by whom, when, note) | Every table that ever got rows, also of connections that are deleted, so that an erasure finds it or names it |
| `lake_table_stats` | size, files, health, column bytes, partition sizes | Partition values can be personal. Keep them only for date, time and bucket partitions, or when a person tagged the column `none` |
| `key_references` | key, provider, address in the customer's key service, purpose | Never the key itself |
| `evidence` | see section 4 | |

**Reuse:** `User`, `Role`, `Permission` (`app/models/auth.py`), `Stream.primary_keys`, `SchemaChangeEvent`, `DQPolicy`.

### "Do not load again"
- The check happens **in the Go sink**, before writing. That one place covers every source, first load and replay.
- Person IDs are stored as HMAC-SHA256 (hex) of the trimmed, lower-case text value, using the key in `PERSON_HASH_KEY`. The control plane, the sink and `lakeops` must all produce the same hash. A plain hash of a phone number could be guessed.
- Tables with no erased people skip the check, so they lose no speed.

---

## 4. Evidence ledger

A new table. `audit_logs` stays for logins and settings.

| Field | Meaning |
|---|---|
| `seq` | Counter per customer, no gaps |
| `at`, `actor` | When, and which person or service |
| `kind` | `commit`, `compaction`, `proof`, `erasure`, `hold`, `policy_change`, `query_decision` |
| `subject` | Table, request or policy it concerns |
| `body` | Facts such as counts, file lists and snapshot IDs. **Never personal data**. Job results are copied here, so they must hold none either |
| `prev_hash`, `hash` | Each entry includes the hash of the one before it |

**Rules**
- The database itself refuses edits and deletes. Today only the application code does that for `audit_logs`.
- The latest hash is regularly copied to storage the customer controls, so we could not rewrite history unnoticed.
- Query decisions are summed per minute. Blocked queries are kept one by one.
- Don't copy how `record_audit` saves: it calls `db.commit()` on the caller's session, which also commits the caller's unfinished work.

---

## 5. Policy service

`platform-go/cmd/policyd`. The question and answer types are in `platform-go/internal/contract/policy.go`.

| Caller | Route | Decides on | If the service is away |
|---|---|---|---|
| QueryFlux guard (`http_webhook`): has the SQL text, no table list | `POST /v1/queryflux/guard` | cost | query runs (`fail_behavior: allow`) |
| QueryFlux access (`provider: opa`): has tables and columns, no SQL | `POST /v1/data/queryflux/access` | access, residency | query is refused (`failOpen: false`) |
| agentgateway (ExtMCP over gRPC) | port 8182 | access, residency | tool call is refused (`failureMode: failClosed`) |
| Tests and our own services | `POST /v1/decide` | all three | caller decides |
| Trying a rule, reports | `POST /v1/check`: same answer, nothing recorded | all three | caller decides |

- Every caller sends `Authorization: Bearer <POLICYD_TOKEN>`.
- Identify people and agents only by claims from the checked sign-in token. QueryFlux's `user` field is whatever the client wrote in a header, so it is never used. No verified identity means refused for access and residency.
- SQL that reads files or table functions names no table, so the access hook is never asked. The gateway must block it.
- The strictest enforced policy wins. Masks and row filters from different policies add up.
- `watch` records what would have happened and lets the query run.
- Module options (engine regions, engine prices) arrive in the bundle as `options.<module>`.
- An access rule with effect `allow` is evaluated on every engine; its evaluator checks `scope.engines` itself.
- Rules, tags and table sizes are held in memory. Evaluators do no network or disk work.
- A caller we do not know is refused by access and residency policies.
- Roles come from our own records, never from the question.
- An untagged column is "not checked". Show it as such; never call it safe.
- If the control plane is away, the last rules stay in use for `POLICY_MAX_AGE` (one hour).

---

## 6. How we test the contract

1. **Round trip:** one table per launch source with every type in section 1, a two-column key, an empty value, a very large number and non-English text. Compare source and lake.
2. **Same output:** the MongoDB oplog and change-stream paths give the same message for the same change, apart from position details.
3. **Changed key:** the old row is gone and the new row is present.
4. **Unreadable entry:** the source stops and shows an error.
5. **Replay:** stop the sink after a commit but before it confirms to Redis. The batch arrives twice and the final rows are correct.
6. **Parallel workers:** hold back one worker. `safe_pos` must not move past its unsent events.
7. **No secrets:** search Redis for the test password. It must not be there.
8. **Old and new together:** version 1 and version 2 messages in one stream both work.
9. **Ledger:** change one entry directly in the database. The database refuses, and a check of the hashes finds any forced change.
10. **Suppression:** erase a person, reload the table, and confirm they do not return.
11. **Speed:** compare version 2 with version 1 on the same machine. Report the difference before accepting it.
