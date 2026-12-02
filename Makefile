VENV := .venv
PY := $(VENV)/bin/python
STAMP := $(VENV)/.installed

.PHONY: venv test lint fmt clean deploy-config

venv: $(STAMP)

$(STAMP): pyproject.toml
	python3 -m venv $(VENV)
	$(PY) -m pip install -q -U pip
	$(PY) -m pip install -q -e '.[dev]'
	touch $(STAMP)

test: venv
	$(PY) -m pytest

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
