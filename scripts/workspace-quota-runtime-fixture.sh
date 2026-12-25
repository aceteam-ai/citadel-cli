#!/usr/bin/env bash
set -euo pipefail

# Proves the workspace disk limit against real engines. It mounts a loopback
# XFS filesystem with project quotas and starts a separate Docker daemon and
# Podman storage on it, so it needs root and is meant for a disposable CI
# runner. The runner's own Docker (ext4) is the refusal case.
if [[ "${CI:-}" != true ]]; then
  echo "run this only on a disposable CI runner (CI=true)" >&2
  exit 2
fi
cd "$(dirname "${BASH_SOURCE[0]}")/.."
work="$(mktemp -d)"
mount="$work/xfs"
dockerd_pid=""
cleanup() {
  if [[ -n "$dockerd_pid" ]]; then
    sudo kill "$dockerd_pid" || true
    for _ in $(seq 30); do sudo kill -0 "$dockerd_pid" 2>/dev/null || break; sleep 1; done
  fi
  sudo umount -l "$mount" || true
  sudo rm -rf --one-file-system "$work" || true
}
trap cleanup EXIT

truncate -s 5G "$work/xfs.img"
mkfs.xfs -q "$work/xfs.img"
mkdir "$mount" "$work/bin"
chmod 755 "$work"
sudo mount -o loop,pquota "$work/xfs.img" "$mount"

run_test() { # engine, mount, test name
  # Compile as the runner user; -v shows the engine's own messages in the log.
  local out
  out="$(WORKSPACE_QUOTA_RUNTIME_ENGINE="$1" WORKSPACE_QUOTA_RUNTIME_MOUNT="$2" \
    go test ./cmd -run "^$3\$" -count=1 -v 2>&1)" || { echo "$out"; return 1; }
  echo "$out"
  # A skipped test must not count as proof.
  grep -q -- "--- PASS: $3" <<<"$out"
}

echo "== docker without quota support"
run_test docker "" TestRuntimeWorkspaceQuotaRefusesWithoutSupport

echo "== docker on XFS with project quotas"
sudo dockerd --data-root "$mount/docker" --exec-root "$work/exec" --pidfile "$work/docker.pid" \
  --host "unix://$work/docker.sock" --group "$(id -gn)" --bridge=none --iptables=false --ip6tables=false \
  >"$work/dockerd.log" 2>&1 &
for _ in $(seq 60); do
  DOCKER_HOST="unix://$work/docker.sock" docker info >/dev/null 2>&1 && break
  sleep 1
done
dockerd_pid="$(sudo cat "$work/docker.pid" || true)"
if ! DOCKER_HOST="unix://$work/docker.sock" docker info; then
  cat "$work/dockerd.log" >&2
  exit 1
fi
DOCKER_HOST="unix://$work/docker.sock" run_test docker "$mount" TestRuntimeWorkspaceQuotaCapsWrites

echo "== rootful podman on XFS with project quotas"
podman_bin="$(command -v podman)"
sudo mkdir -p "$mount/podman/volumes"
cat >"$work/bin/podman" <<EOF
#!/bin/sh
exec sudo "$podman_bin" --root "$mount/podman" --runroot "$work/podman-run" --volumepath "$mount/podman/volumes" "\$@"
EOF
chmod +x "$work/bin/podman"
PATH="$work/bin:$PATH" run_test podman "$mount" TestRuntimeWorkspaceQuotaCapsWrites

echo "== rootless podman cannot set quotas"
run_test podman "" TestRuntimeWorkspaceQuotaRefusesWithoutSupport
