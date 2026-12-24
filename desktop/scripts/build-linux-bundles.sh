#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
Usage: build-linux-bundles.sh <x86_64-unknown-linux-gnu|aarch64-unknown-linux-gnu>

Build one unsigned, architecture-specific Citadel Debian package and AppImage
with Tauri on a Linux host of the same architecture. Native acceptance,
signing, repository publishing and service supervision are separate gates.
EOF
}

# Prints the ELF e_machine value (little-endian hex) for a supported target.
target_elf_machine() {
  case "${1:-}" in
    x86_64-unknown-linux-gnu) printf '%s\n' 3e00 ;;
    aarch64-unknown-linux-gnu) printf '%s\n' b700 ;;
    *)
      echo "Unsupported Linux target: ${1:-<missing>}" >&2
      return 2
      ;;
  esac
}

target_host_machine() {
  case "${1:-}" in
    x86_64-unknown-linux-gnu) printf '%s\n' x86_64 ;;
    aarch64-unknown-linux-gnu) printf '%s\n' aarch64 ;;
    *)
      echo "Unsupported Linux target: ${1:-<missing>}" >&2
      return 2
      ;;
  esac
}

# Reads only the fixed ELF identification and header fields, so no external
# file-type tool is trusted. Accepts 64-bit little-endian executables
# (ET_EXEC for the static Go helper, ET_DYN for a position-independent app).
validate_elf_machine() {
  local path="$1"
  local expected_machine="$2"
  local label="$3"
  local header

  if [[ -L "$path" || ! -f "$path" || ! -x "$path" ]]; then
    echo "$label must be a non-symlink regular executable file: $path" >&2
    return 1
  fi
  if ! header="$(od -An -tx1 -N20 -- "$path" | tr -d ' \n')"; then
    echo "Could not inspect $label: $path" >&2
    return 1
  fi
  if [[ ${#header} -ne 40 || "${header:0:8}" != 7f454c46 ]]; then
    echo "$label is not an ELF file: $path" >&2
    return 1
  fi
  if [[ "${header:8:4}" != 0201 ]]; then
    echo "$label must be a 64-bit little-endian ELF file: $path" >&2
    return 1
  fi
  if [[ "${header:32:4}" != 0200 && "${header:32:4}" != 0300 ]]; then
    echo "$label must be an ELF executable: $path" >&2
    return 1
  fi
  if [[ "${header:36:4}" != "$expected_machine" ]]; then
    echo "$label has ELF machine ${header:36:4}, expected $expected_machine: $path" >&2
    return 1
  fi
}

single_artifact() {
  local dir="$1"
  local suffix="$2"
  local label="$3"
  local -a found=()
  if [[ -L "$dir" || ! -d "$dir" ]]; then
    echo "Tauri $label output directory is missing or symlinked: $dir" >&2
    return 1
  fi
  shopt -s nullglob
  found=("$dir"/*"$suffix")
  shopt -u nullglob

  if [[ ${#found[@]} -ne 1 ]]; then
    echo "Expected exactly one Tauri $label in $dir, found ${#found[@]}" >&2
    return 1
  fi
  if [[ -L "${found[0]}" || ! -f "${found[0]}" || ! -s "${found[0]}" ]]; then
    echo "Tauri $label must be a nonempty non-symlink regular file: ${found[0]}" >&2
    return 1
  fi
  printf '%s\n' "${found[0]}"
}

host_os() {
  uname -s
}

host_machine() {
  uname -m
}

stage_sidecar() {
  local repo_root="$1"
  local target="$2"
  "$repo_root/desktop/scripts/stage-sidecar.sh" "$target"
}

run_tauri_build() {
  local repo_root="$1"
  local target="$2"
  (
    cd "$repo_root/desktop"
    npm run tauri -- build --target "$target" --bundles deb,appimage --no-sign --ci
  )
}

reject_symlink_components() {
  local repo_root="$1"
  local relative_path="$2"
  local current="$repo_root"
  local component
  local -a components

  IFS=/ read -r -a components <<< "$relative_path"
  for component in "${components[@]}"; do
    current="$current/$component"
    if [[ -L "$current" ]]; then
      echo "Refusing symlinked build path: $current" >&2
      return 1
    fi
  done
}

validate_build_paths() {
  local repo_root="$1"
  local target="$2"
  local physical_root
  local release="desktop/src-tauri/target/$target/release"

  target_elf_machine "$target" >/dev/null || return
  if [[ "$repo_root" != /* || ! -d "$repo_root" || -L "$repo_root" ]]; then
    echo "Repository root must be an existing physical absolute directory: $repo_root" >&2
    return 1
  fi
  physical_root="$(cd -P "$repo_root" && pwd -P)" || return
  if [[ "$physical_root" != "$repo_root" ]]; then
    echo "Repository root contains a symlink: $repo_root" >&2
    return 1
  fi

  reject_symlink_components "$repo_root" "desktop/scripts/stage-sidecar.sh" || return
  reject_symlink_components "$repo_root" "desktop/src-tauri/binaries/citadel-$target" || return
  reject_symlink_components "$repo_root" "$release/citadel-desktop" || return
  reject_symlink_components "$repo_root" "$release/citadel" || return
  reject_symlink_components "$repo_root" "$release/bundle/deb" || return
  reject_symlink_components "$repo_root" "$release/bundle/appimage" || return
}

reset_bundle_output() {
  local repo_root="$1"
  local target="$2"
  local release="$repo_root/desktop/src-tauri/target/$target/release"

  validate_build_paths "$repo_root" "$target" || return

  # Tauri's derived outputs for the already validated target. Removing them
  # means a successful command can never report a stale package or binary.
  rm -rf "$release/bundle/deb" "$release/bundle/appimage" \
    "$release/citadel-desktop" "$release/citadel"
}

build_linux_bundles() {
  local repo_root="$1"
  local target="$2"
  local machine
  local host_arch
  local release
  local deb_path
  local appimage_path

  machine="$(target_elf_machine "$target")" || return
  host_arch="$(target_host_machine "$target")" || return
  release="$repo_root/desktop/src-tauri/target/$target/release"
  if [[ "$(host_os)" != Linux ]]; then
    echo 'Citadel Linux bundles must be built on Linux' >&2
    return 1
  fi
  if [[ "$(host_machine)" != "$host_arch" ]]; then
    echo "Citadel Linux bundles for $target must be built on a $host_arch host" >&2
    return 1
  fi
  if ! command -v od >/dev/null 2>&1; then
    echo 'od is required to validate Linux executable architecture' >&2
    return 1
  fi
  if ! command -v npm >/dev/null 2>&1; then
    echo 'npm is required to run the Tauri build' >&2
    return 1
  fi
  validate_build_paths "$repo_root" "$target" || return

  stage_sidecar "$repo_root" "$target" || return
  validate_build_paths "$repo_root" "$target" || return
  validate_elf_machine \
    "$repo_root/desktop/src-tauri/binaries/citadel-$target" \
    "$machine" \
    "Staged Citadel helper" || return

  reset_bundle_output "$repo_root" "$target" || return
  run_tauri_build "$repo_root" "$target" || return
  validate_build_paths "$repo_root" "$target" || return

  validate_elf_machine "$release/citadel-desktop" "$machine" \
    "Citadel desktop executable" || return
  validate_elf_machine "$release/citadel" "$machine" \
    "Bundled Citadel helper" || return
  deb_path="$(single_artifact "$release/bundle/deb" .deb 'Debian package')" || return
  appimage_path="$(single_artifact "$release/bundle/appimage" .AppImage AppImage)" || return

  printf 'Unsigned Tauri Debian package: %s\n' "$deb_path"
  printf 'Unsigned Tauri AppImage: %s\n' "$appimage_path"
  printf 'Required gates: native install acceptance, service supervision and publishing\n'
}

main() {
  if [[ $# -ne 1 ]]; then
    usage
    return 2
  fi
  local repo_root
  repo_root="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
  build_linux_bundles "$repo_root" "$1"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
