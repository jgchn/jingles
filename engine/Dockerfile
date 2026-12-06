# One image for the Go controller, run pods and their LLM sidecar, and the sandbox,
# deps, copy, and verify Jobs (images.agent and images.sandbox). Built with the repo root
# as its context (`-f engine/Dockerfile`), of which it copies only adapterkit/ and engine/.
# They lay out as in the repo, so engine/go.mod's replace of adapterkit resolves.
#
# Toolchains match the reviewed repos so their tests run offline in the sandbox:
#   Go 1.27.2         inference-sim/go.mod (`go 1.27.2`); GOTOOLCHAIN=local, no toolchain downloads
#   golangci-lint     v2.14.0 built from source with that Go, as inference-sim's CI does
#   Python 3.12       blis-config-search CI, its test deps from engine/deploy/image/requirements-repos.txt;
#                     also runs the script agents (config/agents/*.py, stdlib only)
#   Node 22           the web tests of accuracy-dashboard and blis-config-search; also runs Claude Code
#
# The cluster may run the container as any non-root UID in GID 0, so every path the tools write is
# owned by group 0 and group-writable. Build for the cluster with `--platform linux/amd64`.
#
# Layers are ordered for the cache, so a change to the engine's code rebuilds only what it
# must. The `base` stage holds the toolchains and pinned packages and depends on nothing but
# their versions and engine/deploy/image/; the engine's binaries go on top of it in the last
# layer. They compile against a Go build cache of the standard library and the third-party
# packages they import (`deps`), which is rebuilt only when that list of packages, go.sum,
# or Go itself changes, so a code change compiles only the engine's and adapterkit's
# packages.

FROM docker.io/library/golang:1.27.2-trixie AS go
ENV GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0 GOFLAGS=-trimpath
WORKDIR /src/engine

# golangci-lint, built with its caches mounted so they stay out of the layer.
FROM go AS golangci-lint
ARG GOLANGCI_LINT_VERSION=v2.14.0
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod \
    GOBIN=/out go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION} \
    && /out/golangci-lint version

FROM go AS modules
RUN go build std
COPY adapterkit/go.mod adapterkit/go.sum ../adapterkit/
COPY engine/go.mod engine/go.sum ./
RUN go mod download

# The third-party packages the binaries import, not adapterkit's own (a replaced module).
# COPY --from is cached by content, so `deps` below is reused for as long as this list
# stays the same, whatever the code change.
FROM modules AS deps-list
COPY adapterkit ../adapterkit
COPY engine/cmd ./cmd
COPY engine/internal ./internal
RUN go list -deps -f '{{if and .Module (not .Module.Main) (not .Module.Replace)}}{{.ImportPath}}{{end}}' ./cmd/... \
    | grep . > /deps.txt

FROM modules AS deps
COPY --from=deps-list /deps.txt /deps.txt
RUN xargs go build < /deps.txt

# The engine's binaries, static. The build cache is mounted from `deps` and what this run
# adds to it is discarded, so the layer holds only the binaries.
FROM modules AS bin
COPY adapterkit ../adapterkit
COPY engine/cmd ./cmd
COPY engine/internal ./internal
RUN --mount=type=bind,from=deps,source=/root/.cache/go-build,target=/root/.cache/go-build,rw \
    GOBIN=/out/bin go install -ldflags="-s -w" ./cmd/... \
    && ls /out/bin

FROM docker.io/library/node:22.23.5-trixie-slim AS node

FROM docker.io/library/python:3.12.16-slim-trixie AS base

ARG CLAUDE_CODE_VERSION=2.1.334

# git: mirrors, worktrees, and pushes. gcc and libc6-dev: cgo, which `go test -race`
# needs. make: the repos' Makefiles. No gh: agents reach GitHub only through api-proxy.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git gcc libc6-dev make \
    && rm -rf /var/lib/apt/lists/*

COPY --from=go /usr/local/go /usr/local/go
COPY --from=golangci-lint /out/golangci-lint /usr/local/bin/golangci-lint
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
COPY engine/deploy/image/requirements-repos.txt /tmp/pip/
RUN pip install --require-hashes -r /tmp/pip/requirements-repos.txt && rm -rf /tmp/pip

# Non-root user; any UID in group 0 can write HOME (run pods mount an emptyDir over it).
RUN useradd --uid 1001 --gid 0 --home-dir /home/jingles --create-home --shell /bin/bash jingles \
    && mkdir -p /home/jingles/go /data /etc/jingles \
    && chown -R 1001:0 /home/jingles /data \
    && chmod -R g=u /home/jingles /data

FROM base
COPY --from=bin /out/bin/ /usr/local/bin/
RUN command -v jingles-controller jingles-agent-run jingles-save jingles-gh jingles-gh-get jingles-git \
        jingles-push sandbox-run jingles-llm-proxy jingles-npm-lock

USER 1001
WORKDIR /home/jingles
CMD ["jingles-controller"]
