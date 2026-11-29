# Tokamak CLI Makefile.
#
# Wraps the cargo build so cross-Makefile callers (the root Makefile, CI) have
# a stable target surface and don't have to know about cargo flags. The target
# names are a frozen contract — external callers invoke them by name.
#
# Targets:
#   install         - Fetch cargo dependencies. Implicit dep of every build*.
#   build           - Build for the host platform only into dist/.
#   build-all       - Build every target the host toolchain can reach. The full
#                     six-target release matrix (linux/darwin/windows ×
#                     x64/arm64) is produced by CI (tokamak-cli-build.yml),
#                     which runs native runners per OS.
#   build-linux-x64 - Build the static linux-x64 binary into dist/ (musl).
#                     Also duplicates it as tokamak-linux-x64-baseline: the
#                     baseline variant was a Bun AVX2 artifact; rustc's default
#                     x86-64 baseline runs everywhere, so both manifest entries
#                     ship the same binary.
#   build-windows   - Build windows-x64 .exe and also copy to dist/tokamak.exe.
#   build-band      - Build the host binary for one deployment band into dist/:
#                     `make build-band BAND=stag` -> dist/tokamak-stag(.exe).
#                     The band is compiled in (TOKAMAK_CLI_BAND, see build.rs) AND
#                     carried by the file name, so the binary targets
#                     api-stag.example.com with ~/.tokamak-stag however it is invoked.
#   build-bands     - build-band for prod, dev and stag: dist/tokamak,
#                     dist/tokamak-dev, dist/tokamak-stag (isolated per band).
#   clean           - Remove dist/ and cargo build artifacts.

DIST_DIR     ?= dist
CARGO        ?= cargo
LINUX_TARGET := x86_64-unknown-linux-musl
LINUX_BINARY := tokamak-linux-x64
# Deployment band for build-band: prod | dev | stag (src/band.rs).
BAND         ?= prod
ifeq ($(BAND),prod)
BAND_SUFFIX :=
else
BAND_SUFFIX := -$(BAND)
endif

ifeq ($(OS),Windows_NT)
HOST_BINARY := tokamak-windows-x64.exe
HOST_EXE    := tokamak.exe
else
UNAME_S := $(shell uname -s)
UNAME_M := $(shell uname -m)
ifeq ($(UNAME_S),Darwin)
ifeq ($(UNAME_M),arm64)
HOST_BINARY := tokamak-darwin-arm64
else
HOST_BINARY := tokamak-darwin-x64
endif
else
ifneq (,$(filter $(UNAME_M),aarch64 arm64))
HOST_BINARY := tokamak-linux-arm64
else
HOST_BINARY := tokamak-linux-x64
endif
endif
HOST_EXE := tokamak
endif

.PHONY: install build build-all build-band build-bands build-linux-x64 build-windows clean

install:
	@$(CARGO) fetch

build: install
	@$(CARGO) build --release
	@mkdir -p $(DIST_DIR)
	@cp target/release/$(HOST_EXE) $(DIST_DIR)/$(HOST_BINARY)
	@echo "  CLI binary: $(DIST_DIR)/$(HOST_BINARY)"

# One band, host platform. The band is passed to build.rs through the
# environment; cargo re-links when it changes (rerun-if-env-changed).
build-band: install
	@echo "Building Tokamak CLI for band '$(BAND)'..."
	@TOKAMAK_CLI_BAND=$(BAND) $(CARGO) build --release
	@mkdir -p $(DIST_DIR)
ifeq ($(OS),Windows_NT)
	@cp target/release/tokamak.exe $(DIST_DIR)/tokamak$(BAND_SUFFIX).exe
	@echo "  CLI binary: $(DIST_DIR)/tokamak$(BAND_SUFFIX).exe"
else
	@cp target/release/tokamak $(DIST_DIR)/tokamak$(BAND_SUFFIX)
	@echo "  CLI binary: $(DIST_DIR)/tokamak$(BAND_SUFFIX)"
endif

build-bands:
	@$(MAKE) build-band BAND=prod
	@$(MAKE) build-band BAND=dev
	@$(MAKE) build-band BAND=stag

build-all: build
	@echo "  build-all: built the host target ($(HOST_BINARY))."
	@echo "  The full release matrix is built by CI (.github/workflows/tokamak-cli-build.yml)."

build-linux-x64: install
	@echo "Building Tokamak CLI for linux-x64 ($(LINUX_TARGET))..."
	@rustup target add $(LINUX_TARGET) >/dev/null 2>&1 || true
	@$(CARGO) build --release --target $(LINUX_TARGET)
	@mkdir -p $(DIST_DIR)
	@cp target/$(LINUX_TARGET)/release/tokamak $(DIST_DIR)/$(LINUX_BINARY)
	@cp $(DIST_DIR)/$(LINUX_BINARY) $(DIST_DIR)/$(LINUX_BINARY)-baseline
	@echo "  CLI binary: $(DIST_DIR)/$(LINUX_BINARY) (+ $(LINUX_BINARY)-baseline)"

build-windows: install
	@echo "Building Tokamak CLI for windows-x64..."
ifeq ($(OS),Windows_NT)
	@$(CARGO) build --release --target x86_64-pc-windows-msvc
	@powershell -NoProfile -Command "New-Item -ItemType Directory -Force '$(DIST_DIR)' | Out-Null; Copy-Item -Path 'target/x86_64-pc-windows-msvc/release/tokamak.exe' -Destination '$(DIST_DIR)/tokamak-windows-x64.exe' -Force; Copy-Item -Path '$(DIST_DIR)/tokamak-windows-x64.exe' -Destination '$(DIST_DIR)/tokamak.exe' -Force"
else
	@command -v x86_64-w64-mingw32-gcc >/dev/null 2>&1 || { \
	  echo "  x86_64-w64-mingw32-gcc not found — install mingw-w64 to cross-build"; \
	  echo "  (Debian/Ubuntu: sudo apt-get install mingw-w64; macOS: brew install mingw-w64)."; \
	  echo "  CI builds Windows natively on windows-latest (tokamak-cli-build.yml)."; \
	  exit 1; }
	@rustup target add x86_64-pc-windows-gnu >/dev/null 2>&1 || true
	@$(CARGO) build --release --target x86_64-pc-windows-gnu
	@mkdir -p $(DIST_DIR)
	@cp target/x86_64-pc-windows-gnu/release/tokamak.exe $(DIST_DIR)/tokamak-windows-x64.exe
	@cp $(DIST_DIR)/tokamak-windows-x64.exe $(DIST_DIR)/tokamak.exe
endif
	@echo "  CLI binary: $(DIST_DIR)/tokamak.exe (and tokamak-windows-x64.exe)"

clean:
	@$(CARGO) clean
	@rm -rf $(DIST_DIR)
	@echo "  $(DIST_DIR) removed"


# ============================================================================
# Help
# ============================================================================
.PHONY: help
help: ## List the targets in this Makefile
	@sed -n '/^#/p;/^[^#]/q' $(firstword $(MAKEFILE_LIST)) | sed 's/^# \{0,1\}//'
	@echo "Targets:"
	@grep -hE '^[a-zA-Z0-9][a-zA-Z0-9_.-]*:' $(firstword $(MAKEFILE_LIST)) | grep -v -E '^[A-Za-z_]+ ?[:+?]?=' | cut -d: -f1 | sort -u | column -c 100 | sed 's/^/  /'
