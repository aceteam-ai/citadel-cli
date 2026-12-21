#!/usr/bin/env bash
set -euo pipefail

# Run on a host with both engines. Never turn on workspace public egress from
# this fixture; it proves only the socket mount and canary permission path.
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
image="${WORKSPACE_PROXY_RUNTIME_IMAGE:?set a pinned workspace image}"
if [[ ! "$image" =~ ^[[:alnum:]][[:alnum:]._:/-]*@sha256:[[:xdigit:]]{64}$ ]]; then
  echo "WORKSPACE_PROXY_RUNTIME_IMAGE must use a full sha256 digest" >&2
  exit 2
fi
if [[ "$(id -u)" == 0 || "$(id -g)" == 0 ]]; then
  echo "run the fixture as a non-root user and group" >&2
  exit 2
fi
for engine in docker podman; do
  command -v "$engine" >/dev/null || { echo "$engine is required" >&2; exit 2; }
done
if [[ "$(podman info --format '{{.Host.Security.Rootless}}')" != true ]]; then
  echo "the fixture requires rootless Podman" >&2
  exit 2
fi
binary_dir="$(mktemp -d)"
trap 'rm -rf "$binary_dir"' EXIT
(
  cd "$repo_root"
  CGO_ENABLED=0 go build -o "$binary_dir/citadel" ./cmd/citadel
  for engine in docker podman; do
    WORKSPACE_PROXY_RUNTIME_ENGINE="$engine" \
    WORKSPACE_PROXY_RUNTIME_IMAGE="$image" \
    WORKSPACE_PROXY_BINARY="$binary_dir/citadel" \
      go test ./internal/workspaceproxy -run '^TestRuntimeSocketCanary$' -count=1 -v
  done
)
