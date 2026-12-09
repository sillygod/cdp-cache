FROM alpine:3.25
# ca-certificates: root CAs for outbound TLS (ACME, https upstreams);
# curl: used by the HEALTHCHECK below (not in the alpine base image).
RUN apk add --no-cache ca-certificates curl
COPY caddy /app/caddy
CMD ["./app/caddy", "run", "--config", "/app/Caddyfile"]

HEALTHCHECK --interval=5s --timeout=10s --start-period=5s \
  CMD curl -fs http://localhost:$PORT/health || exit 1
