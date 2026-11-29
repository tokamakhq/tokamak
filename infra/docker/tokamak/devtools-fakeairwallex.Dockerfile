# Dev-only image for scripts/dev/fakeairwallex — the Airwallex stand-in a local
# stack points its TEST-BAND billing service at (env demo). Never published to a
# registry and never referenced by a deployment compose file;
# compose.billing-dev.yml is its only consumer.
# Builder pinned by tag and multi-arch index digest to a supported, patched Go
# release. Keep it equal to the `toolchain` line of the module go.mod files and
# move both together (docs/reviews/go-rust-dependency-audit-2026-10-15.md).
FROM golang:1.26.11-bookworm@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 AS builder
ENV GOWORK=off
WORKDIR /src
COPY tokamak-services/scripts/dev/fakeairwallex ./fakeairwallex
RUN cd fakeairwallex && CGO_ENABLED=0 GOOS=linux go build -o /out/fakeairwallex .

FROM debian:bookworm-slim
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*
RUN useradd --system --home /app --no-create-home --uid 10001 appuser
WORKDIR /app
COPY --from=builder /out/fakeairwallex /app/fakeairwallex
USER appuser
ENTRYPOINT ["/app/fakeairwallex"]
