ARG VERSION_TAG=dev

# Builder pinned by tag and multi-arch index digest to a supported, patched Go
# release. Keep it equal to the `toolchain` line of the module go.mod files and
# move both together (docs/reviews/go-rust-dependency-audit-2026-10-15.md).
FROM golang:1.26.11-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS builder
ARG VERSION_TAG
# Force module mode so a leaked tokamak-services/services/go.work from the build context
# can't pull in absent workspace modules.
ENV GOWORK=off

WORKDIR /src/services

COPY tokamak-services/services/contract ./contract
COPY tokamak-services/services/gateway ./gateway
RUN cd gateway && go mod download

RUN cd gateway && CGO_ENABLED=0 GOOS=linux go build \
    -o /out/gateway ./cmd/gateway

FROM debian:bookworm-slim
ARG TOKAMAK_SETTINGS_PROFILE=
ARG VERSION_TAG
ENV TOKAMAK_SETTINGS_PROFILE=${TOKAMAK_SETTINGS_PROFILE}
ENV TOKAMAK_IMAGE_VERSION=${VERSION_TAG}

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*
RUN useradd --system --home /app --no-create-home --uid 10001 appuser
WORKDIR /app
RUN mkdir -p /app/.cache && chown appuser:appuser /app/.cache
COPY --from=builder /out/gateway /app/gateway
USER appuser
ENTRYPOINT ["/app/gateway"]
