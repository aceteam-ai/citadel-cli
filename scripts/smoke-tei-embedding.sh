#!/usr/bin/env bash
# Opt-in smoke for the TEI embedding path (citadel-cli#1933).
#
# Starts the TEI image named in services/compose/tei.yml with a tiny model on a
# random loopback port, then runs the live-TEI integration test, which sends
# `embedding` jobs through EmbeddingHandler.Execute. It needs a container
# engine that runs Linux containers (Docker, Docker Desktop or Podman); on a
# host without one it skips, or fails with --require. It never touches a
# running citadel node: the container has its own name and port and no volume.
#
# Usage:
#   scripts/smoke-tei-embedding.sh [--require] [--engine docker|podman]
#       [--model ID] [--revision REV] [--dim N] [--image REF]
#
# Defaults: sentence-transformers/all-MiniLM-L6-v2 (384 dims), the image tag
# tei.yml falls back to on a node without a usable GPU. The image is amd64
# only, so on an arm64 host (Apple Silicon) it runs under emulation (#1048).
# SMOKE_TIMEOUT_SECS bounds the wait for the model download and load.
set -euo pipefail

REQUIRE=0
ENGINE=""
MODEL="sentence-transformers/all-MiniLM-L6-v2"
REVISION=""
DIM="384"
IMAGE=""
TIMEOUT_SECS="${SMOKE_TIMEOUT_SECS:-600}"

usage() {
  sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//'
  exit "${1:-2}"
}

while [ $# -gt 0 ]; do
  case "$1" in
    --require) REQUIRE=1; shift ;;
    --engine) ENGINE="${2:-}"; shift 2 ;;
    --model) MODEL="${2:-}"; shift 2 ;;
    --revision) REVISION="${2:-}"; shift 2 ;;
    --dim) DIM="${2:-}"; shift 2 ;;
    --image) IMAGE="${2:-}"; shift 2 ;;
    -h|--help) usage 0 ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done

case "$DIM" in ''|*[!0-9]*|0) echo "--dim must be a positive integer" >&2; exit 2 ;; esac
[ -n "$MODEL" ] || { echo "--model must not be empty" >&2; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }
command -v go >/dev/null || { echo "go is required" >&2; exit 2; }

# no_engine skips (exit 0) unless --require, so the smoke can be called on any
# runner and only reports a failure where a Linux engine was promised.
no_engine() {
  if [ "$REQUIRE" = 1 ]; then
    echo "FAIL: $1" >&2
    exit 1
  fi
  echo "SKIP: $1"
  exit 0
}

# linux_engine succeeds when the named engine is installed and its server runs
# Linux containers (a Windows-containers Docker Desktop does not).
linux_engine() {
  local eng="$1" os=""
  command -v "$eng" >/dev/null 2>&1 || return 1
  case "$eng" in
    docker) os="$(docker info --format '{{.OSType}}' 2>/dev/null)" || return 1 ;;
    podman) os="$(podman info --format '{{.Host.OS}}' 2>/dev/null)" || return 1 ;;
    *) return 1 ;;
  esac
  [ "$os" = "linux" ]
}

if [ -n "$ENGINE" ]; then
  case "$ENGINE" in docker|podman) ;; *) echo "--engine must be docker or podman" >&2; exit 2 ;; esac
  linux_engine "$ENGINE" || no_engine "$ENGINE is not available or does not run Linux containers"
else
  for eng in docker podman; do
    if linux_engine "$eng"; then ENGINE="$eng"; break; fi
  done
  [ -n "$ENGINE" ] || no_engine "no container engine that runs Linux containers (docker or podman)"
fi

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
if [ -z "$IMAGE" ]; then
  # The image tag tei.yml uses when no GPU tag is injected, so the smoke tracks
  # the shipped compose file instead of a second copy of the version.
  IMAGE="$(sed -n 's/^[[:space:]]*image:[[:space:]]*\(ghcr\.io\/huggingface\/text-embeddings-inference\):\${CITADEL_TEI_IMAGE_TAG:-\([^}]*\)}[[:space:]]*$/\1:\2/p' \
    "$ROOT/services/compose/tei.yml" | head -n1)"
fi
[ -n "$IMAGE" ] || { echo "could not read the TEI image from services/compose/tei.yml" >&2; exit 2; }

NAME="citadel-smoke-tei-$$"
cleanup() { "$ENGINE" rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT

dump_logs() { "$ENGINE" logs --tail 40 "$NAME" >&2 2>&1 || true; }

MODEL_ARGS=(--model-id "$MODEL")
if [ -n "$REVISION" ]; then MODEL_ARGS+=(--revision "$REVISION"); fi

echo "engine: $ENGINE"
echo "image:  $IMAGE"
echo "model:  $MODEL${REVISION:+ @ $REVISION} ($DIM dims)"

# Same flags as tei.yml: float32 and single-thread MKL/OMP/RAYON, the only CPU
# combination proven stable on this image. An empty host port lets the engine
# pick a free loopback port, read back below.
"$ENGINE" run -d --name "$NAME" --platform linux/amd64 \
  -p "127.0.0.1::80" \
  -e MKL_NUM_THREADS=1 -e OMP_NUM_THREADS=1 -e RAYON_NUM_THREADS=1 \
  "$IMAGE" "${MODEL_ARGS[@]}" --dtype float32 >/dev/null

ADDR="$("$ENGINE" port "$NAME" 80/tcp | head -n1)"
PORT="${ADDR##*:}"
case "$PORT" in ''|*[!0-9]*) echo "FAIL: could not read the published port ($ADDR)" >&2; exit 1 ;; esac
URL="http://127.0.0.1:${PORT}"

deadline=$(( $(date +%s) + TIMEOUT_SECS ))
until curl -fsS "$URL/health" >/dev/null 2>&1; do
  if [ "$("$ENGINE" inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null)" != "true" ]; then
    echo "FAIL: TEI exited before becoming healthy. Last log lines:" >&2
    dump_logs
    exit 1
  fi
  if [ "$(date +%s)" -ge "$deadline" ]; then
    echo "FAIL: TEI not healthy within ${TIMEOUT_SECS}s. Last log lines:" >&2
    dump_logs
    exit 1
  fi
  sleep 3
done

cd "$ROOT"
if ! CITADEL_TEI_URL="$URL" CITADEL_TEI_EXPECT_DIM="$DIM" CITADEL_REQUIRE_LIVE_TEI=1 \
  go test -tags integration -count=1 -run '^TestEmbeddingHandlerLiveTEI$' ./internal/jobs/ -v; then
  echo "FAIL: embedding job against live TEI failed. Last log lines:" >&2
  dump_logs
  exit 1
fi
echo "OK: embedding job served by $IMAGE ($MODEL)"
