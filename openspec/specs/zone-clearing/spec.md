# zone-clearing Specification

## Purpose

Removes this cluster's links and leaves from Cloudflare zones: from every zone it may have touched when it's uninstalled, through the `cleanup` command, and from zones the operator lists for clearing, through the leader while it runs. Carried today by cloudflare-aop-controller.

## Requirements

### Requirement: Clearing voids own links
Clearing a zone SHALL read every hostname the record names in it and every hostname an opted-in Gateway serves through an accepted route whose owning zone it is. It SHALL void, with enabled null and never false, each link that points at one of this cluster's own leaves and isn't voided already. It SHALL make no link write for any other hostname.

#### Scenario: Own link
- **WHEN** `old.example.org` is recorded and linked, enabled, to an own leaf in a zone being cleared
- **THEN** its link is written with enabled null

#### Scenario: Sibling's link
- **WHEN** `api.example.org` is recorded and linked to `us-1`'s leaf in a zone being cleared
- **THEN** the controller running as `eu-1` makes no link write for it

#### Scenario: Hostname the record lost
- **WHEN** an opted-in route serves `shop.example.org`, its link points at an own leaf, and the record doesn't name it
- **THEN** its link is written with enabled null

### Requirement: Cleared hostnames are forgotten once no own leaf is left
Clearing SHALL forget a recorded hostname whose link was voided, or which was read pointing at no own leaf, only once the zone holds no own leaf other than one Cloudflare lists as pending deletion or deleted. Until then it SHALL keep the hostname recorded, so the zone stays covered across runs. It SHALL keep every hostname whose read or void failed.

#### Scenario: Voided hostname
- **WHEN** clearing voids `old.example.org` and deletes the own leaf it pointed at
- **THEN** the record no longer names it

#### Scenario: Leaf left after the void
- **WHEN** clearing voids `old.example.org` but can't delete the own leaf it pointed at
- **THEN** the record still names `old.example.org`, and a rerun covers the zone and deletes the leaf

#### Scenario: Void fails
- **WHEN** the void of `old.example.org` fails
- **THEN** the record still names it

### Requirement: Own leaves are deleted once nothing points at them
After its voids, clearing SHALL delete every own leaf in the zone except one Cloudflare lists as pending deletion or deleted, and except one a hostname read in the clearing still points at. It SHALL never delete a certificate it doesn't own.

#### Scenario: Every link voided
- **WHEN** a zone being cleared holds two own leaves and every hostname linked to them was voided
- **THEN** both leaves are deleted

#### Scenario: Leaf nothing links to
- **WHEN** a zone being cleared holds an own leaf and no hostname read points at it
- **THEN** the leaf is deleted

#### Scenario: Void failed
- **WHEN** the void of the only hostname linked to an own leaf failed
- **THEN** that leaf isn't deleted

#### Scenario: Certificates not owned
- **WHEN** a zone being cleared holds an expired leaf of `us-1`'s and a certificate naming this cluster that verifies against no CA in the bundle
- **THEN** neither is deleted

### Requirement: Clearing needs the trust bundle, not the CA
Without a readable trust bundle holding a certificate, clearing SHALL make no Cloudflare write and SHALL leave the record as it is, and the `cleanup` command SHALL find this before it stops the controller. Clearing SHALL NOT need a usable CA, since it mints nothing.

#### Scenario: Bundle missing
- **WHEN** `cleanup` runs and the bundle ConfigMap doesn't exist
- **THEN** it makes no Cloudflare write, leaves the record as it is and the controller's Deployment at its replicas, and exits non-zero naming the bundle

#### Scenario: CA Secret missing
- **WHEN** `cleanup` runs, the CA Secret doesn't exist, and the bundle is readable
- **THEN** it voids the own links, deletes the own leaves and exits zero

### Requirement: The cleanup command covers every zone this cluster may have touched
The `cleanup` command SHALL clear every zone the allowlist manages (every zone the token lists when there is no allowlist), every zone the record names and every zone listed for clearing. It SHALL make no call in any other zone beyond listing the zones, and SHALL skip, without counting it as left, a zone listed for clearing that the token doesn't list and the record doesn't name.

#### Scenario: Leaf without record entries
- **WHEN** `example.com` is on the allowlist and holds an own leaf, and the record names nothing in it
- **THEN** `cleanup` deletes the leaf

#### Scenario: Recorded zone off the allowlist
- **WHEN** the record names hostnames in `example.org` and the allowlist no longer holds it
- **THEN** `cleanup` clears `example.org`

#### Scenario: Zone never managed
- **WHEN** the token lists `example.net`, the allowlist holds only `example.com`, and neither the record nor the zones listed for clearing name `example.net`
- **THEN** `cleanup` makes no call in `example.net`

#### Scenario: Recorded zone the token no longer lists
- **WHEN** the record names hostnames in `example.org` and the token doesn't list `example.org`
- **THEN** `cleanup` keeps those hostnames in the record and exits non-zero naming the zone

#### Scenario: Listed zone the token doesn't list
- **WHEN** `example.org` is listed for clearing, the token doesn't list it and the record names nothing in it
- **THEN** `cleanup` logs that it skipped `example.org` and doesn't count it as left

### Requirement: The cleanup command writes only while holding the lease
The `cleanup` command SHALL make no Cloudflare or record write until it holds the lease the controller's replicas lead with, and SHALL hold it until it exits. When it loses the lease, it SHALL make no further write and exit non-zero.

#### Scenario: Controller still leading
- **WHEN** a replica holds the lease and `cleanup` starts without the controller's Deployment named
- **THEN** `cleanup` makes no write while that replica holds the lease, and starts once the replica releases it

#### Scenario: Lease lost
- **WHEN** `cleanup` loses the lease part-way through a pass
- **THEN** it makes no further write and exits non-zero

### Requirement: The cleanup command stops the controller first
When given the controller's Deployment, the `cleanup` command SHALL scale it to 0 replicas before waiting for the lease. With leader election off, it SHALL then wait the configured stop wait before taking the lease. A Deployment that doesn't exist SHALL NOT stop it.

#### Scenario: Deployment named
- **WHEN** `cleanup` runs with `cleanup.deployment` naming a Deployment with 2 replicas
- **THEN** the Deployment has 0 replicas before `cleanup` makes any Cloudflare write

#### Scenario: Deployment gone
- **WHEN** the named Deployment doesn't exist
- **THEN** `cleanup` goes on to take the lease and clear the zones

#### Scenario: Leader election off
- **WHEN** leader election is off and `cleanup.stop_wait` is 30s
- **THEN** `cleanup` makes no Cloudflare write until 30 seconds after scaling the Deployment to 0

### Requirement: The cleanup command finishes or names what's left
Left means a recorded hostname in a covered zone, or an own leaf there that Cloudflare doesn't list as pending deletion or deleted. The `cleanup` command SHALL start another pass 30 seconds after a pass ends with anything left, and SHALL exit zero after a pass that leaves nothing. When a pass ends 5 minutes or more after the last void, forget or delete, it SHALL exit non-zero, logging each zone, hostname and leaf left and why.

#### Scenario: Delete refused just after the voids
- **WHEN** Cloudflare refuses to delete an own leaf on the first pass, just after its links were voided, and accepts on a later one
- **THEN** `cleanup` deletes it on that later pass and exits zero

#### Scenario: Leaf already being deleted
- **WHEN** the only own leaf left in a covered zone is listed as pending deletion or deleted and the record names nothing there
- **THEN** `cleanup` makes no delete for it and exits zero

#### Scenario: Leaf linked to an unknown hostname
- **WHEN** an own leaf stays linked to a hostname that neither the record nor any opted-in route names
- **THEN** `cleanup` exits non-zero at the end of the first pass that ends 5 minutes or more after its last progress, naming the leaf

#### Scenario: Zone listing fails
- **WHEN** listing the zones fails during a pass
- **THEN** that pass makes no write, and the run goes on to the next pass or exits non-zero naming the failed listing

#### Scenario: One zone forbidden
- **WHEN** the token is refused in `example.org` and allowed in `example.com`
- **THEN** `example.com` is cleared and `cleanup` exits non-zero naming `example.org`

#### Scenario: Nothing to clear
- **WHEN** the record names nothing and no covered zone holds an own leaf
- **THEN** `cleanup` exits zero without any Cloudflare write

### Requirement: A rerun of the cleanup command resumes
A rerun of the `cleanup` command SHALL make no link write for a hostname an earlier run voided and forgot, and SHALL read only the hostnames the record still names plus the routes' hostnames the record lacks.

#### Scenario: Stopped part-way
- **WHEN** a first run cleared `example.com`, voiding and forgetting its 100 recorded hostnames, and was stopped before clearing `example.org`, where the record names 50
- **THEN** a rerun reads the 50 still recorded and makes no link write for the other 100

### Requirement: The cleanup command deletes the empty record
Once the record names no hostname, the `cleanup` command SHALL delete the record ConfigMap. While the record names any hostname, it SHALL keep it.

#### Scenario: Everything cleared
- **WHEN** `cleanup` clears every hostname the record names
- **THEN** the record ConfigMap no longer exists when it exits

#### Scenario: Something left
- **WHEN** `cleanup` exits with `old.example.org` still recorded
- **THEN** the record ConfigMap still names `old.example.org`

### Requirement: An interrupted cleanup command exits non-zero
When stopped by a signal, the `cleanup` command SHALL make no further write, release the lease and exit with 128 plus the signal's number.

#### Scenario: SIGTERM
- **WHEN** `cleanup` receives SIGTERM part-way through a pass
- **THEN** it releases the lease and exits with status 143

### Requirement: Zones listed for clearing aren't managed
A zone listed for clearing SHALL NOT be managed, even without an allowlist: no hostname SHALL be linked there and no leaf uploaded there. A zone both on the allowlist and listed for clearing SHALL fail startup, naming `cloudflare.clear_zones`.

#### Scenario: Listed without an allowlist
- **WHEN** there is no allowlist, `example.org` is listed for clearing, and an opted-in route serves `new.example.org`
- **THEN** no link write enables `new.example.org` and no leaf is uploaded to `example.org`

#### Scenario: Listed in both
- **WHEN** `example.org` is both on the allowlist and listed for clearing
- **THEN** startup fails naming `cloudflare.clear_zones`

### Requirement: The leader clears listed zones
The leader SHALL clear each zone listed for clearing that the token lists, voiding own links at once rather than after a hostname stays undesired. It SHALL clear the zone again at every resync until the record names no hostname there and the zone holds no own leaf other than one Cloudflare lists as pending deletion or deleted, and then make no further call there until it next becomes leader.

#### Scenario: Zone listed while running
- **WHEN** `example.org` holds own links and leaves and the controller restarts with `example.org` listed for clearing
- **THEN** the leader voids the own links, forgets their hostnames, deletes the own leaves and logs that `example.org` was cleared

#### Scenario: Cleared zone stays quiet
- **WHEN** the leader has cleared `example.org`
- **THEN** it makes no further Cloudflare call in `example.org` while it stays leader
