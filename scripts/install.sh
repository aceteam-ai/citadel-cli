#!/bin/bash
#
# Citadel CLI Installer
#
# Fetches the latest stable version of the Citadel CLI from GitHub,
# verifies its signed checksum manifest, and installs it.
#
# This script is designed to be idempotent and safe.
#
# Usage:
#   curl -fsSL https://get.aceteam.ai/citadel.sh | bash           # User-local install
#   curl -fsSL https://get.aceteam.ai/citadel.sh | sudo bash      # System-wide install
#

# --- Configuration ---
set -e -u -o pipefail

REPO="aceteam-ai/citadel-cli"
BINARY_NAME="citadel"
RELEASE_OPENSSL=openssl

# Determine install location based on privileges
if [ "$(id -u)" -eq 0 ]; then
  INSTALL_DIR="/usr/local/bin"
  INSTALL_MODE="system"
else
  INSTALL_DIR="${HOME}/.local/bin"
  INSTALL_MODE="user"
fi

# --- Helper Functions ---
msg() {
  echo -e "\033[1;32m=>\033[0m \033[1m$1\033[0m" >&2
}

warn() {
  echo -e "\033[1;33mWARNING:\033[0m $1" >&2
}

err() {
  echo -e "\033[1;31mERROR:\033[0m $1" >&2
  exit 1
}

# --- Pre-flight Checks ---
setup_install_dir() {
  if [ "$INSTALL_MODE" = "user" ]; then
    # Create ~/.local/bin if it doesn't exist
    if [ ! -d "$INSTALL_DIR" ]; then
      msg "Creating ${INSTALL_DIR}..."
      mkdir -p "$INSTALL_DIR"
    fi
  fi

  # Verify we can write to the install directory
  if [ ! -w "$INSTALL_DIR" ] && [ -d "$INSTALL_DIR" ]; then
    err "Cannot write to ${INSTALL_DIR}. Try running with sudo for system-wide install."
  fi
}

detect_shell_profile() {
  # Detect the user's shell and return the appropriate profile file
  local shell_name
  shell_name=$(basename "$SHELL")

  case "$shell_name" in
    zsh)
      echo "${HOME}/.zshrc"
      ;;
    bash)
      # Prefer .bashrc on Linux, .bash_profile on macOS
      if [ -f "${HOME}/.bashrc" ]; then
        echo "${HOME}/.bashrc"
      elif [ -f "${HOME}/.bash_profile" ]; then
        echo "${HOME}/.bash_profile"
      else
        echo "${HOME}/.bashrc"
      fi
      ;;
    fish)
      echo "${HOME}/.config/fish/config.fish"
      ;;
    *)
      # Default to .profile for unknown shells
      echo "${HOME}/.profile"
      ;;
  esac
}

is_in_path() {
  # Check if a directory is in PATH
  local dir="$1"
  case ":${PATH}:" in
    *":${dir}:"*) return 0 ;;
    *) return 1 ;;
  esac
}

add_to_path() {
  # Add directory to shell profile if not already in PATH
  local profile_file
  profile_file=$(detect_shell_profile)
  local shell_name
  shell_name=$(basename "$SHELL")

  # Check if the export line already exists in the profile
  local export_line
  if [ "$shell_name" = "fish" ]; then
    export_line="fish_add_path ${INSTALL_DIR}"
  else
    export_line="export PATH=\"\${HOME}/.local/bin:\${PATH}\""
  fi

  # Create profile directory if needed (for fish)
  if [ "$shell_name" = "fish" ] && [ ! -d "$(dirname "$profile_file")" ]; then
    mkdir -p "$(dirname "$profile_file")"
  fi

  # Check if already added
  if [ -f "$profile_file" ] && grep -qF ".local/bin" "$profile_file" 2>/dev/null; then
    return 0  # Already configured
  fi

  # Add to profile
  msg "Adding ${INSTALL_DIR} to PATH in ${profile_file}..."
  echo "" >> "$profile_file"
  echo "# Added by Citadel CLI installer" >> "$profile_file"
  echo "$export_line" >> "$profile_file"

  return 1  # Indicates we added it (needs source)
}

check_deps() {
  local deps=("curl" "tar" "grep" "cut" "awk" "base64" "wc")

  # On Linux, check for sha256sum; on macOS, use shasum
  local os
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  if [ "$os" = "linux" ]; then
    deps+=("sha256sum" "openssl")
  elif [ "$os" = "darwin" ]; then
    deps+=("shasum" "codesign")
  fi

  for dep in "${deps[@]}"; do
    if ! command -v "$dep" &>/dev/null; then
      err "Required command '$dep' is not installed. Please install it and try again."
    fi
  done
}

# RFC 8032's one-byte test vector distinguishes a missing Ed25519 capability
# from a bad release signature. This never uses a release asset as the probe.
openssl_ed25519_capable() {
  local dir="$1"
  printf 'r' > "$dir/probe-message"
  if [ "$(uname -s)" = "Darwin" ]; then
    printf '%s' 'MCowBQYDK2VwAyEAPUAXw+hDiVqStwqnTRt+vJyYLM8uxJaMwM1V8Sr0Zgw=' | base64 -D > "$dir/probe-key.der" || return 1
    printf '%s' 'kqAJqfDUyrhyDoILX2QlQKKye1QWUD+Ps3YiI+vbadoIWsHkPhWZbkWPNhPQ8R2MOHsurrQwKu6wDSkWErsMAA==' | base64 -D > "$dir/probe-signature" || return 1
  else
    printf '%s' 'MCowBQYDK2VwAyEAPUAXw+hDiVqStwqnTRt+vJyYLM8uxJaMwM1V8Sr0Zgw=' | base64 -d > "$dir/probe-key.der" || return 1
    printf '%s' 'kqAJqfDUyrhyDoILX2QlQKKye1QWUD+Ps3YiI+vbadoIWsHkPhWZbkWPNhPQ8R2MOHsurrQwKu6wDSkWErsMAA==' | base64 -d > "$dir/probe-signature" || return 1
  fi
  "$RELEASE_OPENSSL" pkeyutl -verify -pubin -inkey "$dir/probe-key.der" -keyform DER -rawin \
    -in "$dir/probe-message" -sigfile "$dir/probe-signature" >/dev/null 2>&1
}

select_release_openssl() {
  local dir="$1" candidate
  for candidate in "$(command -v openssl || true)" \
      /opt/homebrew/opt/openssl@3/bin/openssl \
      /usr/local/opt/openssl@3/bin/openssl; do
    [ -n "$candidate" ] && [ -x "$candidate" ] || continue
    RELEASE_OPENSSL="$candidate"
    if openssl_ed25519_capable "$dir"; then
      return 0
    fi
  done
  return 1
}

# BEGIN RELEASE KEYS: key id to Ed25519 SPKI. This set must equal trustedKeys
# in internal/releasesig. A rotation lists both keys until the old one retires.
release_public_key_spki() {
  case "$1" in
    acc280898c1b8791) printf '%s\n' 'MCowBQYDK2VwAyEArTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=' ;;
    *) return 1 ;;
  esac
}
# END RELEASE KEYS

# Prints the PEM public key for a trusted key id; any other id fails.
release_public_key() {
  local spki
  spki=$(release_public_key_spki "$1") || return 1
  printf -- '-----BEGIN PUBLIC KEY-----\n%s\n-----END PUBLIC KEY-----\n' "$spki"
}

# This is the public Developer ID Team ID for the notarized macOS CLI. Keep it
# pinned to the release identity; never accept an environment override.
RELEASE_DEVELOPER_TEAM_ID='JYMBZRY94J'

verify_darwin_binary() {
  local binary="$1"
  # The release signer explicitly uses this executable identifier. This
  # requirement binds notarization, the public signing team and that name in
  # one verification step. A stock-Mac check remains post-merge acceptance.
  local requirement
  requirement="notarized and anchor apple generic and certificate leaf[subject.OU] = \"${RELEASE_DEVELOPER_TEAM_ID}\" and identifier \"citadel\""
  codesign --verify --strict --check-notarization "-R=${requirement}" "$binary" >/dev/null 2>&1 ||
    err "macOS release identity or notarization verification failed."
}

verify_release_manifest() {
  local dir="$1"
  local version="$2"
  local archive="$3"
  local envelope
  local key_id
  local signature_b64
  local expected

  [ -s "$dir/checksums.txt" ] && [ -s "$dir/checksums.txt.sig" ] ||
    err "Release checksum manifest or signature is missing."
  if [ "$(wc -c < "$dir/checksums.txt")" -gt 65536 ]; then
    err "Release checksum manifest is too large."
  fi
  # The release signer emits this exact one-line JSON envelope. The strict
  # shape rejects unknown fields, reordering and trailing data.
  if [ "$(wc -c < "$dir/checksums.txt.sig")" -gt 4096 ]; then
    err "Release signature is too large."
  fi
  envelope=$(< "$dir/checksums.txt.sig")
  if [[ ! "$envelope" =~ ^\{\"v\":1,\"key_id\":\"([0-9a-f]{16})\",\"sig\":\"([A-Za-z0-9+/=]+)\"\}$ ]]; then
    err "Release signature has an invalid format."
  fi
  key_id="${BASH_REMATCH[1]}"
  signature_b64="${BASH_REMATCH[2]}"
  release_public_key "$key_id" > "$dir/release-public.pem" ||
    err "Release signature key is not trusted."
  if [ "$(uname -s)" = "Darwin" ]; then
    printf '%s' "$signature_b64" | base64 -D > "$dir/signature.raw" || err "Release signature is invalid."
  else
    printf '%s' "$signature_b64" | base64 -d > "$dir/signature.raw" || err "Release signature is invalid."
  fi
  if ! "$RELEASE_OPENSSL" pkeyutl -verify -pubin -inkey "$dir/release-public.pem" -rawin \
      -in "$dir/checksums.txt" -sigfile "$dir/signature.raw" >/dev/null 2>&1; then
    err "Release signature verification failed."
  fi

  # Bind the signed manifest to this release and require one exact archive row.
  expected=$(LC_ALL=C awk -v prefix="citadel_${version}_" -v target="$archive" '
    {
      if (NF != 2 || length($1) != 64 || $1 !~ /^[0-9a-f]+$/ ||
          index($2, prefix) != 1 || $2 !~ /^[A-Za-z0-9._-]+$/ || seen[$2]++) bad=1
      if ($2 == target) { count++; digest=$1 }
    }
    END { if (bad || count != 1) exit 1; print digest }
  ' "$dir/checksums.txt") || err "Signed checksums do not match this release."
  printf '%s' "$expected"
}

# --- Main Logic ---
get_arch() {
  local os
  local arch
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  arch=$(uname -m)

  case "$os" in
    linux) os="linux" ;;
    darwin) os="darwin" ;;
    *) err "Unsupported operating system: $os" ;;
  esac

  case "$arch" in
    x86_64 | amd64) arch="amd64" ;;
    aarch64 | arm64) arch="arm64" ;;
    *) err "Unsupported architecture: $arch" ;;
  esac

  echo "${os}_${arch}"
}

get_latest_version() {
  # IMPORTANT: The /latest endpoint fetches the most recent *non-prerelease, non-draft* release.
  # Your 'v1.0.1-rc1' will be ignored by this. This is generally what you want for a stable installer.
  local latest_url="https://api.github.com/repos/${REPO}/releases/latest"
  local version

  msg "Fetching latest stable version information..."
  # -f keeps an HTTP error page from ever being parsed as a version.
  version=$(curl -fsSL --max-time 60 --max-filesize 1048576 "$latest_url" |
    grep '"tag_name":' | sed -E 's/.*"([^"]+)".*/\1/') || version=""

  if [ -z "$version" ]; then
    err "Could not determine the latest stable version. Check the repository releases."
  fi

  echo "$version"
}

install_citadel() {
  local arch="$1"
  local version="$2"
  local binary_archive="${BINARY_NAME}_${version}_${arch}.tar.gz"
  local checksum_file="checksums.txt" # Matches your release asset name

  local download_url_base="https://github.com/${REPO}/releases/download/${version}"

  local tmp_dir
  tmp_dir=$(mktemp -d)
  trap 'rm -rf "${tmp_dir:-}"' EXIT # Ensure cleanup on exit/error

  local os
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  if ! select_release_openssl "$tmp_dir"; then
    err "OpenSSL with Ed25519 support is required to verify releases. On macOS, install openssl@3."
  fi

  msg "Downloading Citadel CLI ${version} for ${arch}..."

  if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
    err "Invalid release version."
  fi
  # A checksum is trusted only after verifying its release signature.
  if ! curl -fsSL --max-time 300 --max-filesize 65536 \
      -o "${tmp_dir}/${checksum_file}" "${download_url_base}/${checksum_file}"; then
    err "Failed to download checksums file."
  fi
  if ! curl -fsSL --max-time 300 --max-filesize 4096 -o "${tmp_dir}/checksums.txt.sig" "${download_url_base}/checksums.txt.sig"; then
    err "Failed to download release signature."
  fi
  msg "Verifying release signature..."
  local expected_checksum
  expected_checksum=$(verify_release_manifest "$tmp_dir" "$version" "$binary_archive")

  if ! curl -fsSL -o "${tmp_dir}/${binary_archive}" "${download_url_base}/${binary_archive}"; then
    err "Failed to download binary archive. Check version and architecture."
  fi
  msg "Verifying checksum..."
  local actual_checksum
  if [ "$os" = "darwin" ]; then
    actual_checksum=$(shasum -a 256 "${tmp_dir}/${binary_archive}" | cut -d ' ' -f 1)
  else
    actual_checksum=$(sha256sum "${tmp_dir}/${binary_archive}" | cut -d ' ' -f 1)
  fi
  if [ "$expected_checksum" != "$actual_checksum" ]; then
    err "Checksum validation failed! The downloaded file may be corrupt or tampered with."
  fi
  msg "Checksum valid."

  msg "Extracting and installing..."
  # Stage A release archives contain exactly one member. This deliberately
  # refuses alternate layouts such as the legacy build.sh manual-page archive.
  # Stream that member into a private file before authenticity is checked.
  if [ "$(tar -tzf "${tmp_dir}/${binary_archive}")" != "$BINARY_NAME" ]; then
    err "Binary archive has an invalid member list."
  fi
  local extracted_binary="${tmp_dir}/${BINARY_NAME}"
  tar -xOzf "${tmp_dir}/${binary_archive}" "$BINARY_NAME" > "$extracted_binary" ||
    err "Could not extract the CLI binary."
  [ -s "$extracted_binary" ] || err "CLI binary is empty."
  chmod 755 "$extracted_binary"
  if [ "$os" = "darwin" ]; then
    verify_darwin_binary "$extracted_binary"
  fi

  # `install` is the proper way to do this. It handles permissions and is atomic.
  if ! install -m 755 "$extracted_binary" "${INSTALL_DIR}/${BINARY_NAME}"; then
    err "Failed to install '${BINARY_NAME}' to ${INSTALL_DIR}. Check permissions."
  fi

  # Explicitly clean up the temp directory now that we're done.
  rm -rf "$tmp_dir"
  # Disarm the trap so it doesn't fire on script exit with an out-of-scope variable.
  trap - EXIT
}

# --- Execution ---
main() {
  if [ "$INSTALL_MODE" = "system" ]; then
    msg "Starting Citadel CLI installation (system-wide)..."
  else
    msg "Starting Citadel CLI installation (user-local)..."
  fi

  setup_install_dir
  check_deps

  local arch
  arch=$(get_arch)

  local version
  version=$(get_latest_version)

  install_citadel "$arch" "$version"

  msg "Citadel CLI installed successfully to ${INSTALL_DIR}/${BINARY_NAME}"

  local installed_version
  installed_version=$(${INSTALL_DIR}/${BINARY_NAME} version)

  echo "" >&2
  msg "Installation complete!"
  echo "  Version: ${installed_version}" >&2

  # Handle PATH configuration for user-local installs
  if [ "$INSTALL_MODE" = "user" ]; then
    echo "  Location: ${INSTALL_DIR}/${BINARY_NAME}" >&2

    # macOS: run `citadel init` now so it connects to the network AND installs
    # the launchd service that keeps the node worker running across reboot/login
    # (citadel-cli#1043). `citadel init` installs the service ONLY after it has
    # connected and confirmed credentials, so this never leaves a crash-looping
    # worker behind. Mirrors the system-mode auto-init branch below.
    local os
    os=$(uname -s | tr '[:upper:]' '[:lower:]')
    if [ "$os" = "darwin" ]; then
      # Persist PATH for future terminals first (best-effort).
      if ! is_in_path "$INSTALL_DIR"; then
        add_to_path || true
      fi
      if [ -t 0 ] && [ -t 1 ]; then
        echo "" >&2
        msg "Starting device setup (installs the background launchd service)..."
        echo "" >&2
        "${INSTALL_DIR}/${BINARY_NAME}" init
      else
        echo "" >&2
        echo "  To provision this node and install the background service, run:" >&2
        echo "      ${INSTALL_DIR}/${BINARY_NAME} init" >&2
      fi
      return
    fi

    if is_in_path "$INSTALL_DIR"; then
      # Already on PATH: the bare `citadel` command works immediately.
      echo "" >&2
      echo "  Run 'citadel --help' to get started." >&2
      echo "  To provision this node, run: citadel init" >&2
    else
      # Not on PATH. Persist to the shell profile for future terminals, but the
      # CURRENT shell won't pick that up until it is reloaded — so also show the
      # exact copy-pasteable command to fix this session, plus absolute-path
      # invocations that work RIGHT NOW (before PATH is fixed). This is the
      # "command not found in the first 30 seconds" onboarding trap (#6522).
      add_to_path || true

      local profile_file
      profile_file=$(detect_shell_profile)
      local shell_name
      shell_name=$(basename "$SHELL")

      echo "" >&2
      warn "${INSTALL_DIR} is not on your PATH."
      echo "  Added it to ${profile_file} for new terminals." >&2
      echo "" >&2
      echo "  To use 'citadel' in THIS terminal, run:" >&2
      if [ "$shell_name" = "fish" ]; then
        echo "      fish_add_path ${INSTALL_DIR}" >&2
      else
        echo "      export PATH=\"${INSTALL_DIR}:\$PATH\"" >&2
      fi
      echo "" >&2
      echo "  Or run citadel now by its full path:" >&2
      echo "      ${INSTALL_DIR}/citadel --help" >&2
      echo "      ${INSTALL_DIR}/citadel init" >&2
    fi

    echo "" >&2
    echo "  Note: Full provisioning (Docker, GPU toolkit) requires sudo." >&2
    echo "  You can run 'citadel init --network-only' for network setup without sudo." >&2
  else
    # System-wide install: auto-run citadel init if running interactively
    if [ -t 0 ] && [ -t 1 ]; then
      echo "" >&2
      msg "Starting device provisioning..."
      echo "" >&2
      ${INSTALL_DIR}/${BINARY_NAME} init
    else
      echo "  Run 'citadel --help' to get started." >&2
      echo "  To provision this node, run: sudo citadel init" >&2
    fi
  fi
}

main
