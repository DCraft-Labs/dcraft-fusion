# Routes

All paths start with `/api/v1`. All need a signed-in user, and return only that customer's rows.
A module that is switched off answers `409`. Times are ISO 8601. Lists are plain arrays unless noted.

This page explains the routes of the five products. The complete list is [routes.md](routes.md), made from the code.

## Built in the base

| Route | Purpose |
|---|---|
| `GET /platform/modules`, `PUT /platform/modules/{module}` | Switch `upkeep`, `privacy`, `cost`, `access`, `residency` on or off. `options` are replaced as a whole, so send back the ones to keep |
| `GET, POST /platform/policies`, `PUT, DELETE /platform/policies/{id}` | Cost, access and residency rules. `?module=` |
| `GET, PUT /platform/tags` | Column tags. `PUT` is a person's decision and replaces suggestions. `?table_ref=&confirmed=` |
| `GET, PUT /platform/table-rules` | Person key, region, retention and upkeep settings per table |
| `GET, POST /platform/agents`, `POST /platform/agents/{id}/enable` or `/disable` | AI agents and their owners |
| `GET /platform/jobs` | Lake jobs. `?module=&table_ref=&status=&limit=` |
| `GET /platform/evidence`, `GET /platform/evidence/verify` | The ledger, and a check of its hashes |

Shapes: `control-plane/app/schemas/platform.py`. Changes need the permission `platform:write`.

## Upkeep (#7)

| Route | Returns |
|---|---|
| `GET /upkeep/tables` | `[{table_ref, destination_id, format_version, row_count, total_bytes, data_files, small_files, delete_files, snapshots, health, reasons: [text], measured_at, last_job: {kind, status, finished_at}}]` |
| `GET /upkeep/tables/{table_ref}` | The same for one table, plus `settings` and `history: [{job_id, kind, status, finished_at, result}]` |
| `POST /upkeep/tables/{table_ref}/run` with `{kind}` | A job. Kinds: `measure`, `compact`, `expire`, `remove_orphans`, `upgrade_v3` |
| `GET /upkeep/summary` | `{tables, good, needs_work, bad, bytes_total, files_removed_30d, bytes_freed_30d}` |

`upgrade_v3` also needs `{confirm: true}`, because it cannot be undone.

## Privacy (#3)

| Route | Returns |
|---|---|
| `GET /privacy/readiness` | `{tables, with_person_key, without_person_key: [table_ref], unchecked_columns, ready}` |
| `POST /privacy/erasures` with `{person, reason}` | `{erasure_request_id, status, deadline}`. Needs `privacy:request` |
| `GET /privacy/erasures`, `GET /privacy/erasures/{id}` | `{erasure_request_id, status, deadline, requested_by, approved_by, created_at, closed_at, tables: [{table_ref, rows, status, verified_at}]}`. Never the person |
| `POST /privacy/erasures/{id}/approve` or `/reject` | The request. Needs `privacy:approve` and a different person |
| `GET /privacy/erasures/{id}/certificate` | JSON: what was removed, when, how it was checked, ledger entries |
| `GET, POST /privacy/holds`, `POST /privacy/holds/{id}/request-release`, `POST /privacy/holds/{id}/release` | Legal holds |
| `POST /privacy/proofs` with `{table_ref}`, `GET /privacy/proofs` | `[{job_id, table_ref, status, source_rows, lake_rows, missing, extra, different, safe_pos, finished_at}]` |
| `GET /privacy/suppressed`, `POST /privacy/suppressed/{id}/release` | Held people, as hashes |

## Cost (#1)

| Route | Returns |
|---|---|
| `GET /cost/summary?days=30` | `{spend_usd, waste_usd, queries, blocked, would_block, by_day: [{day, spend_usd, waste_usd}]}` |
| `GET /cost/waste?days=30` | `[{fingerprint, sql_shape, engine, subject, runs, spend_usd, saving_usd, reasons: [text]}]`, largest saving first |
| `POST /cost/imports` with `{engine, destination_id, days}` | A job that reads query history. Engines: `snowflake`, `databricks`, `trino` |
| `GET /cost/decisions?days=7` | `[{minute, policy_id, policy_name, subject, decision, mode, count, estimated_usd}]` |
| `POST /cost/estimate` with `{sql, engine}` | `{bytes, usd, confidence: "high" or "low", tables, reasons}` |

## AI access (#5)

| Route | Returns |
|---|---|
| `GET /access/summary` | `{agents, policies, tool_calls_7d, blocked_7d, would_block_7d, open_findings}` |
| `GET /access/findings`, `POST /access/findings/{id}/resolve` | `[{finding_id, kind, severity, subject, title, detail, status, created_at}]` |
| `POST /access/scans` with `{table_ref}` | A job that suggests column tags |
| `GET /access/decisions?days=7` | As for cost, with `target` |
| `POST /access/check` with `{who, on_behalf_of, engine, table_ref, columns, tool}` | The policy answer, for trying a rule before enforcing it. Without `who` it checks the caller; checking others needs `platform:write` |
| `POST /access/findings/refresh` | Runs the report now. It also runs once a day |
| `GET /access/tokens`, `PUT, DELETE /access/tokens/people/{user_id}` with `{alone}` | Columns stored as tokens, who may turn them back, and every request |
| `POST /access/tokens/open` with `{values, reason}`, `POST /access/tokens/openings/{id}/decision` with `{approve}`, `POST /access/tokens/openings/{id}/open` | Turns tokens back. The values are answered once, and only after another person approved, unless `alone` |
| `POST /access/tokens/make` with `{values}` | The tokens of values, to look for them in a table |

## Residency (#9)

| Route | Returns |
|---|---|
| `GET /residency/map` | `[{table_ref, region, personal_columns, unchecked_columns, engines: [{engine, region, allowed, enforced, reason}], stored}]`. `unchecked_columns` is null for a table that was never measured. `stored` says whether the table's own region is allowed |
| `GET, PUT /residency/engines` | `[{engine, region}]`: where each engine runs |
| `GET, PUT /residency/routing` | How QueryFlux chooses an engine: by the region of the tables, and whether a query over two regions is refused |
| `GET, PUT /residency/keys` with `{mode, regions, installation_region}` | Where encryption keys may be: `off`, `watch` or `enforce`, and every key with its region and problem |
| `GET /residency/assessments`, `PUT /residency/assessments/needed` with `{needed}` | Transfers of personal data that leave a country, with the state of their assessment. `needed` raises an alert for missing ones |
| `GET /residency/assessments/form?connection_id=&place=`, `PUT /residency/assessments` with `{connection_id, place, answers, review_on}` | The facts, the questions and the answers so far. Saving makes a draft |
| `POST /residency/assessments/{id}/ask`, `POST /residency/assessments/{id}/decision` with `{approve, remark}`, `GET /residency/assessments/{id}/export` | Only somebody who did not write in it can approve. The export is one HTML file |
| `GET /residency/findings`, `POST /residency/findings/{id}/resolve` | As for access |
| `POST /residency/findings/refresh` | Runs the report now. It also runs once a day |

## Internal

`/internal/platform/*` is for `lakeops` and `policyd`, with the header `X-Worker-Token`:
`GET policy-bundle`, `POST jobs/claim`, `POST jobs/{id}/renew`, `POST jobs/{id}/finish`, `POST evidence`, `POST decisions`.
A module may add internal routes in its own file under the prefix `/internal/{module}`.

`policyd` itself answers on port 8181 with `Authorization: Bearer <POLICYD_TOKEN>`: `POST /v1/decide` records the decision,
`POST /v1/check` and `POST /v1/check/batch` do not.
