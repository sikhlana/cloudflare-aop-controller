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
  - Helm 4 installs with server-side apply by default (`pkg/cmd/install.go:186`), and `helm rollback` re-applies with the revision's method, `--force-conflicts` off unless it's given (`pkg/cmd/rollback.go:96-97`, `pkg/action/rollback.go:198` and `:269`). A scale patch through the subresource takes `.spec.replicas` out of Helm's Apply entry and records no owner for it: apimachinery's scale handler (`pkg/util/managedfields/scalehandler.go`, `ToParent`) drops the field from the parent's managers and adds back only scale entries that own it, and the scale request carries none. So Helm's server-side re-apply of the chart's replica count over the live 0 needs no force (checked on envtest, Kubernetes 1.37). A release applied client-side (Helm 3) has no conflict either.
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
4. Delete each own leaf no read hostname still points at, skipping those Cloudflare lists as pending deletion or deleted.
5. Once the zone holds no own leaf other than those, forget each recorded hostname voided, or read pointing at no own leaf. Until then they stay recorded, so the zone stays covered across runs: a recorded zone off the allowlist is covered only through the record, and a run that gave up with a leaf left must find the zone again on its rerun. A forget that fails then is left as `forget failed`.

The cleanup command's calls, and the leader's first clearing of a zone in a leadership, are change-driven; the leader's later clearings of the zone, after a refused delete, a failure or a resync, carry `cloudflare.Periodic`, so they wait behind managed zones' change-driven calls. Later clearings of a zone in one command run or one leadership don't read again a hostname, recorded or served, that an earlier clearing voided or read pointing at no own leaf: `Clear` takes and returns that settled set, which the caller keeps per zone, and forgets settled recorded hostnames without reading them again once no own leaf is left. A rerun starts with no settled set, so it reads the still-recorded voided hostnames once and makes no write for them. A failed read or void never settles a hostname. A failure stops nothing else in the zone. The failed hostname stays recorded, and any leaf it points at is kept for the next pass. Once the caller's context ends, `Clear` calls nothing more and its outcome's error carries the context's cause, so a clearing cut short never reads as finished.

Clearing needs a readable trust bundle, since ownership is decided against it, but no usable CA, since it mints nothing. It doesn't copy `deleteUnused`'s rule of deleting nothing without a usable CA (`zone.go:661`): that rule exists because nothing could replace a deleted leaf, and clearing replaces nothing. An uninstall during PKI teardown, or with an expired CA, still clears. leaf-certificate-lifecycle's delta limits "leave existing leaves and links as they are" to managed zones accordingly.

What counts as left, for the command's exit and for the leader's last check of a listed zone: a recorded hostname in the zone, or an own leaf there that Cloudflare doesn't list as pending deletion or deleted. A served hostname the record doesn't name whose read or void failed is named among what's left, with its reason and error, whenever the zone may hold an own leaf its failure keeps, so the give-up says why that leaf stays; with no such leaf there, nothing of this cluster's is left by it and it only fails the outcome. A delete Cloudflare accepted is done. A leaf listed as deleted, a status Cloudflare never moves on from, would otherwise keep every run from finishing.

- **A command-only per-zone run that stops and restarts the controller:** rejected. It stops reconciling for every zone to clear one, and its Job would live in docs as YAML to copy.
- **Clearing only at uninstall:** rejected. A zone removed from the allowlist would keep expired leaves in its slots for as long as the cluster runs.
- **The command clearing a listed zone alongside the running controller, without the lease:** rejected. The leader's next record write resurrects the zone's entries (Context, the record bullet).

### 4. Zones listed for clearing

`cloudflare.clear_zones` lives beside the allowlist in `internal/cloudflare.Config`. Its `Validate` fails under `clear_zones` for a zone also on the allowlist.

- **`internal/zones`:** a listed zone is never allowed, with or without an allowlist. Resolving a hostname there gives a new outcome, Clearing, which discovery reports with its own reason, so the route's Event says the zone is listed for clearing. The zone lister sends listed zones on its channel as it sends managed ones, once per listing that newly holds them, which means once per leadership. It doesn't add them to the set every watched change enqueues, so a Gateway change doesn't clear a zone again.
- **The Reconciler:** for a listed zone it runs the clearing routine after the bundle check and the record load. It doesn't run the zone run.
  - With anything left, it requeues after the activation poll when a delete was refused in a clearing that voided, forgot or deleted something, since Cloudflare is then likely still settling; otherwise after the resync interval, so a leaf that can never be deleted (still linked to a hostname nothing names, or a token that can't delete it) costs one clearing per resync, not one per poll.
  - It logs each thing left at Warn, with its zone, reason and error, once per distinct leftover per leadership, so the operator sees why `cleared zone` doesn't come.
  - With nothing left, it logs "cleared zone" once and returns without a requeue.
  - While something is left, a failed call fails the reconcile, so the workqueue retries under backoff, as for any zone. With nothing left, the zone is cleared as the command takes it, and a call that failed meanwhile, such as the read of a served hostname the record doesn't name, is logged at Warn instead.
  - A clearing its context cut short (a shutdown, a lost lease) fails the reconcile and is never taken as cleared, whatever it left; this is checked first.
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
   - works out the covered zones: those the allowlist manages (every zone the token lists without an allowlist), those the record names and those listed for clearing. A zone covered in any pass stays covered until a pass clears it, whatever the record and the listing say meanwhile; across runs, the record keeps a zone's hostnames until no own leaf is left there (decision 3);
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

  The ClusterRole is unchanged: discovery's cluster-wide reads already cover the routes the command reads. With the hook off, the Role is exactly as before. The hook Job shares the Deployment's ServiceAccount, so the controller holds both hook rules too while `cleanup.onUninstall` is true; a ServiceAccount of the hook's own would need its own Roles as hook resources.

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
  - aborting one: delete the cleanup Job first, so it stops holding the lease and clearing, then `helm rollback <release> <revision>`. The release is stored as `uninstalling`, so `helm upgrade` fails until then. The rollback restores the Deployment's replicas with no force, since the scale patch leaves `.spec.replicas` with no owner (Context); if Helm still reports a field-manager conflict on the replicas, the rollback is rerun with `--force-conflicts`;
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
- [Helm's 5-minute default timeout is too short for a large cluster: about 2 seconds per recorded hostname at 1 request per second, so around 150 hostnames] → the uninstall fails with nothing deleted and the Job keeps running. A rerun with a longer `--timeout` resumes. The docs give the formula: 2n ÷ rate seconds, plus a list call per zone and a delete per leaf, plus a minute to stop the controller and take its lease, plus decision 6's 5-minute limit, so a stuck run gives up and names what's left before Helm stops waiting; when Helm stops first, the Job's own logs name it.
- [A failed uninstall leaves the controller at 0 replicas, so leaves aren't renewed] → they keep working until they expire, and a failed `helm uninstall` is loud. The docs say to rerun it, or to abort it by deleting the Job and rolling back.
- [Cloudflare refuses deletes for longer than 5 minutes after the voids] → the run exits non-zero, and a rerun only has deletes left. The live check measures the delay; decision 6's limit changes if it needs to.
- [Flux uninstalls to remediate, so the hook runs on a failed install, or on a failed upgrade with the `uninstall` remediation strategy] → harmless on a failed first install. The docs say to keep Flux's default `rollback` strategy for upgrades, or set `spec.uninstall.disableHooks`.
- [Argo CD's PreDelete semantics differ from Helm's] → the docs name the mapping and say it isn't tested here.
- [`cleanup` run by hand while the controller leads waits for the lease forever] → it logs once that it's waiting for the lease and that the controller must stop first. A signal ends it with status 143.
- [The safety net reads hostnames routes serve, so it misses a lost-record hostname no route serves any more] → its own leaf stays linked and is named as left. The operator voids it in the dashboard and reruns, or skips with `--no-hooks`.
- [Flux's helm-controller before v1.7.0 crashes on the hook-log annotation, at the moment the cleanup fails] → docs/operations.md names v1.7.0 as the minimum. Below it, upgrade Flux or set `cleanup.onUninstall=false`.
- [Helm 3 before 3.18 doesn't print the failed Job's logs] → the Job is kept after a failure, so `kubectl logs job/<fullname>-cleanup` shows them; the docs say so.
- [A failed uninstall leaves the release stored as `uninstalling`, so `helm upgrade` fails] → the docs give the two ways out: rerun `helm uninstall`, or delete the Job and `helm rollback`.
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

## Plan corrections during implementation

- Decision 6, two more reasons: `reading the cluster failed`, for a pass that couldn't read the trust bundle, the record or the routes and so wrote nothing, and `forget failed`, for a hostname voided, or read pointing at no own leaf, whose record write failed. The planned list had no reason for either path, and each thing left is logged with one.
- Decision 3, a failed read: when any hostname read in a zone fails, that pass deletes no own leaf in the zone, since the hostname may point at any of them; the constitution's "an error never removes" rules out deleting on a guess. The run still exits non-zero naming the read failure, so the spec's "delete every own leaf" holds for every run that finishes (`TestClearAfterAFailedRead`).
- Decision 4, an unreadable bundle on the leader: a zone listed for clearing comes back at the resync while the bundle can't be read. The bundle ConfigMap's watch enqueues only managed zones, as decision 4 keeps listed zones out of that set, so without the requeue a listed zone met first with the bundle missing was never cleared this leadership (`TestLeaderClearsNothingWithoutABundle` failed before it; `TestListedZoneWithoutABundle`).
- Decision 4, failed deletes: any failed delete counts as refused, so the leader comes back after the activation poll and the command at its next pass, 30 seconds on; every other failed call fails the reconcile for the workqueue's backoff. A delete is the one call Cloudflare is expected to refuse while a void settles, and backoff from 5 milliseconds would hammer it (`TestListedZoneComesBackAfterARefusedDelete`, `TestCleanupRetriesARefusedDelete`).
- Smaller ones:
  - The lease takes the manager's timings from `kube.Settings`, as decision 5 says, not from `cleanup.Settings` as task 5.2 put it, so the command and the controller always share them; tests shorten both with `kube.WithSettings`.
  - `controller.ClusterState` gains `Bundle`, and `zones.Zones` gains `Managed`, so the controller's state and the zone list satisfy `internal/cleanup`'s consumer interfaces.
  - The command's later passes skip zones an earlier pass of the same run cleared, and log `cleared zone` once per zone: nothing writes there while it holds the lease.
  - The error for a zone both on the allowlist and listed for clearing names the key, not the zone: docs/configuration.md promises startup errors name keys, never values.
  - The leader's log for a listed zone the token doesn't list lives in `internal/zones`' lister, at Warn, once per leadership, since only the lister sees each listing.
  - The command also tries `Record.Delete` when it gives up, which keeps a record that names a hostname, following "once the record names no hostname" whatever else is left.
  - The chart test of the Job's name uses a 53-character release name, the longest Helm takes, not 60, which Helm refuses.
  - The SIGTERM (status 143) and `run`-exits-zero tests live in tests/integration, since they need envtest and the Cloudflare stub; they drive `cli.Execute` and a kernel built as `app.New` builds it, with `cleanup.ProvideRunner()` as cmd registers it. The cmd package's tests check the graph and that no server runs.
  - Task 5.6 adds the three new environment variables to `.envrc.example`, which lists every variable the controller reads.

## Review fixes during implementation

- Round 1, from the implementation's own check of task 6.4: the proposal review's claim was wrong on the Kubernetes side. Context said cleanup's scale patch takes ownership of `.spec.replicas` under its own field manager, so `helm rollback` of a server-side-applied release conflicts without `--force-conflicts`. On envtest (Kubernetes 1.37) the patch, and an update through the scale subresource too, takes the field out of Helm's Apply entry and records no owner (apimachinery `pkg/util/managedfields/scalehandler.go`, `ToParent`), so Helm's re-apply needs no force; the test as planned failed at its first expected conflict. Context and decision 10 now say so; docs/operations.md aborts with `helm rollback <release> <revision>`, rerunning it with `--force-conflicts` only if Helm reports a field-manager conflict on the replicas; task 6.4's last check now asserts the re-apply succeeds without force and restores the count (`TestRollbackNeedsNoForce`); and the scale patch's field manager is no longer exported, since no test reads it.
- Round 2, from the first code review; each bug's test was written first and failed. (1) The command rebuilt its covered zones from a fresh record load on every pass, so a recorded zone off the allowlist, covered through the record alone, dropped out once the first pass forgot its hostnames: a leaf left there (a refused delete, a failed certificate list, a leaf still linked) was never retried or named, and the run exited zero. A zone covered in any pass of a run now stays covered until a pass clears it (decision 5; `TestCleanupRetriesARefusedDeleteOffTheAllowlist`, the reviewer's repro, which failed with the leaf left). (2) Every clearing of a zone read every served hostname again, and the leader's follow-up clearings ran on the change-driven lane, so a refused delete repeated a full read sweep, outside the `--timeout` formula, and a listed zone with something left for good (a leaf linked to an unknown hostname) repeated it at every resync ahead of managed zones' re-reads. `Clear` now takes and returns the zone's settled served hostnames, those voided or read pointing at no own leaf, a failed read or void never settling one; the command keeps them per zone for the run and the leader per zone for the leadership; and the leader's clearings after a zone's first this leadership carry `cloudflare.Periodic`, which `cloudflare.IsPeriodic` now reports for tests (decision 3; `TestClearSkipsSettledServedHostnames`, `TestListedZoneRequeuedClearingIsPeriodic`, and in envtest `TestCleanupDoesntRereadSettledHostnames`, which failed with the carry removed). (3) The Role's comment said the hook's rules were the hook's only; it now says the controller's ServiceAccount, which the hook Job shares, holds them while `cleanup.onUninstall` is true, and decision 8 says so.
- Round 3, from the second code review; each bug's test was written first and failed. (1) A clearing its context cut short (a shutdown, a rolling upgrade, a lost lease) returned no thing left and no error, so the leader marked the zone cleared and logged `cleared zone`, the line docs/operations.md tells operators to wait for before dropping the zone from the clear list. `Clear` now joins the context's cause into its outcome's error whenever the context has ended, so the leader's reconcile fails with it and the zone isn't marked; the command already checked its context before marking a zone (decision 3; `TestClearCutShortIsNeverFinished`, the reviewer's repro; `TestListedZoneCutShortIsntCleared`). (2) For a recorded zone off the allowlist, a run that forgot the zone's last recorded hostname but couldn't delete its leaf dropped the zone from the record, and the give-up deleted the emptied record, so a rerun no longer covered the zone and exited zero with the leaf left, which broke docs/operations.md's "void the unknown hostname, then rerun". The fix chosen: clearing forgets a recorded hostname that was voided, or read pointing at no own leaf, only once the zone holds no own leaf other than ones Cloudflare lists as being deleted, so the zone stays in the record across runs; the settled set now covers recorded hostnames too, so a retry in the same run or leadership doesn't read them again, and a rerun reads them once and writes nothing for them. The zone-clearing delta spec's requirement is now "Cleared hostnames are forgotten once no own leaf is left": its "Voided hostname" scenario deletes the leaf before the record drops the hostname, and a new "Leaf left after the void" scenario keeps the hostname recorded for a rerun. "A rerun of the cleanup command resumes" holds as worded; its "Stopped part-way" scenario keeps its outcome with its setup spread over two zones, since a zone's hostnames are no longer forgotten before its leaves are deleted (decision 3; `TestCleanupRerunCoversARecordedZoneWithALeafLeft`, the reviewer's repro, which failed with the leaf left; `TestClearKeepsVoidedHostnamesRecordedUntilNoOwnLeafIsLeft`; `TestClearSkipsSettledHostnames`, renamed from `TestClearSkipsSettledServedHostnames`; `TestCleanupResumesAfterAStop`, reworked to two zones). Noted, not acted on: a link that carries an own leaf's ID with an empty or unparseable PEM, since Cloudflare returns the linked certificate's PEM with every linked hostname and the zone run makes the same assumption; and the stop wait with leader election off being timed from the scale patch rather than the pod's termination, since the controller stops well inside its 30-second grace period and leader election off is single-replica only.
- Round 4, from the third code review; the bug's test was written first and failed. (1) A served hostname the record doesn't name whose read or void failed went only into the outcome's error, which the command's pass ignores, so what was left named only the own leaf the failure kept, as "leaf still linked" with no error, and the give-up named neither the hostname nor the real error. Such a hostname is now named among what's left with its reason and error, as a recorded one is, whenever the zone may hold an own leaf its failure keeps (one Cloudflare isn't deleting, or any while the certificates are unlisted); its effect on the outcome's error and on the leaf is unchanged, so the leader still fails its reconcile. In a zone with no such leaf it isn't named: nothing of this cluster's is left by it, and naming it would fail a run the spec says exits zero after a pass that leaves nothing (decision 3; `TestClearNamesAnUnrecordedHostnameThatKeepsALeaf`, the reviewer's repro widened to a failed void; `TestClearUnrecordedReadFailureWithNoOwnLeaf`; `TestClearAfterAFailedRead` now expects the hostname named). (2) docs/operations.md's `--timeout` formula left out the 5-minute give-up limit, so with Helm's default a stuck run always met Helm's timeout first and its named give-up never reached `helm uninstall`'s output. The formula now adds the limit to the estimate and the minute for stopping the controller and taking its lease, the worked example asks for `--timeout 12m`, and the docs say a Job Helm stopped waiting for runs on until it finishes or gives up, its own logs naming what's left, that a rerun of `helm uninstall` replaces it, and that the abort deletes it first; DESIGN.md's Uninstall section and this design's Risks agree.
- Round 5, from the fourth code review, which accepted round 4's narrowing: what's left is a recorded hostname or an own leaf, as the spec defines it. The bug's test was written first and failed. (1) The leader checked a clearing's error before what it left, so a listed zone holding nothing of this cluster's, where a served hostname the record doesn't name kept failing its read, failed its reconcile under backoff for the whole leadership: it was never logged cleared and the leader kept calling Cloudflare there, while the command takes the same outcome as cleared and the spec has the leader stop once nothing is left. The leader now checks its context first, so a clearing cut short still fails the reconcile and isn't marked (round 3); then an empty Left marks the zone cleared and logs `cleared zone`, any failure beside it logged at Warn; a non-empty Left is handled as before (decision 4; `TestListedZoneWithNothingLeftIsCleared`, the reviewer's repro, which failed with the read's error; docs/observability.md says when the leader's Warn line comes).
- Round 6, from the fifth code review; the bug's test was written first and failed. (1) A listed zone whose own leaf can never be deleted (still linked to a hostname nothing names, or a token that can't delete it) was cleared again every activation poll for the whole leadership, and nothing said why: the delete's error was only in what was left, which the leader never logged. The leader now comes back after the poll only when the clearing that met a refused delete also voided, forgot or deleted something, since Cloudflare is then likely still settling, and at the resync otherwise; and it logs each thing left at Warn, `left in a zone listed for clearing`, with its zone, reason and error, once per distinct leftover per leadership. `cleanup.Left` gains an exported `Attrs`, which the command's give-up lines use too. The command is unchanged: its no-progress limit already ends a stuck run, logging each thing left (decision 4; `TestListedZoneStuckDeleteComesBackAtTheResync`, the reviewer's repro, which failed with a 30-second requeue at every clearing and no Warn line; `TestListedZoneComesBackAfterARefusedDelete` still comes back after the poll, its clearing having voided; docs/operations.md and docs/observability.md say so).

## What actually happened

- Delivered as planned: every capability in the proposal, all 10 decisions, and every task (38, of which 14 were added for the plan corrections and review fixes above). The deviations from the plan are the plan corrections. The review fixes are round 1, the implementation's own correction of the proposal review's `--force-conflicts` claim, and rounds 2 to 6 from five code-review rounds. A sixth code review found nothing.
- Specs changed during implementation: zone-clearing's "Cleared hostnames are forgotten" became "Cleared hostnames are forgotten once no own leaf is left" (round 3), and the "Stopped part-way" scenario's setup now spans two zones.
- Landed as one implementation commit after the proposal commit, then archived on the same branch.
- Gates at archive:
  - make fix, lint, test (envtest and the chart test included) and test-short pass;
  - `go test -race ./...` passes in every package;
  - make generate and make tidy leave no diff, and govulncheck finds nothing;
  - helm lint --strict and `openspec validate --strict` pass, and the trial archive was clean.
- Durable rationale lives in DESIGN.md (Uninstall, Zones, Configuration and the failure modes) and in docs/operations.md, docs/configuration.md and docs/observability.md. This file stays the record of how the change was built.
- Open follow-ups, outside this change:
  - the live check's new step: how long a voided link blocks deleting its certificate. Decision 6's poll and limit may change with it;
  - a real `helm uninstall` and an abort on a cluster, confirming the rollback needs no `--force-conflicts` on that cluster's Kubernetes version;
  - Argo CD's and Flux's hook handling (Flux needs helm-controller v1.7.0 or later);
  - a kind end-to-end run of the hook.
- Known and accepted:
  - an own leaf linked to a hostname nothing names can't be deleted by the cleanup, which names it as left;
  - with leader election off, the stop wait is timed from the scale patch rather than the pod's termination (round 3).
