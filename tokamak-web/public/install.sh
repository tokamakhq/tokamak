#!/usr/bin/env bash
#
# Tokamak CLI Installer
# Downloads the compiled Tokamak CLI binary and runs initial authentication.
#
# Usage:
#   curl -fsSL https://tokamak.sh/install.sh | bash
#   curl -fsSL http://localhost:3001/install.sh | bash
#
# Options:
#   -url <url>          Override the base Tokamak URL (e.g., http://localhost:3001)
#   --api-url <url>     Override the API URL directly (e.g., http://localhost:8080)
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
# Download details (URLs, parts, hashes) are for debugging, not for a first
# install: shown only with TOKAMAK_DEBUG set.
log_detail()  { [[ -n "${TOKAMAK_DEBUG:-}" ]] && echo -e "    $1"; return 0; }
log_error()   { echo -e "${RED}✗${NC} $1"; }

print_banner() {
    echo ""
    echo -e "${BOLD}tokamak${NC}"
    echo ""
}

detect_base_url() {
    if [[ -n "${TOKAMAK_BASE_URL:-}" ]]; then
        echo "${TOKAMAK_BASE_URL%/}"
        return
    fi
    # Rewritten for the deployment by the web build; a pipe carries no source URL.
    echo "https://tokamak.sh" # TOKAMAK_INSTALLER_DEFAULT_URL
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

# The CLI used to ship two linux-x64 builds because Bun emitted an AVX2-only
# binary plus a "baseline" fallback, and the installer probed /proc/cpuinfo to
# choose. The Rust build targets the plain x86-64 baseline, which runs on every
# supported CPU, so both manifest entries now carry the same binary and the
# probe is gone. `tokamak-linux-x64` is preferred; the baseline name is only a
# fallback for a manifest that somehow publishes just that one.
select_linux_x64_binary() {
    local manifest="$1"
    local cli_name="${2:-tokamak}"
    if manifest_chunk_count "$manifest" "${cli_name}-linux-x64" >/dev/null; then
        echo "${cli_name}-linux-x64"
    else
        echo "${cli_name}-linux-x64-baseline"
    fi
}

# Print the chunk count for a binary, or fail when the manifest has no entry.
manifest_chunk_count() {
    local count
    count=$(echo "$1" | grep -o "\"${2}\": *[0-9]*" | grep -o '[0-9]*$')
    [[ -n "$count" && "$count" != "0" ]] || return 1
    echo "$count"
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

# Verify the reassembled download against the checksum the manifest publishes
# as `sha256_<binary>`. This is the one moment the user is piping a remote
# script into a shell, so a tampered or truncated download must not be run.
# Manifests from before checksums were published simply have no entry.
verify_download() {
    local file="$1" manifest="$2" binary_name="$3" base_url="${4:-}"
    local expected actual
    # `|| true`: a manifest without this key makes grep exit non-zero, and the
    # script runs under `set -euo pipefail`, so an unguarded assignment would
    # abort the install instead of falling through to the skip below.
    expected=$(echo "$manifest" \
        | grep -o "\"sha256_${binary_name}\": *\"[0-9a-fA-F]\{64\}\"" \
        | grep -o '[0-9a-fA-F]\{64\}' | head -n1 || true)

    if [[ -z "$expected" ]]; then
        # Pre-checksum manifests have no entry, so refusing here would strand
        # every client that meets one. Warn rather than log quietly: someone
        # who can serve the manifest can also just drop the key to switch
        # verification off, and that should not pass unremarked.
        log_warning "Manifest publishes no checksum for ${binary_name} — installing unverified."
        return 0
    fi

    actual=$(file_sha256 "$file")
    if [[ -z "$actual" ]]; then
        # Fail closed. The manifest says what this binary must hash to, and
        # installing it unverified is exactly what the check exists to prevent
        # — warning and continuing would make the guarantee decorative.
        log_error "Cannot verify the download: no SHA-256 tool found."
        echo "  Install one of: coreutils (sha256sum), perl (shasum), openssl, or python3."
        echo "  Or download and verify manually:"
        echo "    curl -fsSL ${base_url}/cli/manifest.json"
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
    local base_url="$1"
    local platform="$2"
    # `tokamak` (prod) or `tokamak-<band>`: both the asset prefix and the
    # installed file name. Defaults to prod for callers that pass two args.
    local cli_name="${3:-tokamak}"

    local manifest_url="${base_url}/cli/manifest.json"

    log_detail "Downloading ${cli_name} for ${platform}"

    # Download manifest
    local manifest
    manifest=$(curl -fsSL "$manifest_url" 2>/dev/null) || {
        log_error "Failed to download CLI manifest from ${manifest_url}"
        exit 1
    }

    # Validate manifest is JSON (not HTML fallback)
    if echo "$manifest" | grep -qi '<!DOCTYPE\|<html'; then
        log_error "CLI manifest not found (got HTML fallback). The release may not include CLI binaries yet."
        exit 1
    fi

    local binary_name
    if [[ "$platform" == "linux-x64" ]]; then
        binary_name=$(select_linux_x64_binary "$manifest" "$cli_name")
    else
        binary_name="${cli_name}-${platform}"
    fi

    local chunk_count
    if ! chunk_count=$(manifest_chunk_count "$manifest" "$binary_name"); then
        log_error "No CLI binary available for platform: ${platform}"
        exit 1
    fi

    log_detail "Downloading ${chunk_count} part(s)"

    local tmp
    tmp=$(mktemp)
    > "$tmp"

    local i
    for ((i = 0; i < chunk_count; i++)); do
        local part_name
        part_name=$(printf "%s.part-%02d" "$binary_name" "$i")
        local part_url="${base_url}/cli/${part_name}"

        log_detail "Part $((i + 1))/${chunk_count}: ${part_name}"
        curl -fsSL "$part_url" >> "$tmp" || {
            log_error "Failed to download ${part_name}"
            rm -f "$tmp"
            exit 1
        }
    done

    verify_download "$tmp" "$manifest" "$binary_name" "$base_url"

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
    local base_url_override=""
    local api_url_override=""
    while [[ $# -gt 0 ]]; do
        case $1 in
            -url|--url)       base_url_override="$2"; shift 2 ;;
            --api-url)        api_url_override="$2"; shift 2 ;;
            *)                shift ;;
        esac
    done

    # Resolve base URL
    local base_url
    if [[ -n "$base_url_override" ]]; then
        base_url="${base_url_override%/}"
    else
        base_url=$(detect_base_url)
    fi

    # Resolve API URLs to web URLs (CLI binaries are served from the web app)
    case "$base_url" in
        *api.tokamak.sh*)   base_url="https://tokamak.sh" ;;
        *api-dev.example.com*) base_url="https://dev.example.com" ;;
        *api-stag.example.com*) base_url="https://stag.example.com" ;;
        *localhost:8080*)   base_url="http://localhost:3001" ;;
    esac

    # Deployment band, from the host. The dev and stag bands install as
    # `tokamak-dev` / `tokamak-stag` from `tokamak-<band>-<platform>` assets and
    # keep their own ~/.tokamak-<band>; prod is plain `tokamak` from the
    # historical asset names. See tokamak-cli/src/band.rs.
    local cli_name="tokamak"
    case "$base_url" in
        *dev.example.com*)  cli_name="tokamak-dev" ;;
        *stag.example.com*) cli_name="tokamak-stag" ;;
    esac

    local label=""
    case "$cli_name" in
        tokamak-dev)  label=" (development)" ;;
        tokamak-stag) label=" (staging)" ;;
    esac
    # A non-standard host (localhost, a preview) is worth naming; the usual ones are not.
    [[ "$base_url" =~ ^https://(dev\.|stag\.)?(tokamak\.sh|example\.com)/?$ ]] || label="${label} from ${base_url}"
    log_detail "Base URL: ${base_url}"
    log_info "Installing Tokamak${label}..."

    # Detect platform and download binary
    local platform
    platform=$(detect_platform)
    install_binary "$base_url" "$platform" "$cli_name"

    echo ""

    # Run auth flow via the installed binary
    log_info "Signing in..."
    echo ""

    local auth_args=()
    if [[ -n "$api_url_override" ]]; then
        auth_args+=(--api-url "$api_url_override")
    fi

    TOKAMAK_BASE_URL="$base_url" "$cli_name" auth ${auth_args[@]+"${auth_args[@]}"} </dev/tty

    echo ""
    echo -e "${GREEN}${BOLD}Setup complete!${NC}"
    echo ""
}

main "$@"
