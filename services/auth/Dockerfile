# Build stage. Pinned to the same major the toolchain in go.mod expects; CI
# derives its Go version from that file, so the two move together.
FROM golang:1.25-alpine AS build

WORKDIR /src

# Dependencies are copied and downloaded first so the module cache layer
# survives every change that does not touch go.mod/go.sum.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# VERSION is stamped into the binary and reported by /, /healthz and /readyz,
# so an operator can tell which build a replica is running. Pass a commit SHA
# or a tag: docker build --build-arg VERSION=$(git rev-parse --short HEAD) .
ARG VERSION=dev

# CGO_ENABLED=0 produces a static binary, which is what lets the runtime stage
# be a scratch-like image with no libc. -trimpath keeps build paths out of the
# binary; -s -w drop the symbol and DWARF tables.
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags "-s -w -X github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/health.Version=${VERSION}" \
    -o /out/nograph-auth ./cmd/server

# Runtime stage. distroless/static carries CA certificates (needed to reach
# GitHub over TLS) and nothing else - no shell, no package manager, no libc.
# There is correspondingly no in-image HEALTHCHECK: nothing exists to run one.
# Probe it over HTTP instead, which is what /healthz and /readyz are for.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/nograph-auth /usr/local/bin/nograph-auth

# Match the PORT and GRPC_PORT defaults in internal/config. Documentation only
# - publishing a port is the runtime's job, and 9090 is the internal gRPC
# surface, which should not be published beyond the service network at all.
EXPOSE 8080 9090

# The image ships no .env; configuration is injected by the runtime. See
# .env.example for the full set.
USER nonroot:nonroot

ENTRYPOINT ["/usr/local/bin/nograph-auth"]
