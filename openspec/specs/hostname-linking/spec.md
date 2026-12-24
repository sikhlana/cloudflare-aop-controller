# hostname-linking Specification

## Purpose

Keeps every desired hostname linked to an active leaf the trusted-siblings bundle trusts, alongside sibling clusters, by owning, adopting, claiming and voiding Cloudflare's per-hostname links, without ever removing a working link on an error. Carried today by cloudflare-aop-controller.

## Requirements

### Requirement: Every write follows a read
Before changing a hostname's link, the controller SHALL read the hostname's current link, including the linked certificate, and decide from that read alone.

#### Scenario: Link changed outside the cluster
- **WHEN** a sibling relinked `api.example.com` since the controller last read it
- **THEN** the controller acts on the sibling's link as it is now, not on what it read before

### Requirement: A link to an own fresh leaf is kept
When a desired hostname's link points at one of this cluster's own leaves that is not stale, is enabled, and is active or still deploying (initializing or pending deployment), the controller SHALL leave the link as it is.

#### Scenario: Already linked to own leaf
- **WHEN** `eu-1.example.com` is enabled and linked to an own leaf with 20 days left and a 10-day renewal point
- **THEN** no link write is made for it

### Requirement: An own link to a stale leaf waits for its rotation
When a desired hostname's link is enabled, active or still deploying, and points at an own leaf that is stale, the controller SHALL make no link write for it outside the zone's rotation, which repoints it.

#### Scenario: Own link to a stale leaf waits for the rotation
- **WHEN** a CA change leaves two own leaves in `example.com` stale, each linked to active hostnames
- **THEN** no link write is made for those hostnames except by the zone's one rotation in progress, which repoints the first leaf's hostnames before the second rotation starts

### Requirement: A failed own link is rewritten
When a desired hostname's link points at an own leaf but its status is deployment timed out, pending deletion, deleted or deletion timed out, the controller SHALL write the link again, to the shard's current leaf or, during a rotation, to the rotation's target.

#### Scenario: Own link that failed to deploy is rewritten
- **WHEN** a rotation repointed `api.example.com` to its target leaf and the link's status is deployment timed out
- **THEN** the controller writes the link to the target leaf again, and the rotation completes once that link is active

### Requirement: Fresh sibling links are adopted
When a desired hostname's link is enabled, is active or still deploying (initializing or pending deployment), and points at a certificate that is not this cluster's own, verifies against the trusted-siblings bundle and stays valid for more than half this controller's renewal point, the controller SHALL leave the link as it is.

#### Scenario: Sibling linked first
- **WHEN** `api.example.com` is desired by `eu-1` and already linked, enabled and active, to `us-1`'s leaf with 25 days left
- **THEN** the controller running as `eu-1` makes no link write for it

#### Scenario: Sibling leaf inside its owner's renewal window
- **WHEN** `api.example.com` is linked, enabled and active, to `us-1`'s leaf with 7 days left and this controller's renewal point is 10 days
- **THEN** the controller running as `eu-1` makes no link write for it, leaving `us-1` to renew its leaf

#### Scenario: Sibling link still deploying
- **WHEN** `api.example.com` is linked, enabled, to `us-1`'s fresh leaf and its status is pending deployment
- **THEN** the controller running as `eu-1` makes no link write for it and re-reads it at the adopted re-check interval

### Requirement: Unusable links are claimed
The controller SHALL link a desired hostname to its shard's own leaf, enabled, when the hostname is unlinked or disabled, when its link to a sibling leaf failed or is being removed (deployment timed out, pending deletion, deleted, deletion timed out), or when it points at a certificate outside the bundle or at a sibling leaf that is expired or has less than half this controller's renewal point left.

#### Scenario: Unlinked hostname
- **WHEN** `new.example.com` is desired and reading its link finds no association
- **THEN** it is treated as unlinked and linked to an own leaf with enabled true

#### Scenario: Sibling link that failed to deploy
- **WHEN** `api.example.com` is linked to `us-1`'s fresh leaf and its status is deployment timed out
- **THEN** it is relinked to an own leaf

#### Scenario: Link outside the bundle
- **WHEN** `api.example.com` is linked to a certificate that verifies against no CA in the bundle
- **THEN** it is relinked to an own leaf

#### Scenario: Sibling leaf near expiry
- **WHEN** `api.example.com` is linked to `us-1`'s leaf with 3 days left and this controller's renewal point is 10 days
- **THEN** it is relinked to an own leaf, and `us-1`'s leaf is not deleted

#### Scenario: Disabled hostname
- **WHEN** `api.example.com` is linked with enabled false
- **THEN** it is relinked to an own leaf with enabled true

### Requirement: One hostname per link write
Each link write SHALL name exactly one hostname.

#### Scenario: Several hostnames to link
- **WHEN** three hostnames in one zone must be linked
- **THEN** the controller makes three link writes, each naming one hostname

### Requirement: Undesired own links are voided with null
When a hostname has stayed undesired for one adopted re-check interval and its link points at an own leaf, the controller SHALL void the link by setting enabled to null, never false. When the link points at a certificate the controller doesn't own, it SHALL leave the link as it is. In a zone listed for clearing, own links are voided at once, without the wait, as zone-clearing says.

#### Scenario: Route removed
- **WHEN** `old.example.com` stops being desired, stays undesired for the adopted re-check interval, and is linked to an own leaf
- **THEN** its link is written with enabled null

#### Scenario: Route replaced
- **WHEN** the only route serving `api.example.com` is deleted and recreated 10 seconds later, with a 1-minute adopted re-check interval
- **THEN** no link write is made for `api.example.com`

#### Scenario: Sibling holds the link
- **WHEN** `api.example.com` stops being desired by `eu-1` and is linked to `us-1`'s leaf
- **THEN** the controller running as `eu-1` makes no link write for it

#### Scenario: Zone listed for clearing
- **WHEN** `old.example.org` is recorded and linked to an own leaf, and `example.org` is listed for clearing
- **THEN** its link is written with enabled null at the zone's first clearing, without waiting an adopted re-check interval

### Requirement: Linked hostnames are recorded before linking
The leader SHALL keep, in a ConfigMap in its own namespace, every hostname per zone that it has linked or is about to link. It SHALL record a hostname before its link write and forget it only after voiding or finding it no longer points at an own leaf. If the record can't be written, it SHALL link nothing new.

#### Scenario: Linking a new hostname
- **WHEN** the controller links `new.example.com`
- **THEN** the record names `new.example.com` under its zone before the link write is made

#### Scenario: Record write fails
- **WHEN** writing the record fails
- **THEN** no new hostname is linked, existing links stay as they are, and the write is retried

#### Scenario: Voided hostname
- **WHEN** the controller voids `old.example.com`
- **THEN** the record no longer names it after the void succeeds

### Requirement: Recorded hostnames are checked on becoming leader
Whenever a replica becomes leader, after a restart or a failover, the controller SHALL load the record, read every recorded hostname that is no longer desired, and void it if it points at an own leaf and stays undesired for one adopted re-check interval. Recorded hostnames in a zone listed for clearing are cleared instead, as zone-clearing says.

#### Scenario: Route removed while the controller was down
- **WHEN** `old.example.com` is in the record, its route was deleted while no replica ran, and its link points at an own leaf
- **THEN** after the controller starts, the link is voided and the hostname is forgotten

#### Scenario: Route removed during a failover
- **WHEN** the leader stops, `old.example.com`'s route is deleted, and a standby takes the lease
- **THEN** the new leader voids `old.example.com` from the record

### Requirement: Change-driven calls go before periodic re-reads
Cloudflare calls a change needs (reads before a claim or void, link writes, uploads, deletes) SHALL be served before the periodic adopted re-checks and resync reads when both wait on the rate limit.

#### Scenario: Claim while re-checks are queued
- **WHEN** 200 adopted re-check reads are waiting on the rate limit and a new hostname becomes desired
- **THEN** the new hostname's read and link write are made before the waiting re-check reads

### Requirement: Adopted links are re-checked often
The controller SHALL re-read every adopted link at the adopted re-check interval, paced by the Cloudflare rate limit, and claim the hostname when the read shows it unusable.

#### Scenario: Sibling voids a shared hostname
- **WHEN** `us-1` voids `api.example.com`, which `eu-1` adopted and still desires, and the adopted re-check interval is 1 minute
- **THEN** `eu-1` links it to its own leaf at its next re-check, within about a minute of the void

#### Scenario: Re-checks don't fit the rate limit
- **WHEN** the adopted links can't all be re-read within the interval at the configured rate
- **THEN** the cycle takes longer than the interval and a metric shows its actual length

### Requirement: A resync re-reads everything
At every resync interval, the controller SHALL re-read the link of every desired and recorded hostname and apply the rules above, so changes made outside the cluster are corrected.

#### Scenario: Link removed by hand
- **WHEN** someone voids `eu-1.example.com` in Cloudflare's dashboard and it isn't adopted
- **THEN** it is linked to an own leaf again within one resync interval

### Requirement: Errors never remove links
A failed read SHALL lead to no write for that hostname, and a failed write SHALL leave the existing link as it is; no link SHALL be voided because of an error.

#### Scenario: Read fails
- **WHEN** reading `api.example.com`'s link returns an error
- **THEN** no write is made for it in that reconcile and the read is retried

#### Scenario: Cloudflare unreachable
- **WHEN** every Cloudflare call fails for an hour
- **THEN** every link that existed before stays as it was

### Requirement: Routes report when their hostnames are ready
When every desired hostname of a route is linked and active, the controller SHALL record an Event on the route saying so.

#### Scenario: All hostnames active
- **WHEN** both hostnames of an HTTPRoute become linked and active
- **THEN** the route gets one Event saying its hostnames are linked and active
