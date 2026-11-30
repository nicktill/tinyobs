# Build stage
FROM golang:1.23-alpine AS builder

WORKDIR /build

# Install build dependencies
RUN apk add --no-cache git

# Copy go mod files
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build both binaries for the platform being built (amd64 or arm64, set by
# buildx), so the image runs natively on Apple Silicon and ARM servers.
ARG TARGETOS=linux TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
    -ldflags='-w -s' \
    -o tinyobs-server \
    ./cmd/server

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
    -ldflags='-w -s' \
    -o tinyobs-example \
    ./cmd/example

# Runtime stage
FROM alpine:3.20

RUN apk --no-cache add ca-certificates tzdata wget

WORKDIR /app

# Copy binaries from builder
COPY --from=builder /build/tinyobs-server .
COPY --from=builder /build/tinyobs-example .
# The dashboard is compiled into the binary. The config and rules are used
# when TINYOBS_CONFIG points at them (docker-compose does); mount your own.
COPY --from=builder /build/tinyobs.yml /build/rules.yml ./

# Create data directory
RUN mkdir -p /app/data && chmod 755 /app/data

# Listen on all interfaces inside the container; publish the port on the host
# loopback (see docker-compose.yml), or set TINYOBS_AUTH_TOKEN.
ENV TINYOBS_LISTEN=0.0.0.0:8080
EXPOSE 8080

# Health check
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://localhost:8080/-/healthy || exit 1

# Run the server
CMD ["./tinyobs-server"]

