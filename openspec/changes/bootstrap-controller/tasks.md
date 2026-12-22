# Tasks

## 1. Repository scaffold and tooling

- [x] 1.1 Write `.go-version` (`1.27`), `go.mod` (`module go.saifmahmud.name/cloudflare-aop-controller`), and `mise.toml` pinning golangci-lint, modernize, goreleaser, helm, setup-envtest, actionlint and hadolint per create-go-project's template; verify `mise install` succeeds and `mise current` lists each tool
- [x] 1.2 Write `make/common.mk` and `make/service.mk` from create-go-project unchanged, and a `Makefile` adding `generate`, `vulncheck` and `image`, an `ENVTEST_K8S_VERSION` pin, envtest binaries fetched in `make install`, and a `KUBEBUILDER_ASSETS` variable resolved offline with `setup-envtest use -i -p path` for service.mk's `test` recipe; verify `make install` fetches the binaries and `make test` then runs with the network off
- [x] 1.3 Write `.golangci.yml` from create-go-project with `local-prefixes: go.saifmahmud.name/cloudflare-aop-controller`, dropping the Echo-only bans and adding design.md decision 14's bans (controller-runtime logger and klog outside `internal/app`, `metrics.Registry` and `prometheus.MustRegister` outside `internal/app` and `internal/metrics`, cloudflare-go paths other than `/v7`); verify `make lint` runs clean on an empty `main.go` and flags a test file that calls `ctrl.SetLogger` outside `internal/app`
- [x] 1.4 Merge create-go-project's Go lines into the existing `.gitignore` and `.gitattributes`, and write `.dockerignore` and `.envrc.example` listing every `CLOUDFLARE_AOP_CONTROLLER_` variable; verify `git status` shows only the intended files
- [x] 1.5 Add the go.mod tool directives for mockgen and govulncheck (the other dependencies arrive with the group that first imports them: 2.2, 3.1, 4.3, 5.2, 6.3); verify `go mod tidy` leaves no diff and `make build` succeeds
- [x] 1.6 Update AGENTS.md's Build, test, run section to every make target except `image` and add a Read-these-first row for `.golangci.yml`; write `docs/development.md` (mise, direnv, the same make targets, envtest) linked from README; verify every command in both runs as written (rows and commands for later code arrive with it: 2.2, 3.1, 12.2, 13.1)
- [x] 1.7 Write the base CI so every later group's PR is checked: `ci.yaml` from create-go-project (lint, tests with `-race`, govulncheck, an actionlint job and a gitleaks job over the history from gitleaks' official image, aggregated as `CI OK`), `pr-title.yaml`, weekly `vulncheck.yaml`, `dependabot.yaml` (gomod, github-actions, docker, 7-day cooldown) and `actionlint.yaml`, with SHA-pinned actions and per-job permissions; verify `actionlint` passes on every workflow

## 2. Operator config (internal/config)

- [x] 2.1 Write tests first for the keys, defaults and rules in design.md decision 11 and the operability spec's settings scenarios (missing cluster name, invalid name, renewal point not below lifetime, adopted re-check above resync, `CLOUDFLARE_AOP_CONTROLLER_TIMING_RESYNC_INTERVAL` over the file, no token in any error); verify they fail
- [x] 2.2 Implement `Config` (embedding `fx.Out`), `defaults()`, `Validate()` and `Provide` with configloader and configvalidator, and the `configtest` helpers, adding the dependencies this group first imports (pkg modules at design.md's versions) and AGENTS.md's Read-these-first row for `internal/config`; verify the 2.1 tests pass with `go test -run Config -v ./internal/config/...` and `go mod tidy` leaves no diff
- [x] 2.3 Write `docs/configuration.md` listing every key, its env name, default and rule, linked from README; verify each key in it exists in `Config` and each `Config` key appears in it
- [x] 2.4 Review round 1: remove the root `Config.Validate`, `ErrSharedPort` and the shared-port test case, so each section's own rules run through configvalidator's walk, and update docs/configuration.md and design.md decision 11; verify a new test fails with the root method and passes without it, reporting a tag failure and the cluster name, token, renewal point and re-check rules in one load

## 3. Application graph and commands (internal/app, cmd)

- [x] 3.1 Write `internal/app` with the three tiers (design.md decision 1) and the app-tier invoke installing `ctrl.SetLogger` and `klog.SetSlogLogger` from the app's logger, adding the dependencies this group first imports (pkg modules at design.md's versions, and controller-runtime and klog for the logger install) and AGENTS.md's Read-these-first row for `internal/app`; verify a unit test shows controller-runtime's logger writes through the app's handler and `go mod tidy` leaves no diff
- [x] 3.2 Write `main.go`, `cmd/root.go`, `cmd/run.go` with `runRunners()` and `cmd/export_test.go`, plus `version` via `cli.NewVersionCommand`; verify `go run . version` prints a version without config and `go run . run --help` lists the flags
- [x] 3.3 Write the graph test (`fx.ValidateApp` over `runRunners()`, as the skill's `TestServeGraph`); verify it fails when a provider is removed and passes with the full graph

## 4. Kubernetes side and the manager runner (internal/kube, internal/controller)

- [x] 4.1 Write the envtest harness under `tests/integration`: start kube-apiserver and etcd, install Gateway API's standard CRDs from the module directory, skip under `-short`; add the envtest binaries step to `ci.yaml`'s test job; verify a smoke test creates a Gateway and an HTTPRoute, locally and in the CI job definition (`actionlint` passes)
- [x] 4.2 Write tests first for the manager options (metrics and probe servers off, leader election ID and namespace, `ReleaseOnCancel`, graceful timeout, controller warm-up on, cache scoped by name for the CA Secret and bundle ConfigMap); verify they fail
- [x] 4.3 Implement `internal/kube` (rest config, scheme with Gateway API v1, manager, cache `ByObject`) and `controller.ProvideRunner()` returning `mgr.Start`, adding the dependencies this group first imports (controller-runtime, if 3.1 hasn't, and gateway-api at design.md's versions, and envtest's test-only imports); verify the 4.2 tests pass and `go mod tidy` leaves no diff
- [x] 4.4 Add the httphealth `cache` check over `WaitForCacheSync`; verify with envtest that `/readyz` answers 503 before sync and 200 after on both the leader and a standby, and 503 once the run is cancelled
- [x] 4.5 Verify with envtest that cancelling the run releases the lease (holder cleared) and the run returns nil, that a second replica takes the lease, and that a leader whose lease is taken from it (the Lease's holder overwritten) ends its run with an error and makes no further writes
- [x] 4.6 Review round 1: record group 4's three additions in design.md beside the plan corrections (`app.ProcessLoggers()` set once per process, `kube.WithSettings` for tests, the cache check failing before start and after stop, each with its reason); verify `openspec validate bootstrap-controller --strict` passes

## 5. Metrics server and instruments (internal/metrics, internal/app)

- [x] 5.0 Review round 2: add a log middleware in `internal/app`, wired through pkg log's middleware hook, that lowers controller-runtime's clean-stop record (`error received after stop sequence was engaged` with err `leader election lost`) from Error to Debug and passes every other record unchanged, and add design.md decision 3's line on why; verify a test first shows the record at Debug with debug on and gone without it, the same message with another error still at Error, and the real binary's run against envtest logs no ERROR line on SIGTERM
- [x] 5.1 Write a test first that scrapes `/metrics` on a free port and expects controller-runtime's workqueue metrics and a test OTel counter, with no duplicate Go or process series; verify it fails
- [x] 5.2 Implement the `metrics` httpserver serving `promhttp.HandlerFor(metrics.Registry, ...)` and the app-supplied MeterProvider (OTel Prometheus exporter on that registry, via `metric.AsMeterProvider`), adding the dependencies this group first imports (the OTel Prometheus exporter and promhttp); verify the 5.1 test passes, the graph test still passes and `go mod tidy` leaves no diff
- [x] 5.3 Write `docs/observability.md` (metrics with their attributes, Events, logs, probes), linked from README, and update DESIGN.md's Technology with the metrics server and Prometheus exporter; verify every metric the operability spec lists is named in the doc

## 6. Cloudflare access (internal/cloudflare)

- [x] 6.1 Declare the consumer interface (list zones, list certificates, upload, delete, read hostname, write one hostname) with a mockgen directive; verify `make generate` writes the mock and a second run leaves no diff
- [x] 6.2 Write adapter tests first against an `httptest` server: void sends `enabled: null`; a null `enabled` reads as void, not false; a hostname with no association (404) reads as unlinked, not an error; pagination reads every page; the token header follows a rotated token file; a 429 beyond the deadline fails at the deadline; the limiter holds the rate with a burst of 1; change-driven calls overtake queued periodic reads; no error contains the token; verify they fail
- [x] 6.3 Implement the adapter over `github.com/cloudflare/cloudflare-go/v7` with the two-lane rate limiter, per-call deadline and token middleware (design.md decision 7), adding the dependencies this group first imports (cloudflare-go/v7 and golang.org/x/time at design.md's versions); verify the 6.2 tests pass and `go mod tidy` leaves no diff

## 7. Zones (internal/zones)

- [x] 7.1 Write tests first for longest-suffix resolution, the allowlist (an owning zone outside it is skipped, never reassigned; a zone removed from it gets no calls, keeps its record entries and is reported once), hostnames with no zone, no resolution before the first complete list, and a failed or partial listing keeping the previous list; verify they fail
- [x] 7.2 Implement zone resolution and the leader-only zone-list runnable that feeds the channel source (design.md decision 6); verify the 7.1 tests pass
- [x] 7.3 Update DESIGN.md: the Zones input says the allowlist narrows which zones are managed and never reassigns a hostname to a shorter suffix, and Failure modes gains a row for a failed zone listing; verify the wording matches the spec

## 8. Discovery (internal/discovery)

- [x] 8.1 Write table tests first for every hostname-discovery scenario: opt-in annotation and GatewayClass filter, acceptance per parent, listener matching (wildcards both ways, no route hostnames, allowed namespaces by name and by label selector, section name, port), duplicates, wildcards reported, ListenerSet parents ignored, Namespace label changes; verify they fail
- [x] 8.2 Implement desired-state computation from cached Gateways, GatewayClasses, HTTPRoutes, GRPCRoutes and Namespaces, returning per-zone hostnames and the skipped ones with reasons; verify the 8.1 tests pass

## 9. Leaves (internal/leaves)

- [x] 9.1 Write tests first for minting (RSA-2048, end-entity, client auth only, subject, lifetime capped at the CA's expiry, signed by the CA), CA usability (key mismatch, expired CA, CA outside the bundle, empty or unparsable bundle), ownership (own name signed by a previous bundle CA, sibling name, own name outside the bundle, expired own leaf still owned), staleness and freshness; verify they fail
- [x] 9.2 Implement minting, ownership, staleness and freshness with crypto/x509 (design.md decision 8); verify the 9.1 tests pass

## 10. Link decisions and the record (internal/links)

- [x] 10.1 Write table tests first for the decision from a link read: keep an own fresh link that is active, initializing or pending deployment; leave an own link to a stale leaf that is active or deploying for the zone's rotation; rewrite an own link that timed out or is being deleted; adopt a fresh trusted sibling link that is active, initializing or pending deployment; claim unlinked, disabled, outside the bundle, stale sibling, and a sibling link that timed out or is being deleted; void own undesired; leave sibling undesired; verify they fail
- [x] 10.2 Implement the decision function; verify the 10.1 tests pass
- [x] 10.3 Write envtest tests first for the record ConfigMap: created on first write, one key per zone, add before link, remove after void, concurrent zone changes applied by one in-process writer, retry on a conflicting update from a stale leader; verify they fail
- [x] 10.4 Implement the record store through the API reader and client (design.md decision 9); verify the 10.3 tests pass
- [x] 10.5 Update DESIGN.md's Links: a fresh trusted sibling link still deploying is adopted; a sibling link that failed to deploy or is being removed is claimed, and an own one is rewritten; verify the wording matches the hostname-linking spec, including the half-renewal-point bar and the wait before voiding already in DESIGN.md

## 11. Reconciler (internal/controller)

- [x] 11.1 Write gomock unit tests first for a zone reconcile with an injected clock: sharding at 100; new hostnames to the first non-stale leaf with room; surplus empty own leaves deleted but a rotation target kept; full zone leaves hostnames pending with nothing deleted; one write per hostname; renewal starting at the renewal point via `RequeueAfter`; a rotation carried across reconciles (upload, repoint, poll, delete) while other hostnames are still linked; a repoint that times out rewritten until the rotation completes; a CA change rotating every stale leaf one at a time, with the second upload only after the first old leaf is deleted; deletion only when nothing points at a leaf, including a sibling taking the last hostname; voids only after a hostname stays undesired for the adopted re-check interval, and none for a route replaced within it; no writes with a missing bundle; record load and full resync on becoming leader; no change after any failed call; a zone whose token can't write reported with no partial change; metric series labelled only by zone, operation and outcome with 500 hostnames; one decision log line per claim and none at Info for a reconcile that changes nothing; an expiring CA reported, with no rotation loop; a recorded zone now outside the allowlist reported once when the record loads, with no Cloudflare call in it; verify they fail
- [x] 11.2 Implement the zone-keyed reconciler with the channel source, watches (including Namespaces), warm-up, in-memory view, `RequeueAfter` scheduling (design.md decision 6), Events, metrics and decision logs; verify the 11.1 tests pass
- [x] 11.3 Write the Cloudflare stub under `tests/integration` (PEM in lists, link statuses moving from pending deployment to active after a delay, 404 for a hostname with no association, 10-certificate cap, delete refused while linked, scripted 429s and errors); verify a stub self-test covers each behaviour
- [x] 11.4 Write integration scenarios against envtest and the stub, with scaled-down intervals and an injected clock: link from scratch with the readiness Event; a route deleted and recreated within the re-check interval keeping its link; two controllers (`eu-1`, `us-1`) adopting a link while it deploys, claiming, voiding and re-checking a shared hostname; CA change to completion with the stale-leaf metric reaching 0; restart mid-rotation; failover to a standby that voids from the record; route removed while stopped and voided from the record; a missing bundle making no writes; full zone reported; an expired sibling certificate reported with an Event and never deleted; a link voided by hand relinked at the next resync; after uploads, no Secret or ConfigMap holding a leaf's private key; a long run of failing calls removing nothing; verify each passes with `make test`
- [x] 11.5 Write `docs/operations.md`, linked from README: CA rotation (stages, what to wait on, the estimate), quota budget, rate budget arithmetic (re-check reads per minute per adopted hostname, resync cost), expired sibling certificates, the live check before the first real zone, and uninstall today; update DESIGN.md's Failure modes with a missing or unreadable bundle row, its live-check line with the three extra reads (never-linked hostname, voided hostname, delete after void), open question 4 to name this change, Shards (first non-stale leaf with room, surplus leaves deleted, rotation target kept), Record (checked on becoming leader) and Status (bundle-problem Events, own leaves and the earliest expiry); verify the doc agrees with DESIGN.md and DESIGN.md with the specs

## 12. Helm chart (charts/cloudflare-aop-controller)

- [ ] 12.1 Write a chart test first under `tests/chart` that runs `helm template` and checks the release-distribution scenarios: values reach the config; the token is mounted as a file with no token value; RBAC with no Secret access beyond the CA Secret by name, no Gateway, route or Namespace writes, cluster-wide create and patch on Events, Namespace reads, and the record limited by name for get and update; probes; ports; grace period; the image tag `v` plus the app version; verify it fails
- [ ] 12.2 Write the chart (Deployment running `run`, ServiceAccount, ClusterRole, Roles, bindings, metrics Service, config ConfigMap from values, downward-API namespace) and add a CI job running `helm lint`, `helm template` and the chart test, and AGENTS.md's Read-these-first row for the chart; verify `helm lint` passes, the 12.1 test passes and `actionlint` passes
- [ ] 12.3 Write README.md's install and configure sections for the chart (no `go install` until the vanity entry exists); verify the documented `helm install` renders with `helm template`

## 13. Release (Dockerfiles, goreleaser, release workflow)

- [ ] 13.1 Write `Dockerfile` from create-go-project (exposing 8090 and 9090, `CMD ["run"]`) and `goreleaser.Dockerfile` on `gcr.io/distroless/static-debian13:nonroot`, and add a CI job that builds the source image for one platform and scans it with Trivy (SHA-pinned action), failing on fixable critical or high vulnerabilities, without pushing, and the `make image` command in docs/development.md and AGENTS.md's Build, test, run section; verify `hadolint` passes on both, `make image` builds as documented and `actionlint` passes
- [ ] 13.2 Write `.goreleaser.yaml` (linux amd64 and arm64, cli version ldflags, multi-arch image for `ghcr.io/sikhlana/cloudflare-aop-controller` tagged `{{ .Tag }}`, SBOM, keyless cosign signing) and add a CI job running `goreleaser check` and hadolint on both Dockerfiles; verify `goreleaser check` passes, `actionlint` passes, and `goreleaser release --snapshot --clean --skip=publish,sign` builds both platform images whose tag matches the chart's default image tag for the same version
- [ ] 13.3 Write `.github/workflows/release.yaml` for `v*` tags (goreleaser release, provenance attestation, `helm package` with `${TAG#v}`, helm push to `oci://ghcr.io/sikhlana/charts`, cosign on the chart), SHA-pinned actions and per-job permissions; verify `actionlint` passes
- [ ] 13.4 Write `docs/releasing.md`, linked from README (tag, what publishes, how to verify signatures and attestations); verify its commands match the workflow

## 14. CI permissions (.github)

- [ ] 14.1 Check the finished workflows against release-distribution's "Workflow permissions" scenario and the CI rules: every job has `timeout-minutes`, every workflow a concurrency group and top-level permissions, every third-party action a SHA pin, all jobs feed `CI OK`, and only `release.yaml` grants `packages: write` and runs on `v*` tags only; verify `actionlint` passes on every workflow

## 15. Verification chain

- [ ] 15.1 Run `make fix`, `make lint`, `make generate` (no diff), `make test` (integration included), `make test-short`, `make vulncheck` and `go mod tidy` (no diff); verify each exits zero and quote any failure
- [ ] 15.2 Run `helm lint` and `helm template` on the chart, `goreleaser check`, `actionlint` and `hadolint` on every workflow and Dockerfile; verify each exits zero
- [ ] 15.3 Run `openspec validate bootstrap-controller --strict`; verify it passes
- [ ] 15.4 Check `git status` and `git diff --stat` list only the files this change intends, and scan the tree for employer, company or internal names; verify both are clean

## Workflow follow-up

- Each task group fits one PR: land the groups as sequential PRs, and archive the change on the branch of the PR that ticks the last task.
- Review the implementation against the specs before that last PR.
- Before the first real zone: run the live check in DESIGN.md and record open questions 7, 10 and 11.
- Add the go-import entry for this module path outside this repository before documenting `go install`.
- Tag `v0.1.0` when asked; check the published image and chart signatures.
