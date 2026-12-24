# hostname-discovery Specification

## Purpose

Works out which exact hostnames each managed Cloudflare zone must link, from the Gateways that opted in and the routes they accepted, and which hostnames are skipped and reported. Carried today by cloudflare-aop-controller.

## Requirements

### Requirement: Only opted-in Gateways contribute hostnames
The controller SHALL take hostnames only from Gateways annotated `cloudflare-aop.saifmahmud.name/enabled: "true"`. When the operator lists GatewayClasses, a Gateway SHALL also belong to one of them.

#### Scenario: Annotated Gateway contributes
- **WHEN** a Gateway carries the annotation with the value "true" and an accepted HTTPRoute serves `api.example.com` through it
- **THEN** `api.example.com` is a desired hostname

#### Scenario: Gateway without the annotation
- **WHEN** a Gateway has no annotation, or the annotation has any other value
- **THEN** none of its routes' hostnames are desired

#### Scenario: GatewayClass filter excludes a Gateway
- **WHEN** the operator lists only the GatewayClass `public` and an annotated Gateway uses the class `internal`
- **THEN** none of that Gateway's routes' hostnames are desired

### Requirement: Only routes the Gateway accepted count
The controller SHALL take hostnames from HTTPRoutes and GRPCRoutes only when the route's status reports the condition Accepted with status True for a parent entry referring to the opted-in Gateway.

#### Scenario: Accepted route
- **WHEN** an HTTPRoute's status shows Accepted=True for the opted-in Gateway
- **THEN** its matching hostnames are desired

#### Scenario: Route not accepted
- **WHEN** a GRPCRoute references the opted-in Gateway but its status shows Accepted=False or no entry for that Gateway
- **THEN** none of its hostnames are desired

#### Scenario: Route accepted later
- **WHEN** a route's status changes from Accepted=False to Accepted=True for the opted-in Gateway
- **THEN** its matching hostnames become desired without a restart

### Requirement: Hostnames come from the listeners that take the route
For an accepted route, the controller SHALL work out which of the Gateway's own listeners take the route, by hostname, allowed routes (namespaces and kinds), section name and port, and SHALL take the most specific of each listener-route hostname pair that intersects.

#### Scenario: Route hostname under a wildcard listener
- **WHEN** a listener has hostname `*.example.com` and an accepted route lists `api.example.com`
- **THEN** `api.example.com` is desired

#### Scenario: Route wildcard under an exact listener
- **WHEN** a listener has hostname `www.example.com` and an accepted route lists `*.example.com`
- **THEN** `www.example.com` is desired

#### Scenario: Route without hostnames
- **WHEN** an accepted route lists no hostnames and attaches to a listener with hostname `eu-1.example.com`
- **THEN** `eu-1.example.com` is desired

#### Scenario: Listener that doesn't allow the route's namespace
- **WHEN** an accepted route in namespace `team-a` attaches to a Gateway whose listener for `admin.example.com` allows routes from its own namespace only, and another listener allows all namespaces
- **THEN** hostnames are taken only from the listener that allows `team-a`, and `admin.example.com` is not desired through that route

#### Scenario: Listener that selects namespaces by label
- **WHEN** a listener for `shop.example.com` allows routes from namespaces labelled `tier=public`, and an accepted route in namespace `team-a` attaches to it
- **THEN** `shop.example.com` is desired while `team-a` carries that label, and stops being desired when the label is removed

#### Scenario: Section name selects one listener
- **WHEN** an accepted route's parent reference names the listener `eu` by section name
- **THEN** only that listener's hostname is matched against the route's hostnames

#### Scenario: Same hostname from several routes
- **WHEN** two accepted routes on opted-in Gateways both serve `api.example.com`
- **THEN** `api.example.com` is one desired hostname, and it stays desired while either route serves it

### Requirement: Wildcard hostnames are skipped and reported
A hostname that is still a wildcard after listener matching SHALL NOT be desired, and the controller SHALL report it with an Event on the route.

#### Scenario: Wildcard listener and route without hostnames
- **WHEN** an accepted route lists no hostnames and attaches to a listener with hostname `*.example.com`
- **THEN** no hostname is desired from that pair and the route gets an Event naming `*.example.com` as not linkable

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

### Requirement: Zones resolve against the last complete zone list
The controller SHALL resolve hostnames only against the last complete list of zones read from Cloudflare, refreshed at every resync. Until the first complete list, it SHALL resolve nothing and report no hostname as zoneless; a failed or incomplete listing SHALL keep the previous list.

#### Scenario: Before the first zone list
- **WHEN** the controller has started and its first zone listing hasn't completed
- **THEN** no hostname is assigned to a zone and no route gets a "no zone" Event

#### Scenario: Zone listing fails
- **WHEN** a later zone listing fails part-way through its pages
- **THEN** hostnames keep resolving against the previous complete list

### Requirement: Routes attached through a ListenerSet are not followed
The controller SHALL take hostnames only through the Gateway's own listeners; a route whose parent is a ListenerSet SHALL contribute no hostname.

#### Scenario: Route on a ListenerSet
- **WHEN** an accepted HTTPRoute's parent is a ListenerSet attached to an opted-in Gateway
- **THEN** none of its hostnames are desired

### Requirement: The desired set follows the cluster
The desired set SHALL change when Gateways, their annotation, their listeners, routes and their status, or the labels of namespaces a listener selects change, without a restart.

#### Scenario: Route deleted
- **WHEN** the only accepted route serving `api.example.com` is deleted
- **THEN** `api.example.com` is no longer desired

#### Scenario: Gateway opts out
- **WHEN** the annotation is removed from an opted-in Gateway
- **THEN** none of its routes' hostnames are desired any more, unless another opted-in Gateway serves them
