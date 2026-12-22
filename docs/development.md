# Development

How to build, lint and test the controller on your own machine. CI runs the same tools at the same versions.

## Tools

Every tool runs on the host, pinned by [mise](https://mise.jdx.dev): Go from `.go-version`, and golangci-lint, modernize, goreleaser, helm, setup-envtest, actionlint and hadolint from `mise.toml`. Install them once from the repository root:

```sh
mise install
mise current
```

mockgen and govulncheck are tool directives in `go.mod`, so `go tool` runs them at the version the module pins; there's nothing to install.

## Environment

The controller reads its settings from `CLOUDFLARE_AOP_CONTROLLER_*` variables, which [direnv](https://direnv.net) loads from `.envrc`. `.envrc.example` lists every one:

```sh
cp .envrc.example .envrc
# edit .envrc, then approve it:
direnv allow
```

Run make through direnv so the targets see that environment, from a shell without direnv's hook too:

```sh
direnv exec . make test
```

`.envrc` is ignored by git. Keep secrets, such as the API token, outside the repository and point at them with a `file:` URI.

## Make targets

Only `install`, `tidy`, `vulncheck` and `image` reach the network; everything else runs offline against what they fetched.

| Target | Does |
|--------|------|
| make install | Downloads the Go modules and the envtest binaries |
| make tidy | Runs go mod tidy |
| make generate | Regenerates the gomock mocks from their go:generate directives |
| make fix | Runs modernize -fix, then golangci-lint run --fix |
| make lint | Runs golangci-lint with no fixes, as CI does |
| make build | Compiles every package |
| make test | Runs every test, the envtest integration tests and the chart test included |
| make test-short | Runs the tests without the integration tests |
| make vulncheck | Runs govulncheck against the Go vulnerability database |
| make image | Builds the container image from source with the Dockerfile, tagged `cloudflare-aop-controller`; needs Docker and the network for the build image and modules |

Before you open a pull request: `make fix`, `make lint`, `make generate` (no diff), `make test`, `make test-short`, `make vulncheck`, and `make tidy` (no diff).

## Integration tests and envtest

The integration tests, under `tests/integration`, run against a real kube-apiserver and etcd that controller-runtime's envtest starts, and never call a real Cloudflare zone. They skip under `go test -short`.

- `ENVTEST_K8S_VERSION` in the `Makefile` pins the Kubernetes version of those binaries, on the same minor as the `k8s.io` modules controller-runtime builds against.
- `make install` fetches them once with setup-envtest into its own store, outside the repository.
- `make test` finds them offline (`setup-envtest use -i -p path`) and passes their directory to the tests as `KUBEBUILDER_ASSETS`.

To see which versions are installed:

```sh
setup-envtest list -i
```

When controller-runtime moves to a new minor, move setup-envtest in `mise.toml` with it, and `ENVTEST_K8S_VERSION` to the Kubernetes minor it builds against, then run `make install`.

## Helm chart

The chart lives in `charts/cloudflare-aop-controller`. `tests/chart` renders it with the helm mise pins and checks what it renders against the release-distribution spec: settings reaching the controller's config, the token Secret mounted as a file, the RBAC, probes, ports and the image tag. `make test` and `make test-short` run it, so they need helm; CI also lints and renders the chart in its own job.

```sh
helm lint --strict charts/cloudflare-aop-controller
go test ./tests/chart/...
```
