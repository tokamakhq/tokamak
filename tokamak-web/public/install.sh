#!/usr/bin/env bash
#
# Tokamak CLI Installer
# Downloads the compiled Tokamak CLI binary, verifies its SHA-256 against the
# release manifest, installs it, and runs initial authentication.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/tokamakhq/tokamak/main/tokamak-web/public/install.sh | bash
#   curl -fsSL http://localhost:3001/install.sh | bash      # a self-hosted web app
#
# Where the binary comes from (the "release source": a URL that serves
# manifest.json and the tokamak-<os>-<arch> binaries). In order:
#   --releases-url <url>      this option
#   TOKAMAK_RELEASES_URL      this environment variable (also read by `tokamak update`)
#   the default               the latest GitHub Release of tokamakhq/tokamak
#
# Options:
#   --releases-url <url>      Override the release source (a mirror or internal server)
#   --api-url <url>           API to sign in to (e.g., http://localhost:8080); the
#                             default is the CLI's built-in local stack
#
# Environment:
#   TOKAMAK_BAND=dev|stag     Install the `tokamak-dev` / `tokamak-stag` binary
#                             published by a custom release source (default: tokamak)
#   TOKAMAK_SKIP_AUTH=1       Install only; do not run `tokamak auth`
#

set -euo pipefail

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
CYAN='\033[0;36m'
NC='\033[0m'
BOLD='\033[1m'

log_info()    { echo -e "${BLUE}i${NC} $1"; }
log_success() { echo -e "${GREEN}✓${NC} $1"; }
log_warning() { echo -e "${YELLOW}!${NC} $1"; }
# Download details (URLs, hashes) are for debugging, not for a first
# install: shown only with TOKAMAK_DEBUG set.
log_detail()  { [[ -n "${TOKAMAK_DEBUG:-}" ]] && echo -e "    $1"; return 0; }
log_error()   { echo -e "${RED}✗${NC} $1"; }

print_banner() {
    echo ""
    echo -e "${BOLD}tokamak${NC}"
    echo ""
}

detect_releases_url() {
    if [[ -n "${TOKAMAK_RELEASES_URL:-}" ]]; then
        echo "${TOKAMAK_RELEASES_URL%/}"
        return
    fi
    # Rewritten for the deployment by the web build; a pipe carries no source URL.
    echo "https://github.com/tokamakhq/tokamak/releases/latest/download" # TOKAMAK_INSTALLER_DEFAULT_URL
}

detect_platform() {
    local os arch
    os="$(uname -s | tr '[:upper:]' '[:lower:]')"
    arch="$(uname -m)"

    case "$os" in
        linux)  os="linux" ;;
        darwin) os="darwin" ;;
        *)
            log_error "Unsupported OS: $os"
            echo "  Supported: linux, darwin (macOS)"
            echo "  For Windows, use install.ps1 instead."
            exit 1
            ;;
    esac

    case "$arch" in
        x86_64|amd64)   arch="x64" ;;
        aarch64|arm64)   arch="arm64" ;;
        *)
            log_error "Unsupported architecture: $arch"
            echo "  Supported: x64 (x86_64), arm64 (aarch64)"
            exit 1
            ;;
    esac

    echo "${os}-${arch}"
}

# SHA-256 of a file, using whichever hasher this machine has: Linux ships
# sha256sum (coreutils or busybox), macOS ships shasum, and openssl/python3
# cover the rest. Empty only if somehow none of the four exist.
file_sha256() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    elif command -v openssl >/dev/null 2>&1; then
        openssl dgst -sha256 "$1" | awk '{print $NF}'
    elif command -v python3 >/dev/null 2>&1; then
        python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$1"
    else
        echo ""
    fi
}

# The checksum the manifest publishes for a binary (`sha256_<binary>`), or
# nothing when the manifest has no entry for it.
manifest_sha256() {
    # `|| true`: a manifest without this key makes grep exit non-zero, and the
    # script runs under `set -euo pipefail`.
    echo "$1" \
        | grep -o "\"sha256_${2}\": *\"[0-9a-fA-F]\{64\}\"" \
        | grep -o '[0-9a-fA-F]\{64\}' | head -n1 || true
}

# Verify the download against the checksum the manifest publishes as
# `sha256_<binary>`. This is the one moment the user is piping a remote script
# into a shell, so a tampered or truncated download must not be run.
verify_download() {
    local file="$1" manifest="$2" binary_name="$3" releases_url="${4:-}"
    local expected actual
    expected=$(manifest_sha256 "$manifest" "$binary_name")

    if [[ -z "$expected" ]]; then
        # Fail closed: a manifest entry always carries the checksum, so a
        # missing one means a broken or tampered manifest.
        log_error "The manifest publishes no checksum for ${binary_name}."
        rm -f "$file"
        exit 1
    fi

    actual=$(file_sha256 "$file")
    if [[ -z "$actual" ]]; then
        # Fail closed. The manifest says what this binary must hash to, and
        # installing it unverified is exactly what the check exists to prevent
        # — warning and continuing would make the guarantee decorative.
        log_error "Cannot verify the download: no SHA-256 tool found."
        echo "  Install one of: coreutils (sha256sum), perl (shasum), openssl, or python3."
        echo "  Or download and verify manually:"
        echo "    curl -fsSL ${releases_url}/manifest.json"
        rm -f "$file"
        exit 1
    fi

    # Lower-case both sides: the manifest may publish either casing.
    if [[ "$(echo "$actual" | tr 'A-F' 'a-f')" != "$(echo "$expected" | tr 'A-F' 'a-f')" ]]; then
        log_error "Downloaded binary failed checksum verification."
        echo "  expected sha256 ${expected}"
        echo "  got      sha256 ${actual}"
        rm -f "$file"
        exit 1
    fi
    log_detail "sha256 ${actual}"
    log_success "Downloaded and verified"
}

prepare_macos_binary() {
    local binary_path="$1"

    # macOS refuses to run a downloaded binary that carries the quarantine
    # attribute, and arm64 requires *a* signature, so ad-hoc sign it.
    #
    # No entitlements: the Bun build needed a JIT/W^X set
    # (allow-jit, allow-unsigned-executable-memory,
    # disable-executable-page-protection, allow-dyld-environment-variables,
    # disable-library-validation) to run its JavaScript engine. The Rust
    # binary needs none of them, and granting them would weaken the process
    # for nothing.
    xattr -c "$binary_path" 2>/dev/null || true
    codesign --remove-signature "$binary_path" >/dev/null 2>&1 || true

    if ! codesign --force --sign - "$binary_path" >/dev/null 2>&1; then
        log_error "Failed to codesign the macOS CLI binary."
        echo "  The downloaded Tokamak CLI could not be prepared for execution on macOS."
        exit 1
    fi
}

install_binary() {
    local releases_url="$1"
    local platform="$2"
    # `tokamak` or `tokamak-<band>`: both the asset prefix and the installed
    # file name. Defaults to `tokamak` for callers that pass two args.
    local cli_name="${3:-tokamak}"

    local manifest_url="${releases_url}/manifest.json"
    local binary_name="${cli_name}-${platform}"

    log_detail "Downloading ${binary_name} from ${releases_url}"

    # Download manifest
    local manifest
    manifest=$(curl -fsSL "$manifest_url" 2>/dev/null) || {
        log_error "Failed to download the release manifest from ${manifest_url}"
        exit 1
    }

    # Validate manifest is JSON (not an HTML error page)
    if echo "$manifest" | grep -qi '<!DOCTYPE\|<html'; then
        log_error "Release manifest not found (got HTML). The release source may not publish CLI binaries yet."
        exit 1
    fi

    if [[ -z "$(manifest_sha256 "$manifest" "$binary_name")" ]]; then
        log_error "No CLI binary available for platform: ${platform}"
        exit 1
    fi

    local binary_url="${releases_url}/${binary_name}"
    local tmp
    tmp=$(mktemp)

    curl -fsSL "$binary_url" -o "$tmp" || {
        log_error "Failed to download ${binary_url}"
        rm -f "$tmp"
        exit 1
    }

    verify_download "$tmp" "$manifest" "$binary_name" "$releases_url"

    chmod +x "$tmp"

    # macOS: strip quarantine and ad-hoc sign the downloaded binary
    if [[ "$(uname -s)" == "Darwin" ]]; then
        prepare_macos_binary "$tmp"
    fi

    # Prefer ~/.local/bin (no sudo), /usr/local/bin if root
    local install_dir
    if [[ "$(id -u)" == "0" ]]; then
        install_dir="/usr/local/bin"
    else
        install_dir="${HOME}/.local/bin"
    fi

    mkdir -p "$install_dir"
    local install_path="${install_dir}/${cli_name}"

    if mv "$tmp" "$install_path" 2>/dev/null; then
        chmod +x "$install_path"
        log_success "Installed ${cli_name} (${install_path})"
    else
        rm -f "$tmp"
        log_error "Failed to install to ${install_path}"
        exit 1
    fi

    # Add to PATH if needed
    if [[ ":$PATH:" != *":${install_dir}:"* ]]; then
        export PATH="${install_dir}:$PATH"
        local shell_profile
        if [[ -n "${ZSH_VERSION:-}" ]] || [[ "$SHELL" == *"zsh"* ]]; then
            shell_profile="${HOME}/.zshrc"
        else
            shell_profile="${HOME}/.bashrc"
        fi
        if [[ -f "$shell_profile" ]] && ! grep -q "${install_dir}" "$shell_profile" 2>/dev/null; then
            echo "export PATH=\"${install_dir}:\$PATH\"" >> "$shell_profile"
            log_info "Added ${install_dir} to PATH in ${shell_profile}"
        fi
        # `curl | bash` runs in a child shell, so the export above never reaches
        # the terminal the user typed into: say how to get the command there.
        log_warning "Open a new terminal, or run this, before using '${cli_name}' here:"
        echo "    export PATH=\"${install_dir}:\$PATH\""
    fi
}

main() {
    print_banner

    # Parse arguments
    local releases_url_override=""
    local api_url_override="" # TOKAMAK_INSTALLER_DEFAULT_API_URL
    while [[ $# -gt 0 ]]; do
        case $1 in
            --releases-url)   releases_url_override="${2:-}"; shift $(( $# > 1 ? 2 : 1 )) ;;
            --api-url)        api_url_override="${2:-}"; shift $(( $# > 1 ? 2 : 1 )) ;;
            *)                shift ;;
        esac
    done

    # Resolve the release source
    local releases_url
    if [[ -n "$releases_url_override" ]]; then
        releases_url="${releases_url_override%/}"
    else
        releases_url=$(detect_releases_url)
    fi

    # Binary name: plain `tokamak`, or a band's own binary (see
    # tokamak-cli/src/band.rs) when the release source publishes one.
    local cli_name="tokamak"
    local label=""
    local default_band="" # TOKAMAK_INSTALLER_DEFAULT_BAND
    case "${TOKAMAK_BAND:-$default_band}" in
        dev|development)  cli_name="tokamak-dev";  label=" (development)" ;;
        stag|staging|stg) cli_name="tokamak-stag"; label=" (staging)" ;;
    esac
    log_detail "Release source: ${releases_url}"
    log_info "Installing Tokamak${label}..."

    # Detect platform and download binary
    local platform
    platform=$(detect_platform)
    install_binary "$releases_url" "$platform" "$cli_name"

    echo ""

    if [[ "${TOKAMAK_SKIP_AUTH:-}" == "1" ]]; then
        echo -e "${GREEN}${BOLD}Installed.${NC} Run '${cli_name} auth' to sign in."
        echo ""
        return 0
    fi

    # Run auth flow via the installed binary
    log_info "Signing in..."
    echo ""

    local auth_args=()
    if [[ -n "$api_url_override" ]]; then
        auth_args+=(--api-url "$api_url_override")
    fi

    "$cli_name" auth ${auth_args[@]+"${auth_args[@]}"} </dev/tty

    echo ""
    echo -e "${GREEN}${BOLD}Setup complete!${NC}"
    echo ""
}

main "$@"
