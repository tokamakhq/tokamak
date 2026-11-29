ARG VERSION_TAG=dev

# Builder pinned by tag and multi-arch index digest to a supported, patched Go
# release. Keep it equal to the `toolchain` line of the module go.mod files and
# move both together (docs/reviews/go-rust-dependency-audit-2026-10-15.md).
FROM golang:1.26.11-bookworm@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 AS builder
ARG VERSION_TAG
# Force module mode so a leaked tokamak-services/services/go.work from the build context
# can't pull in absent workspace modules.
ENV GOWORK=off

WORKDIR /src/services

# Copy the three peer modules. No go.work needed — core/go.mod carries
# `replace tokamak/contract => ../contract`, so the cross-module dep
# resolves by filesystem path inside the build context.
# (tokamak-services/services/go.work is gitignored anyway.)
COPY tokamak-services/services/contract ./contract
COPY tokamak-services/services/tools ./tools
COPY tokamak-services/services/core ./core
RUN cd core && go mod download

RUN cd core && CGO_ENABLED=0 GOOS=linux go build \
    -ldflags="-X tokamak/core/internal/config.Version=${VERSION_TAG}" \
    -o /out/core ./cmd/core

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
RUN mkdir -p /app/.cache /app/data/usage-journal && \
    chown appuser:appuser /app/.cache /app/data/usage-journal
COPY --from=builder /out/core /app/core
COPY --from=builder /src/services/core/migrations /app/migrations
COPY --from=builder /src/services/core/swagger /app/docs/swagger
USER appuser
ENTRYPOINT ["/app/core"]
