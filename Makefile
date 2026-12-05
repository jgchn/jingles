VENV := .venv
PY := $(VENV)/bin/python
STAMP := $(VENV)/.installed

.PHONY: venv test test-agents test-js lint fmt clean deploy-config go-test go-vet go-fmt-check \
	engine-deploy-config engine-image engine-image-check

venv: $(STAMP)

$(STAMP): pyproject.toml
	python3 -m venv $(VENV)
	$(PY) -m pip install -q -U pip
	$(PY) -m pip install -q -e '.[dev]'
	touch $(STAMP)

test: venv
	$(PY) -m pytest

# The script agents' code files in config/agents/ (assigner.py, ci_approver.py, handoff.py). They use
# only the standard library, so their tests skip the jingles package's conftest.
test-agents: venv
	$(PY) -m pytest tests/agents --confcutdir=tests/agents

# The Pages board's live layer (scripts/pages_live.mjs), on the system's Node.
test-js:
	node --test tests/test_pages_live.mjs

lint: venv
	$(VENV)/bin/ruff check .
	$(VENV)/bin/ruff format --check .

fmt: venv
	$(VENV)/bin/ruff check --fix .
	$(VENV)/bin/ruff format .

# The Go engine in engine/, its own module.
go-test:
	cd engine && go test ./...

go-vet:
	cd engine && go vet ./...

go-fmt-check:
	@out="$$(gofmt -l engine)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# Render deploy/jingles.env into deploy/generated/ (client-side only; applies nothing).
deploy-config: venv
	PYTHON=$(abspath $(PY)) deploy/configure.sh

# Render engine/deploy/jingles.env into engine/deploy/generated/ for the Go controller
# (client-side only; applies nothing). engine/deploy/README.md says what to apply when.
engine-deploy-config:
	cd engine && go run ./deploy/configure

# Build the Go engine's image for this machine, and check it as the cluster runs pods.
# DOCKER=podman to use podman. CI builds and checks it for linux/amd64 (image.yml).
DOCKER ?= docker
ENGINE_IMAGE ?= jingles-engine:local

engine-image:
	$(DOCKER) build -t $(ENGINE_IMAGE) engine

engine-image-check: engine-image
	DOCKER=$(DOCKER) scripts/engine-image-check.sh $(ENGINE_IMAGE)

clean:
	rm -rf $(VENV) .pytest_cache .ruff_cache
