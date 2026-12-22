# Proposal

## Why

The repository holds a design (DESIGN.md) and a constitution but no code. Operators running origins behind Cloudflare need per-hostname Authenticated Origin Pulls to follow the hostnames their Gateway API routes serve, across several clusters and through CA rotations, without hand-kept hostname lists. This change builds the controller: the project scaffold and a reconcile loop safe to run against a real zone once the live check in DESIGN.md has passed.

## What Changes

- Scaffold the Go module `go.saifmahmud.name/cloudflare-aop-controller` on `go.saifmahmud.name/pkg`, adapted from create-go-project's http-service shape: one `run` command (plus `version`) that runs the controller, a metrics server and the health probes in one fx graph; the Echo routers and example modules are left out.
- Run controller-runtime's manager as a kernelrun runner with leader election; its own metrics and probe servers stay off. Probes come from httphealth (with a cache-sync readiness check), and Prometheus metrics from a pkg httpserver on :8090 serving controller-runtime's registry, with the controller's own instruments on the OpenTelemetry API.
- Discover desired hostnames: opted-in Gateways (annotation, optional GatewayClass filter), the HTTPRoutes and GRPCRoutes they accepted, per-listener hostname matching computed by the controller, zones by longest suffix with an optional allowlist; wildcards and zoneless hostnames skipped and reported.
- Manage leaves: RSA-2048 client certificates signed by the CA Secret's CA, naming the cluster in their subject, sharded up to 100 hostnames per zone, uploaded to Cloudflare, recognised after a restart by cluster name plus a signature check against the trusted-siblings bundle, renewed at the renewal point, replaced at once after a CA change, and deleted when stale or empty. Minting refuses a CA the bundle doesn't hold.
- Manage links: own, adopt (fresh sibling leaves only), claim and void (enabled: null), one hostname per write, a ConfigMap record of linked hostnames written before each link, and a short re-check of adopted links; errors never remove anything.
- Report: Events, metrics and decision logs, including quota exhaustion, expired sibling certificates and per-route readiness.
- Package and release: a Helm chart exposing every operator setting as a value, a source Dockerfile, a goreleaser setup building a signed multi-arch image for GHCR, and a tag-triggered release workflow pushing the chart to GHCR as an OCI artifact. Nothing is published by this change.
- Tooling: mise pins, make targets, golangci-lint, CI (lint, tests with envtest, vulnerability scan, chart and release checks), pr-title and dependabot.

Out of scope, each for a later change: the `cleanup` command and its pre-delete hook, a DNS gate, a status CRD, ECDSA leaves, ListenerSet, a kind end-to-end run of the image, and OTLP metric export.

## Capabilities

### New Capabilities

- `hostname-discovery`: which exact hostnames each managed zone must link, derived from opted-in Gateways and the routes they accepted, and which are skipped and reported.
- `leaf-certificate-lifecycle`: minting, sharding, uploading, recognising, renewing, replacing after a CA change and deleting this cluster's leaves, within the zone's certificate quota.
- `hostname-linking`: keeping each desired hostname linked to an active leaf the bundle trusts, by owning, adopting, claiming and voiding links alongside siblings, with the record of linked hostnames.
- `operability`: how an operator runs and observes the controller: configuration, leader election, probes, metrics, Events, logs and the Cloudflare rate limit.
- `release-distribution`: how the controller is packaged and published: the signed multi-arch image and the Helm chart on GHCR, built by goreleaser.

### Modified Capabilities

None: no specs exist yet.

## Impact

- **Capability specs affected:** `hostname-discovery`, `leaf-certificate-lifecycle`, `hostname-linking`, `operability`, `release-distribution`, all new. Every one is carried today by `cloudflare-aop-controller` (its binary, image and chart).
- **Units affected:** the whole repository, which gains its first code: the Go module, `charts/cloudflare-aop-controller`, the two Dockerfiles and goreleaser config, `make/` and `.github/`, `docs/`, plus the README and AGENTS.md build sections.
- **Dependencies added:** `go.saifmahmud.name/pkg` modules at their newest tags, `sigs.k8s.io/controller-runtime`, `sigs.k8s.io/gateway-api`, `github.com/cloudflare/cloudflare-go/v7`, `go.opentelemetry.io/otel/exporters/prometheus`, `golang.org/x/time` (rate limiter), and a direct import of `github.com/prometheus/client_golang` (promhttp, already pulled in by controller-runtime); test-only testify, gomock and envtest. design.md names each and why.
- **External systems:** Cloudflare's API (hostname certificates, hostname links, zones) and the cluster's API server. Nothing is called against a real zone by this change; the live check in DESIGN.md gates the first real zone.
- **Rollout:** nothing is released yet. The first release follows the rollout rule: one cluster (for example eu-1) completes a resync before its siblings get it.
- **Replaced rather than updated in place:** nothing; there is no prior state.
- **BREAKING:** none, since nothing is released.
- **Divergence from the principles and conventions:** none. The record ConfigMap holds hostnames, not secrets, and Cloudflare stays the source of truth for where each link points.
- **Module path:** `go.saifmahmud.name` answers go-get only for `/pkg` today. Local builds and goreleaser work from the checkout; `go install` and pkg.go.dev need a go-import entry for this path pointing at `github.com/sikhlana/cloudflare-aop-controller`, outside this repository.
