# make/common.mk: every toolchain runs on the host, pinned per repo by mise; run `mise install` once.
# Include from a unit Makefile with a relative path: include ../../make/common.mk
#
# Rules this encodes:
# - Tool versions come from the root .<tool>-version files and mise.toml (the single sources).
# - Only the fetch steps use the network; build, test and codegen run offline against the fetched cache.
# - Dependency code runs as you on the host: it sees the unit's .envrc and all of $HOME. Accepted; the
#   mitigations are install scripts off unless allow-listed, frozen lockfiles, and no secrets in a unit's
#   .envrc.

REPO_ROOT ?= $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/..)
export REPO_ROOT

GO_VERSION     := $(shell cat $(REPO_ROOT)/.go-version 2>/dev/null)
NODE_VERSION   := $(shell cat $(REPO_ROOT)/.node-version 2>/dev/null)
PYTHON_VERSION := $(shell cat $(REPO_ROOT)/.python-version 2>/dev/null)

# Go: only the fetch step reaches the module proxy; the rest run with GOPROXY=off. GOTOOLCHAIN=local keeps
# Go on the version mise installed from .go-version, as CI does: a go.mod asking for a newer one fails
# instead of downloading it.
GO_FETCH = GOTOOLCHAIN=local
GO_RUN   = GOTOOLCHAIN=local GOPROXY=off GOFLAGS=-mod=readonly

# Node/Python install steps run arbitrary code (postinstall, build backends) and need the network.
NODE_FETCH = pnpm
NODE_RUN   = pnpm_config_offline=true pnpm

PY_FETCH = uv
PY_RUN   = UV_OFFLINE=1 uv
