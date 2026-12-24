# cloudflare-aop-controller

## What
A Kubernetes controller that links every hostname your Gateway API routes serve to a client certificate of your own in Cloudflare's per-hostname Authenticated Origin Pulls, and keeps those links and certificates up to date as routes come and go.

## Why
Cloudflare's global origin-pull certificate is shared by every Cloudflare account, so an origin that trusts it admits traffic from anyone's zone. Per-hostname origin pulls fix that, but only for exact hostnames listed by hand, at most 100 per certificate. This controller keeps that list in step with your routes.

## How
The design is in [DESIGN.md](DESIGN.md), every setting in [docs/configuration.md](docs/configuration.md), its metrics, Events, logs and probes in [docs/observability.md](docs/observability.md), and running it against real zones in [docs/operations.md](docs/operations.md). Run the live check in docs/operations.md before it manages a real zone.

## Install
Not released yet: the first release publishes the chart to GHCR. Until then, install from a checkout with `./charts/cloudflare-aop-controller` in place of the `oci://` reference.

The cluster needs Gateway API's v1 CRDs and a Gateway implementation, and, in the namespace you install into:

- the cluster's CA as a `kubernetes.io/tls` Secret (`tls.crt`, `tls.key`), here `cluster-ca`;
- a ConfigMap whose `ca.crt` key holds the CA certificates of every cluster that may serve the same hostnames, this one's included, here `trusted-siblings`;
- a Secret holding the Cloudflare API token, allowed to read each zone and edit its SSL and certificates:

```sh
kubectl create namespace cloudflare-aop
kubectl --namespace cloudflare-aop create secret generic cloudflare-token --from-file=token=./cloudflare-token
```

Then install the chart, naming this cluster and those three objects:

```sh
helm install cloudflare-aop oci://ghcr.io/sikhlana/charts/cloudflare-aop-controller \
  --version 0.1.0 --namespace cloudflare-aop \
  --set clusterName=eu-1 \
  --set caSecret.name=cluster-ca \
  --set trustBundle.name=trusted-siblings \
  --set cloudflare.apiTokenSecret.name=cloudflare-token
```

Opt a Gateway in by annotating it `cloudflare-aop.saifmahmud.name/enabled: "true"`; its accepted routes' hostnames are then linked.

## Configure
Every setting in [docs/configuration.md](docs/configuration.md) is a chart value, named in [values.yaml](charts/cloudflare-aop-controller/values.yaml) beside the setting it writes. A value left empty keeps the controller's default. For example, to manage only two zones and Gateways of one class:

```yaml
cloudflare:
  zones: [example.com, example.org]
gateways:
  gatewayClasses: [public]
```

The token is read from the Secret as a file and re-read when you update the Secret, with no restart. The chart also sets the replicas (two by default: one leads, one stands by), the image, resources and scheduling.

## Uninstall
`helm uninstall` first runs a hook that stops the controller, voids this cluster's links and deletes its leaves in Cloudflare; turn off client-certificate verification on the origins before it, and pass `--no-hooks` to move or rename a release. [docs/operations.md](docs/operations.md) has the procedure and what to do if it fails.

## Develop
See [docs/development.md](docs/development.md) to build and test it, and [docs/releasing.md](docs/releasing.md) to cut a release and verify what it publishes.
