# operability Specification

## Purpose

Lets an operator configure, run, observe and stop the controller safely: its settings, commands, leader election, health probes, metrics, Events, logs and the pace of its Cloudflare calls. Carried today by cloudflare-aop-controller.

## Requirements

### Requirement: Settings load from defaults, a file and the environment
The controller SHALL read its settings from built-in defaults, then a config file, then environment variables prefixed `CLOUDFLARE_AOP_CONTROLLER_`, and SHALL validate them all before starting, exiting non-zero with every problem named by its key and no secret value.

#### Scenario: Missing cluster name
- **WHEN** `run` starts without a cluster name
- **THEN** it exits non-zero before contacting Kubernetes or Cloudflare, naming the `cluster_name` key

#### Scenario: Renewal point not below the lifetime
- **WHEN** the renewal point is 30 days and the leaf lifetime is 30 days
- **THEN** startup fails naming the renewal point key

#### Scenario: Environment overrides the file
- **WHEN** the config file sets `timing.resync_interval` to 10m and `CLOUDFLARE_AOP_CONTROLLER_TIMING_RESYNC_INTERVAL` is 5m
- **THEN** the controller resyncs every 5 minutes

### Requirement: Required settings and defaults
The cluster name (lowercase letters, digits and hyphens), the CA Secret, the bundle ConfigMap and the API token SHALL be required. Defaults SHALL be: bundle key `ca.crt`, resync 10m, adopted re-check 1m, leaf lifetime 30 days, renewal point 10 days, 1 Cloudflare request per second, metrics port 8090, health port 9090.

#### Scenario: Only the required settings given
- **WHEN** the operator sets only the cluster name `eu-1`, the CA Secret, the bundle ConfigMap and the token
- **THEN** the controller starts with the defaults listed above

#### Scenario: Invalid cluster name
- **WHEN** the cluster name is `EU_1`
- **THEN** startup fails naming the `cluster_name` key

### Requirement: The API token can rotate and is never shown
The API token SHALL be accepted inline or as a `file:` URI; a file-backed token SHALL be re-read as the file changes, without a restart, and the token SHALL never appear in logs, Events, metrics or errors.

#### Scenario: Token file rotates
- **WHEN** the token file's contents are replaced while the controller runs
- **THEN** later Cloudflare calls use the new token without a restart

#### Scenario: Startup error with a literal token
- **WHEN** startup fails while the token was given inline
- **THEN** no output contains the token

### Requirement: Commands
The binary SHALL offer `run`, which runs the controller, the metrics server and the health probes until stopped; `cleanup`, which clears this cluster's links and leaves from every zone it may have touched and then exits, zero only when nothing is left; and `version`, which prints the build's version.

#### Scenario: Version
- **WHEN** an operator runs `cloudflare-aop-controller version`
- **THEN** it prints the version and exits zero without reading config or contacting any API

#### Scenario: Cleanup
- **WHEN** an operator runs `cloudflare-aop-controller cleanup` with the controller's config and nothing of this cluster's is left in Cloudflare
- **THEN** it exits zero without starting the metrics server or the health probes

### Requirement: Only the leader writes
With several replicas, exactly one SHALL hold the leader lease and be the only one to write to Cloudflare and to the record. Every replica SHALL sync its caches and answer probes.

#### Scenario: Two replicas
- **WHEN** two replicas run against the same cluster
- **THEN** only the lease holder makes Cloudflare writes and record writes

#### Scenario: Lease lost
- **WHEN** the leader loses its lease without being stopped
- **THEN** it exits non-zero so it is restarted, and makes no further writes

#### Scenario: Graceful stop
- **WHEN** the leader receives SIGTERM
- **THEN** it releases the lease before exiting zero, so another replica can lead without waiting for the lease to expire

### Requirement: Health probes
The health port SHALL answer `GET /healthz` with 200 while the process is running and `GET /readyz` with 200 only when the controller's caches have synced and the metrics server is serving, and with 503 from the moment it starts stopping.

#### Scenario: Before caches sync
- **WHEN** a replica has started but its caches haven't synced
- **THEN** `/readyz` answers 503 and `/healthz` answers 200

#### Scenario: Standby replica
- **WHEN** a replica that doesn't hold the lease has synced its caches of Gateways, routes, the CA Secret and the bundle
- **THEN** `/readyz` answers 200 on it

#### Scenario: Stopping
- **WHEN** the controller receives SIGTERM
- **THEN** `/readyz` answers 503 until the process exits

### Requirement: Prometheus metrics
The metrics port SHALL answer `GET /metrics` in the Prometheus text format with controller-runtime's built-in metrics and, per zone: hostnames desired, linked and pending; own leaves other than those Cloudflare lists as deleted, and the earliest expiry among those not being deleted; leaves the current CA didn't sign; expired sibling certificates; Cloudflare calls and errors by operation; reconcile duration; and the adopted re-check cycle length.

#### Scenario: Scrape
- **WHEN** a scraper requests `/metrics` on the metrics port
- **THEN** the response includes the workqueue and reconcile metrics and the per-zone metrics listed above

#### Scenario: CA change in progress
- **WHEN** two own leaves in `example.com` were signed by the previous CA
- **THEN** the metric of leaves the current CA didn't sign reads 2 for `example.com`, and 0 once they are replaced

### Requirement: Metric attributes stay bounded
The controller's own metrics SHALL carry only the zone, the operation and the outcome as attributes; no metric on the metrics port SHALL carry a hostname, certificate identifier or route name.

#### Scenario: Many hostnames
- **WHEN** a zone has 500 desired hostnames
- **THEN** no metric series is labelled with any of them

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

### Requirement: Logs record decisions only
The controller SHALL log, as JSON with snake_case keys, each decision someone would act on (a claim, a void, a rotation, a refused write, a failed call after retries) and SHALL NOT log each reconcile at Info level or above.

#### Scenario: Steady state
- **WHEN** nothing changes for an hour
- **THEN** no log line at Info level or above is written for that hour

#### Scenario: Claim
- **WHEN** the controller claims `api.example.com`
- **THEN** one log line records the claim with the zone and hostname

### Requirement: Cloudflare calls are paced
The controller SHALL keep its Cloudflare calls at or under the configured rate, with no burst above one call, and on a 429 SHALL wait the time the response asks within the call's deadline before retrying.

#### Scenario: Rate limit
- **WHEN** the configured rate is 1 request per second and 300 hostnames need reading
- **THEN** the reads take at least 299 seconds and no two calls start less than a second apart

#### Scenario: 429 longer than the deadline
- **WHEN** Cloudflare answers 429 asking for 300 seconds and the call's deadline is shorter
- **THEN** the call fails at its deadline, nothing is removed, and it is retried later under backoff

### Requirement: Missing token permissions are reported per zone
When the token lacks a permission a zone needs, the controller SHALL report that zone and change nothing in it.

#### Scenario: Read-only token
- **WHEN** the token can list a zone but not write its hostname certificates
- **THEN** the zone is reported and no partial change is made there
