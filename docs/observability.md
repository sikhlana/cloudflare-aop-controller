# Observability

What the controller tells an operator: metrics, Kubernetes Events, logs and health probes.

## Metrics

`GET /metrics` on the metrics port (8090 by default, `metrics.port`) answers in the Prometheus text format. It serves controller-runtime's Prometheus registry, which holds controller-runtime's own metrics and the controller's, recorded through OpenTelemetry and exported onto that registry. Every replica serves it; the per-zone metrics come from the leader, since only the leader reconciles.

### The controller's own

Every series is labelled only by `zone`, `operation` and `outcome`, where a metric has them, and a zone dropped from the zone list loses its gauges' series; none carries a hostname, a certificate or a route, so a zone with thousands of hostnames still makes a handful of series.

| Metric | Type | Labels | What it shows |
|--------|------|--------|---------------|
| cloudflare_aop_hostnames_desired | gauge | zone | Exact hostnames the opted-in Gateways serve in the zone. |
| cloudflare_aop_hostnames_linked | gauge | zone | Desired hostnames linked, owned or adopted, to an active leaf the bundle trusts. |
| cloudflare_aop_hostnames_pending | gauge | zone | Desired hostnames not linked yet, including those waiting for a free certificate slot. |
| cloudflare_aop_leaves | gauge | zone | This cluster's own leaves uploaded to the zone, counting those pending deletion but not those Cloudflare lists as deleted, a status that never changes. |
| cloudflare_aop_leaves_earliest_expiry_timestamp_seconds | gauge | zone | When the first of those leaves expires, as a Unix timestamp, counting only leaves not being deleted. No series while the zone has none, or once it leaves the zone list. |
| cloudflare_aop_leaves_previous_ca | gauge | zone | Own leaves the current CA didn't sign, counting those pending deletion but not those listed as deleted. It reaches 0 once a CA change has replaced them; the PKI waits on that before retiring the old CA. |
| cloudflare_aop_sibling_certificates_expired | gauge | zone | Certificates in the zone that verify against the bundle, aren't this cluster's and have expired. Never deleted; each pins a certificate slot. |
| cloudflare_aop_api_calls_total | counter | zone, operation, outcome | Cloudflare API calls by operation (list zones, list certificates, upload, delete, read hostname, write hostname) and outcome (success or error). Errors are the error outcome. |
| cloudflare_aop_reconcile_duration_seconds | histogram | zone, outcome | How long each zone reconcile took. |
| cloudflare_aop_adopted_recheck_cycle_seconds | gauge | zone | How long the last pass over the zone's adopted links took. Above the adopted re-check interval, the rate limit can't fit the re-checks; docs/operations.md gives the arithmetic. No series while the zone adopts no link. |

While the trust bundle is missing or unreadable, the controller writes nothing to Cloudflare and these metrics keep their last values.

### controller-runtime's

| Metric | What it shows |
|--------|---------------|
| workqueue_depth, workqueue_adds_total, workqueue_queue_duration_seconds, workqueue_work_duration_seconds, workqueue_retries_total and the rest of workqueue_* | The zone work queue: one key per managed zone. |
| controller_runtime_reconcile_total, controller_runtime_reconcile_errors_total, controller_runtime_reconcile_time_seconds | Reconciles of the zone controller. |
| leader_election_master_status | 1 on the replica holding the lease. |
| rest_client_requests_total | Calls to the Kubernetes API server. |
| go_* and process_* | The Go runtime and the process. |

`target_info` carries the OpenTelemetry resource: the service name and version.

## Events

The controller records core Kubernetes Events, which the API server keeps for about an hour. Each distinct message is its own Event; similar Events on one object are combined after 10 in 10 minutes, and each reason and message is rate-limited on its own, so a burst of one failure's Events never crowds out a later report. A Cloudflare failure is reported once, not on every retry, and again once it changes or the zone has reconciled cleanly:

- On a route: a hostname it can't link (a wildcard, no zone found, or an owning zone outside the allowlist or listed for clearing), recorded whenever the controller computes the desired hostnames, even with no zone managed or the trust bundle unreadable; and, once each time it becomes true, that every desired hostname of the route is linked and active.
- On each opted-in Gateway: a CA problem (the CA Secret missing, its key not matching its certificate, a certificate that isn't a CA, an expired CA, or a CA the bundle doesn't hold), a missing or unreadable trust bundle, a Cloudflare error, a full zone (naming it) and an expired sibling certificate (naming the zone and its expiry).

## Logs

The controller logs JSON, one object per line with snake_case keys, to standard error; `--format text` reads better in a terminal. At Info and above it logs only what someone would act on: a claim, a void, a rotation, a refused write and a call that still failed after its retries, each with its zone and, where there is one, its hostname. A reconcile that changes nothing logs nothing at Info. A failed reconcile logs one Warn line, and its retries under backoff one each; controller-runtime's own `Reconciler error` record for it is lowered to Debug. Alert on `cloudflare_aop_api_calls_total{outcome="error"}`, not on ERROR lines. `--debug` logs from Debug up, and `--quiet` from Warn.

A zone listed for clearing (`cloudflare.clear_zones`) logs each void and each leaf deleted at Info, `cleared zone` once nothing of this cluster's is left there, and a Warn line for each clearing in which a call failed: retried under backoff while something is left, or logged beside `cleared zone` when nothing is. Each thing left there is logged at Warn once per leadership, `left in a zone listed for clearing`, with its `zone`, its `hostname` or `certificate_id`, its `reason` (the cleanup command's reasons, below) and the `error` behind it. A listed zone the token doesn't list is logged once per leadership at Warn.

Records written inside a traced operation carry its trace_id and span_id when tracing exports (`telemetry.endpoint`). On every clean stop the leader releases its lease and controller-runtime reports the release as a lost lease; that one record is logged at Debug. A lease lost while running ends the process, logged at Error.

### The cleanup command

The `cleanup` command logs the same JSON lines, and no metrics or Events: Helm prints the hook Job's logs when it fails. At Info it logs stopping the controller's Deployment, waiting for the controller's lease (once), holding it, each void, each leaf deleted, each zone cleared, a zone listed for clearing that the token doesn't list (skipped), and `cleared every zone this cluster may have touched` at the end. When it gives up, it logs one Warn line, `giving up on something left`, per zone, hostname or leaf left, with its `zone`, its `hostname` or `certificate_id`, the `error` behind it, and its `reason`: `zone listing failed`, `reading the cluster failed` (the bundle, the record or the routes), `zone not listed by the token`, `certificate list failed`, `read failed`, `void failed`, `forget failed`, or `leaf still linked, or its delete failed`. It then exits non-zero, its error naming the first things left. Reads, forgets and each pass that leaves something log at Debug. A signal ends it non-zero with 128 plus the signal's number, 143 for SIGTERM.

## Probes

The health port (9090 by default, `health.port`) answers:

- `GET /healthz`: 200 while the process runs. Point the liveness probe at it.
- `GET /readyz`: 200 once the replica's caches of Gateways, routes, the CA Secret and the bundle have synced and the metrics server serves; 503 before then and from the moment the replica starts stopping. Point the readiness probe at it. Every replica becomes ready, leader or standby. The body is JSON naming each failing check: cache for the caches and httpserver:metrics for the metrics server.
