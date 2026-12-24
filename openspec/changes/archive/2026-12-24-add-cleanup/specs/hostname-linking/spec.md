# Spec Delta

## MODIFIED Requirements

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

### Requirement: Recorded hostnames are checked on becoming leader
Whenever a replica becomes leader, after a restart or a failover, the controller SHALL load the record, read every recorded hostname that is no longer desired, and void it if it points at an own leaf and stays undesired for one adopted re-check interval. Recorded hostnames in a zone listed for clearing are cleared instead, as zone-clearing says.

#### Scenario: Route removed while the controller was down
- **WHEN** `old.example.com` is in the record, its route was deleted while no replica ran, and its link points at an own leaf
- **THEN** after the controller starts, the link is voided and the hostname is forgotten

#### Scenario: Route removed during a failover
- **WHEN** the leader stops, `old.example.com`'s route is deleted, and a standby takes the lease
- **THEN** the new leader voids `old.example.com` from the record
