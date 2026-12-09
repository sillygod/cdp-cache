# The builder cross-compiles to linux/amd64 (GOARCH below), so run it on the
# build host's own platform instead of emulating amd64.
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
WORKDIR /app
COPY . /app
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-w -s" -o caddy cmd/main.go


FROM alpine:3.25
# ca-certificates: root CAs for outbound TLS (ACME, https upstreams);
# curl: used by the HEALTHCHECK below (not in the alpine base image).
RUN apk add --no-cache ca-certificates curl
COPY --from=builder /app/caddy /app/caddy
CMD ["./app/caddy", "run", "--config", "/app/Caddyfile"]

HEALTHCHECK --interval=5s --timeout=10s --start-period=5s \
  CMD curl -fs http://localhost:$PORT/health || exit 1
