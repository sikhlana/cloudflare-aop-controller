# release-distribution Specification

## Purpose

Packages the controller for operators: a signed multi-arch container image and a Helm chart, both published to GHCR from version tags only, and only for commits CI passed on main. Carried today by cloudflare-aop-controller's image and chart, and by the CI and release workflows in `.github/workflows`.

## Requirements

### Requirement: The image runs on amd64 and arm64 as non-root
A release SHALL build the image for linux/amd64 and linux/arm64 on a distroless static base, running as a non-root user, with the binary as its entrypoint and `run` as its default command.

#### Scenario: Snapshot build
- **WHEN** goreleaser builds a snapshot from a clean checkout
- **THEN** it produces an image for each of linux/amd64 and linux/arm64 whose user is non-root and whose default command is `run`

### Requirement: Released images are signed and attested
Every image a release pushes SHALL be signed keylessly with the release workflow's GitHub OIDC identity and carry SBOM and build-provenance attestations.

#### Scenario: Release configuration
- **WHEN** `goreleaser check` runs on the repository's configuration
- **THEN** it passes, and the configuration signs every pushed image keylessly and generates an SBOM for it

#### Scenario: Provenance step
- **WHEN** the release workflow is inspected
- **THEN** it attests build provenance for every image digest goreleaser pushed, with `id-token: write` and `attestations: write` granted to that job only

### Requirement: Only version tags publish
Images and charts SHALL be published only by the release workflow on a tag of the form `v<semver>`; pull requests and branch pushes SHALL publish nothing.

#### Scenario: Workflow permissions
- **WHEN** the repository's workflows are inspected
- **THEN** only the release workflow grants `packages: write`, and it runs only on tags matching `v*`

### Requirement: The chart is published as a signed OCI artifact
A release SHALL push the Helm chart to `oci://ghcr.io/sikhlana/charts/cloudflare-aop-controller` with the chart version and app version equal to the release version, and sign it keylessly with the workflow's OIDC identity.

#### Scenario: Chart versions
- **WHEN** `helm template` renders the chart packaged for release `v0.1.0`
- **THEN** the chart version and app version are `0.1.0`, and the Deployment's image tag defaults to `v0.1.0`

### Requirement: Every operator setting is a chart value
The chart SHALL expose every operator setting as a value and pass it to the controller, and SHALL read the API token from an existing Secret mounted as a file rather than from a plain value.

#### Scenario: Setting a value
- **WHEN** `helm template` renders the chart with `clusterName=eu-1` and a resync interval of 5m
- **THEN** the rendered controller config carries `eu-1` and 5m

#### Scenario: Token reference
- **WHEN** `helm template` renders the chart with the token Secret `cloudflare-token`
- **THEN** that Secret is mounted as a file and the controller's token setting is a `file:` URI pointing at it, and no rendered object contains a token value

### Requirement: The chart grants least privilege
The chart's RBAC SHALL allow reading Gateways, GatewayClasses, HTTPRoutes, GRPCRoutes and Namespaces, creating Events in any namespace, managing its own lease and record ConfigMap in its namespace, and reading only the named CA Secret and bundle ConfigMap; it SHALL grant no other access to Secrets. Only while the uninstall hook is on, it SHALL also allow scaling the release's own Deployment and deleting the record, each by name.

#### Scenario: Rendered RBAC
- **WHEN** `helm template` renders the chart with defaults
- **THEN** no rule grants access to Secrets other than the CA Secret by name, and no rule grants write access to Gateways, routes or Namespaces

#### Scenario: Events on routes in other namespaces
- **WHEN** `helm template` renders the chart with defaults
- **THEN** a cluster-wide rule allows creating and patching Events, so Events on routes and Gateways outside the controller's namespace are allowed

#### Scenario: Rules for the uninstall hook
- **WHEN** `helm template` renders the chart with defaults
- **THEN** the release's Role allows patching the scale of the release's Deployment and deleting the record, each by name only, and with `cleanup.onUninstall=false` it allows neither

### Requirement: The chart wires probes, metrics and shutdown
The chart's Deployment SHALL point liveness at `/healthz` and readiness at `/readyz` on the health port, expose the metrics port, and give the pod a termination grace period longer than the controller's shutdown.

#### Scenario: Rendered Deployment
- **WHEN** `helm template` renders the chart with defaults
- **THEN** the container has a liveness probe on `/healthz` and a readiness probe on `/readyz` at port 9090, a port 8090 named for metrics, and a termination grace period of at least 30 seconds

#### Scenario: Chart passes lint
- **WHEN** `helm lint` runs on the chart
- **THEN** it reports no errors

### Requirement: Every commit on main is checked
CI SHALL run on every push to `main` as well as on pull requests, and SHALL NOT cancel a run on `main` because a newer one started, so each commit on `main` carries its own `CI OK` result.

#### Scenario: CI triggers
- **WHEN** `ci.yaml` is inspected
- **THEN** it runs on pushes to `main`; pull request runs share one concurrency group per pull request that cancels in-progress runs, and every other run gets a group for its own commit, so no newer run cancels or replaces it

### Requirement: A release publishes only a commit CI passed on main
The release workflow SHALL publish nothing unless the commit its tag points at is reachable from `main` and the latest `CI OK` check on that commit succeeded. It SHALL check both before building anything.

#### Scenario: Guard before build
- **WHEN** `release.yaml` is inspected
- **THEN** a step before goreleaser fails the job unless the tag's commit is an ancestor of `origin/main` and that commit's latest `CI OK` check run concluded `success`, and the job is granted `checks: read`

### Requirement: A published release is never rebuilt
A release workflow run for a tag whose release is already published SHALL stop before building, so it can't rebuild or re-push the image, the chart or the binaries behind a published version.

#### Scenario: Preflight
- **WHEN** `goreleaser check` runs on the repository's configuration
- **THEN** it passes, and the configuration sets `release.preflight.fail_on_error` to true

### Requirement: The chart runs cleanup before uninstalling
Unless `cleanup.onUninstall` is false, the chart SHALL run `cleanup` as a Helm pre-delete hook Job that uses the Deployment's ServiceAccount, config and token mount and names the release's Deployment as the one to stop. Its pod SHALL NOT carry the Deployment's affinity, and its labels SHALL NOT match the Deployment's selector. The Job SHALL ask Helm to print its logs on failure, be kept after a failure until the next attempt or for a day, and be deleted once it succeeds.

#### Scenario: Rendered hook
- **WHEN** `helm template` renders the chart with defaults
- **THEN** a Job named `<release fullname>-cleanup`, annotated `helm.sh/hook: pre-delete`, runs the image's `cleanup` command with the Deployment's ServiceAccount, the config ConfigMap and token Secret mounts, and `cleanup.deployment` set to the release's Deployment
- **AND** it carries the delete policy `before-hook-creation,hook-succeeded`, the log policy `hook-failed` and a one-day time to live after it finishes, and its pod isn't retried after a failure

#### Scenario: Job pod stays apart from the controller's
- **WHEN** `helm template` renders the chart with a required pod anti-affinity in `affinity` and scrape annotations in `podAnnotations`
- **THEN** the Job's pod carries neither, and its labels don't match the Deployment's selector or the metrics Service's

#### Scenario: Hook turned off
- **WHEN** `helm template` renders the chart with `cleanup.onUninstall=false`
- **THEN** no Job is rendered

#### Scenario: Leader election off
- **WHEN** `helm template` renders the chart with `leaderElection.enabled=false` and `replicaCount=1`
- **THEN** the Job sets `cleanup.stop_wait` to the Deployment's termination grace period
