# All routes

Made by `scripts/list_routes.py`. Do not edit it by hand. Paths start with `/api/v1`; `api.md` explains the main ones.
"–" means that the route itself asks for no sign-in: it is public or checks the caller in its own code.

## root

| Route | Needs | What it does |
|---|---|---|
| `GET /` | – | API root |

## access

| Route | Needs | What it does |
|---|---|---|
| `POST /access/check` | signed in | Ask the policy service what would happen. Nothing is recorded. |
| `GET /access/decisions` | `platform:write` | What each rule decided, per minute. ``target`` is known only for what was blocked. |
| `GET /access/findings` | signed in | list_findings |
| `POST /access/findings/refresh` | `platform:write` | Run the permission-leak report now. |
| `POST /access/findings/{finding_id}/resolve` | `platform:write` | resolve_finding |
| `GET /access/log` | `platform:write` | Newest first. ``about`` is part of a tool's name or a whole table. |
| `GET /access/log/export` | `platform:write` | All matching calls as CSV. That somebody took them is itself recorded. |
| `GET /access/scans` | signed in | Every table we copy, when it was last scanned, and why not when it was not. |
| `POST /access/scans` | `platform:write` | Look for personal data in a sample of the table and suggest column tags. |
| `GET /access/summary` | signed in | summary |
| `GET /access/tokens` | signed in | Tokenised columns, who may turn tokens back, and what was asked. Without values and without tokens. |
| `POST /access/tokens/make` | signed in | To look for a value in a tokenised column. |
| `POST /access/tokens/open` | signed in | ``values`` is null while another person has to approve; null inside the list: not a token of this customer. |
| `POST /access/tokens/openings/{ident}/decision` | `platform:write` | decide |
| `POST /access/tokens/openings/{ident}/open` | signed in | Shows the values once. |
| `DELETE /access/tokens/people/{user_id}` | `platform:write` | end_person |
| `PUT /access/tokens/people/{user_id}` | `platform:write` | let_person |
| `GET /access/tools` | `platform:write` | The tools, prompts and greetings that agents were shown. What waits for a person comes first. |
| `DELETE /access/tools/{pin_id}` | `platform:write` | Take it off the list, for a tool that is gone. When it is seen again, it counts as new. |
| `GET /access/tools/{pin_id}` | `platform:write` | The approved text and the one that was seen last. |
| `POST /access/tools/{pin_id}/decision` | `platform:write` | Approve or refuse the text that was seen last. |

## alerts

| Route | Needs | What it does |
|---|---|---|
| `GET /alerts` | signed in | list_alerts |
| `GET /alerts/channels` | signed in | list_notification_channels |
| `POST /alerts/channels` | `alerts:create` | create_notification_channel |
| `DELETE /alerts/channels/{channel_id}` | `alerts:delete` | delete_notification_channel |
| `GET /alerts/channels/{channel_id}` | signed in | get_notification_channel |
| `PATCH /alerts/channels/{channel_id}` | `alerts:update` | update_notification_channel |
| `GET /alerts/channels/{channel_id}/deliveries` | signed in | The latest messages of this channel, with what went wrong. |
| `POST /alerts/channels/{channel_id}/test` | `alerts:create` | Send a real message through the channel, the same way an alert is sent. |
| `GET /alerts/escalations` | signed in | list_escalations |
| `POST /alerts/escalations` | `alerts:create` | create_escalation |
| `DELETE /alerts/escalations/{escalation_id}` | `alerts:delete` | delete_escalation |
| `PUT /alerts/escalations/{escalation_id}` | `alerts:update` | change_escalation |
| `GET /alerts/rules` | signed in | list_alert_rules |
| `POST /alerts/rules` | `alerts:create` | create_alert_rule |
| `POST /alerts/rules/test` | `alerts:create` | Measure a condition now, without saving a rule or raising an alert. |
| `DELETE /alerts/rules/{rule_id}` | `alerts:delete` | The rule is no longer checked. Its alerts stay. |
| `GET /alerts/rules/{rule_id}` | signed in | get_alert_rule |
| `PATCH /alerts/rules/{rule_id}` | `alerts:update` | update_alert_rule |
| `GET /alerts/rules/{rule_id}/evaluations` | signed in | list_rule_evaluations |
| `GET /alerts/severities` | signed in | severity_rule |
| `GET /alerts/suppressions` | signed in | list_alert_suppressions |
| `POST /alerts/suppressions` | `alerts:create` | create_alert_suppression |
| `DELETE /alerts/suppressions/{suppression_id}` | `alerts:delete` | delete_alert_suppression |
| `PATCH /alerts/suppressions/{suppression_id}` | `alerts:update` | update_alert_suppression |
| `GET /alerts/{alert_id}` | signed in | get_alert |
| `POST /alerts/{alert_id}/acknowledge` | `alerts:update` | acknowledge_alert |
| `GET /alerts/{alert_id}/deliveries` | signed in | Who was told about this alert, and what is still being tried. |
| `GET /alerts/{alert_id}/history` | signed in | get_alert_history |
| `GET /alerts/{alert_id}/incident` | signed in | What explains this alert or what it explains, and what happened when. |
| `POST /alerts/{alert_id}/resolve` | `alerts:update` | resolve_alert |

## auth

| Route | Needs | What it does |
|---|---|---|
| `POST /auth/change-password` | signed in | Change current user password |
| `POST /auth/login` | – | Login with username/email and password |
| `POST /auth/logout` | signed in | Logout user and revoke refresh token |
| `GET /auth/me` | signed in | Get current authenticated user information |
| `PATCH /auth/me` | signed in | Update current user profile |
| `POST /auth/refresh` | – | Refresh access token using refresh token |
| `POST /auth/register` | – | Register a new user. |
| `PATCH /auth/users/{user_id}/customer` | superuser | Say which customer an account belongs to. Superusers only; without a customer an account sees nothing. |
| `PATCH /auth/users/{user_id}/email` | signed in | Give a user another email address. Administrators only. |

## capture

| Route | Needs | What it does |
|---|---|---|
| `GET /capture/columns/left-out` | `connections:read` | left_out |
| `GET /capture/columns/possible` | `connections:read` | possible |
| `GET /capture/connections/{connection_id}/columns` | `connections:read` | Tables with a choice of columns. Tables that copy every column are not listed. |
| `POST /capture/connections/{connection_id}/copy-again` | `connections:update` | Starts the next full copy. Rows that are gone at the source leave the copy at its end. |
| `GET /capture/connections/{connection_id}/holds` | `connections:read` | list_holds |
| `POST /capture/connections/{connection_id}/holds/{hold_id}` | `connections:update` | decide |
| `GET /capture/connections/{connection_id}/mode` | `connections:read` | read_mode |
| `PUT /capture/connections/{connection_id}/mode` | `connections:update` | change_mode |
| `GET /capture/connections/{connection_id}/outbox` | `connections:read` | Tables of a connection that are read as events, or can be. |
| `POST /capture/connections/{connection_id}/reload` | `connections:update` | Loads some tables again, or the rows of one table with their key in a range. Everything else goes on. |
| `DELETE /capture/connections/{connection_id}/streams/{stream_id}/outbox` | `connections:update` | The outbox table is copied as a table again. The event tables stay, and stay known to erasure. |
| `PUT /capture/connections/{connection_id}/streams/{stream_id}/outbox` | `connections:update` | Reads a table as events: each new row goes to the table of its kind. |
| `GET /capture/modes/possible` | `connections:read` | modes_possible |
| `GET /capture/slots` | `connections:read` | Slots that exist or existed, the ones that hold back the most log first. |
| `GET /capture/sources/{source_id}/reading` | `sources:read` | read_settings |
| `PUT /capture/sources/{source_id}/reading` | `sources:update` | change_settings |
| `POST /capture/sources/{source_id}/table-checks` | `sources:read` | Says which of these tables would stop the source, before they are copied. Changes nothing. |
| `POST /capture/ssh-host-key` | signed in | read_host_key |
| `GET /capture/ssh-tunnel` | signed in | tunnel_possible |

## connect

| Route | Needs | What it does |
|---|---|---|
| `POST /connect/check` | signed in | check_settings |
| `GET /connect/connections/{connection_id}/copy` | signed in | copy_state |
| `POST /connect/destinations` | `destinations:create` | create_destination |
| `PATCH /connect/destinations/{destination_id}` | `destinations:update` | update_destination |
| `POST /connect/destinations/{destination_id}/check` | `destinations:update` | check_destination |
| `POST /connect/destinations/{destination_id}/move` | `destinations:update` | Its tables are loaded again. Rows that are gone at the source are then removed, also rows that another program wrote. |
| `GET /connect/destinations/{destination_id}/writer` | signed in | writer_of |
| `GET /connect/directories` | `sources:read` | list_directories |
| `PUT /connect/directories/{source_id}` | `platform:write` | use_directory |
| `POST /connect/directories/{source_id}/who` | `sources:update` | who |
| `POST /connect/preview` | `connections:update` | Reads up to 100 rows of the source table and sends them through the program that would write them. |
| `POST /connect/sources` | `sources:create` | create_source |
| `PATCH /connect/sources/{source_id}` | `sources:update` | update_source |
| `GET /connect/sources/{source_id}/address` | `sources:read` | webhook_address |
| `GET /connect/sources/{source_id}/rights` | `sources:read` | rights |
| `GET /connect/types` | signed in | list_types |

## connections

| Route | Needs | What it does |
|---|---|---|
| `GET /connections` | signed in | List all connections for the current tenant |
| `POST /connections` | `connections:create` | Create a new connection between source and destination |
| `DELETE /connections/{connection_id}` | `connections:delete` | Delete connection (soft delete) |
| `GET /connections/{connection_id}` | signed in | Get connection details by ID |
| `PATCH /connections/{connection_id}` | `connections:update` | Update connection configuration |
| `POST /connections/{connection_id}/activate` | `connections:update` | Activate connection and start syncing |
| `GET /connections/{connection_id}/activity` | signed in | Per-minute inserts/updates/deletes, per-table last hour and recent commits, as last reported by the sink. |
| `POST /connections/{connection_id}/admission-confirm` | `connections:create` | Atomically reserves the transient initial-load capacity for the chosen mode (Redis Lua EVAL — check-then-reserve in one step, so two concurrent confirms racing  |
| `POST /connections/{connection_id}/admission-preview` | `connections:read` | Given the connection's selected tables (after the table-selection step in the create wizard), returns the tier, an ETA per speed mode, and which modes actually  |
| `GET /connections/{connection_id}/events` | signed in | Schema changes, alerts, initial load, the sink's last error and connection actions, newest first. |
| `GET /connections/{connection_id}/initial-load/progress` | signed in | v1.2.29 Task 3: real-time initial-load progress + ETA. Aggregates the per-partition ``initial_load_checkpoints`` rows for the connection and returns: |
| `GET /connections/{connection_id}/initial-load/status` | signed in | How far the first load of a connection is. The UI polls this after a reload. |
| `POST /connections/{connection_id}/pause` | `connections:update` | Pause connection (stop streaming) |
| `POST /connections/{connection_id}/resume` | `connections:update` | Resume paused connection |
| `POST /connections/{connection_id}/retry-initial-load` | `connections:update` | Load the tables of a connection again. |
| `GET /connections/{connection_id}/runs` | signed in | The connection's first load with its tables, as a list of one entry; empty before it starts. |
| `GET /connections/{connection_id}/stats` | signed in | What the workers last reported for this connection. ``null`` means not reported. |
| `GET /connections/{connection_id}/streams` | signed in | List streams for a connection (paginated). |
| `POST /connections/{connection_id}/streams` | `connections:update` | Add a new stream to connection |
| `DELETE /connections/{connection_id}/streams/{stream_id}` | `connections:update` | Delete stream from connection |
| `PATCH /connections/{connection_id}/streams/{stream_id}` | `connections:update` | Update stream configuration |
| `GET /connections/{connection_id}/table-checks` | signed in | get_table_checks |
| `PUT /connections/{connection_id}/table-checks/limits` | `connections:update` | Replaces what was set for this table. The next check, within a minute or two, uses it. |
| `POST /connections/{connection_id}/table-checks/links` | `connections:update` | Say which table columns of a table point at. |
| `PUT /connections/{connection_id}/table-checks/links/{link_id}` | `connections:update` | "checked": this is a link, tell me when rows break it. "refused": it is none, stop looking. |
| `POST /connections/{connection_id}/table-checks/values/look` | `connections:update` | Look at some rows of the source for values that seem wrong. Nothing of them is kept. |
| `PUT /connections/{connection_id}/table-checks/values/normal` | `connections:update` | "That is normal": this column is not reported for this any more, until somebody takes it back. |
| `POST /connections/{connection_id}/table-checks/values/rule` | `platform:write` | Make the data contract of the table keep such values out, with a warning. |
| `POST /connections/{connection_id}/trigger-sync` | `connections:update` | Ask the capture workers to pick this connection up again. Nothing is copied twice. |

## connector-definitions

| Route | Needs | What it does |
|---|---|---|
| `GET /connector-definitions` | signed in | List all available connector definitions. |
| `GET /connector-definitions/{connector_id}` | signed in | Get detailed connector definition including configuration schema. |
| `GET /connector-definitions/{connector_id}/usage` | signed in | Get list of sources and destinations using this connector. |

## contracts

| Route | Needs | What it does |
|---|---|---|
| `GET /contracts` | signed in | list_contracts |
| `GET /contracts/for-table/{stream_id}` | signed in | for_table |
| `PUT /contracts/for-table/{stream_id}` | `platform:write` | save |
| `POST /contracts/transform-checks` | `connections:update` | check |
| `POST /contracts/transform-checks/{check_id}/confirm` | `connections:update` | confirm |
| `DELETE /contracts/{contract_id}` | `platform:write` | remove |
| `GET /contracts/{contract_id}` | signed in | one |
| `POST /contracts/{contract_id}/decide` | `platform:write` | decide |
| `GET /contracts/{contract_id}/export` | signed in | export |
| `GET /contracts/{contract_id}/versions` | signed in | versions |

## cost

| Route | Needs | What it does |
|---|---|---|
| `GET /cost/bills` | signed in | bills |
| `POST /cost/bills` | `platform:write` | The first reading starts within a minute. |
| `DELETE /cost/bills/{bill_id}` | `platform:write` | Also removes what was read from it. |
| `POST /cost/bills/{bill_id}/read` | `platform:write` | read_now |
| `PUT /cost/bills/{bill_id}/secret` | `platform:write` | For a key or signature that ran out. What was read before stays. |
| `GET /cost/decisions` | `platform:write` | decisions |
| `GET /cost/engines` | signed in | engines |
| `POST /cost/estimate` | signed in | estimate |
| `GET /cost/focus` | signed in | One month as CSV in the FOCUS format. ``/focus/metadata`` belongs to it. |
| `GET /cost/focus/metadata` | signed in | focus_metadata |
| `GET /cost/idle` | signed in | idle |
| `POST /cost/imports` | `platform:write` | start_import |
| `GET /cost/logins` | signed in | logins |
| `PUT /cost/logins/{destination_id}` | `platform:write` | set_login |
| `GET /cost/logins/{destination_id}/controls` | `platform:write` | The warehouse's own limits, as commands for its administrator. Nothing is run. |
| `GET /cost/logins/{destination_id}/own-limits` | `platform:write` | Asks the warehouse now which of its own limits are in force. Changes nothing there. |
| `GET /cost/refusals` | `platform:write` | The newest refused queries with the reason that was given. |
| `GET /cost/shortcuts` | signed in | What was answered without Trino, and which queries could be. |
| `POST /cost/shortcuts/{fingerprint}/watch-again` | `platform:write` | Forget the comparisons of one query, so that it is watched from the start. |
| `GET /cost/stops` | signed in | stops |
| `GET /cost/summary` | signed in | summary |
| `GET /cost/teams` | signed in | teams |
| `POST /cost/teams` | `platform:write` | add_team |
| `DELETE /cost/teams/{team_id}` | `platform:write` | delete_team |
| `PUT /cost/teams/{team_id}` | `platform:write` | set_team |
| `GET /cost/tokens` | signed in | What language models used and cost, per model, caller and team. |
| `GET /cost/transfers` | signed in | What moving data cost: per kind, per connection where a bill tells it, and the rest. |
| `GET /cost/waste` | signed in | waste |

## destinations

| Route | Needs | What it does |
|---|---|---|
| `GET /destinations` | signed in | List all destinations for the current tenant |
| `POST /destinations` | `destinations:create` | Create a new destination configuration |
| `DELETE /destinations/{destination_id}` | `destinations:delete` | Delete destination (soft delete) |
| `GET /destinations/{destination_id}` | signed in | Get destination details by ID |
| `PATCH /destinations/{destination_id}` | `destinations:update` | Update destination configuration |
| `GET /destinations/{destination_id}/stats` | signed in | Get destination usage statistics |
| `POST /destinations/{destination_id}/test-connection` | `destinations:create` or `destinations:update` | Test destination connectivity |
| `POST /destinations/{destination_id}/validate-write-permissions` | `destinations:create` or `destinations:update` | Validate destination has write permissions |

## dlq

| Route | Needs | What it does |
|---|---|---|
| `GET /dlq` | `connections:read` | overview |
| `GET /dlq/{connection_id}` | `connections:read` | detail |
| `GET /dlq/{connection_id}/changes` | `connections:read` | Each message by itself, oldest first. |
| `POST /dlq/{connection_id}/changes/discard` | `connections:update` | discard_changes |
| `POST /dlq/{connection_id}/changes/replay` | `connections:update` | The writer does the work. A message leaves the list once its rows are written, or when newer ones already are. |
| `DELETE /dlq/{connection_id}/loads/{task_id}` | `connections:update` | discard_load |
| `POST /dlq/{connection_id}/loads/{task_id}/retry` | `connections:update` | retry_load |

## docs

| Route | Needs | What it does |
|---|---|---|
| `GET /docs` | – | docs_redirect |

## health

| Route | Needs | What it does |
|---|---|---|
| `GET /health` | – | Basic health check |
| `GET /health/live` | – | Kubernetes liveness probe |
| `GET /health/ready` | – | Kubernetes readiness probe. Without the database nothing works. Without Redis the console still does. |

## internal

| Route | Needs | What it does |
|---|---|---|
| `POST /internal/access/log` | worker secret | add_log |
| `POST /internal/access/suggestions` | worker secret | store_suggestions |
| `POST /internal/access/tokens/key` | worker secret | Also while the access module is off: a column must not become readable because somebody switched a module off. |
| `POST /internal/access/tools` | worker secret | add_seen |
| `POST /internal/checkpoints/batch` | worker secret | Accept a batch of checkpoint records from a CDC worker and upsert them into the `checkpoint_state` table. |
| `GET /internal/checkpoints/{source_id}` | worker secret | Return a dict of {"{schema_name}.{table_name}": lsn} for the given source_id. Workers call this on startup to resume from the last committed position. |
| `POST /internal/connect/connections/{connection_id}/reloaded` | worker secret | reloaded |
| `GET /internal/connect/connections/{connection_id}/tables` | worker secret | tables_to_write |
| `GET /internal/connect/destinations/{connection_id}` | worker secret | destination_to_write |
| `GET /internal/connect/sources` | worker secret | sources_to_read |
| `GET /internal/connect/sources/{source_id}/state` | worker secret | read_state |
| `PUT /internal/connect/sources/{source_id}/state` | worker secret | save_state |
| `GET /internal/connections/{connection_id}/cdc-batch-config` | worker secret | get_cdc_batch_config |
| `GET /internal/connections/{connection_id}/destination-settings` | worker secret | get_destination_settings |
| `POST /internal/connections/{connection_id}/run-complete` | worker secret | Called by the Airflow `notify_run_complete` task after the Spark batch job finishes. Updates the Connection status and records a run-history entry. |
| `GET /internal/contracts/{connection_id}` | worker secret | for_writer |
| `POST /internal/contracts/{connection_id}/report` | worker secret | report |
| `GET /internal/cost/partitions` | worker secret | Partition sizes of the tables measured since then, oldest first, one page at a time. |
| `POST /internal/cost/shortcuts` | worker secret | Add what one policyd copy counted, and return the queries that may move to DuckDB. |
| `POST /internal/cost/spend` | worker secret | Store the day totals of one policyd copy and return the sum of all the others. |
| `POST /internal/cost/tokens` | worker secret | Store the totals of one policyd copy: calls and tokens per day, model and caller. |
| `GET /internal/directories` | worker secret | to_read |
| `POST /internal/directories/{source_id}/done` | worker secret | finished |
| `POST /internal/directories/{source_id}/failed` | worker secret | not_read |
| `POST /internal/directories/{source_id}/hold` | worker secret | hold |
| `POST /internal/directories/{source_id}/people` | worker secret | put_people |
| `POST /internal/directories/{source_id}/release` | worker secret | release |
| `POST /internal/dq-violations` | worker secret | Persists DQ violations to audit_logs so they are queryable alongside other audit events. Spec §5 (P5-5): 'DQ violations must be written to the audit log, not on |
| `POST /internal/keys/hashes` | worker secret | hashes_for_proxy |
| `POST /internal/keys/open` | worker secret | For our result proxy, which passes on the token of the reader. |
| `POST /internal/keys/people` | worker secret | For the writers of one connection. A person without a key gets one. |
| `POST /internal/keys/tokens` | worker secret | token_key |
| `POST /internal/lake/alerts` | worker secret | The sink reports a problem that does not stop it. An open alert of the same kind is updated, not repeated. |
| `GET /internal/lake/cold/allowed` | worker secret | may_move |
| `POST /internal/lake/cold/preview` | worker secret | save_cold_preview |
| `GET /internal/lake/connections/{connection_id}/dead-letters` | worker secret | Messages the sink set aside, counted by table and reason. Never their rows. |
| `POST /internal/lake/connections/{connection_id}/dead-letters/discard` | worker secret | discard_dead_letters |
| `POST /internal/lake/connections/{connection_id}/dead-letters/replay` | worker secret | The sink does the work: a message leaves the list once its rows are in the lake. |
| `GET /internal/lake/connections/{connection_id}/destination` | worker secret | get_connection_destination |
| `GET /internal/lake/destinations/{destination_id}` | worker secret | get_destination |
| `GET /internal/lake/retention/allowed` | worker secret | may_delete |
| `POST /internal/lake/retention/preview` | worker secret | save_preview |
| `POST /internal/lake/schedule` | worker secret | Called by ``lakeops`` about once a minute. |
| `POST /internal/lake/stats` | worker secret | Newest numbers of one table. Replaces the earlier ones. |
| `POST /internal/lake/waste` | worker secret | save_waste |
| `POST /internal/load-checkpoints` | worker secret | Upsert a row into ``initial_load_checkpoints`` for the given (connection_id, stream_id, chunk_seq) composite key. |
| `GET /internal/load-checkpoints/last/{connection_id}/{stream_id}` | worker secret | Legacy v1.2.17 endpoint — returns the chunk_seq=0 row for the given (connection_id, stream_id) pair. Kept for backward compatibility with older workers; the v1. |
| `GET /internal/load-checkpoints/last/{connection_id}/{stream_id}/{chunk_seq}` | worker secret | Return the ``initial_load_checkpoints`` row for the given (connection_id, stream_id, chunk_seq) composite key. The transform-worker calls this at the start of a |
| `POST /internal/outbox-tables` | worker secret | table_of_event |
| `POST /internal/platform/decisions` | worker secret | add_decisions |
| `POST /internal/platform/evidence` | worker secret | What the services themselves write down. What people do is written by the control plane, which knows who they are: a caller here can neither name a person as th |
| `POST /internal/platform/jobs/claim` | worker secret | claim_job |
| `POST /internal/platform/jobs/{job_id}/finish` | worker secret | finish_job |
| `POST /internal/platform/jobs/{job_id}/renew` | worker secret | renew_job |
| `GET /internal/platform/policy-bundle` | worker secret | get_policy_bundle |
| `POST /internal/privacy/advance` | worker secret | Called every few seconds by ``lakeops``; moves every open erasure one step on and does what is due. |
| `POST /internal/privacy/held` | worker secret | report_held |
| `GET /internal/privacy/jobs/{job_id}/copy` | worker secret | Where a copy outside the lake is, and the login for it. |
| `GET /internal/privacy/jobs/{job_id}/person` | worker secret | Whom an erase or verify job is about. Nobody whom a legal hold protects by now is named. |
| `GET /internal/privacy/jobs/{job_id}/place` | worker secret | A system outside from which a person is erased, with the login for it. |
| `GET /internal/privacy/jobs/{job_id}/position` | worker secret | get_position |
| `GET /internal/privacy/jobs/{job_id}/proof` | worker secret | get_proof_task |
| `POST /internal/privacy/jobs/{job_id}/repair` | worker secret | repair |
| `GET /internal/privacy/suppressed` | worker secret | People the sink of this connection must keep out, also while the module is switched off. |
| `POST /internal/proofs/round` | worker secret | do_round |
| `POST /internal/report-ddl-change` | worker secret | Called by CDC workers (MySQL/Postgres) when a DDL event is detected in the binary log or WAL. |
| `POST /internal/resync-request` | worker secret | Called by connectors (e.g. MongoDB) when the change stream history is lost and a full resync is required. |
| `GET /internal/search/collections` | worker secret | collections_to_serve |
| `POST /internal/search/jobs/{job_id}/release` | worker secret | release_held |
| `POST /internal/search/jobs/{job_id}/reload` | worker secret | reload_tables |
| `GET /internal/search/jobs/{job_id}/{what}` | worker secret | job_input |
| `POST /internal/search/queries` | worker secret | save_queries |
| `POST /internal/sources/{source_id}/capture-status` | worker secret | report_capture_status |
| `POST /internal/sources/{source_id}/first-load` | worker secret | report_first_load |
| `POST /internal/sources/{source_id}/log-status` | worker secret | A reader that knows how long its source keeps the log says that too; the others are asked by the control plane. |
| `POST /internal/sources/{source_id}/table-columns` | worker secret | They stay when a column gets another name. Send them before the column list is registered. |
| `POST /internal/table-schemas` | worker secret | The same column list always gets the same ``schema_id``, however often it is sent. 423: the connection waits for a person to decide about the new list, and the  |
| `GET /internal/table-schemas/latest` | worker secret | get_latest_table_schema |
| `GET /internal/table-schemas/{schema_id}` | worker secret | get_table_schema |
| `POST /internal/workers/heartbeat` | worker secret | Upsert a worker heartbeat record. Workers call this every HEARTBEAT_INTERVAL seconds to signal liveness and report metrics. |
| `GET /internal/workers/{worker_id}/routing` | worker secret | Return the routing table: list of (schema, table, bank_id, tenant_id, source_id) tuples that tell the worker which Redis stream key to use for each DB table. |
| `GET /internal/workers/{worker_id}/sources` | worker secret | Return the sources this specific worker pod (`worker_id` — its own stable StatefulSet pod name, e.g. "<release>-cdc-worker-mysql-1") owns, per app/services/sour |
| `GET /internal/workers/{worker_id}/transform-route/{source_id}/{schema_name}/{table_name}` | worker secret | For a given (source_id, schema, table), return the list of active Connection→Destination→Stream routes that the cdc-worker should bridge into ``fusion:transform |

## lake

| Route | Needs | What it does |
|---|---|---|
| `GET /lake/tables` | signed in | list_lake_tables |

## lineage

| Route | Needs | What it does |
|---|---|---|
| `GET /lineage/export` | signed in | export |
| `GET /lineage/owners` | signed in | owners |
| `PUT /lineage/owners` | `platform:write` | set_owner |
| `GET /lineage/people` | `platform:write` | people |
| `GET /lineage/search` | signed in | search |
| `GET /lineage/tables` | signed in | list_tables |
| `GET /lineage/tables/{stream_id}` | signed in | one_table |
| `GET /lineage/tables/{stream_id}/versions` | signed in | versions |
| `GET /lineage/trace` | signed in | trace |
| `GET /lineage/untagged` | signed in | untagged |

## metrics

| Route | Needs | What it does |
|---|---|---|
| `GET /metrics` | – | Prometheus metrics endpoint — scraped by prometheus-operator. |

## monitoring

| Route | Needs | What it does |
|---|---|---|
| `GET /monitoring/connections/{connection_id}/checkpoints` | signed in | How far capture of a connection's source has got, one entry per worker and table. |
| `GET /monitoring/copying` | signed in | The source types the capture worker loads and follows. The forms need it to say which options act. |
| `GET /monitoring/health` | – | System health check — pings DB and Redis. |
| `GET /monitoring/logs/{pod_name}` | superuser | Fetch the last N log lines from a pod in the fusion namespace. |
| `GET /monitoring/pods` | signed in | The pods of the fusion namespace via the k8s API: all for a superuser, else the person's own committers. |
| `GET /monitoring/workers` | signed in | Worker heartbeats: all of them for a superuser, else those that serve the person's customer. |

## openapi.json

| Route | Needs | What it does |
|---|---|---|
| `GET /openapi.json` | – | openapi_redirect |

## people

| Route | Needs | What it does |
|---|---|---|
| `GET /people` | superuser | list_people |
| `POST /people` | superuser | add_person |
| `GET /people/customers` | superuser | list_customers |
| `POST /people/customers` | superuser | add_customer |
| `PUT /people/customers/{bank_id}` | superuser | Another name, or the first one for a customer that only had an ID. |
| `GET /people/roles` | superuser | list_roles |
| `PATCH /people/{user_id}` | superuser | Rights count from the next request on, also for somebody who is signed in. |
| `POST /people/{user_id}/password` | superuser | For somebody who forgot theirs. Signs them out everywhere and opens a locked account. |

## platform

| Route | Needs | What it does |
|---|---|---|
| `GET /platform/agents` | signed in | list_agents |
| `POST /platform/agents` | `platform:write` | create_agent |
| `POST /platform/agents/{agent_id}/{action}` | `platform:write` | set_agent_status |
| `GET /platform/evidence` | `platform:write` | list_evidence |
| `GET /platform/evidence/verify` | signed in | verify_evidence |
| `GET /platform/jobs` | signed in | list_jobs |
| `GET /platform/modules` | signed in | list_modules |
| `PUT /platform/modules/{module}` | `platform:write` | set_module |
| `GET /platform/policies` | signed in | list_policies |
| `POST /platform/policies` | `platform:write` | create_policy |
| `DELETE /platform/policies/{policy_id}` | `platform:write` | delete_policy |
| `PUT /platform/policies/{policy_id}` | `platform:write` | update_policy |
| `GET /platform/table-rules` | signed in | list_table_rules |
| `PUT /platform/table-rules` | `platform:write` | set_table_rule |
| `GET /platform/tags` | signed in | list_tags |
| `PUT /platform/tags` | `platform:write` | A person's decision. It replaces every earlier tag on that column, suggestions included. |

## privacy

| Route | Needs | What it does |
|---|---|---|
| `GET /privacy/confirmations` | signed in | list_confirmations |
| `POST /privacy/confirmations/{confirmation_id}` | signed in | confirm |
| `POST /privacy/confirmations/{task_id}/again` | `privacy:approve` | After somebody has removed what was in the way. |
| `POST /privacy/confirmations/{task_id}/approve` | `privacy:approve` | The second person has seen how many rows go in which tables. |
| `POST /privacy/confirmations/{task_id}/is-it` | signed in | Whether a value is the person of this task, so that the owner does not delete somebody else. Only for the person responsible. |
| `GET /privacy/confirmations/{task_id}/task` | signed in | The signed document for the owner of the system. It can be checked like a certificate. |
| `POST /privacy/copies/{known_copy_id}/gone` | `privacy:approve` | A copy that nothing writes any more does not exist any more. Erasures stop naming it as not covered; the certificate says who said so. |
| `GET /privacy/encrypted-tables` | signed in | encrypted_tables |
| `PUT /privacy/encrypted-tables` | `privacy:approve` | Which columns of a table are stored encrypted with the key of the row's person. Writers follow within three minutes. |
| `GET /privacy/erase-again` | signed in | list_runs |
| `POST /privacy/erase-again` | `privacy:request` | request_run |
| `POST /privacy/erase-again/{run_id}/approve` | `privacy:approve` | approve_run |
| `POST /privacy/erase-again/{run_id}/reject` | `privacy:approve` | reject_run |
| `GET /privacy/erasures` | signed in | list_erasures |
| `POST /privacy/erasures` | `privacy:request` | request_erasure |
| `POST /privacy/erasures/approve-many` | `privacy:approve` | Approves what this user may approve, and says why not for the others. They start within a minute. |
| `POST /privacy/erasures/upload` | `privacy:request` | CSV with the column ``person``, and if wanted ``reason``, ``law`` and ``reference``. |
| `GET /privacy/erasures/{request_id}` | signed in | get_erasure |
| `POST /privacy/erasures/{request_id}/approve` | `privacy:approve` | Approve a new request, or run a failed one again. |
| `GET /privacy/erasures/{request_id}/certificate` | signed in | get_certificate |
| `GET /privacy/erasures/{request_id}/holds` | signed in | The holds in the way of this request, and the tables that could be left out because of them. |
| `POST /privacy/erasures/{request_id}/leave-out` | `privacy:approve` | Erase from all tables but these, on which a legal hold lies. The certificate names them. |
| `POST /privacy/erasures/{request_id}/reject` | `privacy:approve` | Close a request without erasing (further). Also ends one that is blocked or has failed. |
| `GET /privacy/holds` | signed in | list_holds |
| `POST /privacy/holds` | `privacy:request` | create_hold |
| `POST /privacy/holds/{hold_id}/release` | `privacy:approve` | release_hold |
| `POST /privacy/holds/{hold_id}/request-release` | `privacy:request` | request_release |
| `GET /privacy/intakes` | signed in | list_intakes |
| `POST /privacy/intakes` | `privacy:approve` | The token and the secret for signatures are in this answer only. |
| `POST /privacy/intakes/{intake_id}/revoke` | `privacy:approve` | revoke_intake |
| `GET /privacy/key-readers` | signed in | list_readers |
| `POST /privacy/key-readers` | `privacy:approve` | The token is shown this once. It opens nothing until a second person agrees. |
| `GET /privacy/key-readers/duckdb` | signed in | The functions for DuckDB in Python. The file needs nothing of this product. |
| `DELETE /privacy/key-readers/{key_reader_id}` | `privacy:approve` | end_reader |
| `POST /privacy/key-readers/{key_reader_id}/approve` | `privacy:approve` | approve_reader |
| `GET /privacy/keys` | signed in | list_keys |
| `POST /privacy/keys` | `privacy:approve` | Tries the key, and then puts it in charge: a new data key is made and what is stored moves to it. |
| `POST /privacy/keys/stop` | `privacy:approve` | Back to the key of this installation. The customer's key must still work, because everything is opened with it once. |
| `POST /privacy/keys/{key_reference_id}/check` | signed in | check_key |
| `PUT /privacy/keys/{key_reference_id}/login` | `privacy:approve` | Another login for the same key. It is saved only if it can open what the key protects. |
| `POST /privacy/keys/{key_reference_id}/rotate` | `privacy:approve` | A new data key, wrapped with the newest version of the customer's key. Everything stored moves to it. |
| `GET /privacy/laws` | signed in | laws |
| `GET /privacy/ledger-copy` | signed in | get_anchor |
| `PUT /privacy/ledger-copy` | `privacy:approve` | Saves the bucket only after a first copy was written to it. |
| `POST /privacy/ledger-copy/check` | signed in | check_anchor |
| `GET /privacy/ledger-export` | `platform:write` | export_ledger |
| `GET /privacy/people-responsible` | signed in | Who can be responsible for a place. |
| `GET /privacy/places` | signed in | list_places |
| `POST /privacy/places` | `privacy:approve` | add_place |
| `PUT /privacy/places/{place_id}` | `privacy:approve` | change_place |
| `POST /privacy/places/{place_id}/check` | `privacy:approve` | Tries the login and its rights. Changes nothing there. |
| `POST /privacy/places/{place_id}/retire` | `privacy:approve` | Not asked for new erasures any more. Questions that are open stay open. |
| `GET /privacy/places/{place_id}/setup` | `privacy:approve` | get_setup |
| `PUT /privacy/places/{place_id}/setup` | `privacy:approve` | The answer has the secret of a webhook, once. |
| `GET /privacy/proofs` | signed in | list_proofs |
| `POST /privacy/proofs` | `privacy:request` | start_proof |
| `GET /privacy/readiness` | signed in | readiness |
| `GET /privacy/suppressed` | signed in | list_suppressed |
| `POST /privacy/suppressed/{suppressed_id}/release` | `privacy:approve` | Let the person into this table again, as someone else asked. Held changes were counted, not stored, so the table must be reloaded to bring them in: ``reload_nee |
| `POST /privacy/suppressed/{suppressed_id}/request-release` | `privacy:request` | ask_to_release_suppressed |

## proofs

| Route | Needs | What it does |
|---|---|---|
| `GET /proofs/places` | signed in | Destinations in which another tool may keep its copy. |
| `GET /proofs/runs` | signed in | runs |
| `POST /proofs/runs` | `privacy:request` | compare |
| `GET /proofs/runs/{run_id}` | signed in | With everything the comparison said. ``result`` is empty once the job was deleted. |
| `GET /proofs/schedules` | signed in | schedules |
| `POST /proofs/schedules` | `privacy:request` | add_schedule |
| `DELETE /proofs/schedules/{schedule_id}` | `privacy:request` | Its history stays. |
| `PATCH /proofs/schedules/{schedule_id}` | `privacy:request` | switch_schedule |
| `GET /proofs/tables` | signed in | Every copy, and why one cannot be compared or loaded again. |

## public

| Route | Needs | What it does |
|---|---|---|
| `POST /public/certificates/check` | – | check_certificate |
| `POST /public/erasure-answers/{answer_id}` | – | answer |
| `POST /public/erasures` | – | The same ``reference`` again gives the request made before, so a call can be repeated safely. |
| `GET /public/erasures/{request_id}` | – | status_for_outside |
| `POST /public/keys/hash` | – | hash_values |
| `POST /public/keys/read` | – | Clear values for an approved reader, such as our DuckDB function. None: the key was destroyed, or the value is damaged. The keys themselves stay here, so that a |
| `GET /public/ledger-check.py` | – | A small program that checks an export or a certificate without our product. |
| `GET /public/signing-keys` | – | signing_keys |

## residency

| Route | Needs | What it does |
|---|---|---|
| `GET /residency/assessments` | signed in | Transfers of personal data that leave a country, and those that may. |
| `PUT /residency/assessments` | `platform:write` | save_draft |
| `GET /residency/assessments/form` | `platform:write` | get_form |
| `PUT /residency/assessments/needed` | `platform:write` | Whether a missing assessment raises an alert. It never stops a connection. |
| `POST /residency/assessments/{ident}/ask` | `platform:write` | ask_for_approval |
| `POST /residency/assessments/{ident}/decision` | `platform:write` | decide |
| `GET /residency/assessments/{ident}/export` | `platform:write` | export |
| `GET /residency/connections/{connection_id}` | signed in | The tables of a connection that a rule does not allow at its destination. |
| `GET /residency/engines` | signed in | get_engines |
| `PUT /residency/engines` | `platform:write` | set_engines |
| `GET /residency/findings` | signed in | list_findings |
| `POST /residency/findings/refresh` | `platform:write` | refresh_findings |
| `POST /residency/findings/{finding_id}/resolve` | `platform:write` | resolve_finding |
| `GET /residency/keys` | signed in | The rule, and every key that protects data of this customer. ``proven`` is false where a person typed the region. |
| `PUT /residency/keys` | `platform:write` | set_keys |
| `GET /residency/map` | signed in | ``unchecked_columns`` is null while the table was never measured: nobody knows how many. |
| `GET /residency/packs` | signed in | list_packs |
| `POST /residency/packs/{pack_id}` | `platform:write` | Create the chosen rules. They only watch until a person enforces them. |
| `GET /residency/places` | signed in | list_places |
| `PUT /residency/places` | `platform:write` | set_place |
| `POST /residency/places/find` | `platform:write` | Look up every region again. Asks DNS, and AWS for the location of S3 buckets. |
| `GET /residency/routing` | signed in | The setting, and the tables that no engine may read, each with the reason. |
| `PUT /residency/routing` | `platform:write` | ``watch`` sends queries to the right engine and only logs those over two regions; ``enforce`` refuses them. |
| `GET /residency/transfers` | signed in | What connections copy. Reading by engines, agents and models is on the map instead. |
| `PUT /residency/transfers` | `platform:write` | write_note |
| `GET /residency/transfers/export` | signed in | export_transfers |

## resource-config

| Route | Needs | What it does |
|---|---|---|
| `DELETE /resource-config` | `admin` | Resets the bank's pool config back to unconfigured (deletes the row entirely — the frontend gate then re-blocks every screen until the admin re-runs the one-tim |
| `GET /resource-config` | signed in | Any authenticated user can read this — the frontend's first-login gate needs it on every screen, not just an admin's. |
| `PUT /resource-config` | `admin` | Create-or-update the calling admin's bank-scoped resource pool config. Always sets ``resource_configured=True`` — this endpoint IS the "admin configures, once,  |

## schema-evolution

| Route | Needs | What it does |
|---|---|---|
| `GET /schema-evolution/connections/{connection_id}/schema-changes` | signed in | Schema changes on the tables of one connection, newest first. |
| `GET /schema-evolution/events` | signed in | Every schema change on this customer's sources, newest first. |
| `POST /schema-evolution/events/{change_id}/review` | `connections:update` | Records that somebody has seen the change. Nothing is held back or applied by it. |

## search

| Route | Needs | What it does |
|---|---|---|
| `GET /search/collections` | signed in | list_collections |
| `POST /search/collections` | `platform:write` | create_collection |
| `DELETE /search/collections/{collection_id}` | `platform:write` | delete_collection |
| `PATCH /search/collections/{collection_id}` | `platform:write` | update_collection |
| `POST /search/collections/{collection_id}/count` | `platform:write` | count_collection |
| `GET /search/collections/{collection_id}/counts` | signed in | list_counts |
| `GET /search/collections/{collection_id}/quality` | `platform:write` | list_quality |
| `POST /search/collections/{collection_id}/quality` | `platform:write` | run_quality |
| `GET /search/collections/{collection_id}/questions` | `platform:write` | list_questions |
| `POST /search/collections/{collection_id}/questions` | `platform:write` | add_question |
| `DELETE /search/collections/{collection_id}/questions/{question_id}` | `platform:write` | delete_question |
| `POST /search/collections/{collection_id}/try` | `platform:write` | try_collection |
| `GET /search/held` | `platform:write` | list_held |
| `GET /search/held/{connection_id}/{letter}` | `platform:write` | look |
| `POST /search/held/{connection_id}/{letter}/keep-out` | `platform:write` | keep_out |
| `POST /search/held/{connection_id}/{letter}/release` | `platform:write` | release |
| `GET /search/models` | signed in | list_models |
| `GET /search/models/{destination_id}` | signed in | get_model |
| `POST /search/models/{destination_id}/change` | `destinations:update` | start_change |
| `POST /search/models/{destination_id}/compare` | `destinations:update` | compare_change |
| `POST /search/models/{destination_id}/end` | `destinations:update` | end_change |
| `POST /search/models/{destination_id}/reload` | `destinations:update` | reload_change |
| `POST /search/models/{destination_id}/switch` | `destinations:update` | switch_change |
| `GET /search/outside` | `platform:write` | list_stores |
| `POST /search/outside` | `destinations:create`, `platform:write` | add_store |
| `GET /search/outside/types` | signed in | list_outside_types |
| `DELETE /search/outside/{store_id}` | `platform:write` | forget_store |
| `PATCH /search/outside/{store_id}` | `destinations:create`, `platform:write` | change_store |
| `POST /search/outside/{store_id}/scan` | `platform:write` | scan_store |
| `GET /search/outside/{store_id}/scans` | `platform:write` | list_scans |
| `GET /search/queries` | `platform:write` | list_queries |
| `GET /search/tables` | signed in | list_tables |

## sources

| Route | Needs | What it does |
|---|---|---|
| `GET /sources` | signed in | List sources with filtering and pagination |
| `POST /sources` | `sources:create` | Create a new source connection |
| `POST /sources/test-tunnel` | `sources:create` or `sources:update` | Test an SSH tunnel connection without needing a saved source. Requires: sources:create or sources:update. Accepts a JSON body with a ssh_config object (tunnel_h |
| `DELETE /sources/{source_id}` | `sources:delete` | Soft delete source |
| `GET /sources/{source_id}` | signed in | Get source details by ID |
| `PATCH /sources/{source_id}` | `sources:update` | Update source configuration |
| `GET /sources/{source_id}/cdc-config` | signed in | Get current CDC configuration for a source |
| `POST /sources/{source_id}/cdc-config` | `sources:update` | Configure CDC (Change Data Capture) for a source |
| `POST /sources/{source_id}/discover` | `sources:create` or `sources:update` | Discover available schemas and tables from source database |
| `POST /sources/{source_id}/discover-schemas` | `sources:create` or `sources:update` | Discover available schemas and tables from source database |
| `GET /sources/{source_id}/schemas` | signed in | Get cached discovered schemas/tables for a source (paginated). |
| `GET /sources/{source_id}/stats` | signed in | Get usage statistics for a source |
| `POST /sources/{source_id}/table-schema` | `sources:create` or `sources:update` | Get detailed schema for a specific table including columns and indexes |
| `POST /sources/{source_id}/test-connection` | `sources:create` or `sources:update` | Test source database connectivity, routing through SSH tunnel if configured. |
| `POST /sources/{source_id}/test-tunnel` | `sources:create` or `sources:update` | Test the SSH tunnel configured on an existing source. |

## streams

| Route | Needs | What it does |
|---|---|---|
| `GET /streams/connections/{connection_id}/streams` | signed in | list_streams |

## upkeep

| Route | Needs | What it does |
|---|---|---|
| `GET /upkeep/one-step` | signed in | list_one_step |
| `PUT /upkeep/one-step/{connection_id}` | `platform:write` | set_one_step |
| `GET /upkeep/summary` | signed in | summary |
| `GET /upkeep/tables` | signed in | list_tables |
| `GET /upkeep/tables/{table_ref}` | signed in | get_table |
| `GET /upkeep/tables/{table_ref}/history` | signed in | get_history |
| `PUT /upkeep/tables/{table_ref}/history` | `platform:write` | set_history |
| `GET /upkeep/tables/{table_ref}/retention` | signed in | get_retention |
| `PUT /upkeep/tables/{table_ref}/retention` | `platform:write` | Says what is too old. Nothing is deleted by this, and any change ends an earlier approval. |
| `POST /upkeep/tables/{table_ref}/retention/approve` | `platform:write` | From now on rows that are too old are deleted, once a day. |
| `POST /upkeep/tables/{table_ref}/retention/preview` | `platform:write` | Counts the rows that would be deleted now. Changes nothing. |
| `POST /upkeep/tables/{table_ref}/retention/stop` | `platform:write` | Also ends a run that has begun, before its next commit. |
| `POST /upkeep/tables/{table_ref}/run` | `platform:write` | run |
| `GET /upkeep/tables/{table_ref}/storage` | signed in | get_storage |
| `PUT /upkeep/tables/{table_ref}/storage` | `platform:write` | Says which files are old and where they belong. Nothing moves by this, and any change ends an earlier approval. |
| `POST /upkeep/tables/{table_ref}/storage/approve` | `platform:write` | From now on old files move, once a day. |
| `POST /upkeep/tables/{table_ref}/storage/preview` | `platform:write` | Counts the files that would move now. Moves nothing. |
| `POST /upkeep/tables/{table_ref}/storage/stop` | `platform:write` | Also ends a run that has begun. Files that have moved stay where they are. |

## usage

| Route | Needs | What it does |
|---|---|---|
| `GET /usage` | signed in | The current month so far, and the months that have a signed report. |
| `PUT /usage/counting` | superuser | For the whole installation. What was counted before stays. |
| `GET /usage/reports/{month}` | signed in | The signed report as a file: of all customers for a superuser, else of the own one. |
