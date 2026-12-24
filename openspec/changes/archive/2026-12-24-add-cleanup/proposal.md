# Proposal

## Why

Uninstalling the controller today leaves every link it made and every leaf it uploaded in Cloudflare. The leaves expire within the leaf lifetime, the origins then refuse those hostnames, and nothing ever deletes the expired leaves. Each one holds one of the zone's 10 certificate slots, which siblings share, until someone deletes it by hand. A zone removed from the allowlist has the same problem while the cluster keeps running. DESIGN.md gives both jobs to a `cleanup` command that doesn't exist yet, and docs/operations.md describes the manual steps in its place.

## What Changes

- **A new `cleanup` command:** it clears this cluster's links and leaves from every zone it may have touched, then exits.
  - **Zones:** every zone the allowlist manages (every zone the token lists when there's no allowlist), every zone the record names, and every zone listed for clearing.
  - **Fence:** it first scales the controller's Deployment to 0 when told its name, then takes the lease the controller's replicas lead with and holds it until it exits. Nothing is written before it holds the lease.
  - **Each zone:** it reads every hostname the record names there, plus any hostname opted-in routes serve there that the record lacks. It voids each link that points at an own leaf, forgets each read hostname from the record, then deletes every own leaf. It deletes the record ConfigMap once it names no hostname.
  - **What it needs:** a readable trust bundle, checked before it stops anything. It doesn't need a usable CA, since it mints nothing.
  - **Retries:** it starts another pass 30 seconds after one ends with anything left. When a pass ends 5 minutes or more after its last progress, it exits non-zero, naming each zone, hostname and leaf left and why. A rerun resumes from what the record still names.
- **A pre-delete hook in the chart, on by default:** `helm uninstall` runs `cleanup` as a Job before deleting anything.
  - **Skipping it:** `helm uninstall --no-hooks` skips it once, and the new value `cleanup.onUninstall: false` turns it off.
  - **On failure:** Helm deletes nothing and prints the Job's logs (Helm 4, and Helm 3 from 3.18), and a rerun of `helm uninstall` resumes. Flux needs helm-controller v1.7.0 or later: earlier versions crash on the annotation that asks for the logs.
  - **RBAC:** only while the hook is on, the release's Role also grants patching the Deployment's scale and deleting the record, both by name.
  - **BREAKING** for operators: an uninstall now voids this cluster's links and deletes its leaves. Moving or renaming a release needs `--no-hooks`.
- **A new setting, `cloudflare.clear_zones` (chart value `cloudflare.clearZones`):** zones the leader clears while it keeps running.
  - A listed zone isn't managed, even without an allowlist, and its hostnames are skipped and reported.
  - A zone that is both on the allowlist and listed for clearing fails startup.
  - The leader voids at once there, without the undesired wait, and checks the zone again at each resync until nothing of this cluster's is left.
- **go.saifmahmud.name/pkg bumps:** cli 0.5.1 to 0.6.0, kernel 0.6.0 to 0.6.1 and kernelrun 0.6.0 to 0.7.0, for one-shot runners. A `cleanup` stopped by a signal then exits 128 plus the signal's number, never zero.
- **Docs follow:**
  - DESIGN.md: Uninstall, Zones, Configuration and the failure modes;
  - docs/operations.md: the uninstall procedure, the timeout formula, resuming or aborting a failed uninstall, and GitOps notes;
  - docs/configuration.md: the new settings;
  - the constitution's layout and domain notes.

Out of scope, each for a later change if needed: a kind end-to-end run of the hook, deleting expired sibling certificates, writing several hostnames per link write, and metrics or Events from the `cleanup` command.

## Capabilities

### New Capabilities

- `zone-clearing`: removing this cluster's links and leaves from a Cloudflare zone, from every zone at uninstall through the `cleanup` command, and from zones listed for clearing through the leader while it runs. It covers the lease fence, what is voided, forgotten and deleted, what is never touched, and how the command finishes or reports what's left. Carried today by cloudflare-aop-controller's `cleanup` command and its leader.

### Modified Capabilities

- `operability`: the Commands requirement gains `cleanup`, and "Events report what an operator must act on" gains hostnames whose zone is listed for clearing.
- `hostname-discovery`: a hostname whose owning zone is listed for clearing is skipped and reported, like one outside the allowlist.
- `hostname-linking`: the void after a hostname stays undesired for one adopted re-check interval, and the check on becoming leader, both leave out zones listed for clearing, which are voided at once.
- `leaf-certificate-lifecycle`: "leave existing leaves and links as they are" without a usable CA applies to managed zones; clearing a zone goes ahead without a CA.
- `release-distribution`: "The chart grants least privilege" gains the two hook-only rules, and a new requirement has the chart run `cleanup` as a pre-delete hook.

## Impact

- **Capability specs affected:** `zone-clearing` (new); `operability`, `hostname-discovery`, `hostname-linking`, `leaf-certificate-lifecycle` and `release-distribution` (modified).
- **Units affected:**
  - Go: `cmd/` (the `cleanup` command), `internal/app` (its runner set), a new `internal/cleanup` (clearing a zone and the command's run), `internal/controller` (clear-listed zones, and its cluster state over a given reader), `internal/links` (deleting the empty record), `internal/zones` and `internal/discovery` (clear-listed zones are unmanaged), `internal/cloudflare` (the `clear_zones` setting) and `internal/config`.
  - Chart: a new pre-delete Job template, the Role, `values.yaml` and `tests/chart`.
  - Tests: `tests/integration` (envtest and the Cloudflare stub).
  - Docs: DESIGN.md, docs/operations.md, docs/configuration.md, docs/observability.md, README.md and the constitution, `openspec/config.yaml`.
- **Dependencies:** no new module. go.saifmahmud.name/pkg's cli, kernel and kernelrun move to their newest tags. client-go's leader election, already a direct dependency through `k8s.io/client-go`, takes the lease.
- **External systems:**
  - Cloudflare's API, through the calls the controller already makes: list zones, list certificates, read a hostname, void a link, delete a certificate.
  - Kubernetes' API: the lease, the Deployment's scale subresource and the record ConfigMap.
- **Rollout:** a release reaches one cluster first (for example `eu-1`) and completes a resync there before its siblings.
  - The change adds no behaviour to a running controller until `cloudflare.clear_zones` is set or the release is uninstalled.
  - Minting, recognising leaves, adopt and claim are unchanged. Void changes only in when it happens: in a zone listed for clearing, this cluster voids its own links at once rather than after the undesired wait. The write is the same enabled-null void, so mixed-version siblings coexist without change. A sibling sees a cleared cluster's shared hostnames unlinked at its next adopted re-check and claims them, as it does for any void today.
- **Replaced rather than updated in place:** nothing. The record ConfigMap, which the chart never created, is deleted by `cleanup` once it's empty.
- **BREAKING:** for operators, `helm uninstall` of a release with this chart voids links and deletes leaves unless `--no-hooks` is passed or `cleanup.onUninstall` is false. Nothing breaks for siblings.
- **Divergence from the principles and conventions:** none. The constitution's layout gains the `cleanup` command and the `cleanup` module. Its domain note that uninstalling leaves links and leaves in Cloudflare is rewritten to say the chart clears them unless skipped.
