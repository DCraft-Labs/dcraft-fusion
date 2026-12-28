FROM golang:1.26-trixie AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/lake-mcp .

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=builder /out/lake-mcp /usr/local/bin/lake-mcp
CMD ["/usr/local/bin/lake-mcp"]
