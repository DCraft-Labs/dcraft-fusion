FROM rust:1.98-slim AS builder
WORKDIR /app
RUN apt-get update && apt-get install -y --no-install-recommends pkg-config libsqlite3-dev libssl-dev && rm -rf /var/lib/apt/lists/*
COPY Cargo.toml Cargo.lock ./
COPY src ./src
RUN cargo build --release

# The helper for sources behind an SSH server.
FROM golang:1.26-trixie AS tunnel
WORKDIR /src
COPY tunnel/go.mod tunnel/go.sum ./
RUN go mod download
COPY tunnel ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/fusion-tunnel .

FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=builder /app/target/release/cdc_worker_rust /usr/local/bin/cdc_worker_rust
COPY --from=tunnel /out/fusion-tunnel /usr/local/bin/fusion-tunnel
RUN mkdir -p /var/lib/cdc
CMD ["/usr/local/bin/cdc_worker_rust"]
