# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY web ./web

ARG VERSION=1.3.0-hub.5
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X 'main.Version=${VERSION}'" -o /out/mgy ./cmd/gateway

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -H -u 10001 mgy

WORKDIR /data
COPY --from=builder /out/mgy /usr/local/bin/mgy
RUN chown -R mgy:mgy /data

USER mgy
ENV HOME=/data \
    MULTIGRAVITY_DATA_DIR=/data \
    MULTIGRAVITY_HOST=0.0.0.0 \
    MULTIGRAVITY_PORT=58900 \
    MGY_HUB_HEADLESS=1 \
    MGY_DISABLE_DISCOVERY=1 \
    CF_TUNNEL_ENABLED=0

EXPOSE 58900
ENTRYPOINT ["/usr/local/bin/mgy"]
CMD ["hub", "-headless", "-host", "0.0.0.0", "-port", "58900", "-no-discovery"]
