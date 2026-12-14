# Build stage
FROM golang:1.27.3-alpine AS builder

# VERSION is stamped into the binary via -ldflags="-X main.Version=...".
# CI passes the release tag (or commit SHA) here so the value reported by
# `oz_worker_info{version=...}` matches the published Docker tag. Local
# builds without --build-arg fall back to "dev" to match the source default.
ARG VERSION=dev

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-X main.Version=${VERSION}" -o oz-agent-worker .

# Runtime stage
FROM alpine:3.22

# Install ca-certificates for HTTPS connections and create a non-root runtime user.
# alpine:3.22 image layers lag the v3.22 package repos, and apk add does not
# upgrade packages already in the minirootfs. apk upgrade refreshes the base
# (busybox, openssl libs, zlib). Keep openssl/zlib floors so those packages
# stay current even if a future base already includes them.
RUN apk upgrade --no-cache \
    && apk --no-cache add ca-certificates "openssl>=3.5.10-r0" "zlib>=1.4-r0" \
    && addgroup -S oz \
    && adduser -S -D -u 10001 -G oz oz

WORKDIR /app

# Copy the binary from builder
COPY --from=builder /app/oz-agent-worker .
USER oz

ENTRYPOINT ["./oz-agent-worker"]
