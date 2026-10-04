# Build stage. Pinned to the same major the toolchain in go.mod expects.
FROM golang:1.26-alpine AS build

WORKDIR /src

# Dependencies are copied and downloaded first so the module cache layer
# survives every change that does not touch go.mod/go.sum.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# VERSION is stamped into the binary and reported by /, /healthz and /readyz,
# so an operator can tell which build a replica is running.
ARG VERSION=dev

# CGO_ENABLED=0 produces a static binary, which is what lets the runtime stage
# be an image with no libc. -trimpath keeps build paths out of the binary;
# -s -w drop the symbol and DWARF tables.
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags "-s -w -X github.com/JAAAACCCCCCKKKK/nograph-forum/internal/api/health.Version=${VERSION}" \
    -o /out/nograph-forum ./cmd/server

# Runtime stage: no shell, no package manager, no libc. There is
# correspondingly no in-image HEALTHCHECK; probe /healthz and /readyz over
# HTTP instead.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/nograph-forum /usr/local/bin/nograph-forum

# Match the PORT and GRPC_PORT defaults in internal/config. Documentation only
# - publishing a port is the runtime's job, and 9091 is the internal gRPC
# surface, which should not be published beyond the service network at all.
EXPOSE 8081 9091

USER nonroot:nonroot

ENTRYPOINT ["/usr/local/bin/nograph-forum"]
