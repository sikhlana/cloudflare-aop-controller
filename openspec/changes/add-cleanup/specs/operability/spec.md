# Spec Delta

## MODIFIED Requirements

### Requirement: Commands
The binary SHALL offer `run`, which runs the controller, the metrics server and the health probes until stopped; `cleanup`, which clears this cluster's links and leaves from every zone it may have touched and then exits, zero only when nothing is left; and `version`, which prints the build's version.

#### Scenario: Version
- **WHEN** an operator runs `cloudflare-aop-controller version`
- **THEN** it prints the version and exits zero without reading config or contacting any API

#### Scenario: Cleanup
- **WHEN** an operator runs `cloudflare-aop-controller cleanup` with the controller's config and nothing of this cluster's is left in Cloudflare
- **THEN** it exits zero without starting the metrics server or the health probes

### Requirement: Events report what an operator must act on
The controller SHALL record Events on the route for hostnames it can't link (wildcard, no zone, owning zone not allowed or listed for clearing) and on each opted-in Gateway for CA or bundle problems, Cloudflare errors, a full zone and expired sibling certificates.

#### Scenario: Full zone
- **WHEN** a new leaf is needed in a zone that holds 10 hostname certificates
- **THEN** each opted-in Gateway serving a pending hostname in that zone gets an Event naming the zone

#### Scenario: Expired sibling certificate
- **WHEN** a zone holds a certificate that verifies against the bundle, isn't owned and has expired
- **THEN** the opted-in Gateways serving that zone get an Event naming the zone and the certificate's expiry, and it is never deleted

#### Scenario: Zone listed for clearing
- **WHEN** an opted-in route serves `api.example.org` and `example.org` is listed for clearing
- **THEN** the route gets an Event saying `api.example.org` can't be linked because its zone is listed for clearing
