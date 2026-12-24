# syntax=docker/dockerfile:1
# Multi-stage build: static binaries on a distroless, non-root base image. Both images are pinned by
# digest, so a build cannot take anything else under the same name (docs/05 §4.1).
FROM golang:1.26.12-bookworm@sha256:d82c8c8dab5c865232fec0667bc1d1e7796800739ec1cac0c9ba88dd744adeb0 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/platform ./cmd/signer ./cmd/relaysim ./cmd/schemesim ./cmd/pixsim ./cmd/devpki ./cmd/tapsim

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS base

# The sandbox (docker-compose.yml) also has the simulators of the card host, the bank and a relay, and
# the tool that makes its test keys.
FROM base AS sandbox
COPY --from=build /out/ /usr/local/bin/
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/platform"]
CMD ["serve"]

# The release: the platform and the signer, nothing else.
FROM base
COPY --from=build /out/platform /out/signer /usr/local/bin/
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/platform"]
CMD ["serve"]
