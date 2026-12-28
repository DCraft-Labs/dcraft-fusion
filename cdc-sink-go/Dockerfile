# Redis -> Iceberg merge-on-read sink. cgo is required (embedded DuckDB).
FROM golang:1.26.3-trixie AS builder
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=1 go build -tags=duckdb_arrow -trimpath -ldflags="-s -w" -o /out/cdc-sink .

FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libstdc++6 && rm -rf /var/lib/apt/lists/*
COPY --from=builder /out/cdc-sink /usr/local/bin/cdc-sink
ENTRYPOINT ["/usr/local/bin/cdc-sink"]
