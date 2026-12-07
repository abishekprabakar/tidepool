# syntax=docker/dockerfile:1
#
# Images for tidepool. One file, several targets:
#
#   worker       Verilator, a C++ compiler and the tidepool binary; runs simulations
#   coordinator  the tidepool binary on a minimal base; coordinator and CLI
#   dev          the worker's toolchain plus Go; runs the test suite
#
# The worker image deliberately does not contain the design or the
# testbenches. Those are mounted at /work. If RTL were baked in, every RTL edit
# would produce a new image, and because the image digest is part of the
# result cache key, every cached result would be thrown away.
#
# Every base image is pinned by digest, so a rebuild next month gets the same
# simulator and compiler. docker/images.lock.yaml records what each digest is;
# docker/pins_test.go fails if this file and the lock disagree.

ARG GO_IMAGE=golang:1.27.2-bookworm@sha256:5cf287a799e6b94384bad13d16b14904c531f51ba65792237e122ce42b392f61
ARG VERILATOR_IMAGE=verilator/verilator:v5.052@sha256:a5b73e2fce0b2c483396f3800940f33b6faa802331a061c21694dd27b7352120
ARG DEBIAN_IMAGE=debian:12.15-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# ---------------------------------------------------------------- build
# Compiles the tidepool binary. Nothing from this stage but the binary (and,
# for the dev stage, the Go toolchain) reaches the final images.
FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /out/tidepool ./cmd/tidepool

# ---------------------------------------------------------------- worker
# What runs simulations. The base image's entrypoint (a wrapper around the
# verilator command) is replaced by tidepool. It runs as an unprivileged
# user; /build and /out exist with that owner so that volumes mounted there
# are writable.
FROM ${VERILATOR_IMAGE} AS worker
RUN useradd --system --uid 10001 --create-home tidepool \
 && mkdir -p /build /out \
 && chown tidepool /build /out
COPY --from=build /out/tidepool /usr/local/bin/tidepool
ENV TIDEPOOL_ROOT=/work \
    TIDEPOOL_BUILD_DIR=/build \
    TIDEPOOL_OUT_DIR=/out
USER tidepool
WORKDIR /work
ENTRYPOINT ["tidepool"]

# ---------------------------------------------------------------- coordinator
# The coordinator and the command-line client need only the binary. No
# simulator, no compiler.
FROM ${DEBIAN_IMAGE} AS coordinator
RUN useradd --system --uid 10001 --no-create-home tidepool \
 && mkdir -p /var/lib/tidepool/logs /work \
 && chown tidepool /var/lib/tidepool/logs
COPY --from=build /out/tidepool /usr/local/bin/tidepool
ENV TIDEPOOL_ROOT=/work \
    TIDEPOOL_LOG_DIR=/var/lib/tidepool/logs \
    TIDEPOOL_LISTEN=:8080
USER tidepool
WORKDIR /work
EXPOSE 8080
ENTRYPOINT ["tidepool"]
CMD ["coordinator"]

# ---------------------------------------------------------------- dev
# The worker's toolchain plus Go, for running the test suite (including the
# tests that need Verilator) in the same environment the workers use.
FROM ${VERILATOR_IMAGE} AS dev
COPY --from=build /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:${PATH} \
    GOPATH=/go \
    GOCACHE=/go/build-cache \
    GOFLAGS=-buildvcs=false
WORKDIR /src
ENTRYPOINT []
CMD ["go", "test", "./..."]
