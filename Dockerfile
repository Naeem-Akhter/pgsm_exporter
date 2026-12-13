# Multi-stage build: compile in the full Go image, ship only the binary.

# --- build stage ------------------------------------------------------
# The full version, at least the one in go.mod: with a floating tag, a
# machine that cached an older patch release fails the build.
FROM golang:1.27.5 AS build
WORKDIR /src

# Download modules in their own layer, so editing source code does not
# re-download dependencies on every build.
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
# Version and git revision for --version and pgsm_exporter_build_info.
# .git is not in the build context, so Go cannot read the revision
# itself; pass both in, e.g.
#   docker build --build-arg VERSION=0.1.0 --build-arg REVISION=$(git rev-parse HEAD) .
ARG VERSION=dev
ARG REVISION=""
# CGO_ENABLED=0: a fully static binary that needs no C library at runtime.
# -trimpath: no local file paths in the binary. -s -w: drop debug symbols.
# -X sets a string variable in a package at link time.
RUN CGO_ENABLED=0 go build -trimpath \
        -ldflags="-s -w \
          -X github.com/prometheus/common/version.Version=${VERSION} \
          -X github.com/prometheus/common/version.Revision=${REVISION}" \
        -o /out/pgsm_exporter ./cmd/pgsm_exporter

# --- runtime stage ----------------------------------------------------
# distroless/static: no shell or package manager, just CA certificates,
# timezone data and a non-root user (uid 65532).
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/pgsm_exporter /pgsm_exporter
USER nonroot:nonroot
EXPOSE 9188
ENTRYPOINT ["/pgsm_exporter"]
