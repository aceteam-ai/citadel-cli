#!/usr/bin/env bash
# Release smoke test for the pinned llama.cpp engine image (citadel-cli#2202).
#
# Starts llama-server from the image pinned in the embedded compose file on a
# small GGUF you supply, and requires one chat completion to succeed. It never
# downloads a model and never touches a running citadel node: the container has
# its own name, a random loopback port and a read-only bind of the model.
#
# Usage:
#   scripts/smoke-llamacpp-image.sh --model /path/to/small.gguf [--variant cuda|cpu] [--image REF]
#
# Run it with a model of the architecture family you need the image to support
# when that matters for the release (for example a small Qwen4 GGUF), and once
# with any tiny GGUF otherwise. --variant cuda (default) needs the nvidia
# container runtime; --variant cpu runs anywhere. Pass --image only to test a
# candidate bump before it is written into the compose files.
set -euo pipefail

MODEL=""
VARIANT="cuda"
IMAGE=""
TIMEOUT_SECS="${SMOKE_TIMEOUT_SECS:-240}"

usage() {
  sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'
  exit "${1:-2}"
}

while [ $# -gt 0 ]; do
  case "$1" in
    --model) MODEL="${2:-}"; shift 2 ;;
    --variant) VARIANT="${2:-}"; shift 2 ;;
    --image) IMAGE="${2:-}"; shift 2 ;;
    -h|--help) usage 0 ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done

[ -n "$MODEL" ] || { echo "--model is required (a local .gguf path)" >&2; usage; }
[ -f "$MODEL" ] || { echo "model not found: $MODEL" >&2; exit 2; }
case "$MODEL" in *.gguf) ;; *) echo "model must be a .gguf file: $MODEL" >&2; exit 2 ;; esac
command -v docker >/dev/null || { echo "docker is required" >&2; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
case "$VARIANT" in
  cuda) COMPOSE="$ROOT/services/compose/llamacpp.yml"; GPU_ARGS=(--gpus all) ;;
  cpu) COMPOSE="$ROOT/services/compose/llamacpp.darwin.yml"; GPU_ARGS=() ;;
  *) echo "--variant must be cuda or cpu" >&2; exit 2 ;;
esac

if [ -z "$IMAGE" ]; then
  IMAGE="$(sed -n 's/^[[:space:]]*image:[[:space:]]*\(ghcr\.io\/ggml-org\/llama\.cpp:[^[:space:]]*\)[[:space:]]*$/\1/p' "$COMPOSE" | head -n1)"
fi
[ -n "$IMAGE" ] || { echo "could not read the pinned image from $COMPOSE" >&2; exit 2; }
case "$IMAGE" in
  *@sha256:*) ;;
  *) echo "refusing an image that is not pinned by digest: $IMAGE" >&2; exit 2 ;;
esac

NAME="citadel-smoke-llamacpp-$$"
PORT="$(( 20000 + RANDOM % 20000 ))"
MODEL_DIR="$(cd "$(dirname "$MODEL")" && pwd)"
MODEL_FILE="$(basename "$MODEL")"

cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT

echo "image:   $IMAGE"
echo "variant: $VARIANT"
echo "model:   $MODEL_DIR/$MODEL_FILE"

# The ${arr[@]+...} form keeps an empty GPU_ARGS valid under set -u on bash
# older than 4.4 (stock macOS). Only the model file is mounted, read-only.
docker run -d --name "$NAME" ${GPU_ARGS[@]+"${GPU_ARGS[@]}"} \
  -p "127.0.0.1:${PORT}:8080" \
  -v "${MODEL_DIR}/${MODEL_FILE}:/models/${MODEL_FILE}:ro" \
  "$IMAGE" \
  --host 0.0.0.0 --port 8080 --model "/models/${MODEL_FILE}" -c 512 >/dev/null

deadline=$(( $(date +%s) + TIMEOUT_SECS ))
until curl -fsS "http://127.0.0.1:${PORT}/health" >/dev/null 2>&1; do
  if [ "$(docker inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null)" != "true" ]; then
    echo "FAIL: llama-server exited before becoming healthy. Last log lines:" >&2
    docker logs --tail 40 "$NAME" >&2 || true
    exit 1
  fi
  if [ "$(date +%s)" -ge "$deadline" ]; then
    echo "FAIL: llama-server not healthy within ${TIMEOUT_SECS}s. Last log lines:" >&2
    docker logs --tail 40 "$NAME" >&2 || true
    exit 1
  fi
  sleep 2
done

RESP="$(curl -fsS "http://127.0.0.1:${PORT}/v1/chat/completions" \
  -H 'Content-Type: application/json' \
  -d '{"messages":[{"role":"user","content":"Say hello."}],"max_tokens":8,"temperature":0}')" || {
  echo "FAIL: completion request failed. Last log lines:" >&2
  docker logs --tail 40 "$NAME" >&2 || true
  exit 1
}

# A completion must carry a choices array; the text itself is model-dependent.
if ! printf '%s' "$RESP" | grep -q '"choices"'; then
  echo "FAIL: response has no choices: $RESP" >&2
  exit 1
fi
echo "OK: $IMAGE completed one chat request"
