# leaf-certificate-lifecycle Specification

## Purpose

Mints, shards, uploads, recognises, renews, replaces and deletes this cluster's leaf certificates in each managed Cloudflare zone, within the zone's certificate quota and through CA changes. Carried today by cloudflare-aop-controller.

## Requirements

### Requirement: Leaves have a fixed shape
Every leaf SHALL be an RSA-2048 end-entity certificate signed directly by the cluster CA, for client authentication only, with the subject `O=cloudflare-aop-controller, CN=<cluster name>` and a validity of the configured leaf lifetime, never past the CA's own expiry. It SHALL be uploaded as the leaf alone, without its CA.

#### Scenario: Uploaded leaf
- **WHEN** the controller uploads a leaf for cluster `eu-1` with a 30-day lifetime
- **THEN** the uploaded certificate has an RSA-2048 key, is not a CA, has only the client-authentication extended key usage, chains directly to the CA in the CA Secret, has the subject `O=cloudflare-aop-controller, CN=eu-1` and expires 30 days after it was issued

#### Scenario: CA expires before the lifetime
- **WHEN** the CA expires in 12 days and the leaf lifetime is 30 days
- **THEN** the leaf expires no later than the CA

### Requirement: Leaf keys never reach Kubernetes
A leaf's private key SHALL go only from the controller's memory to Cloudflare; no Kubernetes object SHALL hold it.

#### Scenario: After leaves are uploaded
- **WHEN** the controller has uploaded leaves for every managed zone
- **THEN** no Secret or ConfigMap in the cluster contains any leaf's private key

### Requirement: Minting needs a valid CA the bundle trusts
The controller SHALL mint only with a CA Secret whose certificate and key match, whose certificate hasn't expired and whose certificate is in the trusted-siblings bundle. Otherwise it SHALL mint nothing, leave existing leaves and links in managed zones as they are, and report the problem. Clearing a zone needs no CA, since it mints nothing, and goes ahead without one.

#### Scenario: CA Secret missing
- **WHEN** the CA Secret doesn't exist or lacks `tls.crt` or `tls.key`
- **THEN** no leaf is uploaded, existing leaves stay uploaded and linked, and the problem is reported

#### Scenario: Key doesn't match the certificate
- **WHEN** the CA Secret's key doesn't match its certificate
- **THEN** no leaf is uploaded and the problem is reported

#### Scenario: CA outside the bundle
- **WHEN** the CA Secret switches to a CA the trusted-siblings bundle doesn't hold
- **THEN** no leaf is minted with it, existing leaves keep working until they expire, and the problem is reported

#### Scenario: Expired CA
- **WHEN** the CA Secret's certificate has expired
- **THEN** no leaf is minted and the problem is reported

#### Scenario: CA Secret missing while clearing
- **WHEN** the CA Secret doesn't exist and `example.org`, listed for clearing, holds own links and leaves
- **THEN** the own links in `example.org` are voided and the own leaves there deleted

### Requirement: Without a readable bundle nothing is written
When the trusted-siblings bundle is missing, unreadable or holds no certificate, the controller SHALL make no Cloudflare writes (uploads, deletes or link writes), SHALL report it once until it changes, and SHALL keep its metrics at their last known values.

#### Scenario: Bundle not created yet
- **WHEN** the controller starts before the bundle ConfigMap exists
- **THEN** it makes no Cloudflare write, reports the missing bundle once, and starts work once the bundle appears

#### Scenario: Bundle becomes unreadable during a CA change
- **WHEN** the bundle's key is emptied while own leaves signed by the previous CA remain
- **THEN** no leaf is rotated or deleted, and the metric of leaves the current CA didn't sign keeps its last value

### Requirement: Ownership follows the cluster name and the bundle
A certificate in a zone SHALL be treated as this cluster's own only when its subject names this cluster and it verifies against a CA in the trusted-siblings bundle. The controller SHALL never void links to, rotate or delete a certificate it doesn't own.

#### Scenario: Own leaf signed by the previous CA
- **WHEN** a zone holds a leaf naming `eu-1`, signed by a CA that is in the bundle but is no longer the CA Secret's
- **THEN** the controller running as `eu-1` treats it as its own

#### Scenario: Sibling leaf
- **WHEN** a zone holds a leaf naming `us-1` that verifies against the bundle
- **THEN** the controller running as `eu-1` doesn't treat it as its own and never deletes it

#### Scenario: Name without a trusted signature
- **WHEN** a zone holds a certificate naming `eu-1` that verifies against no CA in the bundle
- **THEN** the controller running as `eu-1` doesn't treat it as its own, never deletes it, and reports it

### Requirement: Uploaded leaves are recognised on becoming leader
Whenever a replica becomes leader, after a restart or a failover, the controller SHALL recognise its uploaded leaves from Cloudflare's certificate list and reuse them, uploading a leaf only where none of its own fits.

#### Scenario: Restart with current leaves
- **WHEN** the controller restarts while each zone already holds a fresh own leaf signed by the current CA, linked to every desired hostname
- **THEN** it uploads no certificate and changes no link

#### Scenario: Failover
- **WHEN** the leader stops and a standby replica takes the lease
- **THEN** the new leader recognises the existing own leaves and uploads no certificate for hostnames they already serve

### Requirement: Hostnames are sharded at most 100 to a leaf
Each own leaf in a zone SHALL serve at most 100 hostnames. A hostname SHALL keep its leaf while it stays desired; a new hostname SHALL go to the first own leaf in its zone that is not stale and has room, and a new leaf SHALL be minted only when every such leaf is full.

#### Scenario: More than 100 hostnames
- **WHEN** a zone has 150 hostnames this cluster must link to its own leaves
- **THEN** the controller uses two own leaves in that zone, neither linked to more than 100 hostnames

#### Scenario: New hostname with room
- **WHEN** a zone's only own leaf serves 40 hostnames and a new hostname must be linked
- **THEN** it is linked to that leaf and no certificate is uploaded

#### Scenario: New hostname during a CA change
- **WHEN** a new hostname must be linked while the zone holds a stale own leaf with room and a current own leaf with room
- **THEN** it is linked to the current leaf

### Requirement: Surplus own leaves are deleted
The controller SHALL keep, per zone, only as many own leaves as its hostnames need at 100 per leaf, plus the target of a rotation in progress. Any other own leaf that nothing links to SHALL be deleted.

#### Scenario: Upload that timed out but succeeded
- **WHEN** an upload timed out, was retried, and the zone now holds two unlinked own leaves where one is needed
- **THEN** one of them is deleted

#### Scenario: Rotation target after a restart
- **WHEN** the controller restarts after uploading a rotation's new leaf and before linking anything to it
- **THEN** the new leaf is kept and used, not deleted as empty

### Requirement: Zone quota is never freed by deleting others' certificates
When a new leaf is needed and the zone already holds 10 hostname certificates, the controller SHALL leave the hostnames that don't fit unlinked and pending, report it, and delete nothing to make room.

#### Scenario: Zone full
- **WHEN** a zone holds 10 hostname certificates and this cluster needs a new leaf there
- **THEN** no certificate is uploaded or deleted, the hostnames that don't fit are reported as pending, and the pending metric counts them

### Requirement: Leaves are renewed at the renewal point
When an own leaf's remaining validity falls to the configured renewal point, and a new leaf from the current CA would expire later than it, the controller SHALL start rotating it then, not at the next resync: move every hostname linked to the old leaf to a current own leaf with room, uploading one only when none has room, wait for those links to go active, then delete the old leaf. The zone's other work SHALL continue while it waits.

#### Scenario: Leaf reaches the renewal point
- **WHEN** an own leaf has 10 days left and the renewal point is 10 days
- **THEN** every hostname linked to the old leaf is repointed to a current own leaf with room, or to a new leaf uploaded when none has room, and the old leaf is deleted only after all those links are active

#### Scenario: Renewal point between resyncs
- **WHEN** an own leaf reaches its renewal point 3 minutes after a resync and the resync interval is 10 minutes
- **THEN** its rotation starts at the renewal point, without waiting for the next resync

#### Scenario: Other work during a rotation
- **WHEN** a rotation in a zone is waiting for its links to go active and a new hostname in that zone becomes desired
- **THEN** the new hostname is linked without waiting for the rotation to finish

#### Scenario: Failure during a rotation
- **WHEN** repointing fails part-way through a rotation
- **THEN** the old leaf stays uploaded and its remaining links stay as they are, and the rotation resumes on a later reconcile

#### Scenario: CA expiring within the renewal point
- **WHEN** the CA expires in 8 days and the renewal point is 10 days
- **THEN** no own leaf is rotated for time, new hostnames are still linked on leaves capped at the CA's expiry, and the expiring CA is reported

### Requirement: A CA change replaces every stale leaf at once
When the CA Secret's CA changes to one the bundle holds, the controller SHALL rotate every own leaf the new CA didn't sign without waiting for its renewal point, one rotation per zone at a time, with zones proceeding in parallel.

#### Scenario: CA Secret switches
- **WHEN** the CA Secret changes from CA `eu-1 2026a` to CA `eu-1 2026b`, both in the bundle, and zones `example.com` and `example.org` each hold own leaves signed by `2026a`
- **THEN** each zone's leaves are rotated one after another, both zones proceed at once, and when it finishes no own leaf signed by `2026a` remains in either zone

#### Scenario: Restart during a CA change
- **WHEN** the controller restarts after uploading a new leaf and repointing some hostnames
- **THEN** it reuses the new leaf, repoints the rest, and deletes the old leaf once nothing links to it

### Requirement: A rotation never deletes to make room
When a rotation needs a free certificate slot and the zone has none, the controller SHALL wait and report it, deleting nothing to make room; the old leaf SHALL stay linked.

#### Scenario: No slot for a rotation
- **WHEN** an own leaf must be rotated and its zone holds 10 hostname certificates
- **THEN** nothing is uploaded or deleted, the old leaf stays linked, and the stalled rotation is reported

### Requirement: Own leaves are deleted only when nothing links to them
The controller SHALL delete an own leaf only when no hostname it knows of, desired or in its record, still points at it, whether the links were repointed, voided or taken by a sibling.

#### Scenario: Shard empties
- **WHEN** every hostname linked to an own leaf stops being desired and each link is voided
- **THEN** the leaf is deleted

#### Scenario: Recorded hostname still linked
- **WHEN** a hostname in the record still points at an own leaf the controller wants to delete
- **THEN** the leaf is not deleted until that hostname no longer points at it

#### Scenario: Sibling took the last hostname
- **WHEN** the last hostname on an own leaf is now linked to a sibling's leaf
- **THEN** the own leaf is deleted

### Requirement: Errors never delete leaves
A failed Cloudflare read, upload or delete SHALL leave every uploaded leaf as it is; the operation SHALL be retried with backoff.

#### Scenario: Listing fails
- **WHEN** listing a zone's hostname certificates returns an error
- **THEN** no leaf in that zone is deleted or rotated in that reconcile, and the listing is retried
