VENV := .venv
PY := $(VENV)/bin/python
STAMP := $(VENV)/.installed

.PHONY: venv test test-agents lint fmt clean go-test go-vet go-fmt-check go-deps-check adapter-test \
	engine-deploy-config engine-image engine-image-check runtime-image runtime-image-check

venv: $(STAMP)

# Only the dev tools (pyproject.toml's dev group): the script agents need nothing else.
$(STAMP): pyproject.toml
	python3 -m venv $(VENV)
	$(PY) -m pip install -q -U pip
	$(PY) -m pip install -q --group dev
	touch $(STAMP)

test: go-test test-agents

# The script agents' code files in config/agents/ (assigner.py, ci_approver.py, handoff.py),
# on the standard library only.
test-agents: venv
	$(PY) -m pytest

lint: venv
	$(VENV)/bin/ruff check .
	$(VENV)/bin/ruff format --check .

fmt: venv
	$(VENV)/bin/ruff check --fix .
	$(VENV)/bin/ruff format .

# Every Go module: adapterkit/, what the engine and adapters share; each adapter in
# adapters/, with its tests behind the engine (adapters/<name>/enginetest, on
# engine/harness); the engine in engine/, with its tests that run adapters (engine/adaptertests)
# and the renderer, which checks config.yaml with every adapter (engine/deploy/configure);
# and the adapter runtime's supervisor in runtime/. Each is checked against its own go.mod
# (GOWORK=off), as its image builds it; the root go.work is for editors.
GO_MODULES := adapterkit adapters/github adapters/jingles adapters/schedule adapters/slack \
	adapters/github/enginetest adapters/jingles/enginetest adapters/schedule/enginetest adapters/slack/enginetest \
	engine engine/adaptertests engine/deploy/configure runtime

# go-test also checks the boundaries between modules (scripts/go-deps-check.sh): an
# adapter imports only adapterkit, and the engine's binaries link no adapter.
go-test: go-deps-check
	@set -e; for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && GOWORK=off go test ./...); done

go-vet:
	@set -e; for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && GOWORK=off go vet ./...); done

go-deps-check:
	scripts/go-deps-check.sh

# One adapter's module, as CI checks it on a change under adapters/<name>: gofmt, vet,
# and its tests, which are its unit tests and its conformance suite (adapterkit/conformance)
# against its mock connection, then its engine tests (adapters/<name>/enginetest) if it
# has them; then the module boundaries. make adapter-test ADAPTER=github
ADAPTERS := $(notdir $(patsubst %/,%,$(wildcard adapters/*/)))

adapter-test:
	@if [ -z "$(ADAPTER)" ] || [ ! -f adapters/$(ADAPTER)/go.mod ]; then \
		echo "usage: make adapter-test ADAPTER=<name>, one of: $(ADAPTERS)"; exit 2; fi
	@out="$$(gofmt -l adapters/$(ADAPTER))"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	cd adapters/$(ADAPTER) && GOWORK=off go vet ./... && GOWORK=off go test ./...
	@if [ -f adapters/$(ADAPTER)/enginetest/go.mod ]; then \
		cd adapters/$(ADAPTER)/enginetest && GOWORK=off go vet ./... && GOWORK=off go test ./...; fi
	scripts/go-deps-check.sh

go-fmt-check:
	@out="$$(gofmt -l $(GO_MODULES))"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# Render engine/deploy/jingles.env into engine/deploy/generated/ (client-side only;
# applies nothing). engine/deploy/README.md says what to apply when. The renderer is its
# own module, which links every adapter to check config.yaml, so the engine links none.
engine-deploy-config:
	cd engine/deploy/configure && GOWORK=off go build -o ../../configure .
	cd engine && ./configure

# Build the Go engine's image for this machine, and check it as the cluster runs pods.
# DOCKER=podman to use podman. CI builds and checks it for linux/amd64 (image.yml).
DOCKER ?= docker
ENGINE_IMAGE ?= jingles-engine:local

engine-image:
	$(DOCKER) build -t $(ENGINE_IMAGE) -f engine/Dockerfile .

engine-image-check: engine-image
	DOCKER=$(DOCKER) scripts/engine-image-check.sh $(ENGINE_IMAGE)

# Build the adapter runtime's image (the Go toolchain and the supervisor), and check that
# it builds and runs an adapter as the cluster runs adapter pods.
RUNTIME_IMAGE ?= jingles-adapter-runtime:local

runtime-image:
	$(DOCKER) build -t $(RUNTIME_IMAGE) -f runtime/Dockerfile .

runtime-image-check: runtime-image
	DOCKER=$(DOCKER) scripts/runtime-image-check.sh $(RUNTIME_IMAGE)

clean:
	rm -rf $(VENV) .pytest_cache .ruff_cache
