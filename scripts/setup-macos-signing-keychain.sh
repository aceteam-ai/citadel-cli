#!/bin/bash
# One-time setup of the dedicated macOS signing keychain that stage A
# (scripts/notarize-draft.sh) prefers over the login keychain.
#
# With the Developer ID identity in the login keychain, codesign asks for the
# login password once per signed file. This helper moves stage A onto its own
# keychain, allows codesign to use the signing key without a prompt, and
# stores the notary profile there unless one is already saved, so a release
# asks at most once, to unlock it.
#
# Usage:
#   scripts/setup-macos-signing-keychain.sh --p12 FILE [--profile NAME]
#   scripts/setup-macos-signing-keychain.sh --check [--profile NAME]
#
# --p12 FILE  Developer ID Application identity exported from Keychain Access
#             (right-click the certificate, Export, .p12). Delete the file
#             after setup. Not needed when the keychain already holds exactly
#             one Developer ID Application identity.
# --check     Report the current state only; changes nothing. It may show an
#             unlock prompt when it reads the notary profile.
#
# Every password is typed into a macOS prompt; none is passed on a command
# line or stored by this script. Safe to rerun: completed steps are skipped.
# Undo: security delete-keychain ~/Library/Keychains/citadel-signing.keychain-db
# (stage A then falls back to the login keychain).
#
# Runs with the macOS system bash (3.2): no associative arrays or mapfile.
set -euo pipefail

profile="citadel-notary"
p12=""
mode="setup"

usage() {
  sed -n '/^# Usage:/,/^#$/p' "$0" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

while [[ "$#" -gt 0 ]]; do
  case "$1" in
    --p12) [[ "$#" -ge 2 ]] || usage; p12="$2"; shift 2 ;;
    --profile) [[ "$#" -ge 2 ]] || usage; profile="$2"; shift 2 ;;
    --check) mode="check"; shift ;;
    -h|--help) usage ;;
    *) usage ;;
  esac
done

die() { echo "error: $*" >&2; exit 1; }
step() { echo "==> $*"; }

[[ "$(uname -s)" == "Darwin" ]] || die "macOS only"
[[ "$(id -u)" -ne 0 ]] || die "run as the release user, not root"
for tool in security xcrun codesign dscl; do
  command -v "$tool" >/dev/null 2>&1 || die "missing $tool"
done
[[ "$profile" =~ ^[A-Za-z0-9._-]+$ ]] || die "invalid profile name"

# notarize_draft.py resolves the path from the account's home directory, not
# $HOME, so do the same here.
home=$(dscl . -read "/Users/$(id -un)" NFSHomeDirectory | awk '{print $2}')
[[ -n "$home" && -d "$home" ]] || die "cannot resolve the home directory"
kc="$home/Library/Keychains/citadel-signing.keychain-db"

identity_count() {
  { security find-identity -v -p codesigning "$kc" 2>/dev/null || true; } \
    | grep -c '"Developer ID Application: ' || true
}

identity_hash() {
  security find-identity -v -p codesigning "$kc" \
    | sed -n 's/^ *[0-9][0-9]*) \([0-9A-Fa-f]\{40\}\) "Developer ID Application: .*/\1/p' \
    | head -1
}

in_search_list() {
  security list-keychains -d user | sed 's/^ *"//; s/"$//' | grep -Fxq "$kc"
}

# Stage A looks the profile up through the default keychain search list
# (login plus this keychain), so a profile already saved by an earlier
# `notarytool store-credentials` keeps working; only a missing one is stored.
notary_ok() {
  xcrun notarytool history --keychain-profile "$profile" >/dev/null 2>&1
}

check_owned_file() {
  [[ -f "$kc" && ! -L "$kc" ]] || die "$kc is not a regular file"
  [[ "$(stat -f %u "$kc")" == "$(id -u)" ]] || die "$kc is not owned by $(id -un)"
}

if [[ "$mode" == "check" ]]; then
  ready=1
  if [[ -e "$kc" ]]; then
    check_owned_file
    echo "keychain: $kc"
  else
    echo "keychain: absent (stage A uses the login keychain)"
    exit 1
  fi
  if in_search_list; then echo "search list: yes"; else echo "search list: no"; ready=0; fi
  n=$(identity_count)
  echo "Developer ID Application identities: $n (stage A needs exactly 1)"
  [[ "$n" == "1" ]] || ready=0
  if notary_ok; then echo "notary profile $profile: ok"; else echo "notary profile $profile: missing or unreadable"; ready=0; fi
  [[ "$ready" == "1" ]] && { echo "ready"; exit 0; }
  exit 1
fi

if [[ -n "$p12" ]]; then
  [[ -f "$p12" ]] || die "no such file: $p12"
fi

# 1. Keychain.
if [[ -e "$kc" ]]; then
  check_owned_file
  step "keychain exists: $kc"
else
  step "creating $kc (choose a new password for this keychain)"
  security create-keychain "$kc"
  [[ -f "$kc" ]] || die "security did not create $kc"
fi

# Lock after two idle hours and on sleep, so one unlock covers a release run.
security set-keychain-settings -l -u -t 7200 "$kc"

# 2. Search list: append, keeping the login keychain first and the default.
if in_search_list; then
  step "keychain already in the user search list"
else
  step "adding the keychain to the user search list"
  current=()
  while IFS= read -r line; do
    line="${line#"${line%%[![:space:]]*}"}"
    line="${line#\"}"; line="${line%\"}"
    [[ -n "$line" ]] && current+=("$line")
  done < <(security list-keychains -d user)
  # bash 3.2 treats "${a[@]}" of an empty array as unset under set -u.
  if [[ "${#current[@]}" -gt 0 ]]; then
    security list-keychains -d user -s "${current[@]}" "$kc"
  else
    security list-keychains -d user -s "$kc"
  fi
fi

step "unlocking the signing keychain"
security unlock-keychain "$kc"

# 3. Identity.
n=$(identity_count)
if [[ "$n" == "1" ]]; then
  step "Developer ID Application identity already present"
elif [[ "$n" != "0" ]]; then
  die "$kc holds $n Developer ID Application identities; stage A needs exactly 1. Remove the extras in Keychain Access."
elif [[ -z "$p12" ]]; then
  die "no identity in $kc yet; rerun with --p12 FILE (export it from Keychain Access)"
else
  step "importing the identity (enter the .p12 export password)"
  security import "$p12" -k "$kc" -f pkcs12 -T /usr/bin/codesign
  n=$(identity_count)
  [[ "$n" == "1" ]] || die "after import $kc holds $n Developer ID Application identities, expected 1"
fi

# 4. Let codesign use the key without a per-file prompt.
step "allowing codesign to use the key (enter the signing keychain password)"
security set-key-partition-list -S apple-tool:,apple:,codesign: -s "$kc" >/dev/null

# 5. Notary profile: reuse any readable one; otherwise store it here.
if notary_ok; then
  step "notary profile $profile already readable; reusing it"
else
  step "storing notary profile $profile (follow the notarytool prompts)"
  xcrun notarytool store-credentials "$profile" --keychain "$kc"
  notary_ok || die "notary profile $profile is still unreadable"
fi

# 6. Prove codesign signs from this keychain without asking again.
step "test signing a scratch binary"
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
cp /usr/bin/true "$scratch/citadel-signing-test"
codesign --force --timestamp=none --sign "$(identity_hash)" --keychain "$kc" \
  "$scratch/citadel-signing-test"
codesign --verify "$scratch/citadel-signing-test"

echo
echo "Signing keychain ready. Stage A now uses it instead of the login keychain."
[[ -n "$p12" ]] && echo "Delete the exported identity file now: rm -P '$p12'"
echo "Check later with: scripts/setup-macos-signing-keychain.sh --check"
