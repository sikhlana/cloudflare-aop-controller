# make/service.mk: default targets per language. A unit Makefile sets UNIT_LANG and includes this
# after common.mk; override any target below the includes when a unit needs to. Not LANG: make passes
# a variable it overrides on to recipes, so every tool would get LANG=go and lose its locale.

ifeq ($(UNIT_LANG),go)
.PHONY: install tidy lint fix test test-short build
install:
	$(GO_FETCH) go mod download
tidy:
	$(GO_FETCH) go mod tidy
lint:
	$(GO_RUN) golangci-lint run ./...
fix:
	$(GO_RUN) sh -c 'modernize -fix ./... && golangci-lint run --fix ./...'
test:
	$(GO_RUN) go test -count=1 ./...
test-short:
	$(GO_RUN) go test -count=1 -short ./...
build:
	$(GO_RUN) go build ./...
endif

ifeq ($(UNIT_LANG),node)
.PHONY: install lint fix typecheck test build
install:
	$(NODE_FETCH) install --frozen-lockfile --ignore-scripts
lint:
	$(NODE_RUN) lint
fix:
	$(NODE_RUN) exec eslint --fix .
typecheck:
	$(NODE_RUN) typecheck
test:
	$(NODE_RUN) test
build:
	$(NODE_RUN) build
endif

ifeq ($(UNIT_LANG),python)
.PHONY: install lint test
install:
	$(PY_FETCH) sync --frozen
lint:
	$(PY_RUN) run ruff check .
test:
	$(PY_RUN) run pytest
endif
