# One image for the Go controller, run pods and their LLM sidecar, and the sandbox,
# deps, copy, and verify Jobs (images.agent and images.sandbox). Built from engine/ as
# its context: nothing of the Python controller goes in, since its entry points share
# names with these binaries.
#
# Toolchains match the reviewed repos so their tests run offline in the sandbox:
#   Go 1.27.2         inference-sim/go.mod (`go 1.27.2`); GOTOOLCHAIN=local, no toolchain downloads
#   golangci-lint     v2.14.0 built from source with that Go, as inference-sim's CI does
#   Python 3.12       blis-config-search CI, its test deps from deploy/image/requirements-repos.txt;
#                     also runs the script agents (config/agents/*.py, stdlib only)
#   Node 22           the web tests of accuracy-dashboard and blis-config-search; also runs Claude Code
#
# OpenShift runs the container with an arbitrary UID in GID 0, so every path the tools write is
# owned by group 0 and group-writable. Build for the cluster with `--platform linux/amd64`.

FROM docker.io/library/golang:1.27.2-trixie AS go
ARG GOLANGCI_LINT_VERSION=v2.14.0
ENV GOTOOLCHAIN=local CGO_ENABLED=0
RUN GOBIN=/out go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION} \
    && /out/golangci-lint version
# The engine's binaries, static. Modules first, so a code change reuses their layer.
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN GOBIN=/out/bin go install -trimpath -ldflags="-s -w" ./cmd/... \
    && ls /out/bin

FROM docker.io/library/node:22.23.5-trixie-slim AS node

FROM docker.io/library/python:3.12.16-slim-trixie

ARG CLAUDE_CODE_VERSION=2.1.334

# git: mirrors, worktrees, and pushes. gcc and libc6-dev: cgo, which `go test -race`
# needs. make: the repos' Makefiles. No gh: agents reach GitHub only through api-proxy.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git gcc libc6-dev make \
    && rm -rf /var/lib/apt/lists/*

COPY --from=go /usr/local/go /usr/local/go
COPY --from=go /out/golangci-lint /usr/local/bin/golangci-lint
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
    && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
    && node --version && npm --version

# Claude Code, pinned; run pods never update it in place.
RUN npm install -g --no-fund --no-audit "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
    && npm cache clean --force \
    && claude --version

ENV PATH=/usr/local/go/bin:${PATH} \
    GOTOOLCHAIN=local \
    GOPATH=/home/jingles/go \
    HOME=/home/jingles \
    DISABLE_AUTOUPDATER=1 \
    CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 \
    PIP_NO_CACHE_DIR=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1

# Test dependencies of accuracy-dashboard and blis-config-search, hash-checked.
COPY deploy/image/requirements-repos.txt /tmp/pip/
RUN pip install --require-hashes -r /tmp/pip/requirements-repos.txt && rm -rf /tmp/pip

COPY --from=go /out/bin/ /usr/local/bin/
RUN command -v jingles-controller jingles-agent-run jingles-gh jingles-gh-get jingles-git \
        jingles-push sandbox-run jingles-llm-proxy jingles-npm-lock jingles-import \
    && ! python3 -c "import jingles" 2>/dev/null

# Non-root user; any UID in group 0 can write HOME (run pods mount an emptyDir over it).
RUN useradd --uid 1001 --gid 0 --home-dir /home/jingles --create-home --shell /bin/bash jingles \
    && mkdir -p /home/jingles/go /data /etc/jingles \
    && chown -R 1001:0 /home/jingles /data \
    && chmod -R g=u /home/jingles /data

USER 1001
WORKDIR /home/jingles
CMD ["jingles-controller"]
