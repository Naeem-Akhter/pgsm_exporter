# Multi-stage build: compile in the full Go image, ship only the binary.

# --- build stage ------------------------------------------------------
FROM golang:1.27 AS build
WORKDIR /src

# Download modules in their own layer, so editing source code does not
# re-download dependencies on every build.
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
# CGO_ENABLED=0: a fully static binary that needs no C library at runtime.
# -trimpath: no local file paths in the binary. -s -w: drop debug symbols.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
        -o /out/pgsm_exporter ./cmd/pgsm_exporter

# --- runtime stage ----------------------------------------------------
# distroless/static: no shell or package manager, just CA certificates,
# timezone data and a non-root user (uid 65532).
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/pgsm_exporter /pgsm_exporter
USER nonroot:nonroot
EXPOSE 9188
ENTRYPOINT ["/pgsm_exporter"]
