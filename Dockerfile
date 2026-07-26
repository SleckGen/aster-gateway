FROM golang:1.24-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/aster-gateway ./cmd/server \
    && mkdir -p /out/data \
    && chown 65532:65532 /out/data

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/aster-gateway /usr/local/bin/aster-gateway
COPY --from=builder --chown=65532:65532 /out/data /data
WORKDIR /data
EXPOSE 8080
ENV HTTP_ADDR=0.0.0.0:8080
ENV DATABASE_DSN=file:/data/aster-gateway.db
ENTRYPOINT ["/usr/local/bin/aster-gateway"]
