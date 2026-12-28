# Sources and destinations

## Which worker handles what
| System | Worker |
|---|---|
| MySQL, MariaDB, PostgreSQL, MongoDB as a source | `cdc-worker-rust` |
| Iceberg v2 and v3 in any catalog | `cdc-sink-go` |
| PostgreSQL as a destination | `transform-worker` |
| Everything else | `connect`: `platform-go/cmd/connect` |

A source writes messages in event format 2 (`contract/README.md`) to Redis. The destination's type decides which
stream they go to, so every source works with every destination.

## Who builds what
| Group | Connectors (`connector_type`) | Files that belong to the group |
|---|---|---|
| Databases | `sqlserver`, `oracle` | `app/connectors/databases.py`, `cmd/connect/databases.go` |
| Streams, files | `kafka`, `kinesis`, `mqtt`, `files_s3`, `files_gcs`, `files_azure`, `files_sftp` | `app/connectors/streams.py`, `cmd/connect/streams.go` |
| Apps | `google_drive`, `sharepoint`, `box`, `confluence`, `dropbox`, `servicenow`, `entra`, `okta`, `salesforce`, `jira`, `rest`, `webhook` | `app/connectors/apps.py`, `documents.py`, `cmd/connect/apps.go` |
| Warehouses | `clickhouse`, `snowflake`, `bigquery`, `redshift`, `motherduck`, `delta`, `fabric` | `app/connectors/warehouses.py`, `cmd/connect/warehouses.go` |
| Vector stores | `pgvector`, `qdrant`, `opensearch`, `elasticsearch`, `pinecone` | `app/connectors/vectors.py`, `cmd/connect/vectors.go` |

The code of a connector is in its own folder, `platform-go/internal/connect/<connector_type>/`. Groups may share a folder
among their own connectors. The files directly in `internal/connect/` belong to the lead: ask for a change.

## Writing one
1. Describe it in the group's Python file: fields, which are `secret`, which are an `address`, what a person must prepare (`needs`).
   The console draws the form from this.
2. Write the Go folder. Call `connect.RegisterSource` or `connect.RegisterDestination` in `init`.
3. Add its blank import to the group's file in `cmd/connect/`.

### A source must
- Read the start position **before** the first load, load every table whose `Loaded` is false, then follow changes from that position.
- Forget a load of its own that was saved halfway, before the next `Save`, when `Loaded` is true for that table. The base then
  starts `Read` again and asks for a whole load: a connection joined during the old one.
- Give every `Change` a value for each of `Wanted.Keys`, also a DELETE. If the source cannot, refuse those keys with a clear error.
- Call `Schema` before the first rows of a table and when its columns change.
- Send first-load rows with `Load`, call `TableLoaded` when a table is done, and `Progress` now and then.
- Call `Save` only after everything up to that position was sent. Confirm to the source after `Save` returned.
- Use `Warn` for what a person should know but what does not stop the copy, such as a column that is not captured.
- Never skip what it cannot read, and never send half a row: return an error that says what a person can do.
- Say honestly in `live_changes` whether it sees deletes. If it does not, compare all keys from time to time, or say so in `needs`.
- Save often enough that a restart does not begin again, also during a long load.
- Without a change log, take positions from `connect.Clock`.

### A destination must
- Give the same result when a batch arrives twice. The rows must be stored when `Apply` returns.
- Decide by `Epoch` and `Pos` which change is newer, never by `TS`: the clocks differ.
- Create the table with typed columns, and add columns later without touching the rows.
- Return `BadRow` only when the destination refused the content, and `Fatal` for what waiting cannot fix.
- Implement `Eraser` if a person's rows can really be removed, old versions included. If they stay for a while, say so in `needs`.

### Both
- Errors, logs and alerts must not hold passwords or values from rows.
- Quote names. Pass values as parameters. Verify TLS certificates unless a person switched it off.
- Keep files under 500 lines. Read memory-bounded pages, never a whole table.

## Limits of the base
- Run one `connect`, or one with `CONNECT_ROLE=read` and one with `write`. Two of a kind would repeat work or change the order.
- Transform steps run in this service before a row is stored. A step it does not know is refused when the connection is saved
  (`app/connectors/steps.py`), and a row that a step cannot handle is set aside, never stored without its mask.
- Choices that end with "of this service" sign in as the service itself. They are off unless `CONNECT_OWN_IDENTITY` is on.
- A paused connection, or a table that is switched off, misses changes while other connections keep the source running. It is loaded
  again when it comes back.
- Only Iceberg destinations remove rows that a repeated load did not bring again. The others keep rows that were deleted at the source
  while nobody was reading.
- Messages that were set aside are in `fusion:connect:dead:<connection>`. Sending them again is not built.
