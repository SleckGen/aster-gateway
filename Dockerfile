FROM golang:1.24-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/aster-gateway ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/aster-gateway /usr/local/bin/aster-gateway
EXPOSE 8080
ENV HTTP_ADDR=0.0.0.0:8080
ENTRYPOINT ["/usr/local/bin/aster-gateway"]
