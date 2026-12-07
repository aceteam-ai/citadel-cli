#!/usr/bin/env bash
# Manual smoke test for the granite-docling document_parse engine
# (citadel-cli#2298). Run it on a GPU host; it is not part of CI.
#
# Starts the engine from the embedded compose file
# (services/compose/granite-docling.yml), the same file citadel materializes on
# a node, under its own compose project, container name and random loopback
# port, so it never touches a running citadel node's containers. It sends one
# bundled sample page (scripts/testdata/granite-docling-sample-page.png) with
# the literal `<doclang>` prompt, requires DocLang back, prints the
# transformers version the image carries, and removes everything it started.
#
# Usage:
#   scripts/granite-docling-smoke.sh [--model ID] [--image REF] [--cache-dir DIR] [--timeout SECS]
#
# --model      ibm-granite/granite-docling-v2-2b (default) or
#              ibm-granite/granite-docling-v2-500m.
# --image      Test a candidate image bump before it is written into the compose
#              file. Must be pinned by digest.
# --cache-dir  HuggingFace cache to mount (default: the compose file's own,
#              ~/citadel-cache/huggingface, shared with the node so weights
#              download once). The first start downloads the model into it.
# --timeout    Seconds to wait for the engine to become ready (default 1200,
#              which covers a first-time model download).
#
# Needs: docker with the compose plugin and the nvidia runtime, curl, base64.
set -euo pipefail

MODEL="ibm-granite/granite-docling-v2-2b"
IMAGE=""
CACHE_DIR=""
TIMEOUT_SECS="${SMOKE_TIMEOUT_SECS:-1200}"

usage() {
  sed -n '2,28p' "$0" | sed 's/^# \{0,1\}//'
  exit "${1:-2}"
}

while [ $# -gt 0 ]; do
  case "$1" in
    --model) MODEL="${2:-}"; shift 2 ;;
    --image) IMAGE="${2:-}"; shift 2 ;;
    --cache-dir) CACHE_DIR="${2:-}"; shift 2 ;;
    --timeout) TIMEOUT_SECS="${2:-}"; shift 2 ;;
    -h|--help) usage 0 ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done

case "$MODEL" in
  ibm-granite/granite-docling-v2-2b|ibm-granite/granite-docling-v2-500m) ;;
  *) echo "--model must be ibm-granite/granite-docling-v2-2b or ibm-granite/granite-docling-v2-500m" >&2; exit 2 ;;
esac
case "$TIMEOUT_SECS" in ''|*[!0-9]*) echo "--timeout must be a number of seconds" >&2; exit 2 ;; esac
command -v docker >/dev/null || { echo "docker is required" >&2; exit 2; }
docker compose version >/dev/null 2>&1 || { echo "the docker compose plugin is required" >&2; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }
command -v base64 >/dev/null || { echo "base64 is required" >&2; exit 2; }

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMPOSE_SRC="$ROOT/services/compose/granite-docling.yml"
SAMPLE="$ROOT/scripts/testdata/granite-docling-sample-page.png"
[ -f "$COMPOSE_SRC" ] || { echo "missing $COMPOSE_SRC" >&2; exit 2; }
[ -f "$SAMPLE" ] || { echo "missing $SAMPLE (regenerate: go run scripts/testdata/gen_granite_docling_sample.go $SAMPLE)" >&2; exit 2; }

PINNED="$(sed -n 's/^[[:space:]]*image:[[:space:]]*\([^[:space:]]*\)[[:space:]]*$/\1/p' "$COMPOSE_SRC" | head -n1)"
[ -n "$PINNED" ] || { echo "could not read the image from $COMPOSE_SRC" >&2; exit 2; }
[ -n "$IMAGE" ] || IMAGE="$PINNED"
case "$IMAGE" in
  *@sha256:*) ;;
  *) echo "refusing an image that is not pinned by digest: $IMAGE" >&2; exit 2 ;;
esac

SUFFIX="$$"
PROJECT="citadel-smoke-granite-docling-$SUFFIX"
CONTAINER="$PROJECT"
PORT="$(( 20000 + RANDOM % 20000 ))"
WORK="$(mktemp -d)"
COMPOSE="$WORK/granite-docling.yml"

cleanup() {
  docker compose -f "$COMPOSE" -p "$PROJECT" down --remove-orphans >/dev/null 2>&1 || true
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

# A private copy of the compose file: the pinned container name would collide
# with a real node's, so it is replaced; the image is replaced when --image was
# given; and the cache mount when --cache-dir was given. Nothing else changes.
sed -e "s|^\([[:space:]]*container_name:\).*|\1 $CONTAINER|" \
    -e "s|^\([[:space:]]*image:\).*|\1 $IMAGE|" "$COMPOSE_SRC" > "$COMPOSE"
if [ -n "$CACHE_DIR" ]; then
  mkdir -p "$CACHE_DIR"
  CACHE_ABS="$(cd "$CACHE_DIR" && pwd)"
  sed -i.bak "s|~/citadel-cache/huggingface:|$CACHE_ABS:|" "$COMPOSE" && rm -f "$COMPOSE.bak"
fi

echo "image:     $IMAGE"
echo "model:     $MODEL"
echo "project:   $PROJECT"
echo "endpoint:  http://127.0.0.1:$PORT"
if command -v nvidia-smi >/dev/null 2>&1; then
  echo "gpu free:  $(nvidia-smi --query-gpu=memory.free --format=csv,noheader | tr '\n' ' ')"
  echo "note: the engine reserves a fraction of the card (GRANITE_DOCLING_GPU_UTIL); stop other engines first if it does not fit"
fi

export CITADEL_GRANITE_DOCLING_HOST_PORT="$PORT"
export GRANITE_DOCLING_MODEL="$MODEL"
docker compose -f "$COMPOSE" -p "$PROJECT" up -d

echo "waiting up to ${TIMEOUT_SECS}s for the engine (the first start downloads the model)..."
deadline=$(( SECONDS + TIMEOUT_SECS ))
until curl -fsS --max-time 5 "http://127.0.0.1:$PORT/v1/models" >/dev/null 2>&1; do
  state="$(docker inspect -f '{{.State.Status}}' "$CONTAINER" 2>/dev/null || echo missing)"
  if [ "$state" != "running" ]; then
    echo "FAIL: container is $state; last log lines:" >&2
    docker logs --tail 40 "$CONTAINER" >&2 || true
    exit 1
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    echo "FAIL: engine not ready after ${TIMEOUT_SECS}s; last log lines:" >&2
    docker logs --tail 40 "$CONTAINER" >&2 || true
    exit 1
  fi
  sleep 5
done
echo "engine is up"

# Informational: the benchmark records the image's transformers version.
TFV="$(docker exec "$CONTAINER" python3 -c 'import transformers; print(transformers.__version__)' 2>/dev/null || true)"
echo "transformers in image: ${TFV:-unknown}"

# One request: the page image, then the literal <doclang> prompt, greedy, with
# special tokens kept (the location tokens are special tokens). max_tokens is
# the adapter's default (docparse.GraniteDoclingMaxTokens), so a request that
# would not fit the served context fails here too; TestSmokeScriptSends... pins it.
IMG_B64="$(base64 < "$SAMPLE" | tr -d '\n')"
REQ="$WORK/request.json"
RESP="$WORK/response.json"
printf '{"model":"%s","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}},{"type":"text","text":"<doclang>"}]}],"max_tokens":4096,"temperature":0,"skip_special_tokens":false}' \
  "$MODEL" "$IMG_B64" > "$REQ"
code="$(curl -sS --max-time 300 -o "$RESP" -w '%{http_code}' \
  -H 'Content-Type: application/json' --data-binary "@$REQ" \
  "http://127.0.0.1:$PORT/v1/chat/completions" || true)"
if [ "$code" != "200" ]; then
  echo "FAIL: chat completion returned HTTP ${code:-none}" >&2
  head -c 600 "$RESP" >&2 || true
  echo >&2
  exit 1
fi

# DocLang shows up as tags plus location tokens. The check is deliberately
# loose: it proves the model answered in its native markup, not that every tag
# is one the Go parser knows (the benchmark measures that).
if ! grep -q '<loc_[0-9]' "$RESP"; then
  echo "FAIL: the reply has no <loc_N> location tokens, so it is not DocLang (special tokens skipped?)" >&2
  head -c 600 "$RESP" >&2
  echo >&2
  exit 1
fi
if ! grep -Eq '<(title|text|section_header[a-z_0-9]*|otsl|list_item|picture|page_header|page_footer|formula)>' "$RESP"; then
  echo "FAIL: the reply has location tokens but none of the expected layout tags" >&2
  head -c 600 "$RESP" >&2
  echo >&2
  exit 1
fi
echo "reply (first 400 bytes):"
head -c 400 "$RESP"
echo
echo "PASS: granite-docling answered with DocLang"
