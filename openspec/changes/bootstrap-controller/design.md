# Design

## Context

The repository has DESIGN.md (the controller's design, failure modes and open questions) and the constitution, and no code. See proposal.md for why. This design turns DESIGN.md into a buildable shape on `go.saifmahmud.name/pkg`, using the decisions taken while exploring it; the specs hold the requirements and this file doesn't restate them.

Facts the approach rests on, checked against source at these versions:

- controller-runtime `v0.25.3`: `Manager.Start` blocks, returns nil once its context ends and returns `errors.New("leader election lost")` when the lease is lost (`pkg/manager/internal.go:488-499,630-643`). Its metrics and probe servers switch off with `"0"`. Its package loggers hang off a global, so `ctrl.SetLogger` is needed even with `Options.Logger` (`pkg/internal/log/log.go:25-31`). Its Prometheus registry is a package-level `metrics.Registry`. Informers are created lazily when a controller starts, so without warm-up non-leaders cache little (decision 4 turns warm-up on).
- gateway-api `v1.7.1` (needs Go 1.27): a parent's Accepted condition is true when any one listener accepts (`apis/v1/shared_types.go:106-113`), so per-listener matching must be computed. GRPCRoute is v1.
- cloudflare-go `v7.16.0`: the certificate list returns each certificate's PEM; a hostname read returns the linked certificate's PEM and expiry (`origin_tls_client_auth/hostname.go:96-124`); no endpoint lists a zone's links; 10 certificates per zone and 100 hostnames per certificate; void is `enabled: null`; the SDK retries twice and waits out `Retry-After` with no cap.
- External DNS `v0.24.0` filters Gateway routes by acceptance and computes listener matching itself (`source/gateway.go:470-531`), the model for discovery.
- pkg (newest tags at proposal time): cli v0.5.1, kernel v0.6.0, kernelrun v0.6.0, config/configloader v0.5.0, config/configvalidator v0.4.0, config/configvalue v0.2.0, log v0.4.0, telemetry v0.8.0, http/httpserver v0.11.0, http/httphealth v0.4.0; Go 1.27. pkg's `telemetry/metric` exports over OTLP only and takes no extra producer.

## Goals / Non-Goals

**Goals:**
- One fx graph on pkg's kernel in which controller-runtime's manager, the metrics server and the probes are runners of one `run` command.
- A reconcile loop that keeps Cloudflare API use proportional to change, so a quiet cluster costs only the resync and the adopted re-checks.
- Every Cloudflare and Kubernetes dependency behind a consumer-declared interface, so the decision logic is unit-tested with gomock and the whole loop is integration-tested against envtest and a Cloudflare stub.

**Non-Goals:**
- Running the decision logic on non-leaders, or sharing work between replicas.
- Exporting metrics over OTLP (pkg can't take controller-runtime's registry as a producer yet).
- Any call to a real Cloudflare zone from tests or CI.

## Decisions

### 1. Adapted http-service shape with one `run` command

Start from create-go-project's http-service templates (Makefile, make/, mise.toml, .golangci.yml, CI, Dockerfile, config package, configtest helpers, graph test) and change what a controller needs:

```
main.go --> cli.Main(cmd.Root)
cmd/root.go   app.New(); root + version + run
cmd/run.go    k.Command("run", ..., runRunners())
  runRunners: controller.ProvideRunner()           kernelrun "controller"
              httpserver.ProvideRunner(metrics.Name) :8090
              httphealth.ProvideRunner()             :9090
internal/app        Infrastructure / Domain / Service tiers
internal/config     Config (fx.Out), defaults, Validate
internal/kube       rest config, scheme, manager, cache scoping, leader election
internal/cloudflare SDK adapter, rate limiter, token reloader
internal/discovery  desired hostnames per zone (pure)
internal/zones      zone list and longest-suffix resolution
internal/leaves     minting, ownership, freshness (pure, crypto/x509)
internal/links      own/adopt/claim/void decisions (pure) and the record
internal/controller the reconciler and its runner
internal/metrics    the metrics server
```

Dropped: the public and private Echo routers, httprouter, httpnegotiation, httpvalidation and the greeting/hello examples. `run` rather than `serve`, since it runs a controller and HTTP is incidental. Rejected: starting from the cli-tool template (more to add than to delete).

### 2. The manager is a kernelrun runner built lazily

`controller.ProvideRunner()` registers the kernelrun runner `controller`. Its constructor takes the manager and the reconciler, calls the reconciler's setup against the manager, and returns `mgr.Start` as the runner's `Func`. Nothing builds the manager in an `fx.Invoke`, so `version` and graph tests never need a cluster, and no goroutine starts outside a runner.

- Leader election: `LeaderElectionID` from config (the chart sets one per release), the namespace auto-detected in-cluster, `LeaderElectionReleaseOnCancel: true`. A lost lease makes `Start` return an error; kernelrun counts it as a crash, the process exits non-zero and the kubelet restarts it.
- Shutdown: `GracefulShutdownTimeout` is a developer setting of 10s, under kernel's 15s stop timeout and the chart's 30s grace period.

Rejected: registering the reconciler from an `fx.Invoke` (builds the manager, and so needs a cluster, in every command); running the manager outside the kernel (two lifecycles and two signal paths).

### 3. Logging goes through the app's slog logger

The manager gets `logr.FromSlogHandler(logger.Handler())`. The app tier adds one `fx.Invoke` that installs `ctrl.SetLogger` and `klog.SetSlogLogger` with the same logger, as kernel installs `slog.SetDefault`. They are process-wide third-party globals the app installs explicitly; without `ctrl.SetLogger`, controller-runtime prints a warning with a stack trace 30 seconds after start and drops its own logs.

A log middleware in `internal/app` lowers one controller-runtime record to Debug: on every clean stop the leader releases its lease, client-go reports the release as a lost lease, and the manager logs `error received after stop sequence was engaged` with err `leader election lost` at Error (`pkg/manager/internal.go:534-540`), which would fire error-log alerts on every rollout. A lease lost while running still ends the run, which kernelrun logs at Error. The same middleware lowers controller-runtime's `Reconciler error`, logged at Error for every failed zone reconcile and every retry: the controller logs its own Warn line for each failure, and a transient Cloudflare error retried under backoff would otherwise fire error-log alerts too, so alerts belong on the API error metric.

### 4. Probes from httphealth; controller-runtime's probe server off

`HealthProbeBindAddress: "0"`. httphealth serves `/healthz` and `/readyz` on 9090, follows the metrics server, and gets one check, `cache`, which calls `mgr.GetCache().WaitForCacheSync` under the check's timeout.

Controller warm-up is on (`Controller.EnableWarmup`, beta in controller-runtime v0.25), so every replica starts its controllers' sources and syncs its informers before it holds the lease, as the constitution's "every replica syncs caches" requires. Without it, informers are created only when a controller starts on the leader, so a standby's `cache` check would pass with nothing cached and a failover would begin with a cold cache. Rejected: warm-up off (readiness meaningless on standbys, slower failover).

### 5. Metrics: pkg httpserver over controller-runtime's registry, own instruments on OTel

controller-runtime's metrics server is off (`BindAddress: "0"`). A pkg `httpserver` server named `metrics` on 8090 serves `promhttp.HandlerFor(metrics.Registry, ...)`, so its drain, timeouts and readiness are pkg's. The controller's own instruments use the injected `otelmetric.MeterProvider`. The app supplies that provider through `metric.AsMeterProvider`: an SDK provider whose reader is OpenTelemetry's Prometheus exporter registered on `metrics.Registry`, with no extra Go or process collectors (controller-runtime registers those). Traces go through pkg's `trace.Module` over OTLP when an endpoint is set.

- New dependencies: `go.opentelemetry.io/otel/exporters/prometheus`, OpenTelemetry's own exporter from the repo pkg's OTel modules come from, since hand-writing a Prometheus bridge for OTel instruments would duplicate it; and a direct import of `github.com/prometheus/client_golang/prometheus/promhttp`, already in the graph through controller-runtime, which serves a registry in the exposition format with content negotiation that a hand-written handler would have to copy.
- The controller's own instruments: per zone, hostnames desired, linked and pending; own leaves and the earliest expiry among them; leaves the current CA didn't sign; expired sibling certificates; calls and errors by operation; reconcile duration; adopted re-check cycle length. Attributes are only zone, operation and outcome.
- Cost: no OTLP metric export. A pkg option such as `metric.WithProducer` would let a later change add it.
- Rejected: controller-runtime's own metrics server (a second HTTP stack outside pkg's drain and readiness, and Prometheus-client instruments instead of OTel); OTLP only (drops controller-runtime's workqueue, reconcile and leader metrics).

### 6. Reconcile keyed by zone, with an in-memory view of Cloudflare

Zones aren't Kubernetes objects, so the reconciler's workqueue keys are zone names, fed by a channel source:

- Any change to a watched object (Gateway, GatewayClass, HTTPRoute, GRPCRoute, Namespace labels, the CA Secret, the bundle ConfigMap) enqueues every managed zone. Discovery recomputes the desired set from the cache; that is in-memory work, cheap at thousands of routes.
- The workqueue never runs one key twice at once, so each zone is serialised. A zone starts a rotation only when none is in progress there; a rotation is in progress while the zone holds both a stale own leaf something still points at and a current own leaf uploaded as its target, which is the state rebuilt from Cloudflare below. So a CA change with several stale leaves takes one spare slot at a time. Zones run concurrently up to a small bound.
- Each zone keeps an in-memory view: its certificates (from the list, with PEM) and the last-read link of every desired, recorded and adopted hostname. An event-driven reconcile acts only on differences between the desired set and that view, reading a hostname's link immediately before writing it.
- `RequeueAfter` drives the timed work, and each zone reconcile returns the earliest of: the adopted re-check (re-read adopted links only), the full resync (re-list certificates and re-read every desired and recorded hostname), the earliest renewal point among the zone's own leaves, and, while a rotation waits for activation, a short poll of 30 seconds.
- A rotation is state carried across reconciles, never a blocking wait: each reconcile does the next step it can (upload the target, repoint some hostnames within the rate limit, read statuses, delete the old leaf once nothing points at it) and returns. The state can be rebuilt from Cloudflare (stale own leaf, current own leaf with room, link reads), so a restart or failover resumes it. The zone's other work proceeds in the same reconciles.
- A leader-only zone-list runnable lists zones at start and every resync interval, keeps the last complete list, and feeds the channel source the managed zones; a zone appearing in the list is enqueued. Discovery resolves only against that list, and nothing is reported as zoneless before the first complete list. A failed or partial listing keeps the previous list.
- On becoming leader (start or failover), each zone's first reconcile loads the record and does a full resync before acting on differences.
- The in-memory view keeps, per hostname that stopped being desired, when it did; a void is due once it has stayed undesired for one adopted re-check interval, and that due time joins the `RequeueAfter` candidates. A hostname desired again before then is dropped from the list with no write. On becoming leader the clock starts at the first reconcile.

Rejected: one global key (serialises unrelated zones); keys per route (a zone's quota and shards need the whole zone at once).

### 7. Cloudflare access behind a consumer interface

`internal/cloudflare` adapts cloudflare-go v7 to a small interface declared by its consumers: list zones, list certificates, upload, delete, read a hostname, write one hostname. The adapter:

- paces every call through a `golang.org/x/time/rate` limiter at the configured rate with a burst of 1 (new dependency: the Go team's maintained limiter; a hand-written token bucket would duplicate it), behind a two-lane queue that serves change-driven calls (reads before a claim or void, link writes, uploads, deletes) before periodic re-check and resync reads;
- maps a hostname read that finds no association to "unlinked" rather than an error (the stub answers 404 for it, and the live check confirms Cloudflare's actual answer), so a never-linked hostname can be claimed;
- gives every call a 30s deadline, keeps the SDK's two retries inside it, and leaves longer backoff to the workqueue's rate limiter, so a 429 asking for five minutes fails the call instead of blocking a worker;
- sets the `Authorization` header per request from a `configvalue` reloader through an SDK middleware, so a rotated token file is picked up within the reloader's interval (the SDK's own token option is fixed at construction);
- writes `enabled: null` through the SDK's param fields to void, and reads a null `enabled` through the response's JSON metadata, since the decoded bool can't tell null from false.

### 8. Leaves with crypto/x509; ownership by name and signature, freshness by time

- Minting: RSA-2048 key, random 128-bit serial, `NotBefore` a few minutes in the past for clock skew, `NotAfter` at the configured lifetime but never past the CA's `NotAfter`, `KeyUsageDigitalSignature`, `ExtKeyUsageClientAuth` only, `IsCA: false`, subject `O=cloudflare-aop-controller, CN=<cluster name>`, signed by the CA Secret's key.
- Ownership: subject matches, and `CheckSignatureFrom` succeeds against some CA in the bundle. A signature check rather than `Verify`, so an expired own leaf is still recognised and can be cleaned up.
- Stale: owned and either not signed by the current CA, or with no more validity left than the renewal point while the current CA outlives it, so a new leaf would expire later; a leaf capped at an expiring CA's expiry isn't rotated for time on every pass. Fresh (for adopting a sibling's leaf): valid for more than half the renewal point, so a healthy owner renews its leaf before any sibling would claim it.
- Link statuses: initializing, pending deployment and active count as in progress or done, so a fresh trusted sibling link in any of them is adopted, a fresh own link in any of them is kept, and an own link to a stale leaf in any of them is left for the zone's rotation to repoint; deployment timed out, pending deletion, deleted and deletion timed out count as failed or going, so a sibling's hostname is claimed and an own link is rewritten, to the shard's current leaf or, mid-rotation, to the rotation's target.
- The CA is usable only when its key matches its certificate, it hasn't expired and the certificate is in the bundle. An empty, missing or unparsable bundle stops every Cloudflare write and freezes the metrics at their last values until it's readable again.
- Sharding: new hostnames go to the first non-stale own leaf with room. A zone keeps `ceil(n / 100)` own leaves for its n own-linked hostnames plus the target of a rotation in progress; any other own leaf nothing points at is deleted, which trims duplicates from an upload that timed out after succeeding.

### 9. The record is a ConfigMap written with optimistic concurrency

The record lives in the controller's namespace under a name from config (the chart derives it from the release). It holds one key per zone, whose value is the sorted list of hostnames, one per line; a zone at its quota needs about 50 KB, far under the ConfigMap limit. Only the leader touches it, so it is read through the manager's uncached API reader and kept in memory, not watched. Zone workers run concurrently, so record writes go through one in-process writer that applies every zone's pending changes in turn; `Update` with the read resource version and a retry on conflict guard only against a stale former leader. The first write creates it. A hostname is added before its link write and removed after its void succeeds, or when a read shows it no longer points at an own leaf (a sibling claimed it).

### 10. Cache scoping and RBAC by name

`cache.Options.ByObject` limits Secrets to the CA Secret's namespace with a `metadata.name` field selector, and ConfigMaps to the bundle's namespace and name the same way; field selectors match one name, which is why the record stays out of the cache. The chart's RBAC:

- ClusterRole: `get`, `list`, `watch` on Gateways, GatewayClasses, HTTPRoutes, GRPCRoutes and Namespaces (listeners can select route namespaces by label, so Namespace labels feed discovery and are watched); `create` and `patch` on Events in both the legacy (`""`) and `events.k8s.io` API groups, because an Event is created in the namespace of the object it's about.
- Role in the CA Secret's namespace and the bundle's namespace: `get`, `list`, `watch` on the CA Secret and the bundle ConfigMap by `resourceNames`, which the API server honours for list and watch requests carrying a matching `metadata.name` field selector.
- Role in the controller's namespace: the lease (`get`, `create`, `update` on `leases`), and the record (`get` and `update` by `resourceNames`, plus `create`, which can't be limited by name).

### 11. Configuration keys

| Key | Default | Notes |
|-----|---------|-------|
| cluster_name | none (required) | lowercase letters, digits, hyphens |
| cloudflare.api_token | none (required) | configvalue: literal or file: URI |
| cloudflare.zones | empty (all) | allowlist of zone names |
| cloudflare.requests_per_second | 1 | greater than 0 |
| gateways.gateway_classes | empty (all) | |
| ca_secret.namespace, ca_secret.name | none (required) | namespace defaults to the controller's |
| trust_bundle.namespace, trust_bundle.name, trust_bundle.key | key ca.crt | namespace defaults to the controller's |
| record.name | cloudflare-aop-controller-record | in the controller's namespace |
| kubernetes.namespace | in-cluster namespace | the chart sets it from the downward API |
| leader_election.enabled, leader_election.id | true, cloudflare-aop-controller | |
| timing.resync_interval | 10m | |
| timing.adopted_recheck_interval | 1m | at most the resync interval |
| leaves.lifetime | 720h | |
| leaves.renew_before | 240h | less than the lifetime |
| metrics.host, metrics.port | port 8090 | httpserver Config |
| health.host, health.port | port 9090 | httphealth Config |
| telemetry.* | pkg's | OTLP traces when an endpoint is set |

Each section owns its rules, as validate tags and a `Validate` method on its type (the renewal point below the lifetime on `leaves.Config`, the adopted re-check within the resync on `controller.TimingConfig`), and configvalidator's walk reaches every section's `Validate` on its own; `Config` has no `Validate` of its own, so a new section needs listing nowhere else. Two listeners on one port fail at startup when the second binds, naming the address. The per-call deadline, graceful shutdown timeout and concurrency bound are developer settings, not config.

### 12. Integration tests: envtest and a Cloudflare stub

`tests/integration` starts envtest with kube-apiserver and etcd and the Gateway API standard CRDs from the module directory (`go list -m -f '{{.Dir}}' sigs.k8s.io/gateway-api` plus `config/crd/standard`). The Kubernetes version of the envtest binaries is pinned in the Makefile (`ENVTEST_K8S_VERSION`); `make install`, a network step, fetches them with `setup-envtest`, and the test step resolves them offline with `setup-envtest use -i -p path` into a Makefile variable that service.mk's `test` recipe passes as `KUBEBUILDER_ASSETS`, so tests stay offline. envtest has no Gateway implementation, so tests write route status themselves. An `httptest` server stubs Cloudflare's endpoints with in-memory state: PEM in lists, link statuses moving from pending deployment to active after a configurable delay, a 404 for a hostname with no association, the 10-certificate cap, delete refused while linked, and scripted 429s and errors. Scenarios that span intervals or an hour run with scaled-down intervals and an injected clock, never real time. Scenarios include two controller instances with different cluster names and CAs against one stub (adopt, including a link still deploying; claim; void; re-check), a CA change, a restart mid-rotation, a failover to a standby, a missing bundle and a full zone. The stub is a third-party HTTP stub, which the testing rules allow; the consumer interfaces are mocked with gomock in unit tests.

### 13. Release with goreleaser and helm

- `Dockerfile` (from source, as the skill's template, exposing 8090 and 9090, `CMD ["run"]`) serves `make image` and a CI job that builds it for one platform and scans it with Trivy (`aquasecurity/trivy-action`, SHA-pinned), failing on fixable critical or high vulnerabilities, without pushing. A gitleaks job runs over the history from gitleaks' official image on every PR. Both follow the shared image workflow example's jobs.
- `goreleaser.Dockerfile` copies goreleaser's binary into `gcr.io/distroless/static-debian13:nonroot`.
- `.goreleaser.yaml` builds linux/amd64 and linux/arm64 binaries with the cli version ldflags, a multi-arch image for `ghcr.io/sikhlana/cloudflare-aop-controller` tagged `{{ .Tag }}` (for example `v0.1.0`), an SBOM, and keyless cosign signatures.
- `.github/workflows/release.yaml` runs on `v*` tags with `contents: write`, `packages: write`, `id-token: write` and `attestations: write`: goreleaser release, build-provenance attestation of the pushed digests, then `helm package --version "${TAG#v}" --app-version "${TAG#v}"`, `helm push` to `oci://ghcr.io/sikhlana/charts` and a cosign signature on the chart. Third-party actions are pinned by SHA.
- The chart's default image tag is `v{{ .Chart.AppVersion }}`, so chart `0.1.0` pulls image `v0.1.0`; the chart test and a snapshot check assert that the two agree.
- `charts/cloudflare-aop-controller`: Deployment, ServiceAccount, Role, ClusterRole and bindings, a Service for metrics, a ConfigMap rendering the config file from values, and the token Secret mounted as a file.

Rejected: buildx for the image with goreleaser for binaries only (DESIGN names goreleaser for the image); ko (another tool and a different base-image story).

### 14. Tooling and CI

mise pins golangci-lint, modernize, goreleaser, helm, setup-envtest, actionlint and hadolint beside `.go-version`; gomock and govulncheck are go.mod tool directives.

`.golangci.yml` turns the "app installs globals" rule into bans: forbidigo bans `ctrl.SetLogger`, `ctrl.Log`, `log.FromContext` and `klog.*` outside `internal/app` (modules take the injected logger), and `metrics.Registry` and `prometheus.MustRegister` outside `internal/app` and `internal/metrics`; depguard bans every `github.com/cloudflare/cloudflare-go` path except `/v7`. CI: lint, tests with `-race` and envtest, govulncheck, `helm lint` and `helm template`, `goreleaser check`, actionlint and hadolint, aggregated as `CI OK`. The base (lint, tests, govulncheck, `CI OK`) lands with the scaffold and each later task group adds its own job, so every PR in the sequence is checked; `pr-title.yaml`, weekly `vulncheck.yaml`, and dependabot for gomod, github-actions and docker with a 7-day cooldown.

### 15. DESIGN.md follow-ups in this change

- The zone allowlist narrows which zones are managed; it never moves a hostname to a shorter suffix (the spec says so; DESIGN's "narrows that" is ambiguous).
- Technology gains the metrics server and the Prometheus exporter.
- Links, Adopt: a fresh trusted sibling link still deploying is adopted; a sibling link that failed to deploy or is being removed is claimed, and an own one is rewritten.
- Failure modes gain rows for a missing or unreadable bundle and for a failed zone listing.
- The live check gains three reads: a never-linked hostname, a voided hostname, and whether a voided association still blocks deleting its certificate.
- Open question 4's "scaffold change" names this change.
- Leaves, Shards: new hostnames go to the first non-stale own leaf with room, and surplus own leaves nothing points at are deleted (a rotation target is kept).
- Links, Record: the record is loaded and checked on becoming leader, after a restart or a failover.
- Status and observability: Events cover bundle problems; metrics give own leaves and the earliest expiry among them.

## Risks / Trade-offs

- [Link activation time is undocumented] → rotations and claims wait on status reads, the CA-change estimate is a deadline, not a promise, and the live check measures it before the first real zone.
- [Whether a link write touches only the hostnames it lists is unverified] → one hostname per write until the live check settles it; batching is a later change.
- [Whether Cloudflare refuses to delete a linked certificate is unverified] → a leaf is deleted only when no known hostname, desired or recorded, still points at it, including one a sibling took; the stub refuses, matching the documented rule.
- [The API budget is shared across siblings on one user] → the configured rate, per-call deadlines and the metric of the adopted re-check cycle length show when the budget is too small.
- [What Cloudflare returns for a hostname with no association is unverified] → the adapter maps a not-found answer to "unlinked" and the stub encodes that; the live check confirms it before the first real zone.
- [Warm-up is beta in controller-runtime v0.25] → if it changes, readiness on standbys falls back to passing with nothing cached, which the standby readiness test catches.
- [About 60 adopted hostnames fill the default rate with re-checks] → change-driven calls go first, the re-check cycle stretches and its metric shows it, and docs/operations.md gives the arithmetic for setting the rate.
- [envtest has no Gateway implementation, so route status is written by tests] → status handling follows the Gateway API spec and External DNS's reading of it; a kind run with a real implementation is a later change.
- [Process-wide globals: controller-runtime's logger and registry, klog] → installed only by the app tier, never by modules, as with kernel's slog default.
- [A token rotation takes up to the reloader's interval to apply] → a call made with a revoked token in that window fails and is retried under backoff, removing nothing.

## Migration Plan

Nothing is deployed and nothing is published by this change.

1. Before the controller manages a real zone: run the live check in DESIGN.md against a test zone the operator names, including what a never-linked and a voided hostname read as and whether a voided association still blocks deleting its certificate, and record the answers to open questions 7, 10 and 11.
2. Before README tells anyone to `go install`: a go-import entry for `go.saifmahmud.name/cloudflare-aop-controller` pointing at `github.com/sikhlana/cloudflare-aop-controller`, outside this repository.
3. First release: push tag `v0.1.0` (an outward step, asked for separately); the release workflow publishes the image and chart. Check the image's signature and attestations and the chart's signature from GHCR.
4. Rollout follows the constitution: one cluster (for example eu-1) completes a resync before its siblings.
5. Rollback: `helm rollback` to the previous release. Uninstalling leaves links and leaves in Cloudflare until the later `cleanup` change.

## Open Questions

None that change the specs, the approach or the tasks. DESIGN.md's open questions 7, 10 and 11 are answered by the live check in the migration plan.

## Plan corrections during implementation

- Task 1.5 now adds only the mockgen and govulncheck tool directives. As planned it also added the pkg modules and the proposal's dependencies in group 1, where nothing imports them yet, so `go mod tidy` would drop them and its no-diff check couldn't pass. Each dependency now arrives with the group that first imports it (tasks 2.2, 3.1, 4.3, 5.2 and 6.3), at the versions in Context above, so the no-diff check holds per group.
- Task 1.6 now documents only what exists after group 1: the `.golangci.yml` row and every make target except `image`. As planned it pointed at `internal/app`, `internal/config` and the chart before they existed, and documented `make image` before the Dockerfile. Each row or command now arrives with its code: tasks 2.2 (`internal/config`), 3.1 (`internal/app`), 12.2 (the chart) and 13.1 (`make image`).
- Group 4, the logger install: `ctrl.SetLogger` and `klog.SetSlogLogger` moved out of the shared graph into `app.ProcessLoggers()`, which `app.New` lists, so a process installs them once. In the shared graph, every in-process test replica called `klog.SetSlogLogger`, an unsynchronised global klog says to set only before anything logs, while an earlier replica's event broadcaster read it, and `-race` flagged it; the integration tests now list it once, in `TestMain`. The install stays in the app tier (decision 3).
- Group 4, `kube.WithSettings`: a developer setting, used only by tests, that shortens leader election (lease duration, renew deadline, retry period) so lease scenarios run in seconds, as decision 12's scaled-down intervals ask. Zero fields keep controller-runtime's defaults, and production sets none.
- Group 4, the cache check: besides `WaitForCacheSync` (decision 4), it fails before the manager runs and from the moment it starts stopping, through a runnable added to the manager on every replica that follows its run. A stopped informer cache still reports itself synced (controller-runtime `pkg/cache/internal/informers.go:292`), so `WaitForCacheSync` alone kept readiness at 200 after the run was cancelled.
- Group 12, the controller's namespace: `kubernetes.namespace` is the one setting the chart doesn't expose as a value. It sets it from the downward API (`metadata.namespace`), since the Roles granting the lease and the record live in the release's namespace, so the controller must run there.
- Group 12, replicas: `replicaCount` defaults to 2, one leading and one standing by with synced caches, so a failover begins warm (decision 4); the chart refuses more than one replica with leader election off.
- Group 12, cluster-scoped names: the ClusterRole and its binding are named `<release namespace>-<fullname>`, so same-named releases in two namespaces don't clash.
- Group 12, RBAC checked by rendering only: tests/chart checks the rendered rules, as the release-distribution spec asks (`helm template`); no test enforces them against a real API server, so the first deploy to a real cluster is the manual check that no permission is missing.

## Review fixes during implementation

- Round 1: `Config` lost its root `Validate`, with `ErrSharedPort` and the shared-port check. configvalidator calls the outermost `Validate` in each branch, so each section's own already ran; the root method only re-listed them, a section missing from its list would silently lose its checks, and a failed tag anywhere hid every section's rules. A shared port already fails when the second server binds. `TestConfigReportsEverySection` shows one load reporting a tag failure and four sections' own rules together, which failed with the root method in place. Decision 11 says so.
- Round 2: the clean-stop record above is lowered to Debug by `leaseReleaseLog`, provided through pkg log's middleware hook and reading log's own debug switch: with debug on it's passed on at Debug, otherwise dropped, since a middleware sees only records that already passed the logger's level; the same message with another error, and the error under another message, pass unchanged (`TestCleanStopLeaseRecordIsDebug`, which failed before the middleware). The real binary's run against envtest now logs no ERROR line on SIGTERM. Decision 3 says why.
- Round 3: the Cloudflare call counter in docs/observability.md is `cloudflare_aop_api_calls_total`, not `cloudflare_aop_cloudflare_calls_total`, which repeated the prefix; the other metric names stand. Integration scenarios with two in-process controllers read each instance's own MeterProvider, built on a ManualReader and supplied through `metric.AsMeterProvider`, never the shared Prometheus registry; `/metrics` scraping stays with single-controller tests.
- Round 4: the adapter no longer imports cloudflare-go's root package, whose `cloudflare.F` and `cloudflare.Null` build the SDK's request fields but which constructs every one of its services. The SDK's param package is internal, so `internal/cloudflare/params.go` sets the fields' exported `Value`, `Null` and `Present` in place, and errors match through `origin_tls_client_auth.Error`, the alias each service package has for the SDK's one error type. The build graph drops from 137 cloudflare-go packages to 13, and the binary from 95.3 MB to 78.6 MB (64.3 MB to 52.9 MB stripped), against 75.3 MB (50.7 MB) before the SDK. The adapter tests pass unchanged, a void still sending `enabled: null`. Decision 7 says so. Re-running the gates showed `TestRateHoldsWithABurstOfOne` flaky (two arrivals 44.7 ms apart at 20 per second): it compared gaps between arrivals, which scheduling skews when one request lands late after its token. It now checks that the k-th request arrives at least k intervals after the calls began, which no lateness can break and a burst of two fails at once.
- Round 5: a CA expiring within the renewal point capped every new leaf at its expiry, stale at birth, so a reconciler following decision 8 would rotate on every pass. `Policy.Stale` now calls an owned leaf stale for time only when its remaining validity is within the renewal point and the current CA expires after it; a leaf another CA signed is still stale regardless. `TestStaleWithAnExpiringCA`, which failed before, covers a leaf capped at an expiring CA (not stale), the same leaf once the CA is re-issued with the same key for a year or replaced by another CA (stale), and a previous CA's leaf while the current CA expires sooner (stale). The leaf-certificate-lifecycle spec's renewal requirement and its new "CA expiring within the renewal point" scenario, DESIGN.md's failure modes, decision 8 and task 11.1 say so.
- Round 6: the leaf-certificate-lifecycle spec's renewal requirement said a rotation uploads a new leaf, while the sharding and surplus requirements mint only when every current own leaf is full; it now says the old leaf's hostnames move to a current own leaf with room, uploading one only when none has room, as the reconciler does, and its "Leaf reaches the renewal point" scenario, DESIGN.md's Rotation bullet and docs/operations.md say the same. Skipping controller-runtime's check that controller names are unique in a process is the developer setting `controller.Settings.SkipNameValidation`, off by default and set only by the integration harness, whose replicas share one process; `TestControllerNameValidation`, which failed while the zone controller always skipped the check, shows a second zone controller refused by default and accepted with the setting. `TestLeaseTakenEndsTheRun` asserted that leader-only work stopped before the run returned, which controller-runtime doesn't guarantee: on a lease lost without being stopped it skips graceful shutdown (`pkg/manager/internal.go:637`), and the zone controller's runnables lost that race once in a full run. It now checks only that the run's error says the lease was lost and that the Lease's holder and resource version stay unchanged after the run returns, watched for five retry periods; 20 runs in a row under `-race` passed. Accepted as built in group 11: the activation poll re-reads every link the controller writes, claims included, until it's active, since the readiness Event needs to know when a claim is (decision 6 named the poll for rotations); a recorded zone now outside the allowlist is reported once, as a Warn log when the record loads, since there is no Gateway to attach an Event to; and `app.PrometheusMeterProvider` is listed by `app.Modules` beside the tiers rather than inside the infrastructure tier, with the zone lister's binding moved from internal/zones into `controller.Module`, which counts its calls, so integration tests running several controllers give each its own MeterProvider through `metric.WithMeterProvider`, as round 3 requires. Finally, controller-runtime's `Reconciler error`, logged at Error for every failed zone reconcile and every retry beside the controller's own Warn line, is lowered to Debug (dropped unless debug logging is on) by the middleware that lowers the clean-stop lease record, renamed from `leaseReleaseLog` to `debugRecords` (internal/app/debuglog.go) now it handles both; every other record passes unchanged. `TestReconcilerErrorRecordIsDebug`, which failed before, shows the record at Debug with debug on and gone without it, the controller's Warn line for the same failure still written, and another controller-runtime Error record unchanged. Decision 3 says why, and docs/observability.md says a failed reconcile logs one Warn line and alerts belong on the API error metric. The real binary's run against envtest, with the zone controller's workers started and its zone list running on the leader (its Cloudflare calls failing at a dead local proxy), exits 0 on SIGTERM with the lease released and no ERROR line.
