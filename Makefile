VENV := .venv
PY := $(VENV)/bin/python
STAMP := $(VENV)/.installed

.PHONY: venv test test-agents lint fmt clean go-test go-vet go-fmt-check \
	engine-deploy-config engine-image engine-image-check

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

# Every Go module: adapterkit/, what the engine and adapters share, and the engine in
# engine/. Each is checked against its own go.mod (GOWORK=off), as its image builds it;
# the root go.work is for editors.
GO_MODULES := adapterkit engine

go-test:
	@set -e; for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && GOWORK=off go test ./...); done

go-vet:
	@set -e; for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && GOWORK=off go vet ./...); done

go-fmt-check:
	@out="$$(gofmt -l $(GO_MODULES))"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# Render engine/deploy/jingles.env into engine/deploy/generated/ (client-side only;
# applies nothing). engine/deploy/README.md says what to apply when.
engine-deploy-config:
	cd engine && go run ./deploy/configure

# Build the Go engine's image for this machine, and check it as the cluster runs pods.
# DOCKER=podman to use podman. CI builds and checks it for linux/amd64 (image.yml).
DOCKER ?= docker
ENGINE_IMAGE ?= jingles-engine:local

engine-image:
	$(DOCKER) build -t $(ENGINE_IMAGE) -f engine/Dockerfile .

engine-image-check: engine-image
	DOCKER=$(DOCKER) scripts/engine-image-check.sh $(ENGINE_IMAGE)

clean:
	rm -rf $(VENV) .pytest_cache .ruff_cache
