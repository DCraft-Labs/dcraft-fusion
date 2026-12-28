# One platform: architecture and build plan

Copy data from databases into a lakehouse, keep it fast, erase people from it, and control who and what may query it.
Five modules on one base. Each can be switched on or off per customer. All of it runs in the customer's own cloud.

## 1. Architecture

```
            Console (React)
                 |
            Control plane (Python)  <-- shared tables, rules, job queue, evidence ledger
             |        |         \
   routing   |        | jobs     \ rules
             v        v           v
 Sources -> Capture   lakeops     policyd  <-- QueryFlux (SQL)          <-- people, BI tools
            (Rust)    (Go)        (Go)     <-- agentgateway (AI tools)  <-- AI agents
              |         |                          |
            Redis       |                          v
              |         v                       Engines: Trino, DuckDB, Snowflake, Databricks
              +-> Sink (Go) -> Iceberg tables <----+
```

- **Copy side** (capture, Redis, sink, lakeops): seconds of delay are fine, losing a row is not.
- **Query side** (gateways, policyd): must answer in milliseconds and stay up. It never waits for the copy side.
- They meet only in the control plane. A heavy compaction cannot slow a query decision.

| Module | What it does | Where its logic lives |
|---|---|---|
| Upkeep (#7) | Merges small files, removes old versions, moves tables to Iceberg v3 | `lakeops`: `internal/upkeep` |
| Privacy (#3) | Erases a person, proves it, keeps them out; compares source and lake | `lakeops`: `internal/erase`, `internal/proof` |
| Cost (#1) | Finds wasted spend, estimates cost, stops expensive queries | `policyd`: `internal/cost` |
| Access (#5) | Decides what people and AI agents may see and which tools they may call | `policyd`: `internal/access` |
| Residency (#9) | Keeps personal data inside its allowed regions | `policyd`: `internal/residency` |

## 2. Languages

| Part | Language | Why |
|---|---|---|
| Capture | Rust | Already written and measured there; steady memory at high event rates |
| Sink, `lakeops` | Go | `iceberg-go` can write deletion vectors, compact and expire. The Python and Rust libraries cannot do all of this yet |
| `policyd` | Go | Shares types and lake code with `lakeops`; good HTTP and gRPC servers. Saves a fourth server language |
| Control plane | Python (FastAPI) | Already there. It handles settings, not data volume |
| Console | TypeScript (React) | Already there |
| Gateways | Not ours | QueryFlux and agentgateway, pinned versions, both replaceable |

Other sources and destinations: see [CONNECTORS.md](CONNECTORS.md). No new language is added. The older Python workers stay only until their Rust or Go replacement passes the tests.

## 3. Who builds what

One chat per row, each on its own branch and folder, all cut from `platform/base`.
**A chat edits only its own files.** Need a change elsewhere? Message that chat or the lead.

| Chat | Branch | Owns |
|---|---|---|
| Capture | `platform/capture` | `cdc-worker-rust/`, `cdc-workers/`, `control-plane/app/api/internal.py` |
| Lake (#7) | `platform/lake` | `cdc-sink-go/` (not `suppress.go`), `transform-worker/`, `platform-go/internal/{lake,upkeep}`, `api/platform/upkeep.py` |
| Privacy (#3) | `platform/privacy` | `platform-go/internal/{erase,proof}`, `cdc-sink-go/suppress.go`, `api/platform/privacy.py` |
| Cost (#1) | `platform/cost` | `platform-go/internal/cost`, `platform-go/cmd/policyd/queryflux.go`, `gateway/queryflux/`, `api/platform/cost.py` |
| Access (#5, #9) | `platform/access` | `platform-go/internal/{access,residency}`, `platform-go/cmd/policyd/agentgateway.go`, `gateway/agentgateway/`, `api/platform/{access,residency}.py` |
| Console | `platform/console` | `frontend/`, and the existing `control-plane/app/api` files whose features are fake |
| Lead | `platform/base` | `contract/`, `docs/platform/`, shared platform files, `helm/`, `docker/`, CI, merging |

Shared-file rules:
- Python helpers go in `control-plane/app/services/platform/<module>*.py`.
- **Tables:** at most one new migration per chat, with `down_revision = "i3c4d5e6f7a8"`. The lead joins them.
- **`platform-go/go.mod`:** anyone may add a dependency. The lead runs `go mod tidy` when merging.
- `cmd/lakeops/main.go`, `cmd/policyd/main.go` and `http.go` change only by adding one line to register something.

## 4. Order

1. **Base** (done): contract, tables, ledger, job queue, policy engine, services that start.
2. **All six chats at once.** Two hand-overs: Lake commits `internal/lake` first, because Privacy needs it. The sink learns format 2 before Capture switches it on.
3. **Join**, in this order: Lake, Capture, Privacy, Cost, Access, Console. Compile after each.
4. **Package:** images, Helm switches per module, one command to start everything locally.
5. **Test everything**, then launch.

## 5. What "launchable" means

| # | Must be true |
|---|---|
| 1 | MongoDB, MySQL and PostgreSQL reach Iceberg with no lost, wrong or extra rows, through stops and restarts at every stage |
| 2 | Two other engines read the same correct rows while upkeep runs |
| 3 | A person is erased from every live file, stays out after a reload, and a legal hold blocks it |
| 4 | An expensive query is stopped with a reason. With `policyd` off, it runs |
| 5 | An AI agent cannot read a tagged column or call a tool it was not given. With `policyd` off, it is refused |
| 6 | Personal data does not leave its region through the gateway |
| 7 | No password in Redis, logs or the ledger. No default login |
| 8 | Every screen shows real data or says that there is none |
| 9 | Installs with one Helm command and upgrades from 1.7.13 |

Known limits to state openly: someone who connects to the warehouse directly bypasses the gateways, so customers must close that path.
100,000 events a second end to end is the target and has not been shown yet.

## 6. Tests

The owner asked for code first and tests afterwards. Until then every chat keeps its code compiling and lists in its report what it has not run.
**Nothing from these branches goes to production before the table above has been tested.**

## 7. Removed from the repository

`cdc-workers-go`, `cdc-rust-spike`, `user-management`, `flyway`, unused schema files, old setup scripts and reports, and nine screens no route led to.
Next, in the Console chat: Spark screens and settings, and buttons that pretend to work (alert channel test, rule evaluation).
