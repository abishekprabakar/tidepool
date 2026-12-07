# syntax=docker/dockerfile:1
#
# Image for running simulations: Verilator, a C++ compiler and the tidepool
# binary.
#
# The image deliberately does not contain the design or the testbenches. Those
# are mounted at /work. If RTL were baked in, every RTL edit would produce a new
# image, and because the image digest is part of the result cache key, every
# cached result would be thrown away.
#
# Both base images are pinned by digest, so a rebuild next month gets the same
# simulator and compiler. docker/images.lock.yaml records what each digest is;
# docker/pins_test.go fails if this file and the lock disagree.

ARG GO_IMAGE=golang:1.27.2-bookworm@sha256:5cf287a799e6b94384bad13d16b14904c531f51ba65792237e122ce42b392f61
ARG VERILATOR_IMAGE=verilator/verilator:v5.052@sha256:a5b73e2fce0b2c483396f3800940f33b6faa802331a061c21694dd27b7352120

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
# verilator command) is replaced by tidepool.
FROM ${VERILATOR_IMAGE} AS worker
COPY --from=build /out/tidepool /usr/local/bin/tidepool
ENV TIDEPOOL_ROOT=/work \
    TIDEPOOL_BUILD_DIR=/build \
    TIDEPOOL_OUT_DIR=/out
WORKDIR /work
ENTRYPOINT ["tidepool"]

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
