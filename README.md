# cloudflare-aop-controller

## What
A Kubernetes controller that links every hostname your Gateway API routes serve to a client certificate of your own in Cloudflare's per-hostname Authenticated Origin Pulls, and keeps those links and certificates up to date as routes come and go.

## Why
Cloudflare's global origin-pull certificate is shared by every Cloudflare account, so an origin that trusts it admits traffic from anyone's zone. Per-hostname origin pulls fix that, but only for exact hostnames listed by hand, at most 100 per certificate. This controller keeps that list in step with your routes.

## How
Not released yet. The design is in [DESIGN.md](DESIGN.md), every setting in [docs/configuration.md](docs/configuration.md), its metrics, Events, logs and probes in [docs/observability.md](docs/observability.md), and running it against real zones in [docs/operations.md](docs/operations.md).

## Develop
See [docs/development.md](docs/development.md) to build and test it.
