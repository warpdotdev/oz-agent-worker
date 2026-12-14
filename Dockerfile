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
# Explicitly pin openssl>=3.5.10-r0 (OpenSSL 3.5.10), zlib>=1.4-r0, and
# busybox>=1.37.0-r21 since alpine:3.22 is a rolling tag and the base image
# layer alone may not yet carry the fix. apk add does not upgrade packages
# already present in the minirootfs.
RUN apk --no-cache add ca-certificates "openssl>=3.5.10-r0" "zlib>=1.4-r0" \
    "busybox>=1.37.0-r21" "busybox-binsh>=1.37.0-r21" "ssl_client>=1.37.0-r21" \
    && addgroup -S oz \
    && adduser -S -D -u 10001 -G oz oz

WORKDIR /app

# Copy the binary from builder
COPY --from=builder /app/oz-agent-worker .
USER oz

ENTRYPOINT ["./oz-agent-worker"]
