#!/bin/bash
# 04-citadel.sh - Install citadel-cli binary and create systemd service
#
# Downloads the latest release from GitHub. Creates a systemd service unit
# for the worker, but does NOT enable it -- the first-boot script enables
# it after citadel init has created the manifest.
set -euo pipefail

echo "==> Installing Citadel CLI..."

REPO="aceteam-ai/citadel-cli"
BINARY_NAME="citadel"
INSTALL_DIR="/usr/local/bin"

# This standalone provisioner carries the compiled release trust root because
# the source checkout is not available in the image during provisioning.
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

verify_release_manifest() {
    local dir="$1" version="$2" archive="$3" envelope key_id signature_b64 expected
    [ -s "$dir/checksums.txt" ] && [ -s "$dir/checksums.txt.sig" ] || {
        echo "ERROR: Release checksum manifest or signature is missing" >&2; return 1;
    }
    [ "$(wc -c < "$dir/checksums.txt")" -le 65536 ] &&
        [ "$(wc -c < "$dir/checksums.txt.sig")" -le 4096 ] || {
        echo "ERROR: Release manifest or signature is too large" >&2; return 1;
    }
    envelope=$(< "$dir/checksums.txt.sig")
    if [[ ! "$envelope" =~ ^\{\"v\":1,\"key_id\":\"([0-9a-f]{16})\",\"sig\":\"([A-Za-z0-9+/=]+)\"\}$ ]]; then
        echo "ERROR: Release signature has an invalid format" >&2; return 1
    fi
    key_id="${BASH_REMATCH[1]}"
    signature_b64="${BASH_REMATCH[2]}"
    release_public_key "$key_id" > "$dir/release-public.pem" || {
        echo "ERROR: Release signature key is not trusted" >&2; return 1;
    }
    printf '%s' "$signature_b64" | base64 -d > "$dir/signature.raw" || {
        echo "ERROR: Release signature is invalid" >&2; return 1;
    }
    [ "$(wc -c < "$dir/signature.raw")" -eq 64 ] || {
        echo "ERROR: Release signature has an invalid length" >&2; return 1;
    }
    openssl pkeyutl -verify -pubin -inkey "$dir/release-public.pem" -rawin \
        -in "$dir/checksums.txt" -sigfile "$dir/signature.raw" >/dev/null 2>&1 || {
        echo "ERROR: Release signature verification failed or OpenSSL lacks Ed25519 support" >&2; return 1;
    }
    expected=$(LC_ALL=C awk -v prefix="citadel_${version}_" -v target="$archive" '
        {
            if (NF != 2 || length($1) != 64 || $1 !~ /^[0-9a-f]+$/ ||
                index($2, prefix) != 1 || $2 !~ /^[A-Za-z0-9._-]+$/ || seen[$2]++) bad=1
            if ($2 == target) { count++; digest=$1 }
        }
        END { if (bad || count != 1) exit 1; print digest }
    ' "$dir/checksums.txt") || {
        echo "ERROR: Signed checksums do not match this release" >&2; return 1;
    }
    printf '%s' "$expected"
}

# ---------------------------------------------------------------------------
# Detect architecture
# ---------------------------------------------------------------------------

get_arch() {
    local arch
    arch=$(uname -m)
    case "$arch" in
        x86_64|amd64)  echo "amd64" ;;
        aarch64|arm64) echo "arm64" ;;
        *) echo "ERROR: Unsupported architecture: $arch" >&2; exit 1 ;;
    esac
}

ARCH="linux_$(get_arch)"

# ---------------------------------------------------------------------------
# Fetch latest version from GitHub API
# ---------------------------------------------------------------------------

echo "==> Fetching latest release version..."
LATEST_URL="https://api.github.com/repos/${REPO}/releases/latest"
VERSION=$(curl -fsSL --max-time 300 "${LATEST_URL}" | grep '"tag_name":' | sed -E 's/.*"([^"]+)".*/\1/')

if [ -z "$VERSION" ]; then
    echo "ERROR: Could not determine latest version."
    exit 1
fi
[[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || {
    echo "ERROR: Invalid release version." >&2
    exit 1
}

echo "==> Latest version: ${VERSION}"

# ---------------------------------------------------------------------------
# Download, verify, and install
# ---------------------------------------------------------------------------

ARCHIVE="${BINARY_NAME}_${VERSION}_${ARCH}.tar.gz"
DOWNLOAD_URL="https://github.com/${REPO}/releases/download/${VERSION}/${ARCHIVE}"
CHECKSUMS_URL="https://github.com/${REPO}/releases/download/${VERSION}/checksums.txt"

TMP_DIR=$(mktemp -d)
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "==> Downloading ${ARCHIVE}..."
curl -fsSL --max-time 300 --max-filesize 65536 -o "${TMP_DIR}/checksums.txt" "${CHECKSUMS_URL}"
curl -fsSL --max-time 300 --max-filesize 4096 -o "${TMP_DIR}/checksums.txt.sig" "${CHECKSUMS_URL}.sig"
EXPECTED=$(verify_release_manifest "$TMP_DIR" "$VERSION" "$ARCHIVE") || exit 1
curl -fsSL --max-time 300 --max-filesize 536870912 -o "${TMP_DIR}/${ARCHIVE}" "${DOWNLOAD_URL}"

# Verify checksum
echo "==> Verifying checksum..."
ACTUAL=$(sha256sum "${TMP_DIR}/${ARCHIVE}" | cut -d ' ' -f 1)

if [ "${EXPECTED}" != "${ACTUAL}" ]; then
    echo "ERROR: Checksum mismatch!"
    echo "  Expected: ${EXPECTED}"
    echo "  Got:      ${ACTUAL}"
    exit 1
fi

echo "==> Checksum valid."

# Extract and install
tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "${TMP_DIR}"
install -m 755 "${TMP_DIR}/${BINARY_NAME}" "${INSTALL_DIR}/${BINARY_NAME}"

echo "==> Citadel CLI installed: $(${INSTALL_DIR}/${BINARY_NAME} version)"

# ---------------------------------------------------------------------------
# Add citadel user to log-reading groups so journalctl returns entries
# ---------------------------------------------------------------------------

for group in systemd-journal adm; do
    getent group "$group" >/dev/null || { echo "ERROR: Required log-reader group $group is missing" >&2; exit 1; }
done
usermod -aG systemd-journal,adm citadel

# ---------------------------------------------------------------------------
# Create directories
# ---------------------------------------------------------------------------

mkdir -p /etc/citadel
chmod 755 /etc/citadel

# ---------------------------------------------------------------------------
# Create systemd service (disabled -- first-boot enables it)
# ---------------------------------------------------------------------------

echo "==> Creating citadel-worker user service..."

install -d -m 755 /etc/systemd/user
cat > /etc/systemd/user/citadel-worker.service << 'UNIT'
[Unit]
Description=Citadel Worker - AceTeam Sovereign Compute Agent
Documentation=https://github.com/aceteam-ai/citadel-cli
After=podman.socket
Wants=podman.socket

# Only start if citadel init has been run (manifest exists)
ConditionPathExists=/etc/citadel/citadel.yaml

# Defense in depth against a crash-loop self-DoS (#443): if the process keeps
# failing fast, enter a cooldown instead of a 10s restart storm.
StartLimitIntervalSec=300
StartLimitBurst=5

[Service]
Type=simple
ExecStart=/usr/local/bin/citadel work
Restart=always
# Exponential restart backoff (10s -> 5m). The worker also backs off in-process
# on a failed control-plane connect, so this is a secondary safety net (#443).
RestartSec=10
RestartSteps=5
RestartMaxDelaySec=300
Environment=HOME=/home/citadel

# Working directory where citadel looks for its manifest
WorkingDirectory=/home/citadel

# Logging
StandardOutput=journal
StandardError=journal
SyslogIdentifier=citadel-worker

# Generous timeout for container startup
TimeoutStartSec=300

[Install]
WantedBy=default.target
UNIT

systemctl daemon-reload
citadel_uid=$(id -u citadel)
runuser -u citadel -- env HOME=/home/citadel XDG_RUNTIME_DIR="/run/user/${citadel_uid}" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/${citadel_uid}/bus" systemctl --user daemon-reload

echo "==> citadel-worker user service created (first-boot will enable it)."
echo "==> Citadel CLI installation complete."
