# cloudflare-aop-controller: design

A Kubernetes controller that keeps Cloudflare per-hostname Authenticated Origin Pulls (AOP) in step with the hostnames Gateway API routes serve. It watches opted-in Gateways and their routes, mints client certificates from a CA the operator provides, uploads them to the right Cloudflare zones and links each served hostname to one of them. Everything is declarative: no hostname lists, certificate uploads or renewals by hand.

## The problem

Cloudflare offers three levels of AOP. Cloudflare presents a client certificate on every connection to the origin, and the origin admits only connections whose certificate it trusts.

| Level | Certificate | Covers | What it proves |
|-------|-------------|--------|----------------|
| Global | Cloudflare's own, shared by every Cloudflare account | the whole zone | the request came through Cloudflare, from any customer's zone |
| Zone-level | one you upload | the whole zone | the request came through your zone |
| Per-hostname | one you upload, linked to listed hostnames | each linked hostname | the request came through your zone, for that hostname |

The most specific level wins: per-hostname over zone-level over global.

Global AOP is too weak on its own: anyone with a Cloudflare account can point their own zone at your origin's address and pass the check. Zone-level fixes that, but Cloudflare expects one active zone-level certificate per zone, so several clusters sharing a zone can't each manage their own. Per-hostname has neither problem, but:

- It needs exact hostnames: a wildcard hostname can't be linked.
- One certificate can be linked to at most 100 hostnames.
- The linked set has to follow the hostnames the origin actually serves, which change every time a route is added or removed.

That last part is a reconcile loop, so it belongs in a controller.

## Goals

- Every exact hostname an opted-in Gateway serves is linked, in its Cloudflare zone, to a client certificate signed by the cluster's CA.
- Client certificates are minted, uploaded, rotated and cleaned up by the controller.
- Several clusters can serve the same hostname without fighting over its link.
- A Cloudflare outage or API error never removes a working link.

## Non-goals

- Configuring the origin to verify client certificates. That belongs to the Gateway implementation (for example Envoy Gateway's ClientTrafficPolicy); this repo documents examples.
- Issuing or rotating the CA. The operator's PKI owns it.
- DNS records. External DNS or similar owns them.
- Zone-level and global AOP.
- Cloudflare for SaaS custom hostnames.

## How it works

```
  Gateway (opted in) <---- HTTPRoute / GRPCRoute (accepted by the Gateway)
        |
        v
  desired state: zone -> exact hostnames
        |
        |    CA Secret (tls.crt, tls.key)
        |        |
        v        v
  leaves: one per (zone, shard of <= 100 hostnames), signed by the CA
        |
        v
  Cloudflare API, per zone:
    upload hostname certificates ---> link hostname -> certificate ---> delete stale certificates
```

### Inputs

- **Gateways:** a Gateway opts in with the annotation `cloudflare-aop.saifmahmud.name/enabled: "true"`.
- **Hostnames:** for each HTTPRoute and GRPCRoute that the Gateway has accepted (the route's status shows Accepted for that parent), the controller works out which of the Gateway's listeners take the route (hostname, allowed routes, section name and port) and takes the route's hostnames that match them. Route status only says at least one listener of the parent accepted it, so the controller can't read this from status; External DNS does the same.
  - A route without hostnames inherits the listener's hostname.
  - A wildcard listener with no route hostnames produces no exact hostname.
  - A wildcard hostname can't be linked. The controller reports it and skips it.
  - Routes the Gateway hasn't accepted are ignored, so the linked set follows what the origin actually serves.
  - Only the Gateway's own listeners count. Routes attached through a ListenerSet (Gateway API's Standard channel since v1.5) aren't followed yet, so their hostnames aren't linked.
- **Zones:** each hostname goes to the zone with the longest matching suffix among the zones the API token can list, resolved against the last complete listing, which the leader refreshes every resync; before the first, nothing resolves and nothing is reported as zoneless. An optional allowlist narrows which zones are managed: a hostname whose owning zone is outside it is skipped and reported, never assigned to a shorter suffix the allowlist holds. A hostname with no zone is reported and skipped. A zone removed from the allowlist is left as it is unless it's listed for clearing: the controller stops reading and writing there, its links and leaves keep working until the leaves expire, and it reports the zone once.
  - **Zones listed for clearing:** a zone the operator lists for clearing is never managed, with or without an allowlist, and its hostnames are skipped and reported like those outside the allowlist. The leader clears it: it voids every link there that points at an own leaf, at once rather than after the undesired wait, deletes every own leaf there and then forgets those hostnames from the record. It checks the zone again at each resync until nothing of this cluster's is left, logs that the zone was cleared, and makes no further call there while it leads. A zone both on the allowlist and listed for clearing fails startup. The same routine clears every zone at uninstall (see [Uninstall](#uninstall)).
- **CA:** a `kubernetes.io/tls` Secret holding the cluster's CA certificate and key. The controller watches it; when it changes, every leaf the previous CA signed is replaced (see [CA changes](#ca-changes)).
- **Trusted siblings:** a bundle of the CA certificates of every cluster that may serve the same hostnames, this cluster's current and previous CAs included, read from a ConfigMap key (default `ca.crt`) that the controller watches. It's normally the same bundle the origins trust.
- **Cluster name:** a name for this cluster, such as `eu-1`, unique among the clusters that share a zone and unchanged across CA changes. Every leaf carries it (see [Leaves](#leaves)).

### Leaves

- **Shards:** one leaf per zone per shard of up to 100 hostnames, Cloudflare's limit for one certificate.
  - A hostname keeps its shard while it stays desired.
  - New hostnames go to the first own leaf in the zone that isn't stale and has room, and a new leaf is uploaded only when every such leaf is full, so a CA change never puts a new hostname on a leaf about to be replaced.
  - Any own leaf nothing links to is deleted, which also trims a duplicate left by an upload that timed out after succeeding. A rotation's target is kept, even before anything links to it.
  - A zone holds at most 10 hostname certificates, across every cluster. When a new shard needs a slot and none is free, its hostnames stay unlinked and pending, and the controller reports it; nothing is deleted to make room. Siblings' shards, plus one rotation each, must fit in 10.
- **Shape:** signed directly by the CA, marked as an end-entity certificate (not a CA), for client authentication, with an RSA-2048 key and the subject `O=cloudflare-aop-controller, CN=<cluster name>`. It's short-lived and renewed well before it expires.
- **No secrets in Kubernetes:** the leaf's private key only goes from memory to Cloudflare. Cloudflare is the source of truth for what's uploaded: after a restart, the controller lists each zone's hostname certificates, whose PEM the list returns, and picks out its own by ownership.
- **Ownership:** a leaf is this cluster's own when its subject names this cluster and it verifies against the trusted-siblings bundle.
  - The name, not the CA, decides ownership, so a CA change doesn't change which leaves are this cluster's. Recognising leaves by the current CA alone would lose every leaf the previous CA signed the moment the Secret changes: they still verify against the bundle, so they'd be adopted as a sibling's and expire while linked.
  - The signature check keeps a certificate that only claims the name, signed by a CA the origins don't trust, from ever being voided or deleted as this cluster's.
  - An owned leaf the current CA didn't sign is stale and is replaced (see [CA changes](#ca-changes)).
  - Changing the cluster name orphans the existing leaves: their hostnames are claimed at half the renewal point (see [Links](#links)), but nothing deletes the certificates.
- **Rotation:** move every hostname linked to the old leaf to a current own leaf with room, uploading one only when none has room, wait for the links to go active, then delete the old leaf. After a restart, a new leaf already uploaded is reused rather than uploaded again.

### CA changes

The operator's PKI rotates a cluster's CA in three stages: the new CA joins every bundle (trusted), the CA Secret switches to it (active), and the old CA leaves the bundles once no hostname is linked to a leaf it signed (retired).

- **Trusted before active:** the controller mints only with a CA its trusted-siblings bundle holds. If the Secret switches to one the bundle doesn't hold, it mints nothing with it, leaves existing leaves as they are and reports. It sees only its own bundle, so the PKI must also wait until every sibling's origins trust the new CA: a shared hostname's leaf is presented to every sibling's origin.
- **Replace stale leaves:** once the Secret changes, every owned leaf the new CA didn't sign goes through the rotation flow at once, not at its renewal point.
  - One rotation per zone at a time: each needs a free certificate slot, and Cloudflare allows 10 hostname certificates per zone. Zones proceed in parallel within the client-side rate limit.
  - Old leaves stay owned and linked until they're replaced, so nothing breaks while it runs.
- **How long until no hostname is linked to a leaf the previous CA signed:** it starts when the leader sees the Secret change, within seconds through its watch, or when a replica starts if none was running. Each old leaf with h linked hostnames takes one upload, h repoints, the wait for its links to go active, h status reads and one delete. Leaves in a zone go one after another; zones overlap but share the rate limit. With single-hostname writes (open question 7), n hostnames on old leaves take about 2n ÷ rate seconds of calls, plus one activation wait per old leaf in the busiest zone. One zone with 250 hostnames on 3 old leaves, at 1 request per second and a 5-minute activation (open question 10), takes about 8 minutes of calls and 15 of waiting: roughly 25 minutes.
- **What the PKI waits on before retiring the old CA:** a condition, not a timer. No hostname certificate the old CA issued is listed in any zone the controller manages, counting those pending deletion but not those listed as deleted, a status Cloudflare never moves on from. Cloudflare's list returns each certificate's PEM, so the check verifies each against the old CA; the controller's metric of leaves the current CA didn't sign shows the same. Use the estimate only as the alert deadline. The condition means no hostname is linked to such a leaf, because the rotation deletes a leaf only after repointing its links and Cloudflare requires a certificate's links to be voided before it's deleted (open question 11).
- **It can stall:** only if the record of linked hostnames is lost (see [Links](#links)). A hostname the controller no longer serves, still linked to an old leaf, then can't be found, so that leaf and the old CA stay. Retiring the CA early makes origins refuse every hostname still linked to its leaves until the controller claims them.

### Links

- **Desired hostnames:** each one is linked to its shard's leaf and enabled, one hostname per write until open question 7 is settled.
- **Several clusters, one hostname:** Cloudflare links a hostname to one certificate only. Before writing, the controller reads the current link, which includes the linked certificate:
  - **Own:** it points at one of this cluster's leaves, so the leaf's lifecycle applies: kept while fresh and active or still deploying, moved by a rotation once stale. An own link that failed to deploy or is being removed is written again, to the shard's current leaf or, mid-rotation, to the rotation's target.
  - **Adopt:** it points at a sibling leaf that verifies against the trusted-siblings bundle and stays valid for more than half this controller's renewal point, and the link is active or still deploying (initializing or pending deployment), so leave it. Every sibling's origin trusts every sibling's CA, so whichever cluster linked it first serves all of them.
  - **Claim:** the hostname is unlinked or disabled, or it points at a certificate outside the bundle, or at a sibling leaf that's expired or has less than half this controller's renewal point left, or its link to a sibling leaf failed to deploy or is being removed (deployment timed out, pending deletion, deleted, deletion timed out), so link it to this cluster's leaf.
  - Adopting is what stops clusters from overwriting each other in a loop. Claiming a stale leaf doesn't start one: every sibling adopts the fresh leaf that replaces it.
  - Freshness keeps an orphaned leaf from expiring while linked: a sibling that stopped running, or whose rotation is stuck, loses its shared hostnames to the first sibling still serving them, days before its leaves expire. Half the renewal point leaves the owner the first half of its renewal window, so siblings don't race a healthy owner's rotation. Keep the renewal point the same on every sibling, or the most eager one ends up holding every shared hostname.
- **Record:** Cloudflare can't list a zone's links, so the leader keeps a ConfigMap in its own namespace naming, per zone, every hostname it has linked or is about to link. A hostname is recorded before it's linked and forgotten after it's voided, so the record never misses a link. Cloudflare stays the truth for where each link points; the controller reads it before acting. Whenever a replica becomes leader, after a restart or a failover, it loads the record and resyncs in full: recorded hostnames that are no longer desired are read and, if owned and still undesired after one adopted re-check interval, voided. Losing the record loses only that list.
- **Removal:** when a hostname has stayed undesired for one adopted re-check interval and its link points at this cluster's leaf, the controller voids the link (sets enabled to null; false would also block zone-level AOP for the hostname) and forgets it. The wait keeps a route that's deleted and recreated, as GitOps tools and Helm do, from losing its link for the activation time.
  - A sibling still serving the hostname sees it unlinked when it next re-reads it, and claims it.
  - Siblings re-read the links they adopted every adopted re-check interval (default 1 minute), more often than the full resync, because those are the links another cluster may void. The client-side rate limit paces the re-reads; when it can't fit them in, the cycle stretches and a metric shows it.
  - The gap is the wait, that interval, plus the time a new link takes to go active (open question 10).
  - Handing the hostname to a sibling's leaf instead would close the gap, but a sibling that doesn't serve the hostname never recorded it and never re-reads it, so the link would pin its leaf for good.
- **Errors:** a failed read or write leaves existing links as they are. Nothing is voided or deleted on an error.

### Status and observability

- **Events** on the route for hostnames that can't be linked (wildcard, no zone, zone outside the allowlist or listed for clearing), and once all its hostnames are linked and active; on the opted-in Gateways for CA problems, a missing or unreadable trust bundle, Cloudflare errors, a full zone and expired sibling certificates.
- **Metrics** per zone: hostnames desired, linked and pending; own leaves, the earliest expiry among them and how many the current CA didn't sign; expired sibling certificates; API calls and errors; reconcile duration; the adopted re-check cycle length.
- **Logs** for decisions someone would act on: a claim, a void, a rotation, a refused write. Not for every reconcile.

### Failure modes

| Failure | Behaviour |
|---------|-----------|
| Cloudflare API error or timeout | retry with backoff; existing links and leaves untouched |
| Rate limited (429) | back off for the time the response asks, within the call's deadline; client-side rate limit beforehand |
| CA Secret missing or invalid | mint nothing; existing uploads keep working until they expire; report |
| Token lacks a permission | report the zone; no partial clean-up |
| Hostname without a zone, or wildcard | skip and report |
| Zone listing fails, or fails part-way through its pages | keep resolving against the last complete list and retry at the next resync; before the first complete list, resolve nothing and report no hostname as zoneless |
| Two replicas running | leader election; only the leader writes |
| CA Secret changes | replace every owned leaf the new CA didn't sign at once, one rotation per zone; old leaves stay linked until replaced |
| Restart during a CA change | old leaves are still owned (name and bundle), so the rotation resumes, reusing a new leaf already uploaded |
| Trust bundle missing, unreadable or holding no certificate | no Cloudflare writes at all, so nothing is rotated or deleted; metrics keep their last values; report once until it changes; work starts once it's readable |
| CA Secret switches to a CA the trusted-siblings bundle doesn't hold | mint nothing with it; existing leaves keep working until they expire; report |
| CA expires within the renewal point | keep linking new hostnames on leaves capped at the CA's expiry; rotate for time only when a new leaf would outlive the old; report the expiring CA |
| A leaf naming this cluster verifies against no CA in the bundle (its CA retired too early) | not owned, so never voided or deleted; claim its desired hostnames at once, since origins refuse it; report it |
| Linked sibling leaf expired or within half the renewal point (sibling stopped, or its rotation is stuck) | claim the hostname; never adopt it |
| No free certificate slot for a new shard | its hostnames stay unlinked and pending; report; nothing is deleted to make room |
| No free certificate slot for a rotation | the rotation waits and is reported; nothing is deleted to make room; the old leaf keeps working until it expires |
| Record write fails | link nothing new; existing links untouched; retry |
| An expired sibling leaf stays uploaded (its cluster stopped for good) | report it per zone; never delete it, since it isn't owned; it pins a certificate slot until someone deletes it |
| Cleanup can't finish (a call keeps failing, or a leaf stays linked to a hostname nothing names) | keep passing every 30 seconds; once a pass ends 5 minutes after the last progress, exit non-zero naming each thing left and why; Helm deletes nothing and a rerun resumes |
| Cloudflare refuses a delete right after the voids | the leaf is left for the next pass, 30 seconds later, or the leader's next clearing after the activation poll; the live check measures how long a void blocks a delete |
| A recorded zone the token no longer lists | cleanup keeps its hostnames recorded and fails every uninstall naming it; the operator checks the zone by hand, uninstalls with `--no-hooks` and deletes the record |
| The lease is held by a running controller when cleanup starts (run by hand, or the Deployment not named) | cleanup logs once that it's waiting for the lease and writes nothing until it holds it; a signal ends it |
| A failed uninstall leaves the controller stopped | its leaves keep working until they expire, unrenewed; rerun `helm uninstall`, or delete the cleanup Job and `helm rollback` to restore the replicas |

### Configuration

Operator settings, from flags, a config file or the environment:

- **Cloudflare API token:** inline, or from a file that may rotate. Scopes needed on the zones it manages: read the zone, and edit SSL and certificates.
- **References:** the CA Secret, and the ConfigMap and key holding the trusted-siblings bundle.
- **Cluster name:** required; see [Inputs](#inputs).
- **Cloudflare rate:** requests per second across this cluster's calls, default 1. Cloudflare allows 1,200 requests per 5 minutes per user, shared by every sibling whose token belongs to the same user, so siblings' rates must add up to under 4 per second.
- **Optional:** the zone allowlist, and which Gateways to consider (the annotation, optionally narrowed to GatewayClasses).
- **Zones listed for clearing:** optional; the leader clears each of this cluster's links and leaves (see [Inputs](#inputs)). None may also be on the allowlist.
- **Timing:** resync interval (default 10 minutes), adopted re-check interval (default 1 minute), leaf lifetime (default 30 days) and renewal point (default 10 days before expiry, so existing leaves keep working for 10 days if minting stops). Half the renewal point is the freshness bar for adopting a sibling's link.

### Uninstall

- **A `cleanup` command** clears this cluster's links and leaves from every zone it may have touched, then exits: every zone the allowlist manages (every zone the token lists without one), every zone the record names and every zone listed for clearing. In each it reads the recorded hostnames and any hostname opted-in routes serve there that the record lacks, voids each link that points at an own leaf, then deletes every own leaf nothing still points at. Only once the zone holds no own leaf does it forget the hostnames read, so a zone with a leaf left stays in the record and a rerun finds it again. The leader clears zones listed for clearing with the same routine (see [Inputs](#inputs)). It needs a readable trust bundle, which decides ownership, but no usable CA, since it mints nothing.
- **A pre-delete hook, fenced by the lease:** the chart runs `cleanup` as a Helm pre-delete hook Job, before anything is deleted. It first checks the bundle, then scales the controller's Deployment to 0 and takes the lease the controller's replicas lead with, holding it until it exits, so a replica that comes back (a GitOps self-heal, say) can't lead and undo it. Nothing is written before it holds the lease. With leader election off it waits the pod's termination grace period instead.
- **On by default, skippable:** `cleanup.onUninstall` defaults to true, so a decommissioned cluster's leaves don't hold certificate slots for good. `helm uninstall --no-hooks` skips it once, for moving or renaming a release: the new install finds its own leaves by cluster name.
- **Passes and giving up:** a pass clears every covered zone, carrying on past a zone's failure. While anything is left, another pass starts 30 seconds after one ends; a zone stays covered until a pass clears it, and a later pass doesn't read again a hostname an earlier one voided or found pointing at no own leaf. The leader's later clearings of a listed zone skip those too, and wait behind change-driven calls. When a pass ends 5 minutes or more after the last void, forget or delete, `cleanup` exits non-zero, logging each zone, hostname and leaf left and why. A failed hook makes Helm delete nothing, and a rerun resumes from what the record still names, replacing the Job. A signal ends it with 128 plus the signal's number.
- **Helm's timeout:** `--timeout` bounds the hook Job, so it should cover the clearing, a minute to stop the controller and take its lease, and the 5-minute give-up limit, or Helm stops waiting before a stuck run names what's left. The Job then runs on until it finishes or gives up, and only its own logs name what's left; docs/operations.md gives the formula.
- Turn off client-certificate verification on this cluster's origins first: a voided hostname falls back to zone-level or global AOP, which they refuse. Siblings still serving a shared hostname claim it on their next re-check.
- Not a post-delete hook: the release's ServiceAccount, Roles and config are gone by then, and a failed post-delete hook doesn't stop Helm purging the release. Not a plain pre-delete hook without the fence: the controller keeps leading and undoes it. Not a Gateway finalizer: once the controller is gone, every opted-in Gateway would stay stuck deleting.

## Example

Two clusters, `eu-1` and `us-1`, behind Cloudflare in the zone `example.com`:

```
                      Cloudflare zone example.com
   eu-1.example.com  --> linked to eu-1's leaf
   us-1.example.com  --> linked to us-1's leaf
   api.example.com   --> linked to whichever cluster claimed it first

   origin eu-1 trusts { CA eu-1, CA us-1 }      origin us-1 trusts { CA eu-1, CA us-1 }
```

- **Each cluster:** runs the controller with its own CA Secret, its cluster name and a trusted-siblings bundle of both CAs.
- **Both origins:** trust the same bundle. With Envoy Gateway, for example, that's a ClientTrafficPolicy whose client validation references the bundle.
- **`api.example.com`:** served by both clusters. Whichever cluster linked it first holds the link, the other adopts it, and both origins accept the connection.

## Technology

- **Language and module:** Go. Module path `go.saifmahmud.name/cloudflare-aop-controller`, MIT licence.
- **Base:** the shared modules in `go.saifmahmud.name/pkg`:
  - Cobra commands through `cli`;
  - the fx app through `kernel` and `kernelrun`;
  - operator config through `config/configloader` and `config/configvalidator`;
  - `log` and `telemetry`, and probes through `http/httphealth`.
- **Kubernetes side:** `sigs.k8s.io/controller-runtime` for watches, caches and leader election, with the `sigs.k8s.io/gateway-api` types.
- **Metrics:** a `http/httpserver` server on port 8090 serves controller-runtime's Prometheus registry with `prometheus/client_golang`'s `promhttp`; the controller's own instruments use the OpenTelemetry API, exported onto that registry by OpenTelemetry's Prometheus exporter. controller-runtime's own metrics and probe servers are off.
- **Cloudflare side:** Cloudflare's official Go SDK, for hostname certificates and hostname links.
- **Certificates:** the standard library's `crypto/x509` mints leaves and checks signatures.
- **Release:** goreleaser builds a signed multi-arch image for GHCR and publishes the Helm chart to GHCR as an OCI artifact.

## Open questions

Questions 1, 7, 10 and 11 need a live check against a test zone. It runs before the controller manages a real zone: upload RSA and ECDSA test leaves, write two hostnames in one request, void one with null, try to delete a linked certificate, time activation, read a hostname that was never linked and one that was voided, try to delete a certificate whose only link was voided, then clean up. [docs/operations.md](docs/operations.md) lists the steps.

1. Key type. Answered: RSA-2048 for now, the only key type Cloudflare's AOP docs show besides ML-DSA. Whether Cloudflare accepts ECDSA still needs a live check.
2. Removal gap. Answered: see [Links](#links), Removal.
3. New-hostname gap. Answered: report only. External DNS's only per-route hold, setting `external-dns.kubernetes.io/controller` to another value, drops the whole route from its sources, which under `--policy=sync` deletes the records of a route that's only gaining a hostname. `--annotation-filter` applies to a whole External DNS deployment, so every route it serves would need the annotation. A DNS gate can come later.
4. Manager inside pkg's kernel. Answered: Manager.Start runs as a kernelrun runner. It blocks until its context ends and returns an error when the lease is lost, which ends the run and restarts the pod. controller-runtime's own metrics and probe servers are off; probes come from httphealth with a cache-sync check. The metrics plan is in the bootstrap-controller change.
5. Status surface. Answered: Events and metrics. Routes belong to other teams, so the controller writes no annotations on them. A status CRD can come later if Events, which Kubernetes keeps for about an hour, prove too short-lived.
6. Uninstall. Answered: see [Uninstall](#uninstall).
7. Does a write of the hostname links touch only the hostnames it lists? It needs checking against the API before the controller relies on it.
8. Leaf or chain. Answered: the leaf alone. Cloudflare requires a leaf certificate, and origins trust the CA that signed it.
9. Vanity import. Answered: not yet. `go.saifmahmud.name` answers only for `/pkg`; this path needs its own go-import entry pointing at this repository before `go install` works.
10. How long does a link take to go active? Cloudflare doesn't document it, and the CA-change estimate depends on it; measure it against a test zone.
11. Does Cloudflare refuse to delete a linked certificate? Its docs say a certificate's links must be voided before it's deleted, and the CA-change condition relies on that.
12. Orphaned certificates. Answered: reported, never deleted; see [Failure modes](#failure-modes).
