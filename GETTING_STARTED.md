# Getting started

## On one machine

You need Docker with about 10 GB of memory.

```bash
scripts/start-local.sh
```

The first run builds every image (this takes a while) and creates random secrets in `docker/local.settings`, which git ignores. Open http://localhost:8088 and sign in as `admin` with the `ADMIN_PASSWORD` from that file.

To use the lake that comes with it, add an Iceberg destination with catalog type `rest`, catalog address `http://nessie:19120/iceberg/`, warehouse `lake`, storage address `http://minio:9000`, path-style access on, region `us-east-1`, key `dcraft`, and `S3_PASSWORD` as its secret.

The query gateways start separately: [gateway/README.md](gateway/README.md).

Stop with `docker compose -f docker/compose.yaml --env-file docker/local.settings down`. Adding `-v` also deletes the data.

## On Kubernetes

See [helm/fusion-cdc/README.md](helm/fusion-cdc/README.md).

## Where things are

| Folder | What | Language |
|---|---|---|
| `cdc-worker-rust` | Reads the sources | Rust |
| `cdc-sink-go` | Writes to Iceberg | Go |
| `transform-worker` | Writes to PostgreSQL | Python |
| `platform-go` | `lakeops`: upkeep, erasure, proof. `policyd`: cost, access and residency rules | Go |
| `control-plane` | API, settings, jobs, evidence | Python |
| `frontend` | Console | TypeScript |
| `gateway` | Settings of the two query gateways | – |
| `contract` | What the parts agree on. Read this first | – |

The plan and who owns what: [docs/platform/BUILD_PLAN.md](docs/platform/BUILD_PLAN.md).
