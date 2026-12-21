#!/usr/bin/env bash
set -euo pipefail

# Run on a host with both engines. Never turn on workspace public egress from
# this fixture; it proves only the socket mount and canary permission path.
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
image="${WORKSPACE_PROXY_RUNTIME_IMAGE:?set a pinned workspace image}"
case "$image" in
  *@sha256:*) ;;
  *) echo "WORKSPACE_PROXY_RUNTIME_IMAGE must use a digest" >&2; exit 2 ;;
esac
for engine in docker podman; do
  command -v "$engine" >/dev/null || { echo "$engine is required" >&2; exit 2; }
done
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
