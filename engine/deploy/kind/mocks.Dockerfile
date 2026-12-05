# The kind end-to-end job's mock connections (mocks.yaml), fakegithub and fakeslack,
# built in and run from the adapter runtime image, which has Go and the git that
# fakegithub serves its repo with (git http-backend). scripts/kind-e2e.sh builds it from
# a copy of adapterkit/, adapters/github/, and adapters/slack/ as the context.
ARG RUNTIME_IMAGE
FROM ${RUNTIME_IMAGE}
COPY --chown=1001:0 . /home/jingles/src
RUN cd /home/jingles/src/adapters/github && go build -o /home/jingles/bin/fakegithub ./cmd/fakegithub \
    && cd ../slack && go build -o /home/jingles/bin/fakeslack ./cmd/fakeslack \
    && go clean -cache -modcache && rm -rf /home/jingles/src
ENV PATH=/home/jingles/bin:$PATH
ENTRYPOINT []
