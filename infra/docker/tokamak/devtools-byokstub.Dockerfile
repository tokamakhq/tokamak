# Dev-only image for tests/cmd/byokstub — a deterministic fake of the Anthropic
# and OpenAI APIs so a local stack can exercise bring your own key (an
# organization's own provider key, its failure, fallback and pricing) without a
# real provider account. Consumed only by compose.byok-dev.yml; never published.
# Builder pinned by tag and multi-arch index digest to a supported, patched Go
# release. Keep it equal to the `toolchain` line of the module go.mod files and
# move both together (docs/reviews/go-rust-dependency-audit-2026-10-15.md).
FROM golang:1.26.11-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS builder
ENV GOWORK=off
WORKDIR /src/tests
COPY tokamak-services/tests/go.mod tokamak-services/tests/go.sum ./
RUN go mod download
COPY tokamak-services/tests/cmd/byokstub ./cmd/byokstub
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/byokstub ./cmd/byokstub

FROM debian:bookworm-slim
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*
RUN useradd --system --home /app --no-create-home --uid 10001 appuser
WORKDIR /app
COPY --from=builder /out/byokstub /app/byokstub
USER appuser
ENTRYPOINT ["/app/byokstub"]
