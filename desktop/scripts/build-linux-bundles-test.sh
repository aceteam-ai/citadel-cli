#!/usr/bin/env bash
set -euo pipefail

# Hermetic fixtures for build-linux-bundles.sh. Stage, Tauri and host probes
# are shell fakes; the ELF headers are synthetic byte strings. This does not
# build, install or launch a real Linux package.

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=build-linux-bundles.sh
source "$script_dir/build-linux-bundles.sh"

fixture_root="$(mktemp -d "${TMPDIR:-/tmp}/citadel-linux-bundle-test.XXXXXXXX")"
fixture_root="$(cd -P "$fixture_root" && pwd -P)"
trap 'rm -rf "$fixture_root"' EXIT

tests_run=0

assert_fails() {
  local message="$1"
  shift
  tests_run=$((tests_run + 1))
  if "$@" >/dev/null 2>&1; then
    echo "Expected failure: $message" >&2
    exit 1
  fi
}

assert_ok() {
  local message="$1"
  shift
  tests_run=$((tests_run + 1))
  if ! "$@" >/dev/null 2>&1; then
    echo "Expected success: $message" >&2
    exit 1
  fi
}

assert_equals() {
  local expected="$1"
  local actual="$2"
  local message="$3"
  tests_run=$((tests_run + 1))
  if [[ "$expected" != "$actual" ]]; then
    echo "$message: expected '$expected', got '$actual'" >&2
    exit 1
  fi
}

assert_absent() {
  local path="$1"
  local message="$2"
  tests_run=$((tests_run + 1))
  if [[ -e "$path" || -L "$path" ]]; then
    echo "$message: unexpected path exists: $path" >&2
    exit 1
  fi
}

# make_elf <path> <machine: x86_64|aarch64|other> [class] [data] [type]
make_elf() {
  local path="$1"
  local machine="$2"
  local class="${3:-02}"
  local data="${4:-01}"
  local type="${5:-02}"
  local machine_bytes
  case "$machine" in
    x86_64) machine_bytes='\x3e\x00' ;;
    aarch64) machine_bytes='\xb7\x00' ;;
    *) machine_bytes='\x28\x00' ;;
  esac
  mkdir -p "$(dirname "$path")"
  printf "\\x7fELF\\x$class\\x$data\\x01\\x00\\x00\\x00\\x00\\x00\\x00\\x00\\x00\\x00\\x$type\\x00$machine_bytes\\x01\\x00\\x00\\x00" > "$path"
  chmod 755 "$path"
}

arch_for() {
  case "$1" in
    x86_64-unknown-linux-gnu) printf '%s\n' x86_64 ;;
    aarch64-unknown-linux-gnu) printf '%s\n' aarch64 ;;
  esac
}

assert_equals 3e00 "$(target_elf_machine x86_64-unknown-linux-gnu)" 'x86_64 ELF machine'
assert_equals b700 "$(target_elf_machine aarch64-unknown-linux-gnu)" 'aarch64 ELF machine'
assert_equals x86_64 "$(target_host_machine x86_64-unknown-linux-gnu)" 'x86_64 host machine'
assert_equals aarch64 "$(target_host_machine aarch64-unknown-linux-gnu)" 'aarch64 host machine'
for bad in '' x86_64-unknown-linux-musl aarch64-apple-darwin x86_64-pc-windows-msvc i686-unknown-linux-gnu; do
  assert_fails "unsupported target '$bad' is rejected" target_elf_machine "$bad"
  assert_fails "unsupported host target '$bad' is rejected" target_host_machine "$bad"
done

elf="$fixture_root/elf"
make_elf "$elf/x86" x86_64
assert_ok 'x86_64 executable ELF accepted' validate_elf_machine "$elf/x86" 3e00 fixture
make_elf "$elf/arm" aarch64
assert_ok 'aarch64 executable ELF accepted' validate_elf_machine "$elf/arm" b700 fixture
make_elf "$elf/pie" x86_64 02 01 03
assert_ok 'position-independent ELF accepted' validate_elf_machine "$elf/pie" 3e00 fixture
assert_fails 'wrong machine rejected' validate_elf_machine "$elf/x86" b700 fixture
make_elf "$elf/arm32" other
assert_fails 'unsupported machine rejected' validate_elf_machine "$elf/arm32" b700 fixture
make_elf "$elf/class32" x86_64 01
assert_fails '32-bit ELF rejected' validate_elf_machine "$elf/class32" 3e00 fixture
make_elf "$elf/bigendian" aarch64 02 02
assert_fails 'big-endian ELF rejected' validate_elf_machine "$elf/bigendian" b700 fixture
make_elf "$elf/relocatable" x86_64 02 01 01
assert_fails 'relocatable object rejected' validate_elf_machine "$elf/relocatable" 3e00 fixture
printf '#!/bin/sh\nexit 0\n' > "$elf/script"
chmod 755 "$elf/script"
assert_fails 'non-ELF script rejected' validate_elf_machine "$elf/script" 3e00 fixture
printf '\x7fELF' > "$elf/short"
chmod 755 "$elf/short"
assert_fails 'truncated ELF header rejected' validate_elf_machine "$elf/short" 3e00 fixture
make_elf "$elf/noexec" x86_64
chmod 644 "$elf/noexec"
assert_fails 'non-executable file rejected' validate_elf_machine "$elf/noexec" 3e00 fixture
ln -s "$elf/x86" "$elf/link"
assert_fails 'symlink to a valid ELF rejected' validate_elf_machine "$elf/link" 3e00 fixture
mkdir "$elf/dir"
assert_fails 'directory rejected' validate_elf_machine "$elf/dir" 3e00 fixture
assert_fails 'missing file rejected' validate_elf_machine "$elf/missing" 3e00 fixture

art="$fixture_root/artifacts"
mkdir -p "$art"
assert_fails 'missing package rejected' single_artifact "$art" .deb pkg
: > "$art/empty.deb"
assert_fails 'empty package rejected' single_artifact "$art" .deb pkg
rm "$art/empty.deb"
printf 'deb\n' > "$art/Citadel_0.1.0_amd64.deb"
mkdir "$art/Citadel_0.1.0_amd64"
assert_equals "$art/Citadel_0.1.0_amd64.deb" "$(single_artifact "$art" .deb pkg)" \
  'single package selected beside the Tauri staging directory'
printf 'deb\n' > "$art/other.deb"
assert_fails 'ambiguous package rejected' single_artifact "$art" .deb pkg
rm "$art/other.deb" "$art/Citadel_0.1.0_amd64.deb"
mkdir "$art/dir.deb"
assert_fails 'directory with package suffix rejected' single_artifact "$art" .deb pkg
rmdir "$art/dir.deb"
printf 'keep\n' > "$fixture_root/outside.deb"
ln -s "$fixture_root/outside.deb" "$art/link.deb"
assert_fails 'package symlink rejected' single_artifact "$art" .deb pkg
assert_equals keep "$(sed -n '1p' "$fixture_root/outside.deb")" 'refusal preserves symlink target'
rm "$art/link.deb"
ln -s "$art" "$fixture_root/linked-artifacts"
printf 'deb\n' > "$art/valid.deb"
assert_fails 'symlinked output directory rejected' \
  single_artifact "$fixture_root/linked-artifacts" .deb pkg

# Entry point scenarios with fake host probes, stage and Tauri.
exercise_build() (
  local scenario="$1"
  local target="$2"
  local repo="$3"
  local outside="$4"
  local record="$5"
  local arch
  arch="$(arch_for "$target")"

  # Tool presence is not under test; od itself is still used for real.
  command() { return 0; }
  host_os() {
    if [[ "$scenario" == darwin-host ]]; then printf 'Darwin\n'; else printf 'Linux\n'; fi
  }
  host_machine() {
    if [[ "$scenario" == cross-host ]]; then
      if [[ "$arch" == x86_64 ]]; then printf 'aarch64\n'; else printf 'x86_64\n'; fi
    else
      printf '%s\n' "$arch"
    fi
  }
  stage_sidecar() {
    local helper_arch="$arch"
    if [[ "$scenario" == wrong-stage ]]; then
      if [[ "$arch" == x86_64 ]]; then helper_arch=aarch64; else helper_arch=x86_64; fi
    fi
    make_elf "$1/desktop/src-tauri/binaries/citadel-$2" "$helper_arch" || return
    if [[ "$scenario" == stage-parent ]]; then
      mv "$1/desktop/src-tauri/binaries" "$outside/binaries" || return
      ln -s "$outside/binaries" "$1/desktop/src-tauri/binaries" || return
    fi
    printf 'staged\n' > "$record.stage"
  }
  run_tauri_build() {
    local release="$1/desktop/src-tauri/target/$2/release"
    local desktop_arch="$arch"
    local helper_arch="$arch"
    if [[ "$scenario" == stale-only ]]; then
      printf 'built\n' > "$record.tauri"
      return 0
    fi
    if [[ "$scenario" == tauri-fails ]]; then
      printf 'built\n' > "$record.tauri"
      return 9
    fi
    [[ "$scenario" == wrong-desktop ]] && desktop_arch=other
    [[ "$scenario" == wrong-helper ]] && helper_arch=other
    make_elf "$release/citadel-desktop" "$desktop_arch" || return
    make_elf "$release/citadel" "$helper_arch" || return
    mkdir -p "$release/bundle/deb/Citadel_0.1.0_amd64" "$release/bundle/appimage/citadel.AppDir" || return
    if [[ "$scenario" != no-deb ]]; then
      printf 'deb\n' > "$release/bundle/deb/Citadel_0.1.0.deb"
    fi
    if [[ "$scenario" != no-appimage ]]; then
      printf 'appimage\n' > "$release/bundle/appimage/Citadel_0.1.0.AppImage"
    fi
    case "$scenario" in
      extra-deb) printf 'deb\n' > "$release/bundle/deb/Other.deb" ;;
      deb-link)
        rm "$release/bundle/deb/Citadel_0.1.0.deb"
        printf 'keep\n' > "$outside/Citadel.deb"
        ln -s "$outside/Citadel.deb" "$release/bundle/deb/Citadel_0.1.0.deb"
        ;;
      desktop-link)
        mv "$release/citadel-desktop" "$outside/citadel-desktop"
        ln -s "$outside/citadel-desktop" "$release/citadel-desktop"
        ;;
      bundle-parent)
        mv "$release/bundle/appimage" "$outside/appimage"
        ln -s "$outside/appimage" "$release/bundle/appimage"
        ;;
    esac
    printf 'built\n' > "$record.tauri"
  }
  build_linux_bundles "$repo" "$target"
)

capture_build() {
  local output_file="$1"
  shift
  exercise_build "$@" > "$output_file"
}

for target in x86_64-unknown-linux-gnu aarch64-unknown-linux-gnu; do
  for scenario in valid stale-only darwin-host cross-host wrong-stage stage-parent tauri-fails \
    wrong-desktop wrong-helper no-deb no-appimage extra-deb deb-link desktop-link bundle-parent; do
    case_root="$fixture_root/build cases/$target/$scenario"
    repo="$case_root/repo"
    outside="$case_root/outside"
    record="$case_root/record"
    release="$repo/desktop/src-tauri/target/$target/release"
    mkdir -p "$repo/desktop/scripts" "$repo/desktop/src-tauri/binaries" "$outside"
    printf '#!/usr/bin/env bash\n' > "$repo/desktop/scripts/stage-sidecar.sh"
    if [[ "$scenario" == stale-only ]]; then
      # A previous successful build must never satisfy the next one.
      make_elf "$release/citadel-desktop" "$(arch_for "$target")"
      make_elf "$release/citadel" "$(arch_for "$target")"
      mkdir -p "$release/bundle/deb" "$release/bundle/appimage"
      printf 'old\n' > "$release/bundle/deb/old.deb"
      printf 'old\n' > "$release/bundle/appimage/old.AppImage"
    fi

    if [[ "$scenario" == valid ]]; then
      output="$(exercise_build "$scenario" "$target" "$repo" "$outside" "$record")"
      assert_equals \
        "Unsigned Tauri Debian package: $release/bundle/deb/Citadel_0.1.0.deb
Unsigned Tauri AppImage: $release/bundle/appimage/Citadel_0.1.0.AppImage
Required gates: native install acceptance, service supervision and publishing" \
        "$output" "valid $target build reports the exact unsigned artifacts"
      continue
    fi

    assert_fails "$target refuses $scenario" capture_build "$record.stdout" \
      "$scenario" "$target" "$repo" "$outside" "$record"
    assert_fails "$target $scenario never announces an artifact" \
      grep -q 'Unsigned Tauri' "$record.stdout"
    case "$scenario" in
      darwin-host|cross-host)
        assert_absent "$record.stage" "$scenario stops before staging"
        assert_absent "$record.tauri" "$scenario stops before Tauri"
        ;;
      wrong-stage|stage-parent)
        assert_equals staged "$(sed -n '1p' "$record.stage")" "$scenario staged"
        assert_absent "$record.tauri" "$scenario stops before Tauri"
        ;;
      stale-only)
        assert_absent "$release/bundle/deb/old.deb" 'stale package removed before Tauri'
        assert_absent "$release/bundle/appimage/old.AppImage" 'stale AppImage removed before Tauri'
        assert_absent "$release/citadel-desktop" 'stale desktop executable removed before Tauri'
        ;;
      deb-link)
        assert_equals keep "$(sed -n '1p' "$outside/Citadel.deb")" 'package link target preserved'
        ;;
    esac
  done
done

assert_fails 'main refuses no arguments' main
assert_fails 'main refuses extra arguments' main x86_64-unknown-linux-gnu extra

echo "Linux bundle entrypoint tests passed ($tests_run assertions)"
