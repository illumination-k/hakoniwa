# syntax=docker/dockerfile:1
# Targets: agent (hk-agent, copied into every sandbox by an init container, and run
# as it is by janitors), sandbox (what commands run in) and server (the default).
FROM golang:1.27.5-bookworm AS build
WORKDIR /src
COPY go.mod go.sum go.work ./
COPY archive/go.mod archive/go.sum ./archive/
COPY workspace/go.mod workspace/go.sum ./workspace/
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/hakoniwa ./cmd/hk-agent

# Not scratch: a janitor uploads over HTTPS and needs the CA certificates.
FROM gcr.io/distroless/static-debian12:nonroot AS agent
COPY --from=build /out/hk-agent /hk-agent
ENTRYPOINT ["/hk-agent"]

# Any image will do in its place. Pods run it as user 1000 with a read-only
# root filesystem; hk-agent is not part of it.
FROM debian:bookworm-slim AS sandbox
RUN apt-get update \
  && apt-get install -y --no-install-recommends bash ca-certificates coreutils curl git \
  && rm -rf /var/lib/apt/lists/* \
  && useradd --uid 1000 --home-dir /workspace --no-create-home --shell /bin/bash sandbox
USER 1000:1000

FROM gcr.io/distroless/static-debian12:nonroot AS server
COPY --from=build /out/hakoniwa /hakoniwa
ENTRYPOINT ["/hakoniwa"]
