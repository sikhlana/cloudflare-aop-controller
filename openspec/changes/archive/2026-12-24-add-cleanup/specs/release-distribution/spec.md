# Spec Delta

## MODIFIED Requirements

### Requirement: The chart grants least privilege
The chart's RBAC SHALL allow reading Gateways, GatewayClasses, HTTPRoutes, GRPCRoutes and Namespaces, creating Events in any namespace, managing its own lease and record ConfigMap in its namespace, and reading only the named CA Secret and bundle ConfigMap; it SHALL grant no other access to Secrets. Only while the uninstall hook is on, it SHALL also allow scaling the release's own Deployment and deleting the record, each by name.

#### Scenario: Rendered RBAC
- **WHEN** `helm template` renders the chart with defaults
- **THEN** no rule grants access to Secrets other than the CA Secret by name, and no rule grants write access to Gateways, routes or Namespaces

#### Scenario: Events on routes in other namespaces
- **WHEN** `helm template` renders the chart with defaults
- **THEN** a cluster-wide rule allows creating and patching Events, so Events on routes and Gateways outside the controller's namespace are allowed

#### Scenario: Rules for the uninstall hook
- **WHEN** `helm template` renders the chart with defaults
- **THEN** the release's Role allows patching the scale of the release's Deployment and deleting the record, each by name only, and with `cleanup.onUninstall=false` it allows neither

## ADDED Requirements

### Requirement: The chart runs cleanup before uninstalling
Unless `cleanup.onUninstall` is false, the chart SHALL run `cleanup` as a Helm pre-delete hook Job that uses the Deployment's ServiceAccount, config and token mount and names the release's Deployment as the one to stop. Its pod SHALL NOT carry the Deployment's affinity, and its labels SHALL NOT match the Deployment's selector. The Job SHALL ask Helm to print its logs on failure, be kept after a failure until the next attempt or for a day, and be deleted once it succeeds.

#### Scenario: Rendered hook
- **WHEN** `helm template` renders the chart with defaults
- **THEN** a Job named `<release fullname>-cleanup`, annotated `helm.sh/hook: pre-delete`, runs the image's `cleanup` command with the Deployment's ServiceAccount, the config ConfigMap and token Secret mounts, and `cleanup.deployment` set to the release's Deployment
- **AND** it carries the delete policy `before-hook-creation,hook-succeeded`, the log policy `hook-failed` and a one-day time to live after it finishes, and its pod isn't retried after a failure

#### Scenario: Job pod stays apart from the controller's
- **WHEN** `helm template` renders the chart with a required pod anti-affinity in `affinity` and scrape annotations in `podAnnotations`
- **THEN** the Job's pod carries neither, and its labels don't match the Deployment's selector or the metrics Service's

#### Scenario: Hook turned off
- **WHEN** `helm template` renders the chart with `cleanup.onUninstall=false`
- **THEN** no Job is rendered

#### Scenario: Leader election off
- **WHEN** `helm template` renders the chart with `leaderElection.enabled=false` and `replicaCount=1`
- **THEN** the Job sets `cleanup.stop_wait` to the Deployment's termination grace period
