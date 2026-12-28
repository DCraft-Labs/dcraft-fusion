# SQL gateway

[QueryFlux](https://github.com/lakeops-org/queryflux) 0.4.0 (Apache-2.0) with Trino 483 and DuckDB 1.5.6 behind it, all pinned by digest in `compose.yaml`. People and tools connect here with any Trino client, never to an engine.

```
client --token--> QueryFlux --tables, columns--> policyd   access and residency; away = refused
                     |
                     +--------the SQL----------> policyd   cost; away = query runs
                     |
                     +--> Trino or DuckDB --> Iceberg
```

## Start

```bash
cp .env.example .env
```

Fill in `.env`. The three passwords and tokens need at least 16 characters; `openssl rand -hex 24` makes one.

```bash
docker compose up -d
```

- QueryFlux listens on `127.0.0.1:8080`. Put a TLS proxy in front.
- QueryFlux does not read environment variables in its configuration. `render.py` fills them in when the container starts and writes the result to memory.
- `python/sitecustomize.py` makes QueryFlux see that `count(*)` reads no column. Without it every query with `count(*)` is refused.
- There is no default admin login, and the admin port 9000 is not published.
- Give Trino and DuckDB an S3 key that can only read. DuckDB uses only that key, never one that the catalog hands out.
- The Iceberg catalog is used without a login. If yours needs one, set it in `config.yaml` (`catalogProvider.auth`), `trino/catalog/iceberg.properties` and `compose.yaml` (`attach`).
- DuckDB downloads four signed extensions at its first start and keeps them in a volume.
- Send `X-Engine: duckdb` to use DuckDB. Everything else goes to Trino. On DuckDB write the full name, `iceberg.schema.table`.

## Who is calling

Only claims from the checked token count: `sub`, `azp` or `client_id`, `act`, and `email` when `email_verified` is true. `X-Trino-User` is ignored. A token without `sub` is refused.

A person's token from an application (`azp`) that was never registered as an agent counts as the person: that is how BI tools work. So register every agent. A disabled agent is refused.

## Clients that speak Snowflake's protocol

```bash
SNOWFLAKE_USERS='{"ana@example.com": "<at least 16 characters>"}' docker compose --profile snowflake up -d
```

A second QueryFlux then listens on `127.0.0.1:8443`, with the same guards, hooks and engines. Point a Snowflake driver at it: `host`, `port`, `protocol=http` (or `https` through your TLS proxy), any account name, database `iceberg`, and as warehouse `trino` or `duckdb`. Checked with Snowflake's own Go driver 2.4.1.

- **The queries run on the lake, not on Snowflake.** Sending them on to a Snowflake account needs a driver that is not in the image and settings that QueryFlux 0.4.0 takes only from its database.
- A query over a limit never starts, and the driver shows the reason.
- The user name is looked up in the rules like the name in a token. Use long random passwords: QueryFlux has no lock after wrong ones.
- `USE WAREHOUSE` does not change the engine; sign in again for that. Asynchronous queries, several statements at once and transactions do not work.

## Reuse and move

An optional service, `shortcuts`, stands between QueryFlux and Trino. It answers a query without Trino in two cases. Both are off until somebody switches them on in the console under Query cost, Reuse and move.

- **Reuse:** the same text, with the same masks and row filters, session and user, while every table still has the version it had. The results are in memory only, for at most an hour. Queries with a function such as `now()` or `random()`, views, system tables and results over 4 MB always run.
- **Move:** DuckDB answers when it is cheaper by your prices and gives the same result. Each query is watched for seven days first: at least five runs on both engines must agree. Later one run in twenty stays on Trino and is compared again. `same_on_duckdb.py` holds the list of what means the same on both engines; the rest stays on Trino, such as division, `round`, casts, window functions, and comparisons of `double` columns. A rule or a region that treats the two engines differently also keeps a query on Trino.

At any doubt or failure Trino answers. Only queries from Trino to DuckDB move. A query that goes to Snowflake, Databricks, BigQuery or Redshift directly does not pass here; the console lists those that DuckDB or Trino could run. Budgets still count the estimate for Trino. A query that was answered here is not in the history of Trino.

```bash
SHORTCUTS_URL=http://shortcuts:8080 docker compose --profile shortcuts up -d
```

## What is refused here, before any rule

`guards/tables_only.py` works from lists of what is allowed: functions, parts of a query, statements. Everything else is refused, also what is new or harmless. So files, table functions, metadata tables (`orders$files`), other catalogs, writes, prepared statements and tables written without a schema never reach an engine.

- **A function is missing?** Add its name to the list of its engine in the guard, but only if it works on nothing but the values it is given.
- **`DESCRIBE schema.table` and `SHOW COLUMNS FROM schema.table`** work for a table that the caller may read. The guard asks `policyd` for that. Other `SHOW` and `DESCRIBE` statements and `EXPLAIN` are refused.
- **A new engine** needs its dialect and its functions in the guard, or its queries are refused.

Test it with the parser that QueryFlux uses:

```bash
sh gateway/queryflux/tests/run.sh
```

## Engines in other regions

One Trino for each region, so that data is read where it is stored. In `.env`, or `gateways.sql.regions` in Helm:

```
SQL_REGIONS=in=https://trino.in.example.com,us=https://trino.us.example.com
```

They become the engines `trino-in` and `trino-us`; the Trino of this file stays `trino`. Logins go into `regions.env` as `SQL_REGION_IN_USER` and `SQL_REGION_IN_PASSWORD`, only for addresses with `https`. Then, in the console under Residency: set the region of each engine, and switch on *Routing by region*.

- `guards/by_region.py` asks `policyd` which engine fits the tables of a query. `policyd` also checks the engine when it decides on each table, so a wrong choice is refused and not run.
- **A query over two regions is refused**, except on tables that a person released because they hold only masked or summed data. A mask or a sum inside the query does not count: the engine works it out after it has read the values.
- A table whose region nobody knows is refused, as is one whose name exists in two regions.
- All engines need the same Iceberg catalog, because QueryFlux asks only one for the columns. The names of schemas, tables and columns are therefore the same everywhere; the files stay in their region.
- `X-Engine: duckdb` counts only for tables of the home region.
- QueryFlux and these engines talk over the network: let each engine accept connections only from QueryFlux. Results of a query go through QueryFlux to the person who asked, wherever that person is. Limit that with a residency rule.

## DuckDB and secrets

A query on DuckDB can read the environment of its process. So the storage key and the password are files, which `duckdb/init.sql` reads once. After that DuckDB cannot open any file of its container, and it does not start without a password. The price: a query that needs more than its memory limit fails, because DuckDB cannot use the disk. Send large queries to Trino.

## Limits of QueryFlux 0.4.0

- **On Trino, a person does not see why a query was stopped.** They get "Backend engine error" for a cost rule and HTTP 403 for an access rule. The reason is in QueryFlux's log, and blocked queries are in the evidence ledger. On DuckDB the cost reason is shown.
- Prepared statements do not work, because their text does not reach the hooks. Some JDBC tools need them switched off.
- **Keep `configReloadIntervalSecs: 0`.** Otherwise QueryFlux drops all guardrails 30 seconds after its start. A change through its admin API can do the same: change the files and restart instead.
- Do not switch on the result cache or Postgres persistence without checking again: settings in the database replace `config.yaml`.

## Prices

The cost module's options hold the price of each engine:

```json
{"engines": {"trino": {"usd_per_tb": 5, "lake_catalogs": ["iceberg"]},
             "snowflake": {"usd_per_credit": 3}, "databricks": {"usd_per_dbu": 0.7}},
 "storage_usd_per_tb_month": 23}
```

These are examples, not recommendations. Without a price there is no USD figure, and USD limits do not apply.
