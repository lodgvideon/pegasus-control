# syntax=docker/dockerfile:1

# ---- build stage -----------------------------------------------------------
# Pure-Go build (CGO_ENABLED=0) so the binary is fully static and can run in a
# scratch image. modernc.org/sqlite is pure Go, so no C toolchain is needed.
FROM golang:1.26 AS build
WORKDIR /src

# Cache module downloads independently of source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath -ldflags="-s -w" \
    -o /out/pegasus-ctl ./cmd/pegasus-ctl

# ---- runtime stage ---------------------------------------------------------
# scratch: nothing but the static binary. ca-certificates is copied in case a
# co-located pegasus binary needs to dial HTTPS targets.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/pegasus-ctl /pegasus-ctl

WORKDIR /data
EXPOSE 8080

# NOTE: runs as root for a frictionless quickstart. For production, add a
# non-root user and ensure the /data volume is writable by it.
ENTRYPOINT ["/pegasus-ctl"]
CMD ["-addr=:8080", "-db=/data/pegasus-control.db"]
