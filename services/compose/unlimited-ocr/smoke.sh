#!/usr/bin/env bash
# Manual GPU smoke test for the unlimited-ocr engine (citadel-cli#2347).
#
# Run it on a GPU host; it is not part of CI. This is the unlimited-ocr analogue
# of scripts/granite-docling-smoke.sh. It lives beside the service's Dockerfile
# instead of in scripts/ because this lane may not edit scripts/.
#
# The bug this guards against is an ImportError raised while the model loads:
#
#   This modeling file requires the following packages that were not found in
#   your environment: addict, matplotlib.
#
# Model load finishes before the OpenAI server answers /v1/models, so a ready
# engine proves the derived image carries both packages. The script builds the
# derived image (compose/unlimited-ocr/Dockerfile) from its digest-pinned base,
# starts it under a private compose project/container name/loopback port so it
# never touches a running node, then removes everything it started.
#
# Usage:
#   services/compose/unlimited-ocr/smoke.sh [--timeout SECS] [--cache-dir DIR]
#
# --cache-dir  HuggingFace cache to mount (default: the compose file's own,
#              so weights download once). The first start downloads the model.
# --timeout    Seconds to wait for the engine to become ready (default 1800).
#
# Needs: docker with the compose plugin and the nvidia runtime, curl.
set -euo pipefail

# set_yaml_value FILE KEY VALUE: rewrite every `KEY: ...` line, keeping its
# indent. Plain string surgery, never sed: a value may contain sed's
# metacharacters and must land in the copy exactly as given.
set_yaml_value() {
  local file="$1" key="$2" value="$3" line indent out="$1.new"
  : > "$out"
  while IFS= read -r line || [ -n "$line" ]; do
    indent="${line%%[![:space:]]*}"
    if [[ "${line#"$indent"}" == "$key:"* ]]; then
      line="$indent$key: $value"
    fi
    printf '%s\n' "$line" >> "$out"
  done < "$file"
  mv "$out" "$file"
}

replace_literal() {
  local file="$1" old="$2" new="$3" line before out="$1.new"
  : > "$out"
  while IFS= read -r line || [ -n "$line" ]; do
    if [[ "$line" == *"$old"* ]]; then
      before="${line%%"$old"*}"
      line="$before$new${line#*"$old"}"
    fi
    printf '%s\n' "$line" >> "$out"
  done < "$file"
  mv "$out" "$file"
}

TIMEOUT_SECS="${SMOKE_TIMEOUT_SECS:-1800}"
CACHE_DIR=""

usage() {
  sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'
  exit "${1:-2}"
}

while [ $# -gt 0 ]; do
  case "$1" in
    --cache-dir) CACHE_DIR="${2:-}"; shift 2 ;;
    --timeout) TIMEOUT_SECS="${2:-}"; shift 2 ;;
    -h|--help) usage 0 ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done

case "$TIMEOUT_SECS" in ''|*[!0-9]*) echo "--timeout must be a number of seconds" >&2; exit 2 ;; esac
command -v docker >/dev/null || { echo "docker is required" >&2; exit 2; }
docker compose version >/dev/null 2>&1 || { echo "the docker compose plugin is required" >&2; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
COMPOSE_SRC="$ROOT/services/compose/unlimited-ocr.yml"
DOCKERFILE="$HERE/Dockerfile"
[ -f "$COMPOSE_SRC" ] || { echo "missing $COMPOSE_SRC" >&2; exit 2; }
[ -f "$DOCKERFILE" ] || { echo "missing $DOCKERFILE" >&2; exit 2; }

# Refuse to start from a floating base: the whole point of the derived image is
# a pinned base plus the two missing packages.
if ! grep -Eq '^[[:space:]]*FROM[[:space:]].*@sha256:[0-9a-f]{64}[[:space:]]*$' "$DOCKERFILE"; then
  echo "FAIL: $DOCKERFILE does not pin its FROM image by digest" >&2
  exit 2
fi

SUFFIX="$$"
PROJECT="citadel-smoke-unlimited-ocr-$SUFFIX"
CONTAINER="$PROJECT"
PORT="$(( 20000 + RANDOM % 20000 ))"
WORK="$(mktemp -d)"
COMPOSE="$WORK/unlimited-ocr.yml"

cleanup() {
  docker compose -f "$COMPOSE" -p "$PROJECT" down --remove-orphans >/dev/null 2>&1 || true
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

# A private copy of the compose file and its build context: the pinned container
# name would collide with a real node's. The cache mount is replaced only when
# --cache-dir was given.
cp "$COMPOSE_SRC" "$COMPOSE"
cp -r "$HERE" "$WORK/unlimited-ocr"
set_yaml_value "$COMPOSE" container_name "$CONTAINER"
if [ -n "$CACHE_DIR" ]; then
  mkdir -p "$CACHE_DIR"
  CACHE_ABS="$(cd "$CACHE_DIR" && pwd)"
  nl=$'\n'
  case "$CACHE_ABS" in
    *:*|*\"*|*\'*|*"$nl"*) echo "--cache-dir may not contain ':', quotes or newlines (it becomes a compose volume source)" >&2; exit 2 ;;
  esac
  # shellcheck disable=SC2088 # the compose file contains a literal ~
  replace_literal "$COMPOSE" "~/citadel-cache/huggingface:" "$CACHE_ABS:"
fi

echo "compose:   $COMPOSE_SRC"
echo "project:   $PROJECT"
echo "endpoint:  http://127.0.0.1:$PORT"
if command -v nvidia-smi >/dev/null 2>&1; then
  echo "gpu free:  $(nvidia-smi --query-gpu=memory.free --format=csv,noheader | tr '\n' ' ')"
fi

export CITADEL_UNLIMITED_OCR_HOST_PORT="$PORT"
docker compose -f "$COMPOSE" -p "$PROJECT" up -d --build

echo "waiting up to ${TIMEOUT_SECS}s for the engine (the first start downloads the model)..."
deadline=$(( SECONDS + TIMEOUT_SECS ))
until curl -fsS --max-time 5 "http://127.0.0.1:$PORT/v1/models" >/dev/null 2>&1; do
  state="$(docker inspect -f '{{.State.Status}}' "$CONTAINER" 2>/dev/null || echo missing)"
  if [ "$state" != "running" ]; then
    echo "FAIL: container is $state; last log lines:" >&2
    docker logs --tail 60 "$CONTAINER" >&2 || true
    exit 1
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    echo "FAIL: engine not ready after ${TIMEOUT_SECS}s; last log lines:" >&2
    docker logs --tail 60 "$CONTAINER" >&2 || true
    exit 1
  fi
  sleep 5
done

if docker logs "$CONTAINER" 2>&1 | grep -q 'ImportError.*addict.*matplotlib'; then
  echo "FAIL: the engine logged the missing-package ImportError" >&2
  exit 1
fi

echo "engine is up"
echo "PASS: unlimited-ocr loaded the model and served /v1/models"
