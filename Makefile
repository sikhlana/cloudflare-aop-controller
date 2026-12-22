# cloudflare-aop-controller: run through direnv, e.g. `direnv exec . make test`. Toolchains run on the host, pinned
# by mise (mise.toml, .go-version); see make/common.mk.
UNIT_LANG := go
include make/common.mk
include make/service.mk

# Kubernetes version of the kube-apiserver and etcd binaries the integration tests run on envtest. Keep it on the
# k8s.io minor controller-runtime builds against.
ENVTEST_K8S_VERSION := 1.37.0

# lint and fix come from make/service.mk and run golangci-lint and modernize at the versions in mise.toml,
# which CI installs too.
.PHONY: envtest generate vulncheck image

# install also fetches the envtest binaries, so test finds them offline.
install: envtest

# Needs the network: downloads the binaries into setup-envtest's own store once, and prints their directory, which CI
# exports as KUBEBUILDER_ASSETS (`make -s envtest`).
envtest:
	@setup-envtest use -p path $(ENVTEST_K8S_VERSION)

# test resolves the binaries already fetched (-i never reaches the network) only when it runs.
test: export KUBEBUILDER_ASSETS = $(shell setup-envtest use -i -p path $(ENVTEST_K8S_VERSION))

# Mocks come from mockgen, pinned by the tool directive in go.mod.
generate:
	$(GO_RUN) go generate ./...

# Needs the vulnerability database, so it runs with network.
vulncheck:
	GOTOOLCHAIN=local go tool govulncheck ./...

image:
	docker build --build-arg GO_VERSION="$(GO_VERSION)" \
		--build-arg VERSION="$$(git describe --tags --always --dirty)" \
		--build-arg REVISION="$$(git rev-parse HEAD)" \
		--build-arg TIME="$$(TZ=UTC git log -1 --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ)" \
		-t cloudflare-aop-controller .
