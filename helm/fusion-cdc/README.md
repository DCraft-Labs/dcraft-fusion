# Helm chart

Installs the whole product. The two gateways are off until you give them a sign-in service (see "Gateways"). It needs a PostgreSQL database.

## Install

1. Create a secret with these keys. Keep a copy of `ENCRYPTION_KEY` and `PERSON_HASH_KEY`: without the first, saved source passwords are lost, and without the second, erased people can be loaded again.

   | Key | Value |
   |---|---|
   | `DATABASE_URL` | `postgresql://user:password@host:5432/database` |
   | `REDIS_URL` | `redis://:password@<release>-redis-master:6379/0` for the Redis of this chart |
   | `JWT_SECRET_KEY`, `ENCRYPTION_KEY`, `WORKER_SHARED_SECRET`, `POLICYD_TOKEN` | random, for example `openssl rand -hex 24` |
   | `PERSON_HASH_KEY` | random, 32 characters or more |
   | `ADMIN_PASSWORD` | the first administrator's password; needed only for the first start |

2. Set `controlPlane.secrets.secretName` to its name, `redis.password` to the same Redis password, and `controlPlane.admin.email`.
3. For Iceberg with the Nessie of this chart, set `nessie.catalog`. A catalog of your own works too.
4. `helm install <release> helm/fusion-cdc -f my-values.yaml`

## Gateways

Cost, access and region rules can stop a query or a tool call only when it comes through a gateway. Without them the rules only report.

| Setting | What it starts |
|---|---|
| `gateways.sql.enabled` | QueryFlux for SQL, with Trino and DuckDB behind it |
| `gateways.ai.enabled` | agentgateway for AI agents (MCP) and our lake tools. Needs the SQL gateway |
| `gateways.search.enabled` | search over your documents, for people and agents |
| `gateways.models.enabled` | agentgateway in front of one language model (`name`, `url`); checks prompts and answers. Secret key `MODEL_API_KEY` |

1. Fill in `gateways.oidc` and, per gateway, `publicUrl` and `ingress.host` with `ingress.tlsSecret`.
2. Fill in `gateways.sql.lake`. The engines use the catalog without a login.
3. Add these keys to the secret: `LAKE_READ_ACCESS_KEY`, `LAKE_READ_SECRET_KEY` (a storage key that can only read), `QUERYFLUX_ADMIN_PASSWORD` and `DUCKDB_PASSWORD` (16 characters or more), and `LAKE_MCP_TOKEN` for the AI gateway.
4. `networkPolicy.enabled` (on) gives every part a rule, so only the gateways reach the engines. It works only when the cluster's network plugin enforces such rules. Close every other way to your data yourself, for example direct logins to Snowflake.

DuckDB downloads four signed extensions each time it starts, so it needs access to `extensions.duckdb.org` and `community-extensions.duckdb.org`.

## From 2.0.0-alpha.3 to 2.0.0-alpha.4

- **Databases in the same cluster must be named.** Sources, and PostgreSQL destinations, whose address is a `*.svc` name, a name without a dot or an address of this cluster stop with a clear message until you list them, before the upgrade, in `addresses.allowedInternalHosts`, for example `orders-db.shop.svc:5432`. Databases outside the cluster need nothing.
- **People without a customer:** nothing changes by itself. To let somebody other than an administrator work with what belongs to no customer, choose "This installation" for them under Settings, People.
- The database gets one new column (`users.of_installation`).

## Upgrade from 2.0.0-alpha.1

Back up the control-plane database first. It is upgraded when the new control plane starts; the upgrade only adds tables and columns, but the old control plane does not start on the upgraded database, so going back means restoring the copy. Redis, the capture worker's folder and Nessie's volume stay as they are.

```sh
helm upgrade <release> helm/fusion-cdc -f your-values.yaml
```

- **Image tags.** The chart names its own version for every image. Remove tags such as `latest` from your values file: a node that already has an old `latest` would start it again.
- **Not `--reuse-values`.** The new chart has new settings, and rendering fails without their defaults. Pass your values file, or use `--reset-then-reuse-values`.
- **All parts change together.** The control plane, connect service, transform worker, lake sink and lakeops need each other's new version. Until the new control plane answers, new writers wait and try again. For a strict order, pause the connections first and resume them when the control plane is ready.
- **Network rules are new and on.** Allow your Prometheus (`networkPolicy.monitoringFrom`, default namespace `monitoring`), other engines that use the Nessie catalog (`extraFrom.nessie`), other users of this Redis (`extraFrom.redis`) and other callers of the API inside the cluster (`extraFrom.controlPlane`). `networkPolicy.enabled: false` switches them off.
- **Secrets:** no new keys, unless you switch on a gateway.
- **SQL gateway, upgrade soon.** Until now it lost its guards 30 seconds after its start: queries then ran without the cost rules and the table guard, and on DuckDB they could read the storage key. Change `LAKE_READ_ACCESS_KEY`, `LAKE_READ_SECRET_KEY` and `DUCKDB_PASSWORD` if people could use it. The guard now allows listed functions only, `DESCRIBE` needs the right to read the table, and `SHOW SCHEMAS`, `SHOW TABLES` and the like are refused. DuckDB no longer writes to disk, so a query larger than its memory fails: send it to Trino.
- **Disabled agents** are refused everywhere, also when no rule is on. Until now the SQL gateway gave them the rights of the person they acted for.
- **Okta and Entra as directory:** switching one on or off, and changing or deleting the source of one that is in use, now needs the right `platform:write`, not only `sources:update`.
- **Signing in to the console with a token of your own sign-in service:** the token must now carry `email` and `email_verified: true`. The name somebody signs in with (`preferred_username`) is no longer taken as an address. Microsoft Entra leaves `email_verified` out: let your sign-in service add it before the upgrade, or people get "no matching local user". Signing in with a password goes on working.
- **`/api/v1/internal` is closed from outside**, at the console and at the ingress. Workers that run outside the cluster must reach the control plane's service directly, not through the ingress. A control plane with a service of the type `LoadBalancer` or `NodePort` still shows these routes.
- **`APP_ENV`:** a control plane that you start yourself without it now counts as production and needs real secrets. The chart and `docker/compose.yaml` always set it. The folder `kubernetes/` with the old manifests is gone.
- **Who may see what:** administrators of a customer without a sub-tenant now see only rows of that customer. Sources, destinations and connections that a superuser made for nobody stay visible to superusers alone, until they are given to a customer.
- **Signing in:** 50 wrong passwords from one address in 15 minutes stop that address for a while (`controlPlane.signInFailuresPerAddress`). With a load balancer before the console or the ingress, set `controlPlane.proxiesInFront` to 2.
- **Addresses that customers type** may no longer lead into the cluster (`*.svc`, names without a dot), to the machine or to metadata services. This also holds for a lake catalog, a database or a store in the same cluster: name each in `addresses.allowedInternalHosts`. The chart's own Nessie and storage need nothing.
- **Lakes with the pod's cloud identity** (a role without keys) need `lakeSink.ownIdentity: true`. Everybody who may add a destination can then write wherever that role can, so use it only for one customer. A destination with another catalog than `lakeSink.catalogUri` and without storage keys no longer gets the installation's keys. Tables outside our own warehouse folder need it in `lakeSink.locations`.
- **One lake table, one connection:** a second connection that fills the same table is refused, also when a destination is changed to another catalog or namespace. A name that another customer used before stays taken while their rows are there. Those that exist go on and raise the alert `lake_table_shared`. Several customers are best kept apart by a catalog, or a warehouse folder, for each.
- **Transform steps:** an expression may use only the functions on the list and no query. DuckDB is now 1.4.5: `x::TIMESTAMP` on a text with a time zone drops the zone (write `x::TIMESTAMPTZ::TIMESTAMP`), decimals are rounded instead of cut, and `hash()` and `md5_number()` give other values. Look for such steps first. Steps with functions of your own (`udf`) are refused.
- **Saved secrets** inside settings of sources and destinations are now encrypted by the migration. Old control planes and workers cannot read them, so all parts change together, with the same `ENCRYPTION_KEY`. Back up first.
- **Changing the server of a source or destination** asks for its password again.
- **SSH tunnels** at destinations are refused: no writer ever used them.
- **Webhook sources** made from now on have an address of their own (`/hooks/<address>/<name>`), so an ingress must pass deeper paths under `/hooks/`. Older ones keep theirs.
- **The evidence ledger** can belong to an owner of its own, so that the application cannot change old entries: an administrator runs `psql -v app=<login of the application> -f migrations/ledger_owner.sql` after the migrations. It needs an application login that is no superuser; the bundled database uses one, and the console then says that the ledger has no owner of its own.
- **MongoDB connections that were paused during their first load:** load their tables again after the upgrade. The old capture worker went on in the middle when they were resumed, so changes made during the pause can be missing.
- **A QueryFlux group named `trino-<something>`** or `duckdb-<something>` now needs a region of its own under Residency. Until now it counted as `trino` or `duckdb`. While its region is missing, an enforced residency rule refuses it.
- **Data of Jira and Salesforce sources:** all rows of the `access` table arrive once more.

**From 2.0.0-alpha.2 to 2.0.0-alpha.3**
- **Same version everywhere:** lakeops, the lake sink and the control plane must change together. An older lake sink ignores the new switches, and the console then says so.
- **Encrypted columns** (off until you choose them) need `CDC_EVENT_FORMAT=2` on every capture worker. People who may read them connect to `policyd.sealedReader`, not to the SQL gateway. From then on the control plane's database holds the keys of the people: **lost keys mean lost columns**, so back it up, and keep old copies no longer than your erasure deadline allows.
- **Delta Lake on Azure:** the first check of a destination ended the whole connect service. This is repaired.
- **Vector stores that hold data:** piece size, overlap and word forms can no longer be changed in place. AI search builds a second index beside the first.
- **Documents:** hidden text is no longer copied, tables in PDF files become rows, and pages that are only a picture count as "partly" read. This shows when a file is read again.
- **New gateways, all off:** `gateways.sql.snowflake` for clients that speak Snowflake's protocol, `gateways.sql.shortcuts` for reused results and cheaper engines.
- **`/health/ready`** now looks: 503 while the database does not answer. Without Redis it stays 200 and names it.

**After:** open the console, check that no alert is new, and for every connection that its lake table gets a new snapshot.

## Encryption

All of it is off until you name Kubernetes secrets of your own.

- **Redis:** `redis.tls.secretName` holds `ca.crt`, `tls.crt` and `tls.key` for the parts that connect. With the Redis of this chart, `redis.tls.serverSecretName` holds `server.crt` and `server.key` for `<release>-redis-master.<namespace>.svc.cluster.local`. Committers are then not created by the control plane; list them in `committer.targets`.
- **With your own secret** (`controlPlane.secrets.secretName`), write `REDIS_URL` there as `rediss://:<password>@<host>:6379/0?ssl_ca_certs=/etc/redis-tls/ca.crt&ssl_certfile=/etc/redis-tls/tls.crt&ssl_keyfile=/etc/redis-tls/tls.key`.
- **Rules service:** `policyd.tls.secretName` holds `tls.crt`, `tls.key` and `ca.crt` for the name `<release>-fusion-cdc-policyd` (with `fullnameOverride`, that name). The SQL gateway still asks without encryption.

## Upgrade from 1.x

Try it on a copy first. Back up the control-plane database, Nessie's database and the capture worker's folder: 1.x does not start on the upgraded database, so going back means restoring them.

**Do not run `helm upgrade` on a 1.x release.** It fails halfway, because the control plane has other selector labels and Kubernetes does not allow that change. Install a second release beside the old one instead:
1. Pause all connections, wait until their streams are empty, and scale every workload of the old release to 0, control plane first.
2. Copy the control-plane database and the capture worker's folder. Point the new release at the copies and at another Redis database number.
3. Install under a new release name, compare one table with its source, then resume the connections in the new console.

To go back, scale the new release to 0 and the old one up. Never let both run at the same time.

**Before**
- **Secret:** `SECRET_KEY` is now `JWT_SECRET_KEY`. `WORKER_TOKEN_SECRET` and `WORKER_TOKEN` are now the one key `WORKER_SHARED_SECRET`. `PERSON_HASH_KEY` and `POLICYD_TOKEN` are new. `ENCRYPTION_KEY` must stay the same. Everyone has to sign in again.
- **Nessie:** 1.x with RocksDB kept the catalog in the container's temporary folder, not on the volume. Export it before the pod restarts, or the table list is lost.
- **Redis:** the new Redis starts empty. Pause all connections and wait until their streams are empty. If the upgrade cannot change the old StatefulSet, delete that StatefulSet after this step.
- **PostgreSQL sources:** the old Python worker can drop its replication slot when it stops. The new worker then copies the tables again.

**Order:** control plane, lake sink and transform worker, capture worker with `captureWorker.eventFormat: 1`, then `eventFormat: 2`. Never let two workers read one source.

**Names:** `rustOplogWorker` is now `captureWorker` and `sinkGo` is now `lakeSink`. Set `captureWorker.hostPath` to keep the old worker's positions.

**Lake sink**
- It writes nothing without the control plane: it must know which erased people to keep out. Look for `writing stopped to keep erased people out` in its log.
- Storage keys come from the destination, or, when it has none, from `lakeSink.s3SecretName`; the two are never mixed. `lakeops` uses the same secret. The control plane never gets them: for such a destination the connection test checks the catalog and says that the storage is not tested.
- The control plane sets the number of transform workers (PostgreSQL destinations): none while nothing waits, the first one again within about 15 seconds. An upgrade leaves that number alone.

**Changed**
- PostgreSQL and MySQL sources move to the capture worker and are copied once more in full.
- PostgreSQL destinations with the old way of writing (`snapshot_mode` empty or `inline`) are not served by this chart. Add the database again as a new destination.
- Python workers and the ingress are off by default.
- 1.x created an administrator with a public password. Change it: `GET /api/v1/monitoring/health` shows `seed: unsafe_admin` until you do.

**After:** for every connection, check that its stream in Redis empties and that its lake table gets a new snapshot. A running pod is not enough.
