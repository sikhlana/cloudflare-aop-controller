# Operations

Running the controller against real zones: rotating its CA, budgeting certificate slots and API calls, dealing with expired sibling certificates, clearing a zone, the live check before the first real zone, and uninstalling. [DESIGN.md](../DESIGN.md) explains why each works the way it does; [observability.md](observability.md) lists the metrics and Events named here.

## CA rotation

Your PKI rotates a cluster's CA in three stages. The controller follows the CA Secret and the trust bundle; it never touches the CA itself.

1. **Trusted:** add the new CA to every cluster's trust bundle and to every origin's trust. Wait until every sibling's origins trust it: a shared hostname's leaf is presented to every sibling's origin.
2. **Active:** switch this cluster's CA Secret to the new CA. Within seconds the leader starts replacing every own leaf the old CA signed, one rotation per zone at a time, zones in parallel. Each rotation moves the old leaf's hostnames to a current own leaf with room, uploading one only when none has room, waits for them to go active and deletes the old leaf. Old leaves stay linked until they're replaced. If the Secret switches to a CA the bundle doesn't hold, the controller mints nothing, leaves everything as it is, and records a `CAUnusable` Event on the opted-in Gateways.
3. **Retired:** remove the old CA from the bundles and origins only once `cloudflare_aop_leaves_previous_ca` reads 0 for every zone on this cluster's leader. It counts the old CA's leaves pending deletion, but not those Cloudflare lists as deleted, a status it never moves on from. That is the condition; any time estimate is only the deadline for an alert. Retiring early makes origins refuse every hostname still linked to a leaf the old CA signed.

How long stage 2 takes: n hostnames on old leaves cost about 2n ÷ rate seconds of calls (a read and a write each), plus one activation wait per old leaf in the busiest zone. One zone with 250 hostnames on 3 old leaves, at 1 request per second and a 5-minute activation, takes about 8 minutes of calls and 15 of waiting: roughly 25 minutes. Activation time is undocumented; the live check measures it.

A CA that expires within the renewal point still mints, capping each leaf at its own expiry, and is reported with a `CAExpiring` Event; leaves aren't rotated for time until the CA is replaced.

## Certificate quota

A Cloudflare zone holds at most 10 hostname certificates, counted across every cluster. Each cluster needs one leaf per 100 hostnames it links in the zone, plus one free slot while a rotation runs. So for clusters sharing a zone:

    sum over clusters of (ceil(own-linked hostnames ÷ 100) + 1) ≤ 10

Three clusters with 150 own-linked hostnames each need 2 leaves and a rotation slot apiece: 9. Expired sibling certificates count too, since nothing deletes them.

When a new leaf is needed and the zone is full, the hostnames that don't fit stay unlinked: `cloudflare_aop_hostnames_pending` counts them and each opted-in Gateway serving one gets a `ZoneFull` Event. A rotation without a free slot waits, its old leaf still linked, with a `ZoneFull` Event. Nothing is ever deleted to make room. The controller deletes its own leaves nothing links to, so a zone settles at what its hostnames need.

## API rate budget

Set `cloudflare.requests_per_second` (default 1) so the calls below fit. Cloudflare allows 1,200 requests per 5 minutes per user, shared by every sibling whose token belongs to the same user, so siblings' rates must add up to under 4 per second. The controller never exceeds its rate, and serves change-driven calls (reads before a write, writes, uploads, deletes) before periodic re-reads.

Steady state, per cluster:

- **Adopted re-checks:** one read per adopted hostname per adopted re-check interval. At the default 1 minute, each adopted hostname costs 1 read per minute, so 60 adopted hostnames fill the default rate on their own. When they don't fit, the cycle stretches: `cloudflare_aop_adopted_recheck_cycle_seconds` above the interval means the rate is too low, or the interval too short, for the hostnames this cluster adopts.
- **Resync:** every resync interval (default 10 minutes), per zone, one certificate list call per 50 certificates and one read per desired or recorded hostname; plus one zone list call per 50 zones. 600 hostnames at the default interval cost 1 read per second.

So the rate needs to be at least about A ÷ re-check interval + (H + Z) ÷ resync interval, for A adopted hostnames, H desired or recorded hostnames and Z zones, with headroom for changes.

Changes, on top:

- A newly desired hostname costs a read and a write, then a read every 30 seconds until its link is active.
- A void costs a read and a write. A rotation costs an upload, a read and a write per hostname, the status reads and a delete.
- On each leader's first resync (start or failover), every hostname is read before anything is written, and each hostname then written is read again just before its write.

## Expired sibling certificates

A certificate that verifies against the bundle, isn't this cluster's and has expired is usually left behind by a sibling that stopped for good. The controller never deletes it: it counts it in `cloudflare_aop_sibling_certificates_expired` and records a `SiblingCertificateExpired` Event naming the zone and the expiry on the opted-in Gateways. Each one pins a certificate slot. Once you know its cluster is gone, delete it by hand in the Cloudflare dashboard; any hostname still linked to it is claimed by a cluster serving it first, since an expired leaf is never adopted.

## Clearing a zone

Removing a zone from `cloudflare.zones` only stops the controller there: its links stay and its leaves keep their certificate slots until someone deletes them. To take this cluster out of a zone while it keeps running elsewhere, list the zone for clearing:

1. Turn off client-certificate verification for the hostnames this cluster still serves in that zone, on its origins first: a voided hostname falls back to zone-level or global AOP, which they'd refuse. Siblings still serving a shared hostname claim it on their next adopted re-check.
2. Move the zone from `cloudflare.zones` to `cloudflare.clearZones` (`cloudflare.clear_zones` in the config file) and `helm upgrade`. Without an allowlist, just add it to `cloudflare.clearZones`. A zone in both fails startup.
3. The leader voids, with `enabled: null`, every link there that points at one of this cluster's leaves, at once rather than after the adopted re-check interval; deletes every own leaf there; and, once none is left, forgets those hostnames from the record. Routes still serving hostnames in the zone get a `HostnameSkipped` Event saying the zone is listed for clearing, and nothing there is linked again.
4. Wait for the leader's `cleared zone` log line naming the zone. Until then it clears the zone again at each resync, or after 30 seconds when Cloudflare refused a delete just after the clearing voided, forgot or deleted something, and a failed call is retried under backoff with a Warn line naming it. Each thing left is logged once per leadership at Warn, `left in a zone listed for clearing`, with its reason and error: a leaf still linked to a hostname nothing names stays until you void that link in the dashboard. Meanwhile, what's left is the zone's key in the record ConfigMap (`record.name`), naming its hostnames until the zone's own leaves are gone, and the zone's certificates whose subject names this cluster (`O=cloudflare-aop-controller, CN=<cluster name>`) that Cloudflare doesn't list as being deleted. A listed zone the token doesn't list is logged once and gets no call.
5. Drop the zone from `cloudflare.clearZones` in a later upgrade, or keep it there: that costs one certificate list per zone each time a replica becomes leader.

## Live check before the first real zone

Before the controller manages a real zone, run these against a test zone with a token scoped to it, and record the answers in DESIGN.md's open questions 1, 7, 10 and 11:

1. Upload an RSA-2048 and an ECDSA test leaf; note whether Cloudflare accepts each (question 1).
2. Write two hostnames in one request; check that the write touched only those two (question 7).
3. Time how long a new link takes to go from pending deployment to active (question 10).
4. Read a hostname that was never linked; note the status code and body. The controller treats a 404 as unlinked.
5. Void a hostname with `enabled: null`, then read it; note whether it reads as no association or as a link with a null `enabled`.
6. Try to delete a certificate a hostname links to; it should be refused (question 11). Then void that link and delete the certificate again; note whether the voided association still blocks the delete and, if it does, retry every 30 seconds and time how long until the delete succeeds. The cleanup command gives up after 5 minutes without progress, so a longer block needs its limit raised.
7. Clean up: void every test link and delete every test certificate.

## Uninstall

`helm uninstall` runs the `cleanup` command as a pre-delete hook Job, `<fullname>-cleanup`, before it deletes anything. It voids every link to this cluster's leaves and deletes those leaves, in every zone this cluster may have touched, so they don't hold certificate slots after the cluster is gone.

1. **Turn off client-certificate verification on this cluster's origins first.** A voided hostname falls back to zone-level or global AOP, which they'd refuse. Siblings still serving a shared hostname claim it at their next adopted re-check.
2. **Moving or renaming a release:** uninstall with `helm uninstall --no-hooks` instead, which skips the hook once; the new release finds its own leaves by cluster name. Tools that can't pass `--no-hooks` set `cleanup.onUninstall=false` with a `helm upgrade` first, which removes the hook and its two Role rules.
3. **What the hook does:**
   - it reads the trust bundle, and fails at once, changing nothing, if it can't;
   - it scales the release's Deployment to 0 and takes the lease the controller's replicas lead with, holding it until it exits; with leader election off it waits the pod's termination grace period instead of the lease;
   - it clears every zone the allowlist manages (every zone the token lists without one), every zone the record names and every zone listed for clearing;
   - it passes over them again every 30 seconds while anything is left, and exits non-zero once a pass ends 5 minutes after its last void, forget or delete, naming each zone, hostname and leaf left and why;
   - once the record names no hostname, it deletes the record ConfigMap, which the chart didn't create.
4. **Set `--timeout` to fit** (default 5m, for the hook Job alone), so a run that gets stuck can still give up, naming what's left, before Helm stops waiting: the clearing's estimate, about (2n + z + l) ÷ rate seconds for n recorded hostnames, z zones and l own leaves at `cloudflare.requests_per_second`; plus a minute for stopping the controller and taking its lease; plus the 5-minute give-up limit. 150 hostnames in 2 zones on 3 leaves at 1 request per second take about 305 seconds; with the minute and the 5 minutes that's about 11 minutes, so run `helm uninstall <release> --timeout 12m`. Follow it with `kubectl logs job/<fullname>-cleanup -f`.

When the hook fails or times out, Helm deletes nothing and, from Helm 4 and Helm 3.18, prints the Job's logs. When Helm's `--timeout` runs out first, the Job keeps running until it finishes or gives up, and only its own logs, `kubectl logs job/<fullname>-cleanup`, then name what's left and why; Helm printed the logs as they were when it stopped waiting. With Helm 3 before 3.18, read them with `kubectl logs job/<fullname>-cleanup`: a failed Job is kept until the next attempt, or for a day. The controller stays at 0 replicas, so leaves aren't renewed, but they keep working until they expire. Helm stores the release as `uninstalling`, so `helm upgrade` fails until you either:

- **resume:** run `helm uninstall` again, with a longer `--timeout` if it ran out. It replaces the Job, a running one included, and starts from what the record still names.
- **abort:** delete the Job first, `kubectl delete job <fullname>-cleanup`, so it stops holding the lease and clearing, then `helm rollback <release> <revision>`, with the revision before the uninstall from `helm history <release>`. The rollback stores the release as deployed again and restores the Deployment's replicas. If Helm reports a field-manager conflict on the Deployment's replicas, rerun the rollback with `--force-conflicts`.

Other things that fail an uninstall:

- **NetworkPolicies or admission policies** that admit the controller's pods by `app.kubernetes.io/name` or `podLabels` must also admit `app.kubernetes.io/component: cleanup`, the Job pod's label, or the Job can't reach the API server or Cloudflare. The Job pod takes the Deployment's image, ServiceAccount, security contexts, resources, `nodeSelector`, `tolerations` and `priorityClassName`, but not its `affinity`, `podAnnotations` or `podLabels`.
- **A recorded zone the token no longer lists**, for example one deleted from the account, fails every uninstall, naming the zone. Check the zone by hand: void any link there to a certificate naming this cluster and delete those certificates, if the zone still exists. Then uninstall with `--no-hooks` and delete the record ConfigMap (`record.name`).

GitOps tools:

- **Argo CD** maps `helm.sh/hook: pre-delete` to its PreDelete hook. Its docs call that annotation compatibility rather than the same lifecycle, and it isn't tested here.
- **Flux's helm-controller** runs the hook on every uninstall unless `spec.uninstall.disableHooks` is set, including the uninstalls it uses to remediate a failed install and, with the `uninstall` remediation strategy, a failed upgrade. Keep the default `rollback` strategy for upgrades, or set `spec.uninstall.disableHooks`. It needs helm-controller v1.7.0 or later: earlier versions crash on the `helm.sh/hook-output-log-policy` annotation when the hook fails. Below v1.7.0, upgrade Flux or set `cleanup.onUninstall=false`.

To clear by hand instead, as after a `--no-hooks` uninstall:

1. Turn off client-certificate verification on this cluster's origins first.
2. Read the record ConfigMap (`record.name`, in the controller's namespace) before deleting it: it lists, per zone, every hostname this cluster linked.
3. For each recorded hostname still linked to a certificate naming this cluster, void the link (`enabled: null`).
4. Delete every hostname certificate whose subject names this cluster (`O=cloudflare-aop-controller, CN=<cluster name>`).
