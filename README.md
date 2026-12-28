<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/hero-dark.svg">
  <img alt="Fusion CDC Engine copies every insert, update and delete from databases, streams, files and apps through one ordered log to lakes, databases and search stores." src="docs/assets/readme/hero-light.svg" width="100%">
</picture>

<p>
  <img alt="Version 2.0.0-alpha.6" src="docs/assets/readme/badge-version.svg" height="24">
  <img alt="Status: alpha" src="docs/assets/readme/badge-status.svg" height="24">
  <img alt="31 sources" src="docs/assets/readme/badge-sources.svg" height="24">
  <img alt="14 destinations" src="docs/assets/readme/badge-destinations.svg" height="24">
</p>

**Change data capture** (CDC) means: when a row changes in one system, the same change is made in another. Fusion CDC Engine does this from 31 kinds of sources to 14 kinds of destinations. Five more features look after the copy: they keep the lake tidy, erase people on request, stop expensive queries, limit what AI agents see, and keep data in its region.

> [!IMPORTANT]
> This is an **alpha**. Try it with test data. No person has reviewed the security code yet, and many connectors have never met the vendor's real service. This page says which ones.

**[Quick start](#quick-start)** · [Five features](#five-features) · [How it works](#how-it-works) · [Sources and destinations](#sources-and-destinations) · [Speed](#speed) · [Editions](#open-source-and-enterprise) · [Security](#security) · [Limits](#known-limits) · [Roadmap](#roadmap)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-dashboard-dark.webp">
  <img alt="The dashboard: seven demo connections with their changes in the last hour, how far each one is behind, and recent events" src="docs/assets/readme/screen-dashboard-light.webp" width="100%">
</picture>

<sub>All pictures on this page show the real console with an invented demo shop. The numbers in them are made up. Measured speeds are under <a href="#speed">Speed</a>.</sub>

<br>

## Five features

Each one answers one question. All five are **off** until you switch them on. New rules for cost, access and residency start in "watch" mode: they report what they would do, and stop nothing until you choose "enforce". Upkeep rules work as soon as upkeep is on, and an erasure starts when a second person approves it.

| | Feature | The question | What it does |
|---|---|---|---|
| 1 | [Iceberg upkeep](#iceberg-upkeep) | Is my lake healthy? | Merges small files, removes old versions, measures every table |
| 2 | [Privacy erasure](#privacy-erasure) | Can I erase a person? | Removes one person from every covered copy, checks, and signs a certificate |
| 3 | [Query cost firewall](#query-cost-firewall) | Where is money wasted? | Estimates a query before it runs and refuses the ones over your limit |
| 4 | [AI access control](#ai-access-control) | What can my agents see? | Allows, masks, filters or refuses, per agent, table, column and tool |
| 5 | [Data residency](#data-residency) | Where does personal data live? | Shows the region of every table and refuses copies and reads outside it |

> [!NOTE]
> Rules on queries can only stop what passes a **gateway** (a door in front of your SQL engines, AI tools and models). Without a gateway they report. A direct login to a warehouse goes around them, so close it. The gateways are off in the Helm chart.

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-upkeep-dark.svg">
  <img alt="" src="docs/assets/readme/band-upkeep-light.svg" width="100%">
</picture>

### Iceberg upkeep

**The problem.** Copying changes all day leaves thousands of small files and old table versions. Every query then gets slower, and storage grows.

**What it does.** Every table that has an upkeep rule is measured and cared for on a schedule, 60 minutes by default. Small files become files of about 256 MB. Old versions go; the newest 20 and the last 5 days stay, up to 2,000 versions in a busy table. Files that no version uses are removed once a week. The writers keep working meanwhile: when two commits meet, the later one is tried again.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-upkeep-dark.webp">
  <img alt="The upkeep page: one of the demo tables is in bad shape because 1,180 small files could be merged" src="docs/assets/readme/screen-upkeep-light.webp" width="100%">
</picture>

<details>
<summary><b>More: retention, history, Iceberg v3, and what it cannot do</b></summary>

- **Retention and cheaper storage.** You see the exact number of rows or files first, then approve that number. A legal hold stops retention.
- **History.** A second table `<table>_history` can keep every version of a row with "valid from" and "valid to".
- **Iceberg v3.** Deleted rows are marked with deletion vectors, small bitmaps beside the data. Moving a v2 table to v3 is started by a person and cannot be undone. It is refused for Nessie and Unity Catalog.
- **Several tables in one step.** Optional, where the catalog can do it.
- **Not there:** no button that takes a table back to an older version.

Code: [`platform-go/internal/upkeep`](platform-go/internal/upkeep), [`platform-go/internal/lake`](platform-go/internal/lake), [`upkeep_scheduler.py`](control-plane/app/services/platform/upkeep_scheduler.py)
</details>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-erasure-dark.svg">
  <img alt="" src="docs/assets/readme/band-erasure-light.svg" width="100%">
</picture>

### Privacy erasure

**The problem.** A person asks to be forgotten. Their rows sit in many tables, in old versions of those tables, and in copies in other systems. The next load may bring them back.

**What it does.** One person requests, another approves. The person's rows are removed from every covered table together with the older versions that still hold them. A separate job then reads the files again and looks for the person. The writers keep a list of erased people, as keyed hashes and never as names, so a later load does not bring them back. At the end you get a signed certificate. It also lists what was **not** checked.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-erasure-dark.webp">
  <img alt="An erasure request: approved by a second person, 53 demo rows removed from six tables in eight copies, five tables listed as not covered" src="docs/assets/readme/screen-erasure-light.webp" width="100%">
</picture>

<details>
<summary><b>More: which copies, legal holds, keys, and what it cannot do</b></summary>

- **Copies it reaches:** the Iceberg lake, PostgreSQL, ClickHouse, Snowflake, BigQuery, Redshift, MotherDuck, Delta Lake, Microsoft Fabric and the search stores. See the [marks](#sources-and-destinations) for which of these were tried on real software.
- **Other systems** (source databases, Kafka, Redis, Feast, HubSpot, Stripe, Salesforce, Atlassian and your own webhook) can be erased too, once set up. Otherwise a named person gets a task and confirms it.
- **Legal holds** are checked three times on the way. The person who asks for a release cannot grant it.
- **One key per person** is optional: destroy the key and the encrypted values are unreadable. It does not work for PostgreSQL destinations. Your own key service (AWS KMS, Azure Key Vault, Google Cloud KMS, HashiCorp Vault) is built, but was not tried on the real services.
- **Not covered:** backups, exports, and tables without a person key. The console lists such tables.

Code: [`platform-go/internal/erase`](platform-go/internal/erase), [`platform-go/internal/outside`](platform-go/internal/outside), [`privacy_erasure.py`](control-plane/app/services/platform/privacy_erasure.py), [`suppress.go`](cdc-sink-go/suppress.go)
</details>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-cost-dark.svg">
  <img alt="" src="docs/assets/readme/band-cost-light.svg" width="100%">
</picture>

### Query cost firewall

**The problem.** One forgotten filter reads a whole table. An agent repeats the same query all night. You learn it from the bill.

**What it does.** Before a query runs, its cost is estimated from the measured size of the columns and partitions it reads. You set the limits: bytes or dollars per query, a budget per day or month, "large tables need a filter", "no `SELECT *` on large tables", "not the same query again and again". The page also finds waste in your query history and says how each saving was worked out.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-cost-dark.webp">
  <img alt="The cost page with demo numbers: spent, wasted, and the queries that waste most, each with the reason" src="docs/assets/readme/screen-cost-light.webp" width="100%">
</picture>

<details>
<summary><b>More: running queries, AI models, reuse, and what it cannot do</b></summary>

- **Running queries** in Snowflake, Databricks, BigQuery and Redshift can be watched and stopped. Optional.
- **Language models:** tokens are counted after each call and charged to the caller's budget.
- **Saved results** can be used again for up to one hour, and suitable queries can move from Trino to DuckDB after a week of equal results. Both are off by default.
- **Reports** on idle warehouses, data transfer bills and teams, with an export in the FOCUS format.
- **When the rule service is away, the cost check lets queries run.** The access check on the same SQL gateway does not: it refuses them. A budget can be passed by a little, because copies of the service compare their totals every two seconds.

Code: [`platform-go/internal/cost`](platform-go/internal/cost), [`platform-go/internal/shortcut`](platform-go/internal/shortcut), [`gateway/queryflux`](gateway/queryflux)
</details>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-access-dark.svg">
  <img alt="" src="docs/assets/readme/band-access-light.svg" width="100%">
</picture>

### AI access control

**The problem.** An AI agent with a database login sees everything that login sees, also the phone numbers.

**What it does.** Every agent has a name and an owner. Rules say what it gets: the real value, a masked value, only some rows, or nothing. When several rules fit, the strictest wins. The check below asks the rule service directly, so you see what an agent would get before it asks.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-access-dark.webp">
  <img alt="The check: a demo support bot asks for a customer table and gets the year of birth only, fixed text for name, e-mail and phone, and real values for country and date" src="docs/assets/readme/screen-access-light.webp" width="100%">
</picture>

<details>
<summary><b>More: tools, models, search, and what it cannot do</b></summary>

- **SQL** through the gateway is read-only and may use only listed functions.
- **Tools (MCP)**, the way agents call other programs: calls and results are checked. The list of allowed tools applies to agents that have an "allow" rule.
- **Language models:** prompts and answers are checked. Tool-call arguments and "reasoning" text inside answers are not.
- **AI search** returns only documents that the asking person may open. When the rights of a document are unknown, nobody gets it.
- **When the rule service is away, access is refused.**
- **Off by default:** approval of changed tools, and the search for hidden instructions in tool texts.

Code: [`platform-go/internal/access`](platform-go/internal/access), [`platform-go/internal/policy`](platform-go/internal/policy), [`platform-go/internal/search`](platform-go/internal/search), [`gateway/agentgateway`](gateway/agentgateway)
</details>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-residency-dark.svg">
  <img alt="" src="docs/assets/readme/band-residency-light.svg" width="100%">
</picture>

### Data residency

**The problem.** A law or a contract says that personal data stays in one region. Nobody can say where all the copies are.

**What it does.** You tag columns and name the region of each destination and engine. The map shows where personal data is stored and which engine may read it. An enforced rule refuses a new connection that would carry tagged columns outside the allowed regions. An unknown region counts as **not** allowed, and an unchecked column counts as tagged.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-residency-dark.webp">
  <img alt="The residency map: demo tables stored in eu-central-1; two European engines may read them, the American one is blocked" src="docs/assets/readme/screen-residency-light.webp" width="100%">
</picture>

<details>
<summary><b>More: running connections, routing, papers, and what it cannot do</b></summary>

- **Creating, starting or changing** a connection against an enforced rule is refused.
- **Running connections** raise an alert. They are paused only when the rule says so.
- **Reads** are checked at the gateways. Sending a query to the engine in the right region is optional and off by default.
- **Papers:** a register of transfers, assessments, and starting rules for privacy laws. They help you to document. They are not legal advice and prove no compliance.

Code: [`platform-go/internal/residency`](platform-go/internal/residency), [`residency_gate.py`](control-plane/app/services/platform/residency_gate.py)
</details>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-more-dark.svg">
  <img alt="" src="docs/assets/readme/band-more-light.svg" width="100%">
</picture>

### And the smaller ones

<table>
<tr>
<td width="50%" valign="top">

**Source and copy, compared**

Reads both sides and says "the same" only when every row and every column was compared. Can run on a schedule and load wrong rows again. Repair is off by default.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-comparisons-dark.webp">
  <img alt="Comparisons: seven demo results, one of them repaired" src="docs/assets/readme/screen-comparisons-light.webp" width="100%">
</picture>

</td>
<td width="50%" valign="top">

**Data contracts and table checks**

Agree on columns, types and allowed values. A broken rule warns, sets the row aside, or holds the table. Checks also find late copies, lost rows and empty columns.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-contract-dark.webp">
  <img alt="A data contract for a demo orders table with three rows that break a rule" src="docs/assets/readme/screen-contract-light.webp" width="100%">
</picture>

</td>
</tr>
<tr>
<td valign="top">

**Column lineage**

Where each column comes from, which steps changed it, and since when. Export as CSV or OpenLineage.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-lineage-dark.webp">
  <img alt="Lineage of a demo customer table with tags and steps" src="docs/assets/readme/screen-lineage-light.webp" width="100%">
</picture>

</td>
<td valign="top">

**Evidence ledger**

Every change of a rule, every approval and every erasure, each entry tied to the one before by a hash. It also says what it cannot prove.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-evidence-dark.webp">
  <img alt="The evidence ledger after a check: 117 demo entries, none changed or missing as far as the ledger itself can tell" src="docs/assets/readme/screen-evidence-light.webp" width="100%">
</picture>

</td>
</tr>
</table>

Also there: a check and a preview for transform steps, a dead letter queue (rows that could not be written: list, send again, discard), changes of the source's columns (added or widened, never dropped), and alerts by e-mail, Slack, Teams, PagerDuty or webhook.

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-flow-dark.svg">
  <img alt="" src="docs/assets/readme/band-flow-light.svg" width="100%">
</picture>

## How it works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/architecture-dark.svg">
  <img alt="Sources are read by the Rust capture worker and by the Go connect service into Redis Streams. Three writers bring the changes to the destinations. Below: control plane and console, lakeops, policyd and the gateways." src="docs/assets/readme/architecture-light.svg" width="100%">
</picture>

**The way of one change**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/change-dark.svg">
  <img alt="Six steps: read, store, check, write, confirm, compare" src="docs/assets/readme/change-light.svg" width="100%">
</picture>

1. **Read.** The capture worker reads the database's own log. No triggers, no polling of your tables.
2. **Store.** The change goes into a Redis stream of its connection. Only then is the position in the source saved.
3. **Check.** The writer applies the contract, leaves out erased people and runs your transform steps.
4. **Write.** Rows are written by key, many in one commit.
5. **Confirm.** Only after the commit is the change taken out of Redis.
6. **Compare.** When you ask, both sides are read and compared.

If a program stops in the middle, the change comes again. Because rows are written by key, the result is the same table: **delivered at least once, stored once**.

| Part | Folder | Language | Does |
|---|---|---|---|
| Capture worker | [`cdc-worker-rust`](cdc-worker-rust) | Rust | Reads PostgreSQL, MySQL, MariaDB and MongoDB |
| Connect | [`platform-go/internal/connect`](platform-go/internal/connect) | Go | Reads all other sources, writes all other destinations |
| Lake writer | [`cdc-sink-go`](cdc-sink-go) | Go | Writes Apache Iceberg |
| PostgreSQL writer | [`transform-worker`](transform-worker) | Python | Writes PostgreSQL |
| lakeops | [`platform-go/cmd/lakeops`](platform-go/cmd/lakeops) | Go | Upkeep, erasure, comparisons |
| policyd | [`platform-go/cmd/policyd`](platform-go/cmd/policyd) | Go | Answers: may this query or tool call run? |
| Control plane | [`control-plane`](control-plane) | Python | API, settings, jobs, evidence |
| Console | [`frontend`](frontend) | TypeScript | What you see on this page |
| Gateways | [`gateway`](gateway) | – | Settings for QueryFlux (SQL) and agentgateway (tools, models) |

<details>
<summary><b>See one connection in the console</b></summary>
<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/screen-connection-dark.webp">
  <img alt="One demo connection: the five stations from source to destination, its tables, commits and events" src="docs/assets/readme/screen-connection-light.webp" width="100%">
</picture>

</details>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-connectors-dark.svg">
  <img alt="" src="docs/assets/readme/band-connectors-light.svg" width="100%">
</picture>

## Sources and destinations

| Mark | Meaning |
|---|---|
| 🟢 **Measured** | Ran against the real software, or the stand-in named beside it. Speed is in the table below |
| 🟡 **Stand-in** | Built, and tested only against an imitation of the service that we wrote or a similar program |
| ⚪ **Not tried** | Built, but it has never sent a request to the service or an imitation |

**31 sources**

| Group | 🟢 Measured | 🟡 Stand-in | ⚪ Not tried |
|---|---|---|---|
| Databases | PostgreSQL, MySQL, MariaDB, MongoDB, SQL Server, Oracle | | |
| Streams | Kafka or Redpanda, MQTT, Amazon Kinesis *(Moto, an imitation of AWS)* | | |
| Files | Amazon S3 or MinIO *(tried on MinIO)*, SFTP | | Google Cloud Storage, Azure Blob Storage |
| Open interfaces | REST API *(own test server)*, MCP tool *(own test server)*, webhook *(test script)* | | |
| Documents | | Google Drive, SharePoint and OneDrive, Box, Dropbox, Confluence, Notion | |
| Business apps | | Salesforce, HubSpot, Stripe, Jira, ServiceNow, NetSuite, SAP (OData) | |
| People and groups | | Microsoft Entra ID, Okta | |

**14 destinations**

| Group | 🟢 Measured | 🟡 Stand-in |
|---|---|---|
| Lakes | Apache Iceberg, Delta Lake *(both on MinIO)* | Microsoft Fabric |
| Databases and warehouses | PostgreSQL, ClickHouse | Snowflake, BigQuery, Amazon Redshift, MotherDuck |
| AI search | pgvector, Qdrant, OpenSearch, Elasticsearch | Pinecone |

<details>
<summary><b>Versions, Iceberg catalogs, file formats and special cases</b></summary>

**Versions that were tried:** PostgreSQL 16 and 18, MySQL 8.0 and 8.4, MariaDB 10.6 and 11.8, MongoDB 7 as a replica set, SQL Server 2022, Oracle Free 23, Kafka 3.9, OpenSearch 3, Elasticsearch 9.6.

| Iceberg catalog | State |
|---|---|
| Nessie, SQL (JDBC) | Tried on real servers |
| Polaris, AWS Glue, Amazon S3 Tables, Unity Catalog, Google BigLake | Unit tests only |
| Other REST catalogs | May work, not tried |
| Hive, DynamoDB | Refused, with a hint what to use instead |

**File formats:** CSV, TSV, text, JSON lines, Parquet, Avro, and mainframe files with a COBOL copybook (never tried with files from a real mainframe).

**Good to know**
- MongoDB must be a replica set. Oracle must run in ARCHIVELOG mode; RAC is not supported.
- MQTT has no deletes.
- The console lists more connector entries than 31 and 14, because it also counts logins that only read query history, for example Databricks and Trino. Those are not places to copy to.

What each connector needs: [docs/platform/CONNECTORS.md](docs/platform/CONNECTORS.md) (HubSpot, Stripe, Notion, NetSuite, SAP and MCP are still missing there).
</details>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-speed-dark.svg">
  <img alt="" src="docs/assets/readme/band-speed-light.svg" width="100%">
</picture>

## Speed

14 sources × 8 destinations = 112 pairs, measured on 28 December 2026. For the lake, PostgreSQL, ClickHouse and Delta Lake these are the **lowest** figures of the last rounds, not the best ones.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/speed-dark.svg">
  <img alt="Bar chart of the lowest speed for 14 sources into the Iceberg lake, PostgreSQL, ClickHouse and Delta Lake, with a line at 100,000 rows per second. All figures are in the table below." src="docs/assets/readme/speed-light.svg" width="100%">
</picture>

**Rows per second, new rows, until the last row was stored**

| From ↓ &nbsp; to → | Iceberg lake | PostgreSQL | ClickHouse | Delta Lake |
|---|--:|--:|--:|--:|
| **PostgreSQL** | 100,978&nbsp;● | 116,248&nbsp;● | 87,585&nbsp;● | 119,610&nbsp;● |
| **MySQL** | 139,010&nbsp;● | 125,247&nbsp;● | 147,507&nbsp;● | 166,285&nbsp;● |
| **MariaDB** | 114,668&nbsp;● | 200,123&nbsp;● | 231,019&nbsp;● | 185,464&nbsp;● |
| **MongoDB** | 74,390&nbsp;● | 77,318&nbsp;● | 75,838&nbsp;● | 103,805&nbsp;○ |
| **SQL Server** | 57,357&nbsp;● | 44,402&nbsp;● | 175,850&nbsp;○ | 159,336&nbsp;○ |
| **Oracle** | 85,261&nbsp;● | 84,724&nbsp;○ | 96,360&nbsp;● | 96,315&nbsp;● |
| **Kafka** | 144,182&nbsp;○ | 157,316&nbsp;○ | 164,438&nbsp;○ | 101,451&nbsp;○ |
| **Files (S3)** | 245,310&nbsp;○ | 198,954&nbsp;○ | 151,571&nbsp;○ | 117,879&nbsp;○ |
| **SFTP** | 193,943&nbsp;○ | 181,969&nbsp;○ | 152,974&nbsp;○ | 123,097&nbsp;○ |
| **MQTT** | 91,513&nbsp;● | 94,792&nbsp;● | 93,615&nbsp;● | 99,025&nbsp;○ |
| **Kinesis** | 103,259&nbsp;○ | 222,849&nbsp;○ | 64,418&nbsp;○ | 44,236&nbsp;○ |
| **REST API** | 217,171&nbsp;○ | 121,325&nbsp;○ | 183,092&nbsp;○ | 155,220&nbsp;○ |
| **MCP tool** | 109,340&nbsp;○ | 121,882&nbsp;○ | 124,106&nbsp;○ | 84,295&nbsp;○ |
| **Webhook** | 187,624&nbsp;● | 86,225&nbsp;● | 157,770&nbsp;● | 151,244&nbsp;● |

● **live**: the rows were inserted while we measured &nbsp;&nbsp; ○ **catching up**: the rows were already waiting at the source

**18 of these 56 pairs are below 100,000.** For some we know why: while we measured live, the test MongoDB itself took only 80,000 to 85,000 inserts a second, and SQL Server's own capture job passes on 70,000 to 83,000. For Kinesis into Delta Lake the cause is not found.

<!-- SEARCH-STORES:START  Replace everything up to SEARCH-STORES:END when the new figures are there. Each cell carries SPEED:source:store. -->
**AI search stores, rows per second**

Text has to be turned into numbers (an "embedding") before it can be searched by meaning, so these pairs are much slower. The figures come from the first round, before any work on speed, with 15,000 to 30,000 rows and two pairs running at the same time. They count from the first stored row, so the wait before it is left out. The test used a stand-in model with 32 numbers per text. Real models use many more, and are slower.

| From ↓ &nbsp; to → | Qdrant | pgvector | OpenSearch | Elasticsearch |
|---|--:|--:|--:|--:|
| **MySQL** | <!-- SPEED:mysql:qdrant -->43&nbsp;¹ | <!-- SPEED:mysql:pgvector -->1,211 | <!-- SPEED:mysql:opensearch -->2,132 | <!-- SPEED:mysql:elasticsearch -->1,443 |
| **PostgreSQL** | <!-- SPEED:postgresql:qdrant -->2,292 | <!-- SPEED:postgresql:pgvector -->2,020 | <!-- SPEED:postgresql:opensearch -->3,569 | <!-- SPEED:postgresql:elasticsearch -->4,579 |
| **MariaDB** | <!-- SPEED:mariadb:qdrant -->4,421 | <!-- SPEED:mariadb:pgvector -->2,341 | <!-- SPEED:mariadb:opensearch -->4,406 | <!-- SPEED:mariadb:elasticsearch -->4,377 |
| **MongoDB** | <!-- SPEED:mongodb:qdrant -->888 | <!-- SPEED:mongodb:pgvector -->1,817 | <!-- SPEED:mongodb:opensearch -->2,393 | <!-- SPEED:mongodb:elasticsearch -->1,509 |
| **SQL Server** | <!-- SPEED:sql-server:qdrant -->3,553 | <!-- SPEED:sql-server:pgvector -->2,119 | <!-- SPEED:sql-server:opensearch -->6,217 | <!-- SPEED:sql-server:elasticsearch -->4,688 |
| **Oracle** | <!-- SPEED:oracle:qdrant -->2,164 | <!-- SPEED:oracle:pgvector -->1,644 | <!-- SPEED:oracle:opensearch -->1,694 | <!-- SPEED:oracle:elasticsearch -->2,639 |
| **Kafka** | <!-- SPEED:kafka:qdrant -->2,539 | <!-- SPEED:kafka:pgvector -->1,355 | <!-- SPEED:kafka:opensearch -->1,541 | <!-- SPEED:kafka:elasticsearch -->2,155 |
| **Files (S3)** | <!-- SPEED:files-s3:qdrant -->1,695 | <!-- SPEED:files-s3:pgvector -->1,248&nbsp;¹ | <!-- SPEED:files-s3:opensearch -->1,385 | <!-- SPEED:files-s3:elasticsearch -->1,308&nbsp;¹ |
| **SFTP** | <!-- SPEED:sftp:qdrant -->1,741 | <!-- SPEED:sftp:pgvector -->997&nbsp;¹ | <!-- SPEED:sftp:opensearch -->1,410&nbsp;¹ | <!-- SPEED:sftp:elasticsearch -->1,120&nbsp;¹ |
| **MQTT** | <!-- SPEED:mqtt:qdrant -->3,940 | <!-- SPEED:mqtt:pgvector -->2,353 | <!-- SPEED:mqtt:opensearch -->3,383 | <!-- SPEED:mqtt:elasticsearch -->3,693 |
| **Kinesis** | <!-- SPEED:kinesis:qdrant -->1,990 | <!-- SPEED:kinesis:pgvector -->1,505&nbsp;¹ | <!-- SPEED:kinesis:opensearch -->1,851&nbsp;¹ | <!-- SPEED:kinesis:elasticsearch -->2,133&nbsp;¹ |
| **REST API** | <!-- SPEED:rest-api:qdrant -->1,169 | <!-- SPEED:rest-api:pgvector -->1,444&nbsp;¹ | <!-- SPEED:rest-api:opensearch -->1,703&nbsp;¹ | <!-- SPEED:rest-api:elasticsearch -->1,370&nbsp;¹ |
| **MCP tool** | <!-- SPEED:mcp-tool:qdrant -->1,689 | <!-- SPEED:mcp-tool:pgvector -->1,002&nbsp;¹ | <!-- SPEED:mcp-tool:opensearch -->1,499&nbsp;¹ | <!-- SPEED:mcp-tool:elasticsearch -->1,393&nbsp;¹ |
| **Webhook** | <!-- SPEED:webhook:qdrant -->470 | <!-- SPEED:webhook:pgvector -->494 | <!-- SPEED:webhook:opensearch -->610 | <!-- SPEED:webhook:elasticsearch -->585 |

¹ This run ended before all rows had arrived. That is so for 15 of the 56. The lowest was MySQL into Qdrant with 500 of 30,000 rows.
<!-- SEARCH-STORES:END -->

**What it ran on**

| | Processors | Memory | Ran |
|---|--:|--:|---|
| Server 1 | 8 vCPU | 24 GB | Source databases, Kafka, file storage, all destinations and Redis, on one disk that writes 90 to 130 MB/s |
| Server 2 | 8 vCPU | 32 GB | The application, and the test services for SFTP, MQTT, Kinesis, REST, MCP, webhook and embeddings |

| Program | Limit in the test | Default in the Helm chart |
|---|---|---|
| Capture worker | 4 CPU, 4 GiB | 2 CPU, 2 GiB |
| Lake writer | 4 CPU, 9 GiB | 4 CPU, 8 GiB |
| Connect | 4 CPU, 6 GiB | 2 CPU, 2 GiB |
| PostgreSQL writer | 4 CPU, 4 GiB | 4 CPU, 4 GiB |

<details>
<summary><b>How it was measured, and what the figures do not say</b></summary>

- **Machines:** two x86-64 virtual machines at Oracle Cloud in one private network, one k3s cluster.
- **Rows:** small, four columns: a number, a name, a price and a note. Mostly 2 to 4 million rows per run, some runs shorter. Wide rows will be slower.
- **Clock:** from the first insert to the last stored row for the live figures. For most "catching up" figures, from the first stored row to the last. That leaves out the start, so a short run as a whole is slower: Kinesis into PostgreSQL averaged 54,737 with the start counted. REST into PostgreSQL is shown with the start counted, because only 3.5 seconds were left without it; an earlier run gave 40,956 that way.
- **Correct:** in every table that was checked after a run, each row was there exactly once.
- **Updates and deletes:** updates ran at 59,301 (MySQL to PostgreSQL), 68,046 (PostgreSQL to PostgreSQL) and 85,584 (MySQL to the lake); deletes at 111,945 to 134,789.
- **Three databases at once:** PostgreSQL, MySQL and MongoDB, 34,000 changes a second each, into Iceberg for two minutes: 12.3 million changes, 2 to 4 seconds behind, totals equal.
- **Stand-ins:** Kinesis was Moto. The REST and MCP servers and the webhook sender were our own. A vendor's limits will be lower.
- **Webhook:** 1,000 events in each request. With one event per request it is slower: 42,000 to 64,000 on a laptop.
- **MongoDB into PostgreSQL:** an earlier, smaller sample gave 52,721.
- **Kinesis:** an earlier round, before the last change, gave 73,124 into the lake and 121,008 into PostgreSQL.
- **A little older:** some ClickHouse and Delta Lake figures (among them MongoDB, SQL Server and Oracle) were measured before the last small change to the code.
- **PostgreSQL as a source:** 2.0.0-alpha.6 has a change for servers that are close by. It was only imitated on the test machines with a system setting. The table shows the figures without it.
- **After a quiet time** the first rows into PostgreSQL can wait 15 to 30 seconds, because its writer scales down to zero.
</details>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-editions-dark.svg">
  <img alt="" src="docs/assets/readme/band-editions-light.svg" width="100%">
</picture>

## Open source and enterprise

> [!WARNING]
> **This is a plan. Nothing here is decided legally.** The repository is private, it has no licence file, and no right to use, copy or share the code is given today.

The idea: everything one company needs to copy its data well becomes the open core. What large or regulated companies need on top becomes the enterprise edition.

| | Planned open source core | Planned enterprise edition |
|---|---|---|
| **Sources** | PostgreSQL, MySQL, MariaDB, MongoDB, Kafka, files, REST, webhook | Oracle, SQL Server, and apps with document rights such as Google Drive, SharePoint, Jira and Salesforce |
| **Destinations** | Iceberg, PostgreSQL, ClickHouse, Delta Lake; pgvector and Qdrant without document rights | Snowflake and BigQuery (at first), Pinecone, OpenSearch |
| **Iceberg upkeep** | Merging and expiry for tables this engine writes | The whole lake |
| **Privacy erasure** | The writer respects the list of erased people | Requests, approval, checks, certificates |
| **Cost, AI access, residency** | Later: a read-only waste report | The three features and the rule service |
| **Trust in the copy** | Compare one table by hand, activity history | Scheduled comparisons, signed evidence for auditors |
| **Transforms and operation** | Transform steps, simple masking, alerts, dead letters, schema changes, metrics | |
| **People** | Password sign-in, fixed roles, one company | Single sign-on and own roles *(partly not built)*, several customers in one installation |
| **Help** | Community | Support with agreed times |

Connectors that are not named here have no place in the plan yet.

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-start-dark.svg">
  <img alt="" src="docs/assets/readme/band-start-light.svg" width="100%">
</picture>

## Quick start

### On your computer

You need Docker with about 10 GB of memory, and `openssl`.

```bash
scripts/start-local.sh
```

The first run builds every image, so it takes a while. It also writes random passwords to `docker/local.settings`, which git ignores.

1. Open <http://localhost:8088> and sign in as `admin`. The password is `ADMIN_PASSWORD` in that file.
2. Add a **source**, for example your test PostgreSQL.
3. Add a **destination**. For the lake that comes with it, choose Apache Iceberg with these values:

   | Field | Value |
   |---|---|
   | Catalog type | `rest` |
   | Catalog address | `http://nessie:19120/iceberg/` |
   | Warehouse | `lake` |
   | Storage address | `http://minio:9000`, path-style access on |
   | Region | `us-east-1` |
   | Access key and secret | `dcraft` and the `S3_PASSWORD` from the file |

4. Add a **connection** between them, choose tables, and watch the first load.

Stop it. Your data stays (add `-v` to delete it too):

```bash
docker compose -f docker/compose.yaml --env-file docker/local.settings down
```

### On Kubernetes

You need Helm and a PostgreSQL database for the settings. Redis and Nessie, an Iceberg catalog, come with the chart.

<details open>
<summary><b>Install with Helm</b></summary>

1. Make a secret. Keep a copy of `ENCRYPTION_KEY` and `PERSON_HASH_KEY`: without the first, saved passwords are lost; without the second, erased people can come back.

   ```bash
   REDIS_PASSWORD=$(openssl rand -hex 24)
   kubectl create secret generic fusion-cdc-secrets \
     --from-literal=DATABASE_URL='postgresql://user:password@host:5432/database' \
     --from-literal=REDIS_URL="redis://:$REDIS_PASSWORD@fusion-redis-master:6379/0" \
     --from-literal=JWT_SECRET_KEY=$(openssl rand -hex 24) \
     --from-literal=ENCRYPTION_KEY=$(openssl rand -hex 24) \
     --from-literal=WORKER_SHARED_SECRET=$(openssl rand -hex 24) \
     --from-literal=POLICYD_TOKEN=$(openssl rand -hex 24) \
     --from-literal=PERSON_HASH_KEY=$(openssl rand -hex 24) \
     --from-literal=ADMIN_PASSWORD="Aa1$(openssl rand -hex 12)"
   echo "$REDIS_PASSWORD"
   ```

2. Write `my-values.yaml`:

   ```yaml
   controlPlane:
     secrets:
       secretName: fusion-cdc-secrets
     admin:
       email: you@example.com
   redis:
     password: "the REDIS_PASSWORD from step 1"
   ```

3. Install. The name `fusion` is part of the Redis address above.

   ```bash
   helm install fusion helm/fusion-cdc -f my-values.yaml
   ```

The images are private, so the cluster needs access to them. To use the Nessie of this chart, also set `nessie.catalog` with your bucket. Databases inside the same cluster must be named in `addresses.allowedInternalHosts`. Both are explained in the [chart's README](helm/fusion-cdc/README.md).
</details>

**Where to go next**

| You want to | Read |
|---|---|
| Set up Helm, encryption, gateways, or upgrade | [helm/fusion-cdc/README.md](helm/fusion-cdc/README.md) |
| Start the gateways | [gateway/README.md](gateway/README.md) |
| See what each connector needs | [docs/platform/CONNECTORS.md](docs/platform/CONNECTORS.md) |
| Work on the code | [contract/README.md](contract/README.md), [docs/platform/BUILD_PLAN.md](docs/platform/BUILD_PLAN.md) |
| See what changed | [CHANGELOG.md](CHANGELOG.md) |

Older files in `docs/` and in the main folder describe 1.x in part. When they disagree with this page, this page is newer.

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-security-dark.svg">
  <img alt="" src="docs/assets/readme/band-security-light.svg" width="100%">
</picture>

## Security

**No person has reviewed the security code.** Automated reviews found 3 critical and 14 high problems before this version. Fixes were made and looked at again, also by programs. A person has to check them before real customers use it.

What is built in:

- **Secrets** of sources and destinations are encrypted in the database.
- **Addresses** that people type are checked, so a connection cannot be pointed at the installation itself or a cloud's metadata service. Other private networks are allowed.
- **Network rules** for every part are on by default. Your cluster's network plugin has to enforce them.
- **Roles** are ready for viewer, editor, rule manager, erasure requester and erasure approver.
- **Transform steps** for PostgreSQL and the lake run in a closed DuckDB: only listed functions, no files, no network. For other destinations our own code runs them, and refuses a step that it cannot repeat exactly.
- **Encryption between parts** (Redis, rule service) is there and off until you give it certificates.

Known to be open: whoever controls the database can rewrite the evidence ledger, unless the ledger has an owner of its own or a copy of its hash is kept outside. One person can lock another's account for a while with wrong passwords. The lake writer's own cloud identity is only safe with one customer per installation.

Please report a problem privately to the maintainers, not in a public issue.

<br>

## Known limits

- **One copy of each:** capture worker, lake writer, connect and the bundled Redis run as one copy. If one stops, copying waits until it is back. It then goes on where it stopped, as long as the source still has its log and Redis still has its data.
- **Vendor services:** most cloud warehouses and all business apps were tried only with stand-ins.
- **Storage:** tried on MinIO. Amazon S3, Google Cloud Storage and Azure were not measured.
- **No standby** in a second region.
- **Deleted files:** when a file disappears from a file source, its rows stay.
- **Columns** that disappear at the source are never dropped at the destination.
- **Restart:** the capture worker takes up to a minute to stop and about 20 seconds to start.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/band-roadmap-dark.svg">
  <img alt="" src="docs/assets/readme/band-roadmap-light.svg" width="100%">
</picture>

## Roadmap

No dates, because none are fixed.

| | Step |
|---|---|
| **Now** | Faster AI search stores |
| **Next** | Tests against the vendors' real services, one account after the other |
| **Next** | A security review by a person |
| **Before anything is opened** | Decide who owns the code, the licence, and which part goes where |
| **Later** | Single sign-on for the console with SAML and SCIM, a connector kit, a read-only health and waste report |

<br>

## Licence

There is no licence yet. Until there is one, all rights stay with the owner of the code. The one exception: [`platform-go/internal/access/extmcp`](platform-go/internal/access/extmcp) holds files taken from agentgateway under their own [Apache-2.0 licence](platform-go/internal/access/extmcp/LICENSE).
