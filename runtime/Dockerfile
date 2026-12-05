# The adapter runtime image: the Go toolchain and the supervisor, which builds and runs one
# connection's adapter from its ConfigMap (runtime/supervisor). Built with the repo root as
# its context (`-f runtime/Dockerfile`), of which it copies only adapterkit/ and runtime/.
# It holds no adapter code, so it changes only when Go, the supervisor, or the adapterkit
# packages the supervisor imports (rpc's InterfaceVersion) do.
#
# Go matches engine/Dockerfile's, so adapters build with the toolchain the controller's
# tests use; GOTOOLCHAIN=local, no toolchain downloads. The cluster may run the container
# as any non-root UID in GID 0, so HOME is owned by group 0 and group-writable; the build
# and module caches live on the PVC (JINGLES_RUNTIME_CACHE). Build for the cluster with
# `--platform linux/amd64`.

FROM docker.io/library/golang:1.27.2-trixie AS go
ENV GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0 GOFLAGS=-trimpath

# The supervisor, static. It imports no third-party module, so it needs no downloads.
FROM go AS bin
WORKDIR /src/runtime
COPY adapterkit ../adapterkit
COPY runtime/go.mod ./
COPY runtime/cmd ./cmd
COPY runtime/supervisor ./supervisor
RUN go build -ldflags="-s -w" -o /out/jingles-adapter-runtime ./cmd/jingles-adapter-runtime

FROM go
COPY --from=bin /out/jingles-adapter-runtime /usr/local/bin/jingles-adapter-runtime
# Non-root user; any UID in group 0 can write HOME.
RUN useradd --uid 1001 --gid 0 --home-dir /home/jingles --create-home --shell /bin/bash jingles \
    && chmod -R g=u /home/jingles
ENV HOME=/home/jingles GOPATH=/home/jingles/go
USER 1001
WORKDIR /home/jingles
ENTRYPOINT ["jingles-adapter-runtime"]
