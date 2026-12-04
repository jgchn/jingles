VENV := .venv
PY := $(VENV)/bin/python
STAMP := $(VENV)/.installed

.PHONY: venv test test-agents test-js lint fmt clean deploy-config go-test go-vet go-fmt-check

venv: $(STAMP)

$(STAMP): pyproject.toml
	python3 -m venv $(VENV)
	$(PY) -m pip install -q -U pip
	$(PY) -m pip install -q -e '.[dev]'
	touch $(STAMP)

test: venv
	$(PY) -m pytest

# The script agents' code files in config/agents/ (assigner.py, ci_approver.py). They use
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

clean:
	rm -rf $(VENV) .pytest_cache .ruff_cache
