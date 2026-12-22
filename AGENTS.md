# cloudflare-aop-controller

A Kubernetes controller that keeps Cloudflare per-hostname Authenticated Origin Pulls in step with the hostnames Gateway API routes serve.

## Read these first

| File | Owns |
|------|------|
| openspec/config.yaml | The constitution: position, stack, glossary, principles, conventions, and the rules for every OpenSpec artifact |
| DESIGN.md | The controller's design, its failure modes and the open questions |
| internal/app/app.go | The fx graph: the modules every command shares, one function per tier, and the only place process-wide loggers are installed |
| internal/config | The operator config: every value an operator can set, its defaults and its validation; each section is the owning module's Config |
| .golangci.yml | Lint and format rules, including the "use X, not Y" bans |
| charts/cloudflare-aop-controller | The Helm chart: every operator setting as a value (values.yaml), the RBAC granted by name, checked by tests/chart |

## Build, test, run

Tools run on the host, pinned by mise (`mise install` once); run make through direnv (`direnv exec . make <target>`). docs/development.md has the details, envtest included.

- `make install` / `make tidy`: fetch modules and the envtest binaries (with `make vulncheck` and `make image`, the only steps with network)
- `make generate`: regenerate mocks
- `make fix`, then `make lint`
- `make build`, `make test`, `make test-short`
- `make vulncheck`
- `make image`: the container image from source (needs Docker)
- `helm lint --strict charts/cloudflare-aop-controller`; `make test` runs the chart test (tests/chart) too
