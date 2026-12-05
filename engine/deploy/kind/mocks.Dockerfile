# The kind end-to-end job's mock connections (mocks.yaml), fakegithub and fakeslack, on
# the adapter runtime image for the git that fakegithub serves its repo with (git
# http-backend). scripts/kind-e2e.sh builds both static on the host, with its Go caches,
# into the context; it loads this image into kind with the runtime image, whose layers it
# shares, so it adds only the two binaries.
ARG RUNTIME_IMAGE
FROM ${RUNTIME_IMAGE}
COPY fakegithub fakeslack /usr/local/bin/
ENTRYPOINT []
