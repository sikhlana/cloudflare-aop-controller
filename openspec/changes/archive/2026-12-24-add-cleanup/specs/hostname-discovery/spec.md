# Spec Delta

## MODIFIED Requirements

### Requirement: Each hostname resolves to its owning zone
The controller SHALL assign each hostname to the zone with the longest matching suffix among all zones the API token can list. When the operator gives a zone allowlist, a hostname whose owning zone is not on it SHALL be skipped and reported, never assigned to a shorter zone. A hostname whose owning zone is listed for clearing SHALL be skipped and reported the same way, with or without an allowlist.

#### Scenario: Longest suffix wins
- **WHEN** the token lists the zones `example.com` and `eu.example.com`
- **THEN** `api.eu.example.com` belongs to `eu.example.com` and `api.example.com` belongs to `example.com`

#### Scenario: Owning zone outside the allowlist
- **WHEN** the allowlist holds only `example.com` and the token also lists `eu.example.com`
- **THEN** `api.eu.example.com` is skipped and reported, and is not assigned to `example.com`

#### Scenario: Zone removed from the allowlist
- **WHEN** `example.org` held own leaves and links, is removed from the allowlist and isn't listed for clearing
- **THEN** no Cloudflare call is made in `example.org`, its record entries stay, and the zone is reported once

#### Scenario: Owning zone listed for clearing
- **WHEN** there is no allowlist, `eu.example.com` is listed for clearing and the token lists both `example.com` and `eu.example.com`
- **THEN** `api.eu.example.com` is skipped, not assigned to `example.com`, and the route gets an Event saying its zone is listed for clearing

#### Scenario: Hostname without a zone
- **WHEN** a desired hostname `shop.example.net` matches no zone the token lists
- **THEN** it is skipped and the route gets an Event saying no zone was found
