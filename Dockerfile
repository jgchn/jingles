# One image for the jingles controller, the agent Jobs, and the sandbox Jobs (CONTRACT.md, deploy).
#
# Toolchains match the reviewed repos so tests run offline in the sandbox:
#   Go 1.27.2         inference-sim/go.mod (`go 1.27.2`); GOTOOLCHAIN=local, no toolchain downloads
#   golangci-lint     v2.14.0 built from source with that Go, as inference-sim's CI does
#   Python 3.12       blis-config-search CI; repo test deps in deploy/image/requirements-repos.txt
#   Node 22           the web tests of accuracy-dashboard and blis-config-search; also runs Claude Code
#
# OpenShift runs the container with an arbitrary UID in GID 0, so every path the tools write is
# owned by group 0 and group-writable. Build for the cluster with `--platform linux/amd64`.

FROM docker.io/library/golang:1.27.2-trixie AS go
ARG GOLANGCI_LINT_VERSION=v2.14.0
RUN GOBIN=/out GOTOOLCHAIN=local CGO_ENABLED=0 \
        go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION} \
    && /out/golangci-lint version

FROM docker.io/library/node:22.23.5-trixie-slim AS node

FROM docker.io/library/python:3.12.16-slim-trixie

ARG GH_VERSION=2.103.3
ARG CLAUDE_CODE_VERSION=2.1.334

# gcc and libc6-dev: cgo, which `go test -race` needs. make: the repos' Makefiles.
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates curl git gcc libc6-dev make openssh-client \
    && rm -rf /var/lib/apt/lists/*

# gh CLI from the release tarball, verified against the release's checksums file.
RUN set -eux; \
    arch="$(dpkg --print-architecture)"; \
    tarball="gh_${GH_VERSION}_linux_${arch}.tar.gz"; \
    base="https://github.com/cli/cli/releases/download/v${GH_VERSION}"; \
    cd /tmp; \
    curl -fsSLO "${base}/${tarball}"; \
    curl -fsSL "${base}/gh_${GH_VERSION}_checksums.txt" | grep " ${tarball}\$" | sha256sum -c -; \
    tar -xzf "${tarball}"; \
    install -m 0755 "gh_${GH_VERSION}_linux_${arch}/bin/gh" /usr/local/bin/gh; \
    rm -rf /tmp/gh_*; \
    gh --version

COPY --from=go /usr/local/go /usr/local/go
COPY --from=go /out/golangci-lint /usr/local/bin/golangci-lint
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
    && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
    && node --version && npm --version

# Claude Code, pinned; the agent pods never update it in place.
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

# Test dependencies of accuracy-dashboard and blis-config-search, hash-checked, then the
# jingles package with its dependencies pinned by constraints.txt.
COPY deploy/image/requirements-repos.txt deploy/image/constraints.txt /tmp/pip/
RUN pip install --require-hashes -r /tmp/pip/requirements-repos.txt
COPY pyproject.toml README.md /src/jingles/
COPY src /src/jingles/src
RUN pip install -c /tmp/pip/constraints.txt /src/jingles \
    && pip check \
    && rm -rf /tmp/pip /src/jingles \
    && command -v jingles-controller jingles-agent-run sandbox-run

# Non-root user; any UID in group 0 can write HOME (agent pods mount an emptyDir over it).
RUN useradd --uid 1001 --gid 0 --home-dir /home/jingles --create-home --shell /bin/bash jingles \
    && mkdir -p /home/jingles/go /data /etc/jingles \
    && chown -R 1001:0 /home/jingles /data \
    && chmod -R g=u /home/jingles /data

USER 1001
WORKDIR /home/jingles
CMD ["jingles-controller"]
