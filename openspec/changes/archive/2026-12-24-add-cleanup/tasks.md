# Tasks

## 1. Dependencies (go.mod)

- [x] 1.1 Move `go.saifmahmud.name/pkg/cli`, `kernel` and `kernelrun` to their newest tags, at least v0.6.0, v0.6.1 and v0.7.0 (design.md decision 9), and run `make tidy`. Record any newer version in design.md decision 9. Verify `go.mod` holds them, `direnv exec . make build` succeeds and `make test-short` passes with `run` unchanged.

## 2. Zones listed for clearing (internal/cloudflare, internal/zones, internal/discovery)

- [x] 2.1 Add `clear_zones` to `internal/cloudflare.Config`, whose `Validate` fails under `clear_zones` for a zone also on the allowlist (design.md decision 4). Add a row to docs/configuration.md and a "Zones listed for clearing" note in DESIGN.md's Zones bullet and Configuration. Verify:
  - a config test where `example.org` is on both lists fails startup naming `cloudflare.clear_zones` (zone-clearing "Listed in both");
  - a config with the lists apart loads;
  - the docs row matches the key, its env name and its default.
- [x] 2.2 In `internal/zones`, per design.md decision 4:
  - a listed zone is never allowed, with or without an allowlist, and resolving a hostname there gives the new outcome Clearing;
  - `Clearing(zone)` reports a listed zone;
  - the lister sends a listed zone it newly holds, as it sends managed ones;
  - `Unmanaged` leaves out listed zones;
  - a one-off complete listing serves the `cleanup` command.

  Verify with tests in `internal/zones`: Clearing with and without an allowlist; a listed zone is sent once per listing that newly holds it, and never when the token doesn't list it; the one-off listing resolves hostnames and keeps the last complete list on a failed page.
- [x] 2.3 In `internal/discovery`, give a hostname in a listed zone its own skip reason, carrying the zone. In the Reconciler's skipped-hostname Event, say "its zone <zone> is listed for clearing". Verify with a discovery test (the skip reason and zone, and no assignment to a shorter zone) and a reconciler test (the Event text), which together cover hostname-discovery's "Owning zone listed for clearing".

## 3. Clearing a zone (internal/links, internal/cleanup, internal/controller state)

- [x] 3.1 Add `Record.Delete` to `internal/links`: it deletes the record ConfigMap only while the record names no hostname, with a resource-version precondition, and treats not found as done (design.md decision 5). Verify with an envtest test in `tests/integration/record_test.go`: an empty record is deleted; a record naming a hostname is kept; a concurrent write makes the delete fail with a conflict rather than lose the write.
- [x] 3.2 Create `internal/cleanup` with the routine that clears one zone (design.md decision 3). Give it its own consumer interfaces (design.md decision 5's package boundaries) with gomock mocks through `go:generate`, so it imports nothing that imports it back. It returns what's left, as decision 3 defines it, each item with its reason (decision 6). Verify:
  - `go list -deps ./internal/cleanup` names no `internal/controller`;
  - unit tests cover every scenario of zone-clearing's first three requirements: "Own link", "Sibling's link", "Hostname the record lost"; "Voided hostname", "Void fails"; "Every link voided", "Leaf nothing links to", "Void failed", "Certificates not owned";
  - a disabled link to an own leaf is voided;
  - a leaf listed as pending deletion or deleted isn't deleted again and doesn't count as left;
  - clearing works with no CA at all;
  - no call carries `cloudflare.Periodic`.
- [x] 3.3 Give `ClusterState` a constructor over a given reader (design.md decision 5), with `run` keeping the cached client. Verify with an envtest test that a state built on the manager's API reader, with no cache started, returns the desired hostnames and the bundle.

## 4. Clearing listed zones on the leader (internal/controller)

- [x] 4.1 In the Reconciler, run the clearing routine for a listed zone after the bundle check and the record load, instead of the zone run (design.md decision 4):
  - requeue after the activation poll when a delete was refused, or after the resync interval when anything else is left;
  - with nothing left, log "cleared zone" once and stop requeueing;
  - keep listed zones out of the set watched changes enqueue;
  - leave listed zones out of the record-load warning;
  - log once per leadership a listed zone the token doesn't list;
  - count the calls in `cloudflare_aop_api_calls_total` under the zone.

  Verify with reconciler unit tests for each requeue, the log, and the calls counted under the zone in `cloudflare_aop_api_calls_total`. Also verify with envtest integration tests against the stub:
  - zone-clearing's "Zone listed while running", "Cleared zone stays quiet" and "Listed without an allowlist";
  - hostname-linking's "Zone listed for clearing";
  - leaf-certificate-lifecycle's "CA Secret missing while clearing";
  - operability's "Zone listed for clearing" Event;
  - an unreadable bundle making no write in a listed zone;
  - a leaf listed as deleted ending the zone's clearing.
- [x] 4.2 Add a "Clearing a zone" section to docs/operations.md:
  - first turn off verification for the hostnames this cluster still serves in the zone, since a voided hostname falls back to zone-level or global AOP;
  - move the zone from `cloudflare.zones` to `cloudflare.clearZones`;
  - wait for the "cleared zone" log, and read what's left;
  - drop the zone from the list afterwards.

  Verify it agrees with zone-clearing's "The leader clears listed zones" and design.md decision 4.

## 5. The cleanup command (internal/cleanup, cmd, internal/app, internal/config)

- [x] 5.1 Add the `cleanup` config section, owned by `internal/cleanup.Config`: `deployment` (empty stops nothing) and `stop_wait` (default 0), as design.md decision 7 says. Add docs/configuration.md rows saying the chart sets them on the hook Job. Verify with config tests for the defaults and the env names `CLOUDFLARE_AOP_CONTROLLER_CLEANUP_DEPLOYMENT` and `CLOUDFLARE_AOP_CONTROLLER_CLEANUP_STOP_WAIT`.
- [x] 5.2 Implement the command's run in `internal/cleanup` (design.md decisions 5 and 6):
  - read the bundle before anything else;
  - scale the named Deployment to 0, and wait the stop wait with leader election off;
  - take and hold the lease with client-go's leader election;
  - per pass, list the zones and read the bundle, work out the covered zones, and clear them;
  - start a pass 30 seconds after one ends with anything left, and check the no-progress limit only when a pass ends;
  - delete the empty record, and return an error naming what's left, or the context's cause when stopped.

  The poll, the no-progress limit and the lease timings are `cleanup.Settings` that tests shorten. Verify with envtest integration tests against the stub for every scenario of zone-clearing's command requirements:
  - "Bundle missing" (the Deployment keeps its replicas), "CA Secret missing";
  - "Leaf without record entries", "Recorded zone off the allowlist", "Zone never managed", "Recorded zone the token no longer lists", "Listed zone the token doesn't list";
  - "Controller still leading" (a running controller replica holds the lease), "Lease lost";
  - "Deployment named" (replicas read 0 at the stub's first call), "Deployment gone", "Leader election off";
  - "Delete refused just after the voids", "Leaf already being deleted", "Leaf linked to an unknown hostname", "One zone forbidden", "Zone listing fails", "Nothing to clear";
  - "Stopped part-way";
  - "Everything cleared", "Something left".
- [x] 5.3 Add `cmd/cleanup.go`, which registers `cleanup` with one runner, `kernelrun.ProvideOneShot("cleanup", …)`, and no servers, and list it in the command tree. Verify with cmd tests:
  - the graph builds with the same modules `run` uses;
  - no metrics or health server is registered (operability's "Cleanup");
  - a run interrupted by SIGTERM releases the lease and exits with status 143 (zone-clearing's "SIGTERM");
  - `run` still exits zero on SIGTERM.
- [x] 5.4 Log as design.md decision 6 says:
  - Info for stopping the Deployment, waiting for the lease (once), holding it, each void, each delete, each cleared zone and the end;
  - one Warn per zone, hostname or leaf left, with its reason;
  - Debug for reads and forgets.

  Add a "The cleanup command" paragraph to docs/observability.md's Logs. Verify with a test asserting the Warn lines and their reasons for a run with leftovers, and by reading the doc against the code.
- [x] 5.5 Update the constitution in `openspec/config.yaml` (design.md decision 10):
  - the layout names the `cleanup` command beside `run` and `version`, and `cleanup` among the internal modules;
  - the domain note on uninstalling says the chart clears this cluster's links and leaves first unless the hook is skipped, and that skipped, they stay until the leaves expire;
  - the glossary gains "Clear: void every link to an own leaf and delete every own leaf in a zone, forgetting its hostnames in the record".

  Verify `openspec instructions proposal --change add-cleanup --json` shows the new text in its context.
- [x] 5.6 Add `CLOUDFLARE_AOP_CONTROLLER_CLOUDFLARE_CLEAR_ZONES`, `CLOUDFLARE_AOP_CONTROLLER_CLEANUP_DEPLOYMENT` and `CLOUDFLARE_AOP_CONTROLLER_CLEANUP_STOP_WAIT` to `.envrc.example` in its existing style. Verify each of the three names matches the environment variable of its row in docs/configuration.md.

## 6. The chart (charts/cloudflare-aop-controller, tests/chart)

- [x] 6.1 Add `cloudflare.clearZones: []` to `values.yaml`, rendered as `cloudflare.clear_zones`, and `cleanup.onUninstall: true`. Extend `testdata/every-value.yaml`. Verify `TestValuesReachTheConfig` and `TestEveryOperatorSettingIsAValue` cover `clear_zones`, and that the settings walk skips `cleanup.deployment` and `cleanup.stop_wait` as it skips `kubernetes.namespace`.
- [x] 6.2 Move the pod fields the Deployment and the Job share into helpers, and add `templates/cleanup-job.yaml` (design.md decision 8), setting `CLOUDFLARE_AOP_CONTROLLER_CLEANUP_DEPLOYMENT` to the release's Deployment and `CLOUDFLARE_AOP_CONTROLLER_CLEANUP_STOP_WAIT` to `<terminationGracePeriodSeconds>s`. Verify with chart tests for:
  - release-distribution's "Rendered hook", "Job pod stays apart from the controller's", "Hook turned off" and "Leader election off";
  - the Job's image, ServiceAccount, security contexts, resources, `nodeSelector`, `tolerations`, `priorityClassName`, image pull secrets, volumes and namespace environment matching the Deployment's;
  - the Job's name staying within 63 characters for a release name of 60.
- [x] 6.3 In the release's Role, only with `cleanup.onUninstall` true, add patch on `apps` `deployments/scale` for the release's Deployment by name, and delete on the record by name (design.md decision 8's table). Verify `TestRBACIsLeastPrivilege` covers release-distribution's "Rules for the uninstall hook", that `assertNarrow` still passes, and that the Role with the hook off renders exactly as on `origin/main`.
- [x] 6.4 Rewrite docs/operations.md's "Uninstall today" as "Uninstall":
  - turn off the origins' verification first;
  - what the hook does, and the `--timeout` estimate (2n ÷ rate seconds plus a list call per zone and a delete per leaf, with a worked example);
  - `--no-hooks` to move or rename a release;
  - resuming a failed uninstall by running it again;
  - aborting one: delete the cleanup Job, then `helm rollback <release> <revision>`, because the release is stored as `uninstalling` and `helm upgrade` fails until then; if Helm reports a field-manager conflict on the Deployment's replicas, rerun the rollback with `--force-conflicts`;
  - NetworkPolicies or admission policies that admit the controller's pods by name label or `podLabels` must also admit `app.kubernetes.io/component: cleanup`;
  - reading the logs with `kubectl logs job/<fullname>-cleanup` where the Helm client doesn't print them (Helm 3 before 3.18);
  - the way out when a recorded zone the token no longer lists fails every uninstall;
  - Argo CD's PreDelete mapping, Flux's `spec.uninstall.disableHooks` and remediation strategies, and helm-controller v1.7.0 as Flux's minimum.

  Add the live-check step that times how long a voided link blocks deleting its certificate, add a one-line uninstall note to README.md, and update DESIGN.md's Uninstall section and failure-mode rows (design.md decision 10). Verify:
  - the docs agree with zone-clearing, release-distribution and design.md;
  - each command in them runs as written against `helm template` output;
  - the Helm behaviours they state (the `uninstalling` status, `helm upgrade` failing, `helm rollback` restoring, the server-side apply default) match Helm's source at the version the docs name;
  - an envtest test in tests/integration shows the rollback needs no force: a Deployment applied server-side by the field manager `helm`, then scaled to 0 through the scale subresource by `cleanup`'s scale patch, takes `helm`'s server-side re-apply of its replica count without force, which restores the count.
- [x] 6.5 Run `helm lint --strict charts/cloudflare-aop-controller` and `helm template` with defaults, with `cleanup.onUninstall=false`, and with `leaderElection.enabled=false` and `replicaCount=1`; verify each succeeds and renders the Job and Role rules the chart tests expect

## 7. Verification

- [x] 7.1 Run `~/.ai/tools/go_verify.py` (`make fix`, `make lint`, `make test` with integration and the chart test, `make test-short`), then `direnv exec . make generate` and `make tidy` with no diff, and `make vulncheck`; verify each exits zero and the new tests ran (`-run` with `-v` on each new test name)
- [x] 7.2 Run `go test -race ./...`; verify every package passes
- [x] 7.3 Run `openspec validate add-cleanup --strict`; verify it passes
- [x] 7.4 Run `git diff --stat origin/main...` and `git status --short`, and scan the changed files for employer, company or internal names. Verify only the units in proposal.md's Impact and this change's artifacts are listed, and the scan finds nothing.

## 8. Review fixes (design.md, Review fixes round 2)

- [x] 8.1 Keep a zone covered in any pass of a cleanup run covered until a pass clears it (decision 5). Verify with `TestCleanupRetriesARefusedDeleteOffTheAllowlist` in tests/integration: a refused delete in a recorded zone off the allowlist is retried and the run exits zero with the leaf deleted.
- [x] 8.2 Carry each zone's settled served hostnames across clearings, per command run and per leadership, and mark the leader's clearings after a zone's first this leadership with `cloudflare.Periodic` (decision 3). Verify with `TestClearSkipsSettledHostnames`, `TestListedZoneRequeuedClearingIsPeriodic` and `TestCleanupDoesntRereadSettledHostnames`.
- [x] 8.3 Reword the Role's comment on the hook's rules to say the controller's ServiceAccount, which the hook Job shares, holds them while `cleanup.onUninstall` is true, and say so in decision 8. Verify the hook-off Role still renders as on `origin/main`.
- [x] 8.4 Re-run the verification in group 7.

## 9. Review fixes (design.md, Review fixes round 3)

- [x] 9.1 Make a clearing its context cut short never read as finished: `Clear`'s outcome carries the context's cause (decision 3). Verify with `TestClearCutShortIsNeverFinished` and `TestListedZoneCutShortIsntCleared`.
- [x] 9.2 Forget a recorded hostname that was voided, or read pointing at no own leaf, only once the zone holds no own leaf other than ones being deleted, and settle recorded hostnames too (decision 3), with the zone-clearing delta spec's "Cleared hostnames are forgotten once no own leaf is left" and "Stopped part-way" updated. Verify with `TestCleanupRerunCoversARecordedZoneWithALeafLeft`, `TestClearKeepsVoidedHostnamesRecordedUntilNoOwnLeafIsLeft`, `TestClearSkipsSettledHostnames` and `TestCleanupResumesAfterAStop`, and `openspec validate add-cleanup --strict`.
- [x] 9.3 Re-run the verification in group 7.

## 10. Review fixes (design.md, Review fixes round 4)

- [x] 10.1 Name a served hostname the record doesn't name whose read or void failed among what's left, with its reason and error, whenever the zone may hold an own leaf its failure keeps (decision 3). Verify with `TestClearNamesAnUnrecordedHostnameThatKeepsALeaf`, `TestClearUnrecordedReadFailureWithNoOwnLeaf` and `TestClearAfterAFailedRead`.
- [x] 10.2 Add the 5-minute give-up limit to docs/operations.md's `--timeout` formula and worked example, say what a Job Helm stopped waiting for does and how a rerun and the abort treat it, and make DESIGN.md's Uninstall section agree. Verify the example's arithmetic and that the docs match `cleanup.DefaultLimit` and the chart's hook delete policy.
- [x] 10.3 Re-run the verification in group 7.

## 11. Review fixes (design.md, Review fixes round 5)

- [x] 11.1 In the leader's clearing of a listed zone, check the context first, then mark a zone whose clearing left nothing cleared, logging any failed call at Warn, and keep the handling of a clearing that left something (decision 4). Verify with `TestListedZoneWithNothingLeftIsCleared` and `TestListedZoneCutShortIsntCleared`.
- [x] 11.2 Re-run the verification in group 7.

## 12. Review fixes (design.md, Review fixes round 6)

- [x] 12.1 Bring a listed zone back after the activation poll only when its clearing met a refused delete and also made progress, at the resync otherwise, and log each thing left there at Warn once per distinct leftover per leadership (decision 4). Verify with `TestListedZoneStuckDeleteComesBackAtTheResync` and `TestListedZoneComesBackAfterARefusedDelete`.
- [x] 12.2 Re-run the verification in group 7.

## Workflow follow-up

- Review the proposal with openspec-review-proposal before committing it.
- With every task ticked, archive the change on the same branch before opening the pull request, recording what actually happened in design.md.
- What the first sibling, the live check, the first real uninstall and clearing a zone must show is in design.md's Migration Plan.
