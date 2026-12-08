# Layer a prepared CLI release over the existing Lite deployment image.
# Build context contains install.sh, install.ps1 and the cli release directory.
ARG BASE_IMAGE=tokamak-lite:local
FROM ${BASE_IMAGE}
COPY --chmod=0644 install.sh install.ps1 /app/web/
COPY --chmod=0644 cli/ /app/web/cli/
USER appuser
