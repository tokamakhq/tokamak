# Dev-only image for tests/cmd/usagestub — a deterministic OpenAI-shaped
# upstream (fixed token usage, one always-failing model) so a local stack can
# run PRICED inference through the credit gate without a real provider key.
# Consumed only by compose.billing-dev.yml; never published.
# Builder pinned by tag and multi-arch index digest to a supported, patched Go
# release. Keep it equal to the `toolchain` line of the module go.mod files and
# move both together (docs/reviews/go-rust-dependency-audit-2026-10-15.md).
FROM golang:1.26.11-bookworm@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 AS builder
ENV GOWORK=off
WORKDIR /src/tests
COPY tokamak-services/tests/go.mod tokamak-services/tests/go.sum ./
RUN go mod download
COPY tokamak-services/tests/cmd/usagestub ./cmd/usagestub
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/usagestub ./cmd/usagestub

FROM debian:bookworm-slim
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*
RUN useradd --system --home /app --no-create-home --uid 10001 appuser
WORKDIR /app
COPY --from=builder /out/usagestub /app/usagestub
USER appuser
ENTRYPOINT ["/app/usagestub"]
