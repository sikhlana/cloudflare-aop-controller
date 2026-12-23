# Design

## Context

See proposal.md for why. The constraints that shape the approach, checked against `origin/main` at `4dd31dd` unless noted:

- **What clearing can reuse:**
  - The record (`internal/links/record.go`) holds hostnames per zone in a ConfigMap. It reads through the manager's uncached API reader and writes with a resource-version precondition, so it works without a started cache.
  - On a write conflict it merges its whole in-memory copy back in (`record.go:107-134`), so another writer can't remove entries while the leader holds them.
  - `links.Decide` already returns Void for an undesired link to an own leaf and Forget otherwise (`internal/links/decide.go:70-76`). `leaves.Policy.Owned` is the ownership rule: the subject names this cluster and a CA in the bundle signed it.
  - Every Cloudflare call clearing needs already exists on `internal/cloudflare.Client`, paced by the configured rate: list zones, list certificates, read a hostname, write a void, delete a certificate.
  - The integration stub refuses to delete a certificate that is still linked (`tests/integration/stub_test.go:384`).
- **The controller doesn't stop by itself:** a running leader claims any desired hostname it reads as unlinked (`decide.go:79`) and uploads a leaf when none of its own has room (`internal/controller/zone.go:619-633`). Anything that voids or deletes while it runs gets undone within a resync.
- **Helm's uninstall sequence** (Helm's `main` branch, `pkg/action/uninstall.go:194-251`; the Helm 4.3.3 docs agree):
  - pre-delete hooks run before any resource is deleted, and a failed one returns before anything is deleted;
  - post-delete hooks run after the delete calls, and their failure is recorded while the release is purged anyway;
  - with the default wait strategy (`hookOnly`) Helm doesn't wait for deleted resources to go (`pkg/kube/statuswait.go:297`);
  - `--timeout` (default 5m) bounds each hook Job;
  - `helm.sh/hook-output-log-policy: hook-failed` makes Helm print a failed hook Job's logs (`pkg/action/hooks.go:127`). Helm 4 has it, and Helm 3 from 3.18.0 (`pkg/release/hook.go` at the v3.18.0 tag; absent at v3.17.0);
  - running a hook stores the release with its status set to `uninstalling` (`hooks.go:94`, `recordRelease`). After a failed pre-delete hook, `helm upgrade` finds no deployed release and fails (`pkg/action/upgrade.go:252-268`), while `helm rollback` to a revision still works and stores the release as deployed again (`pkg/action/rollback.go:340`);
  - Helm 4 installs with server-side apply by default (`pkg/cmd/install.go:186`), and `helm rollback` re-applies with the revision's method, `--force-conflicts` off unless it's given (`pkg/cmd/rollback.go:96-97`, `pkg/action/rollback.go:198` and `:269`). A scale patch through the subresource takes ownership of `.spec.replicas` under another field manager. So re-applying the chart's replica count over the live 0 conflicts unless `--force-conflicts` is passed. A release applied client-side (Helm 3) has no such conflict.
- **GitOps tools:**
  - Argo CD maps `helm.sh/hook: pre-delete` to its PreDelete hook. Its docs warn this is annotation compatibility, not identical lifecycle semantics.
  - Flux's helm-controller runs hooks on uninstall unless `spec.uninstall.disableHooks` is set. It also uninstalls to remediate a failed install, and to remediate a failed upgrade when the upgrade remediation strategy is `uninstall`.
  - helm-controller before v1.7.0 crashes when a hook with `helm.sh/hook-output-log-policy` prints its logs (fluxcd/helm-controller#1562). The fix, #1604, merged on 2026-10-16 and first shipped in v1.7.0; v1.6.5 lacks it.
- **go.saifmahmud.name/pkg (tags on its `origin/main`):** kernelrun 0.7.0 adds one-shot runners (`ProvideOneShot`), which fail with `ErrInterrupted` when the caller's context stops them. cli 0.6.0 exits 128 plus the signal's number for such a failure; kernel 0.6.1 rewords its docs to match. This repository pins cli 0.5.1, kernel 0.6.0 and kernelrun 0.6.0.

## Goals / Non-Goals

**Goals:**
- One routine clears a zone. The `cleanup` command runs it over every zone at uninstall, and the leader runs it for zones listed for clearing.
- Nothing writes to Cloudflare or the record unless it holds the controller's lease, the `cleanup` command included.
- A failed uninstall changes nothing more and can be resumed by running the same command again.

**Non-Goals:**
- Turning off the origins' client-certificate verification. The operator does that first; docs/operations.md says so.
- Restoring the controller after a failed uninstall. The operator reruns the uninstall, or aborts it as decision 10's Uninstall docs say.
- Deleting certificates this cluster doesn't own, expired sibling certificates included.
- Metrics or Events from the `cleanup` command: it's a one-shot Job nothing scrapes, and Helm prints its logs when it fails.

## Decisions

### 1. A pre-delete hook that stops the controller, fenced by its lease

The chart runs `cleanup` as a pre-delete hook Job. With `cleanup.deployment` set (the chart sets it to the release's Deployment), `cleanup` first patches that Deployment's scale subresource to 0 replicas. It then takes the lease the controller's replicas lead with and holds it until it exits. The leader releases the lease when it stops (`LeaderElectionReleaseOnCancel`), so the wait is the controller's shutdown, at most its 10-second graceful timeout, or the 15-second lease duration if the pod is killed. Holding the lease keeps any replica that comes back, from a GitOps self-heal for example, from leading during the run.

- **A plain pre-delete hook (DESIGN.md's earlier wording):** rejected. The controller keeps leading during the hook and undoes it, and the leaves it uploads meanwhile are orphaned once Helm deletes the Deployment.
- **A post-delete hook that waits for the lease:** rejected. The release's ServiceAccount, Roles and config are deleted by then, so the hook needs its own copies as hook resources. A failed hook doesn't stop Helm purging the release, so a rerun means starting a Job by hand.
- **Restoring the replicas when `cleanup` fails:** rejected. The controller would re-claim what was voided and upload leaves the rerun deletes again. And a hook Helm stopped waiting on keeps running, so a restore could race it.

A Deployment that doesn't exist is treated as stopped. Any other error from the scale patch fails the run before any write.

### 2. On by default, skippable

`cleanup.onUninstall` defaults to true. `helm uninstall --no-hooks` skips the hook once, for moving or renaming a release, where skipping costs nothing: the new install finds its own leaves by cluster name. Off by default was rejected because a decommissioned cluster's leaves would expire in place and hold certificate slots for good unless someone remembered to opt in with `helm upgrade` first. The value also serves tools that can't pass `--no-hooks`.

### 3. One clearing routine, two callers

A new module, `internal/cleanup`, owns clearing a zone and the command's run. `internal/controller` calls the same routine for zones listed for clearing.

To clear a zone:
1. List its certificates and pick out the own leaves.
2. Read each hostname: those the record names in the zone, plus those an opted-in Gateway serves through an accepted route whose owning zone it is. The second set is normally empty; it covers a record that lost entries.
3. Decide each with `links.Decide` as undesired: void (enabled null, with the linked certificate's ID, as `zoneRun.void` writes it) when the link points at an own leaf; otherwise only forget it.
4. Forget each hostname from the record after its void, or after a read showing no own leaf.
5. Delete each own leaf no read hostname still points at, skipping those Cloudflare lists as pending deletion or deleted.

Calls carry a change-driven context, not `cloudflare.Periodic`. A failure stops nothing else in the zone. The failed hostname stays recorded, and any leaf it points at is kept for the next pass.

Clearing needs a readable trust bundle, since ownership is decided against it, but no usable CA, since it mints nothing. It doesn't copy `deleteUnused`'s rule of deleting nothing without a usable CA (`zone.go:661`): that rule exists because nothing could replace a deleted leaf, and clearing replaces nothing. An uninstall during PKI teardown, or with an expired CA, still clears. leaf-certificate-lifecycle's delta limits "leave existing leaves and links as they are" to managed zones accordingly.

What counts as left, for the command's exit and for the leader's last check of a listed zone: a recorded hostname in the zone, or an own leaf there that Cloudflare doesn't list as pending deletion or deleted. A delete Cloudflare accepted is done. A leaf listed as deleted, a status Cloudflare never moves on from, would otherwise keep every run from finishing.

- **A command-only per-zone run that stops and restarts the controller:** rejected. It stops reconciling for every zone to clear one, and its Job would live in docs as YAML to copy.
- **Clearing only at uninstall:** rejected. A zone removed from the allowlist would keep expired leaves in its slots for as long as the cluster runs.
- **The command clearing a listed zone alongside the running controller, without the lease:** rejected. The leader's next record write resurrects the zone's entries (Context, the record bullet).

### 4. Zones listed for clearing

`cloudflare.clear_zones` lives beside the allowlist in `internal/cloudflare.Config`. Its `Validate` fails under `clear_zones` for a zone also on the allowlist.

- **`internal/zones`:** a listed zone is never allowed, with or without an allowlist. Resolving a hostname there gives a new outcome, Clearing, which discovery reports with its own reason, so the route's Event says the zone is listed for clearing. The zone lister sends listed zones on its channel as it sends managed ones, once per listing that newly holds them, which means once per leadership. It doesn't add them to the set every watched change enqueues, so a Gateway change doesn't clear a zone again.
- **The Reconciler:** for a listed zone it runs the clearing routine after the bundle check and the record load. It doesn't run the zone run.
  - With anything left, it requeues after the activation poll when a delete was refused, or after the resync interval otherwise.
  - With nothing left, it logs "cleared zone" once and returns without a requeue.
  - A failed call fails the reconcile, so the workqueue retries under backoff, as for any zone.
  - Its calls are counted in `cloudflare_aop_api_calls_total` like any zone's. The per-zone gauges aren't reported for it.
- **Logs:**
  - The record-load warning about recorded zones off the allowlist leaves out listed zones.
  - A listed zone the token doesn't list is logged once per leadership and gets no call.

### 5. The cleanup command's run

`cmd/cleanup.go` registers `cleanup` with one runner, `kernelrun.ProvideOneShot("cleanup", …)`, and no servers. The command:

1. Reads the bundle through the API reader. An unreadable bundle, or one holding no certificate, fails the run before anything is stopped or written, so the controller keeps running.
2. Scales the named Deployment to 0 (decision 1).
3. With `leader_election.enabled` false, waits `cleanup.stop_wait`, which the chart sets to the pod's termination grace period, since there's no lease the controller holds.
4. Takes the lease. It uses client-go's leader election (`k8s.io/client-go/tools/leaderelection`, the library controller-runtime's own election uses), with a Lease lock named by `leader_election.id` in the controller's namespace, the manager's timings (`kube.Settings`, controller-runtime's 15s, 10s and 2s defaults) and `ReleaseOnCancel`. It takes the lease even with leader election off, so two `cleanup` runs never overlap. Losing the lease cancels the work and fails the run.
5. Runs passes (decision 6). Each pass:
   - lists the zones through a one-off method on `internal/zones` (the runnable's loop is unchanged) and reads the bundle again;
   - works out the covered zones: those the allowlist manages (every zone the token lists without an allowlist), those the record names and those listed for clearing;
   - clears each covered zone.

   A recorded zone the token no longer lists is left, with its reason. A zone listed for clearing that the token doesn't list and the record doesn't name is skipped with a log line and not counted as left. A failed zone listing makes the pass write nothing, and it counts as left with the reason "zone listing failed".
6. Deletes the record ConfigMap once it names no hostname, through a new `Record.Delete` with a resource-version precondition.
7. Returns nil, or an error naming what's left. When its context ends (a signal), it returns the context's cause, never nil: kernelrun counts a nil return as a clean exit even for a one-shot runner, so only a non-nil return makes the exit status 128 plus the signal's number.

The command reads Gateways, routes, Namespaces and the bundle through the manager's API reader, since it starts no cache. `ClusterState` gains a constructor over a given reader, and `run` keeps the cached client.

**Package boundaries:** the controller imports `internal/cleanup` for the clearing routine, so `internal/cleanup` imports neither `internal/controller` nor anything that imports it. It declares its own consumer interfaces for what it uses: the cluster state (desired hostnames and the bundle), Cloudflare, the record, the zone listing and the Deployment's scale. It also keeps its own 30-second poll default. The graph in `internal/app` and `cmd/` supplies the controller's and the clients' implementations.

Starting a full manager with a leader-only runnable was rejected. It starts informers and warm-up for nothing, and stopping the manager once the work ends needs a cancel hook anyway. client-go is already a direct dependency, so no module is added.

### 6. Passes, progress and giving up

A pass clears every covered zone, carrying on past a zone's failure. When a pass ends with anything left (decision 3 defines it), `cleanup` waits the poll, 30 seconds and the same as the controller's activation poll, then starts another pass. A void, a forget or a delete counts as progress.

The limit is checked when a pass ends: if 5 minutes or more have passed since the last progress, or since the run started without any, it exits non-zero, logging one line at Warn per zone, hostname or leaf left, with the reason. Checking only at the end of a pass keeps a pass that lists certificates in hundreds of zones, before its first void, from being cut short.

The reasons are:
- zone listing failed;
- zone not listed by the token;
- certificate list failed;
- read failed;
- void failed;
- leaf still linked, or its delete failed.

The poll and the limit are developer settings (`cleanup.Settings`), which tests shorten.

- **A single pass:** rejected. If Cloudflare refuses to delete a leaf until its voids settle, an unknown that open question 11's second half covers, every first uninstall would fail.
- **Running until Helm's timeout:** rejected. The command can't see it, and a stuck run must end and release the lease so the operator can abort the uninstall and the controller can lead again. Because the limit counts from the last progress, a large clean-up that keeps progressing never gives up.

### 7. Settings the chart sets on the hook

The new `cleanup` section, owned by `internal/cleanup.Config`, holds `deployment` (empty stops nothing) and `stop_wait` (default 0). The chart sets both on the hook Job's environment, as it sets the namespace from the downward API, and never in the shared config file, so `run` never sees them. docs/configuration.md lists them as set by the chart, and the chart test's settings walk skips them as it skips `kubernetes.namespace`. Flags were rejected: operator config comes only through configloader.

### 8. The chart

- **`templates/cleanup-job.yaml`,** rendered only when `cleanup.onUninstall` is true:
  - Name: `<fullname>-cleanup`, with the fullname truncated first so the name stays within 63 characters.
  - Annotations: `helm.sh/hook: pre-delete`, `helm.sh/hook-weight: "0"`, `helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded` and `helm.sh/hook-output-log-policy: hook-failed`. The last makes Helm 4 and Helm 3.18+ print the logs of a failed Job; older clients ignore it. Flux's helm-controller before v1.7.0 crashes on it (Context), so docs/operations.md names v1.7.0 as the minimum.
  - The pod shares with the Deployment its image, ServiceAccount, security contexts, resources, `nodeSelector`, `tolerations`, `priorityClassName`, image pull secrets, config and token volumes, and namespace environment. It runs `args: [cleanup, --config, <config file>]` with the two `cleanup` settings in its environment.
  - The pod doesn't take `affinity`: a required anti-affinity spreading the replicas would keep the Job off every node running one, and the Job starts before it scales them down. Nor does it take `podAnnotations` (scrape annotations) or `podLabels`.
  - Its labels are `helm.sh/chart`, `app.kubernetes.io/instance`, `app.kubernetes.io/managed-by` and `app.kubernetes.io/component: cleanup`, without `app.kubernetes.io/name`. So neither the Deployment's selector nor the metrics Service matches it.
  - `restartPolicy: Never`, `backoffLimit: 0` (retries happen inside the command; a second pod would only repeat a stuck run behind Helm's timeout) and `ttlSecondsAfterFinished: 86400`, so a failed Job kept for its logs doesn't outlive an aborted uninstall by more than a day.
  - The shared pod fields come from helpers both templates use, so they can't drift. The chart test checks they match.
- **`values.yaml`:** gains `cleanup.onUninstall: true` and `cloudflare.clearZones: []`.
- **RBAC,** in the release's Role, only with `cleanup.onUninstall` true:

  | Rule | Before | After |
  |------|--------|-------|
  | `coordination.k8s.io` leases | get, create, update | unchanged |
  | `""` configmaps, the record by name | get, update | get, update, delete |
  | `""` configmaps, any name | create | unchanged |
  | `apps` deployments/scale, the release's Deployment by name | none | patch |

  The ClusterRole is unchanged: discovery's cluster-wide reads already cover the routes the command reads. With the hook off, the Role is exactly as before.

### 9. go.saifmahmud.name/pkg bumps

| Module | Before | After | Why |
|--------|--------|-------|-----|
| `go.saifmahmud.name/pkg/cli` | v0.5.1 | v0.6.0 | exit status 128 plus the signal's number for an interrupted one-shot run |
| `go.saifmahmud.name/pkg/kernel` | v0.6.0 | v0.6.1 | the version that documents it; no API change |
| `go.saifmahmud.name/pkg/kernelrun` | v0.6.0 | v0.7.0 | `ProvideOneShot` |

These were the newest tags on 2026-12-23. The implementer takes the newest at implementation time and records any change here. `run` keeps `ProvideRunner`: a signal still stops it cleanly with status 0.

### 10. Docs and the constitution

- **DESIGN.md:**
  - Uninstall describes decisions 1, 2 and 6.
  - The Zones bullet says a zone removed from the allowlist is left as it is unless listed for clearing.
  - Configuration gains the clear list.
  - Failure modes gains rows for: a cleanup that can't finish; a delete refused right after voids; a recorded zone the token no longer lists; the lease held by a running controller; a failed uninstall leaving the controller stopped.
- **docs/operations.md:** "Uninstall today" becomes "Uninstall", covering:
  - turning off verification first;
  - the `--timeout` formula;
  - `--no-hooks` for moves;
  - resuming a failed uninstall by running `helm uninstall` again;
  - aborting one: delete the cleanup Job first, so it stops holding the lease and clearing, then `helm rollback <release> <revision> --force-conflicts`. The release is stored as `uninstalling`, so `helm upgrade` fails until then. The rollback restores the Deployment's replicas; it needs `--force-conflicts` for a release applied server-side, Helm 4's default (Context), and not for one Helm 3 applied client-side;
  - NetworkPolicies or admission policies that admit the controller's pods by `app.kubernetes.io/name` or `podLabels` must also admit `app.kubernetes.io/component: cleanup`, or the Job can't reach the API server or Cloudflare;
  - a recorded zone the token no longer lists, which fails every uninstall: check the zone by hand, then uninstall with `--no-hooks` and delete the record ConfigMap;
  - Argo CD's PreDelete mapping, Flux's `spec.uninstall.disableHooks` and remediation strategies, and helm-controller v1.7.0 as Flux's minimum.

  A new section, "Clearing a zone", starts with turning off verification for the hostnames this cluster still serves in that zone, then describes the clear list. The live check gains timing how long a voided link blocks deleting its certificate.
- **docs/configuration.md:** the new settings.
- **docs/observability.md:** the `cleanup` command's log lines.
- **README.md:** the uninstall note.
- **The constitution:**
  - Tech stack and layout name the `cleanup` command and the `cleanup` module.
  - The domain note on uninstalling says the chart clears links and leaves first unless the hook is skipped.
  - The glossary gains "Clear".

## Risks / Trade-offs

- [Origins still check client certificates at uninstall, so every hostname no sibling serves is refused once voided] → docs/operations.md puts turning verification off first, and `--no-hooks` for moves, at the top of Uninstall. The cleanup can't see the origins.
- [Helm's 5-minute default timeout is too short for a large cluster: about 2 seconds per recorded hostname at 1 request per second, so around 150 hostnames] → the uninstall fails with nothing deleted and the Job keeps running. A rerun with a longer `--timeout` resumes. The docs give the formula: 2n ÷ rate seconds, plus a list call per zone and a delete per leaf.
- [A failed uninstall leaves the controller at 0 replicas, so leaves aren't renewed] → they keep working until they expire, and a failed `helm uninstall` is loud. The docs say to rerun it, or to abort it by deleting the Job and rolling back.
- [Cloudflare refuses deletes for longer than 5 minutes after the voids] → the run exits non-zero, and a rerun only has deletes left. The live check measures the delay; decision 6's limit changes if it needs to.
- [Flux uninstalls to remediate, so the hook runs on a failed install, or on a failed upgrade with the `uninstall` remediation strategy] → harmless on a failed first install. The docs say to keep Flux's default `rollback` strategy for upgrades, or set `spec.uninstall.disableHooks`.
- [Argo CD's PreDelete semantics differ from Helm's] → the docs name the mapping and say it isn't tested here.
- [`cleanup` run by hand while the controller leads waits for the lease forever] → it logs once that it's waiting for the lease and that the controller must stop first. A signal ends it with status 143.
- [The safety net reads hostnames routes serve, so it misses a lost-record hostname no route serves any more] → its own leaf stays linked and is named as left. The operator voids it in the dashboard and reruns, or skips with `--no-hooks`.
- [Flux's helm-controller before v1.7.0 crashes on the hook-log annotation, at the moment the cleanup fails] → docs/operations.md names v1.7.0 as the minimum. Below it, upgrade Flux or set `cleanup.onUninstall=false`.
- [Helm 3 before 3.18 doesn't print the failed Job's logs] → the Job is kept after a failure, so `kubectl logs job/<fullname>-cleanup` shows them; the docs say so.
- [A failed uninstall leaves the release stored as `uninstalling`, so `helm upgrade` fails] → the docs give the two ways out: rerun `helm uninstall`, or delete the Job and `helm rollback --force-conflicts`.
- [A cluster's NetworkPolicies select the controller's pods by labels the Job pod lacks] → the Job can't reach the API server or Cloudflare and the uninstall fails. The docs say to admit `app.kubernetes.io/component: cleanup` too.
- [A recorded zone the token no longer lists, for example one deleted from the account, fails every uninstall] → the run names it. The docs give the way out: check the zone by hand, then `--no-hooks` and delete the record ConfigMap.

## Migration Plan

1. Release to `eu-1` first: `helm upgrade` adds the hook Job template, which doesn't run, and the two Role rules. Check:
   - `helm get hooks` shows the pre-delete Job;
   - `kubectl auth can-i patch deployments/scale --as=system:serviceaccount:<ns>:<sa> -n <ns>` is yes for the release's Deployment;
   - a resync completes with no change in behaviour.

   Then the siblings follow.
2. The live check (docs/operations.md) gains a step: after voiding a hostname, time how long until deleting its certificate succeeds. Record it with open question 11.
3. The first real uninstall:
   - turn off the origins' verification;
   - run `helm uninstall --timeout <estimate>`;
   - follow `kubectl logs job/<fullname>-cleanup -f`;
   - then confirm that no certificate naming the cluster remains in its zones, and that siblings claimed the shared hostnames.
4. Clearing a zone: turn off verification for the hostnames this cluster still serves there, then move the zone from `cloudflare.zones` to `cloudflare.clearZones` and `helm upgrade`. Wait for the "cleared zone" log, then drop it from `cloudflare.clearZones` in a later upgrade, or keep it there: that costs one certificate list per leadership.
5. Rollback: `helm rollback` to a chart without the hook. An uninstall then leaves links and leaves as it did before.

## Open Questions

- Whether a voided link keeps Cloudflare from deleting its certificate, and for how long. The live check answers it. Only decision 6's constants could change.
