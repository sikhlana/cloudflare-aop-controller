# Configuration

Every operator setting, its environment variable, its default and its rule.

## Where settings come from

Each layer overrides the one before for the keys it sets:

1. Built-in defaults, listed below.
2. A config file: the one `--config` names, otherwise the first of `.cloudflare-aop-controller.<ext>` in the working directory, `~/.config/cloudflare-aop-controller/config.<ext>`, `~/.cloudflare-aop-controller/config.<ext>` and `/etc/cloudflare-aop-controller/config.<ext>`, where `<ext>` is a format such as `yaml`, `toml` or `json`. A key the file sets that matches no setting fails startup.
3. Environment variables: `CLOUDFLARE_AOP_CONTROLLER_` followed by the key uppercased, with dots replaced by underscores. An empty variable counts as unset.

Startup validates every setting before it contacts Kubernetes or Cloudflare, and exits non-zero naming each problem by its key, never by its value. Durations take Go's form (`90s`, `10m`, `720h`). A list given in the environment is comma-separated (`example.com, example.org`).

## Settings

| Key | Environment variable | Default | Rule |
|-----|----------------------|---------|------|
| cluster_name | CLOUDFLARE_AOP_CONTROLLER_CLUSTER_NAME | none: required | Lowercase letters, digits and hyphens. Unique among the clusters that share a zone, and unchanged across CA changes: every leaf names it, and changing it orphans the existing leaves. |
| cloudflare.api_token | CLOUDFLARE_AOP_CONTROLLER_CLOUDFLARE_API_TOKEN | none: required | The token itself, or a file: URI naming a file that holds it, re-read as the file changes (the example below shows one). Never logged. It needs, on every zone it manages, permission to read the zone and to edit SSL and certificates. |
| cloudflare.zones | CLOUDFLARE_AOP_CONTROLLER_CLOUDFLARE_ZONES | empty: every zone the token can list | The allowlist of zone names managed. A hostname whose owning zone isn't on it is skipped and reported, never assigned to a shorter zone. |
| cloudflare.clear_zones | CLOUDFLARE_AOP_CONTROLLER_CLOUDFLARE_CLEAR_ZONES | empty: no zone is cleared | Zones listed for clearing: the leader voids this cluster's links and deletes its leaves there, then leaves the zone alone. A listed zone isn't managed, even without an allowlist, and its hostnames are skipped and reported. A zone both here and in cloudflare.zones fails startup. docs/operations.md, Clearing a zone, has the steps. |
| cloudflare.requests_per_second | CLOUDFLARE_AOP_CONTROLLER_CLOUDFLARE_REQUESTS_PER_SECOND | 1 | Greater than 0. Cloudflare allows 1,200 requests per 5 minutes per user, shared by every sibling whose token belongs to that user, so their rates must add up to under 4. |
| gateways.gateway_classes | CLOUDFLARE_AOP_CONTROLLER_GATEWAYS_GATEWAY_CLASSES | empty: every GatewayClass | Narrows the Gateways annotated cloudflare-aop.saifmahmud.name/enabled: "true" to those of these classes. |
| ca_secret.namespace | CLOUDFLARE_AOP_CONTROLLER_CA_SECRET_NAMESPACE | the controller's namespace | The namespace of the kubernetes.io/tls Secret holding the cluster's CA certificate and key. |
| ca_secret.name | CLOUDFLARE_AOP_CONTROLLER_CA_SECRET_NAME | none: required | The CA Secret's name. |
| trust_bundle.namespace | CLOUDFLARE_AOP_CONTROLLER_TRUST_BUNDLE_NAMESPACE | the controller's namespace | The namespace of the ConfigMap holding the trusted-siblings bundle. |
| trust_bundle.name | CLOUDFLARE_AOP_CONTROLLER_TRUST_BUNDLE_NAME | none: required | The bundle ConfigMap's name. |
| trust_bundle.key | CLOUDFLARE_AOP_CONTROLLER_TRUST_BUNDLE_KEY | ca.crt | Required. The ConfigMap key holding the PEM bundle: the CA certificates of every cluster that may serve the same hostnames, this cluster's current and previous CAs included. |
| record.name | CLOUDFLARE_AOP_CONTROLLER_RECORD_NAME | cloudflare-aop-controller-record | Required. The ConfigMap, in the controller's namespace, recording the hostnames this cluster has linked. |
| kubernetes.namespace | CLOUDFLARE_AOP_CONTROLLER_KUBERNETES_NAMESPACE | detected in the cluster | The namespace the controller runs in, holding its lease and its record. Set it when running outside a cluster. |
| leader_election.enabled | CLOUDFLARE_AOP_CONTROLLER_LEADER_ELECTION_ENABLED | true | With it off, every replica writes: run only one. |
| leader_election.id | CLOUDFLARE_AOP_CONTROLLER_LEADER_ELECTION_ID | cloudflare-aop-controller | Required when leader election is on. Names the lease; unique per release in the namespace. |
| timing.resync_interval | CLOUDFLARE_AOP_CONTROLLER_TIMING_RESYNC_INTERVAL | 10m | Greater than 0. How often every desired and recorded hostname, and the zone list, is re-read. |
| timing.adopted_recheck_interval | CLOUDFLARE_AOP_CONTROLLER_TIMING_ADOPTED_RECHECK_INTERVAL | 1m | Greater than 0 and no longer than the resync interval. How often adopted links are re-read, and how long a hostname stays undesired before its link is voided. |
| leaves.lifetime | CLOUDFLARE_AOP_CONTROLLER_LEAVES_LIFETIME | 720h (30 days) | Greater than 0. How long a new leaf is valid, never past the CA's own expiry. |
| leaves.renew_before | CLOUDFLARE_AOP_CONTROLLER_LEAVES_RENEW_BEFORE | 240h (10 days) | Greater than 0 and shorter than the lifetime. The renewal point; half of it is the freshness bar for adopting a sibling's link. Keep it the same on every sibling. |
| metrics.host | CLOUDFLARE_AOP_CONTROLLER_METRICS_HOST | empty: every interface | The address the metrics server listens on. |
| metrics.port | CLOUDFLARE_AOP_CONTROLLER_METRICS_PORT | 8090 | From 0 to 65535. 0 picks a free port. A port another listener uses fails startup when the second one binds, naming the address. |
| metrics.shutdown_timeout | CLOUDFLARE_AOP_CONTROLLER_METRICS_SHUTDOWN_TIMEOUT | 10s | Not negative. Bounds draining in-flight scrapes when the controller stops. |
| metrics.tls | CLOUDFLARE_AOP_CONTROLLER_METRICS_TLS_* | off | Serves HTTPS; see go.saifmahmud.name/pkg/tls/tlsconfig for its keys. |
| metrics.trusted_proxies | CLOUDFLARE_AOP_CONTROLLER_METRICS_TRUSTED_PROXIES_* | trusts none | See go.saifmahmud.name/pkg/http/httpserver for its keys. |
| metrics.public_endpoint | CLOUDFLARE_AOP_CONTROLLER_METRICS_PUBLIC_ENDPOINT | false | See go.saifmahmud.name/pkg/http/httpserver. |
| health.host | CLOUDFLARE_AOP_CONTROLLER_HEALTH_HOST | empty: every interface | The address the health probes listen on. |
| health.port | CLOUDFLARE_AOP_CONTROLLER_HEALTH_PORT | 9090 | From 0 to 65535. 0 picks a free port. A port another listener uses fails startup when the second one binds, naming the address. |
| health.shutdown_timeout | CLOUDFLARE_AOP_CONTROLLER_HEALTH_SHUTDOWN_TIMEOUT | 10s | Not negative. |
| health.tls | CLOUDFLARE_AOP_CONTROLLER_HEALTH_TLS_* | off | Serves HTTPS; see go.saifmahmud.name/pkg/tls/tlsconfig for its keys. |
| health.trusted_proxies | CLOUDFLARE_AOP_CONTROLLER_HEALTH_TRUSTED_PROXIES_* | trusts none | See go.saifmahmud.name/pkg/http/httpserver for its keys. |
| health.public_endpoint | CLOUDFLARE_AOP_CONTROLLER_HEALTH_PUBLIC_ENDPOINT | false | No effect: the health server isn't instrumented. |
| telemetry.endpoint | CLOUDFLARE_AOP_CONTROLLER_TELEMETRY_ENDPOINT | empty: nothing exported | An http or https URL of an OTLP collector for traces; OTEL_EXPORTER_OTLP_ENDPOINT works too. |
| telemetry.headers | CLOUDFLARE_AOP_CONTROLLER_TELEMETRY_HEADERS_* | none | Headers sent with every export; entries come from the config file. See go.saifmahmud.name/pkg/telemetry. |
| telemetry.tls | CLOUDFLARE_AOP_CONTROLLER_TELEMETRY_TLS_* | off | How an https endpoint is verified; see go.saifmahmud.name/pkg/tls/tlsconfig for its keys. |
| cleanup.deployment | CLOUDFLARE_AOP_CONTROLLER_CLEANUP_DEPLOYMENT | empty: stops nothing | Read only by the cleanup command. The controller's Deployment, in its namespace, scaled to 0 before the command takes the lease. The chart sets it to the release's Deployment on the uninstall hook Job, never in the config file. |
| cleanup.stop_wait | CLOUDFLARE_AOP_CONTROLLER_CLEANUP_STOP_WAIT | 0 | Read only by the cleanup command, when leader election is off: how long it waits after stopping the Deployment before it takes the lease. The chart sets it to the pod's termination grace period on the uninstall hook Job. |

## Example

A config file setting only what has no default:

```yaml
cluster_name: eu-1
cloudflare:
  api_token: file:///var/run/secrets/cloudflare/token
ca_secret:
  name: cluster-ca
trust_bundle:
  name: trusted-siblings
```
