FROM golang:1.26-trixie AS builder
WORKDIR /src
COPY go.mod go.su[m] ./
RUN go mod download
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=builder /out/ /usr/local/bin/
# Run "policyd" or "lakeops".
CMD ["/usr/local/bin/policyd"]
