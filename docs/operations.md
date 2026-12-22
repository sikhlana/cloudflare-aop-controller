# Operations

Running the controller against real zones: rotating its CA, budgeting certificate slots and API calls, dealing with expired sibling certificates, the live check before the first real zone, and uninstalling. [DESIGN.md](../DESIGN.md) explains why each works the way it does; [observability.md](observability.md) lists the metrics and Events named here.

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

## Live check before the first real zone

Before the controller manages a real zone, run these against a test zone with a token scoped to it, and record the answers in DESIGN.md's open questions 1, 7, 10 and 11:

1. Upload an RSA-2048 and an ECDSA test leaf; note whether Cloudflare accepts each (question 1).
2. Write two hostnames in one request; check that the write touched only those two (question 7).
3. Time how long a new link takes to go from pending deployment to active (question 10).
4. Read a hostname that was never linked; note the status code and body. The controller treats a 404 as unlinked.
5. Void a hostname with `enabled: null`, then read it; note whether it reads as no association or as a link with a null `enabled`.
6. Try to delete a certificate a hostname links to; it should be refused (question 11). Then void that link and delete the certificate again; note whether the voided association still blocks the delete.
7. Clean up: void every test link and delete every test certificate.

## Uninstall today

This release has no `cleanup` command; it comes in a later change. Uninstalling the chart stops the controller and leaves Cloudflare as it was: links stay and leaves keep working until they expire. To clear them by hand:

1. Turn off client-certificate verification on this cluster's origins first: a voided hostname falls back to zone-level or global AOP, which they'd refuse.
2. Read the record ConfigMap (`record.name`, in the controller's namespace) before deleting it: it lists, per zone, every hostname this cluster linked. The chart didn't create it, so uninstalling leaves it in place.
3. For each recorded hostname still linked to a certificate naming this cluster, void the link (`enabled: null`). Siblings still serving a shared hostname claim it on their next re-check.
4. Delete every hostname certificate whose subject names this cluster (`O=cloudflare-aop-controller, CN=<cluster name>`).
