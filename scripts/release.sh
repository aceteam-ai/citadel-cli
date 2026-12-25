#!/bin/bash
# release.sh — Release automation for Citadel CLI
#
# CI builds the unsigned draft after a reviewed VERSION bump. This operator
# entrypoint verifies it, signs locally, publishes and updates Homebrew.
# The previous all-local engine is explicit emergency recovery only.
#
# Usage:
#   ./scripts/release.sh --cut X.Y.Z          # Create release/vX.Y.Z, open its bump PR
#   ./scripts/notarize-draft.sh vX.Y.Z --apple-only # Apple-only transformation
#   ./scripts/sign-windows-draft.sh vX.Y.Z --windows-only \
#       --endpoint URL --account NAME --profile NAME   # Windows-only Authenticode stage
#   ./scripts/release.sh --sign-draft vX.Y.Z  # Sign the manifest; leave a draft
#   ./scripts/release.sh --publish-draft vX.Y.Z # Verify and publish a signed draft
#   ./scripts/release.sh --draft-status      # Read-only stage and age per draft
#   ./scripts/release.sh --legacy ...        # Operator-only old-engine recovery
#
# Order: --cut, merge the bump PR into release/vX.Y.Z, CI draft, Apple stage,
# Windows stage, --sign-draft, --publish-draft.
# Every stage runs from a clean checkout of fresh origin/release/vX.Y.Z (the
# branch is derived from the tag), never from main, so main can keep moving
# while a release is in flight. The release bump never lands on main; main's
# VERSION file is informational. See docs/release-signing.md.
# The two platform stages may run in either order; --sign-draft refuses a
# draft unless both receipts are present and match their assets. Windows stage
# inputs: see docs/windows-code-signing.md.
#
# Normal releases use VERSION from the merged PR and ldflags at build time.
# The legacy engine retains its tag-derived version and resume journal.

set -euo pipefail

# ── Be gentle with the build host ─────────────────────────────────────────
#
# The release gate runs `go test ./...` and six cross-compiles. On a shared
# build host that can starve other work, so by default the whole run is
# re-executed once under a CPU limit:
#   - CITADEL_RELEASE_CPUS (default 4): Go parallelism (GOMAXPROCS and
#     `go test`/`go build -p`).
#   - CITADEL_RELEASE_CPU_QUOTA (default 400%): a hard cgroup cap via a
#     transient `systemd-run --user --scope`, when a user manager is available.
#     Set it to "off" to skip the cap.
#   - nice 19 and idle-class I/O priority, when available.
# Set CITADEL_RELEASE_GENTLE=off to run at full speed.
if [[ "${CITADEL_RELEASE_GENTLE:-on}" != "off" && -z "${CITADEL_RELEASE_GENTLE_ACTIVE:-}" ]]; then
  export CITADEL_RELEASE_GENTLE_ACTIVE=1
  _cpus="${CITADEL_RELEASE_CPUS:-4}"
  if ! [[ "$_cpus" =~ ^[1-9][0-9]*$ ]]; then
    echo "CITADEL_RELEASE_CPUS must be a positive integer, got: $_cpus" >&2
    exit 1
  fi
  export GOMAXPROCS="$_cpus"
  export GOFLAGS="${GOFLAGS:+$GOFLAGS }-p=$_cpus"
  _prefix=()
  _quota="${CITADEL_RELEASE_CPU_QUOTA:-400%}"
  # Probe with a no-op scope first, so a host without a usable user manager
  # falls back to nice/ionice instead of failing the release.
  if [[ "$_quota" != "off" ]] && command -v systemd-run >/dev/null 2>&1 \
     && systemd-run --user --scope --quiet -p "CPUQuota=$_quota" -- true >/dev/null 2>&1; then
    _prefix+=(systemd-run --user --scope --quiet -p "CPUQuota=$_quota" --)
  fi
  command -v ionice >/dev/null 2>&1 && _prefix+=(ionice -c 3)
  command -v nice >/dev/null 2>&1 && _prefix+=(nice -n 19)
  if ((${#_prefix[@]} > 0)); then
    exec "${_prefix[@]}" "$0" "$@"
  fi
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

# Cut: branch release/vX.Y.Z off fresh, green origin/main and open the bump PR.
if [[ "${1:-}" == "--cut" ]]; then
  if [[ "$#" -ne 2 ]]; then
    echo "Usage: scripts/release.sh --cut X.Y.Z" >&2
    exit 1
  fi
  exec python3 -I -B "$SCRIPT_DIR/release_draft.py" cut "$2"
fi

# Read-only draft status: each draft's stage and age. Exits 2 when a draft has
# gone two hours without stage A, so the operator's loop can alert on it.
if [[ "${1:-}" == "--draft-status" ]]; then
  if [[ "$#" -ne 1 ]]; then
    echo "Usage: scripts/release.sh --draft-status" >&2
    exit 1
  fi
  exec python3 -I -B "$SCRIPT_DIR/release_draft.py" status
fi

# Primary release path: CI builds the unsigned draft; the operator performs
# only verification, local signing, publication and the Homebrew update here.
if [[ "${1:-}" == "--apple-only" && "$#" -eq 3 ]]; then
  exec python3 -I -B "$SCRIPT_DIR/release_draft.py" apple "$2" --notary-profile "$3"
fi
if [[ "${1:-}" == "--windows-only" && "$#" -eq 5 ]]; then
  exec python3 -I -B "$SCRIPT_DIR/release_draft.py" windows "$2" \
    "--endpoint=$3" "--account=$4" "--profile=$5"
fi
if [[ "${1:-}" == "--sign-draft" || "${1:-}" == "--publish-draft" ]]; then
  if [[ "$#" -ne 2 ]]; then
    echo "Usage: scripts/release.sh --sign-draft|--publish-draft vX.Y.Z" >&2
    exit 1
  fi
  mode=sign
  [[ "$1" == "--publish-draft" ]] && mode=publish
  exec python3 -I -B "$SCRIPT_DIR/release_draft.py" "$mode" "$2"
fi
if [[ "${1:-}" != "--legacy" ]]; then
  echo "Cut with scripts/release.sh --cut X.Y.Z, merge its bump PR, then scripts/release.sh --sign-draft vX.Y.Z." >&2
  echo "The old all-local engine requires the explicit --legacy recovery option." >&2
  exit 2
fi
shift

# ── Project config ─────────────────────────────────────────────────────────

RELEASE_PROJECT_NAME="citadel-cli"
RELEASE_TAG_PREFIX="v"
RELEASE_GITHUB_REPO="aceteam-ai/citadel-cli"
RELEASE_HAS_PRODUCTION="false"
RELEASE_STATE_DIR="$REPO_ROOT/.release"

# Offline Ed25519 release-signing key (PKCS#8 PEM). checksums.txt is signed
# with it and the updater refuses releases without a valid signature. See
# docs/release-signing.md.
RELEASE_SIGNING_KEY="${CITADEL_RELEASE_SIGNING_KEY:-${HOME}/.config/citadel-release/release-signing-ed25519.pem}"

# ── Config hooks ───────────────────────────────────────────────────────────

hook_get_version() {
  local tag
  tag=$(git tag --list 'v*' --sort=-version:refname 2>/dev/null | head -1)
  if [[ -n "$tag" ]]; then
    echo "${tag#v}"
  else
    echo "0.0.0"
  fi
}

hook_set_version() {
  # Version is set via git tag + ldflags at build time, not a file
  true
}

hook_release_notes_preamble() {
  # Stamp the fabric wire-protocol compatibility line into the release notes
  # (issue #363). Read the integer straight from the Go constant so it is never
  # hand-maintained.
  local proto
  proto=$(grep -oE 'FabricProtocolVersion[[:space:]]*=[[:space:]]*[0-9]+' \
    "$REPO_ROOT/internal/protocol/protocol.go" 2>/dev/null | grep -oE '[0-9]+$')
  [[ -z "$proto" ]] && return 0
  echo "**Fabric protocol: v${proto}** — the citadel-cli ↔ aceteam node/control-plane wire-contract version (#363). Bumped only on breaking wire changes, independent of this release version."
  echo
}

hook_preflight() {
  # Fail before tagging if the signing key is missing, unreadable, or not in
  # the compiled trusted key set. Prints only the key id.
  if [[ ! -r "$RELEASE_SIGNING_KEY" ]]; then
    err "Release signing key not readable: $RELEASE_SIGNING_KEY"
    err "Set CITADEL_RELEASE_SIGNING_KEY to the offline signing key path."
    return 1
  fi
  go run ./scripts/releasesign check --key "$RELEASE_SIGNING_KEY"
}

hook_pre_publish() {
  # Releases created since immutable releases were enabled cannot gain assets
  # later, so the signature must be attached at creation. Refuse to
  # publish unless the signature is present and verifies for this tag.
  local version
  version=$(read_state "target_version")
  local release_dir="$REPO_ROOT/release"
  if [[ ! -f "$release_dir/checksums.txt.sig" ]]; then
    err "checksums.txt.sig is missing from $release_dir"
    return 1
  fi
  go run ./scripts/releasesign verify --tag "v${version}" \
    --in "$release_dir/checksums.txt" --sig "$release_dir/checksums.txt.sig"
}

# Legacy engine only (explicit emergency recovery): it still tags from main.
# The primary path above is the release-branch flow and never reaches this hook.
# The test gate trusts main's CI instead of re-running it here: CI already
# runs the full suite, vet and lint on every main commit, and re-running them
# on the release host duplicates that work on a shared machine. The release
# must be cut from a clean tree at origin/main where every CI check succeeded.
# Set CITADEL_RELEASE_LOCAL_TESTS=1 to run go test and go vet locally instead.
hook_test() {
  if [[ "${CITADEL_RELEASE_LOCAL_TESTS:-0}" == "1" ]]; then
    info "Running Go tests locally (CITADEL_RELEASE_LOCAL_TESTS=1)..."
    go test ./...
    info "Running Go vet..."
    go vet ./...
    return
  fi

  # git status --porcelain also lists untracked files: go build compiles any
  # stray .go file in the tree, and CI never saw those.
  local dirty
  dirty=$(git status --porcelain --untracked-files=all)
  if [[ -n "$dirty" ]]; then
    err "The working tree has uncommitted or untracked files; CI did not test them:"
    printf '%s\n' "$dirty" | head -20 >&2
    return 1
  fi
  local sha main_sha
  sha=$(git rev-parse HEAD)
  git fetch -q origin main
  main_sha=$(git rev-parse origin/main)
  if [[ "$sha" != "$main_sha" ]]; then
    err "HEAD ($sha) is not origin/main ($main_sha); release only from a CI-tested main commit."
    return 1
  fi

  info "Checking main CI at ${sha:0:12} (set CITADEL_RELEASE_LOCAL_TESTS=1 to test locally instead)..."
  # Every check run at the commit must have finished as success, skipped or
  # neutral: the "Build + Test" aggregate is required, and a red lint, vet or
  # Windows job under another name blocks the release too. A re-run check
  # counts by its latest attempt.
  local report
  if ! report=$(gh api --paginate "repos/${RELEASE_GITHUB_REPO}/commits/${sha}/check-runs?per_page=100" \
      --jq '.check_runs[] | [.name, (.completed_at // ""), .status, (.conclusion // "")] | @tsv'); then
    err "Could not read CI check runs for ${sha}."
    return 1
  fi
  local latest bad
  latest=$(printf '%s\n' "$report" | sort -t$'\t' -k1,1 -k2,2 | awk -F'\t' 'NF{last[$1]=$0} END{for (n in last) print last[n]}')
  if ! printf '%s\n' "$latest" | awk -F'\t' '$1=="Build + Test"{f=1} END{exit !f}'; then
    err "Required check \"Build + Test\" has not run at ${sha:0:12}. Wait for CI."
    return 1
  fi
  bad=$(printf '%s\n' "$latest" | awk -F'\t' 'NF && !($3=="completed" && ($4=="success" || $4=="skipped" || $4=="neutral")){print "  " $1 ": " $3 " " $4}')
  if [[ -n "$bad" ]]; then
    err "CI at ${sha:0:12} is not all green. Wait for CI, re-run flakes, or fix main:"
    printf '%s\n' "$bad" >&2
    return 1
  fi
  info "Main CI passed at ${sha:0:12} ($(printf '%s\n' "$latest" | grep -c .) checks)."
}

hook_build() {
  local version
  version=$(read_state "target_version")
  if [[ -z "$version" ]]; then
    fatal "No target version found in state."
  fi

  info "Building citadel-cli v${version} for all platforms..."

  local release_dir="$REPO_ROOT/release"
  rm -rf "$release_dir"
  mkdir -p "$release_dir"

  local ldflags="-X github.com/aceteam-ai/citadel-cli/cmd.version=${version}"
  local platforms=(
    "linux/amd64"
    "linux/arm64"
    "darwin/amd64"
    "darwin/arm64"
    "windows/amd64"
    "windows/arm64"
  )

  for platform in "${platforms[@]}"; do
    local os="${platform%/*}"
    local arch="${platform#*/}"
    local ext=""
    [[ "$os" == "windows" ]] && ext=".exe"

    info "  Building ${os}/${arch}..."
    local build_dir
    build_dir=$(mktemp -d)

    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build \
      -tags=ts_omit_peerapiserver \
      -ldflags "$ldflags" \
      -o "$build_dir/citadel${ext}" \
      ./cmd/citadel

    local archive_name="citadel_v${version}_${os}_${arch}"
    if [[ "$os" == "windows" ]]; then
      # Ship the double-click launcher (citadel-start.exe) alongside the CLI
      # (citadel.exe). The launcher is the obvious clickable "start the node"
      # entrypoint; citadel.exe remains the CLI for terminal use. This replaces
      # the old citadel.bat wrapper (#508).
      CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build \
        -o "$build_dir/citadel-start${ext}" \
        ./cmd/citadel-start
      (cd "$build_dir" && zip -q "$release_dir/${archive_name}.zip" "citadel${ext}" "citadel-start${ext}")
    else
      tar -czf "$release_dir/${archive_name}.tar.gz" -C "$build_dir" "citadel${ext}"
    fi

    rm -rf "$build_dir"
  done

  (cd "$release_dir" && sha256sum * > checksums.txt)

  info "Signing checksums.txt..."
  go run ./scripts/releasesign sign --key "$RELEASE_SIGNING_KEY" --tag "v${version}" \
    --in "$release_dir/checksums.txt" --out "$release_dir/checksums.txt.sig"

  ok "Built $(ls "$release_dir"/*.tar.gz "$release_dir"/*.zip 2>/dev/null | wc -l) archives"
  ls -lh "$release_dir/"
}

hook_artifact() {
  local release_dir="$REPO_ROOT/release"
  if [[ -d "$release_dir" ]]; then
    find "$release_dir" -type f \( -name '*.tar.gz' -o -name '*.zip' -o -name 'checksums.txt' -o -name 'checksums.txt.sig' \) | sort
  fi
}

hook_post_release() {
  local version
  version=$(read_state "target_version")
  [[ -z "$version" ]] && version=$(hook_get_version)

  info "Updating Homebrew tap (aceteam-ai/homebrew-tap)..."
  # Feed the freshly built checksums.txt so the tap update doesn't have to wait
  # for GitHub to finish processing the just-created release assets.
  if CHECKSUMS_FILE="$REPO_ROOT/release/checksums.txt" \
       bash "$SCRIPT_DIR/update-homebrew-tap.sh" "$version"; then
    ok "Homebrew tap updated to ${version}."
  else
    warn "Homebrew tap update failed — run it manually once the release is up:"
    warn "  ./scripts/update-homebrew-tap.sh ${version}"
  fi

  info "Citadel OS will pick up the new CLI version on next ISO build."
}

# ── Load engine and run ────────────────────────────────────────────────────

source "$SCRIPT_DIR/release-engine.sh"
engine_main "$@"
