# syntax=docker/dockerfile:1
#
# Build from this directory: `make image`, or
#   docker build --build-arg GO_VERSION="$(cat .go-version)" -t cloudflare-aop-controller .
# Releases build their image with goreleaser.Dockerfile instead, from the binaries goreleaser builds.

# No default: a forgotten build arg fails the build instead of silently using a stale version.
ARG GO_VERSION
# The build image: official, on the floating tag .go-version names.
FROM golang:${GO_VERSION} AS build
WORKDIR /src
COPY go.mod go.sum ./
# The only step with network. The modules land in this layer, not a cache mount, so the offline build below still
# finds them when BuildKit has pruned its cache but kept the layer.
RUN go mod download
COPY . .
# The build has no .git, so the version comes in as build args; empty ones fall back to what cli can work out.
ARG VERSION
ARG REVISION
ARG TIME
RUN --network=none \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOPROXY=off GOFLAGS=-mod=readonly \
    go build -trimpath -ldflags "-s -w \
      -X 'go.saifmahmud.name/pkg/cli.Version=${VERSION}' \
      -X 'go.saifmahmud.name/pkg/cli.Revision=${REVISION}' \
      -X 'go.saifmahmud.name/pkg/cli.Time=${TIME}'" \
    -o /out/app .

# Shipped base: distroless static on a floating tag, so each rebuild picks up base fixes. Multi-arch, so it runs on
# arm64 laptops and amd64 nodes; non-root by default.
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/app /app
# distroless's nonroot user by its numeric ID, which the kubelet needs to verify runAsNonRoot.
USER 65532:65532
# Metrics, health probes.
EXPOSE 8090 9090
ENTRYPOINT ["/app"]
CMD ["run"]
