VENV := .venv
PY := $(VENV)/bin/python
STAMP := $(VENV)/.installed

.PHONY: venv test test-js lint fmt clean deploy-config

venv: $(STAMP)

$(STAMP): pyproject.toml
	python3 -m venv $(VENV)
	$(PY) -m pip install -q -U pip
	$(PY) -m pip install -q -e '.[dev]'
	touch $(STAMP)

test: venv
	$(PY) -m pytest

# The Pages board's live layer (scripts/pages_live.mjs), on the system's Node.
test-js:
	node --test tests/test_pages_live.mjs

lint: venv
	$(VENV)/bin/ruff check .
	$(VENV)/bin/ruff format --check .

fmt: venv
	$(VENV)/bin/ruff check --fix .
	$(VENV)/bin/ruff format .

# Render deploy/jingles.env into deploy/generated/ (client-side only; applies nothing).
deploy-config: venv
	PYTHON=$(abspath $(PY)) deploy/configure.sh

clean:
	rm -rf $(VENV) .pytest_cache .ruff_cache
