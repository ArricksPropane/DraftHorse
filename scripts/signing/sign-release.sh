#!/usr/bin/env bash
# Sign a DraftHorse release on macOS (or Linux) and replace the published
# assets with signed ones. Bash twin of sign-release.ps1 (ARRICKS-34): Dave's
# signing machine is a Mac. Same model: CI builds and publishes UNSIGNED
# assets; this script, on the one machine holding the key:
#
#   1. Downloads the tag's three binaries + CI's SHA256SUMS.txt (via the API;
#      the repo is private)
#   2. VERIFIES the hashes: you sign exactly what CI built and tested
#   3. Signs the binaries (osslsigncode, SHA-256, RFC 3161 timestamp)
#   4. Rebuilds the installer from the SIGNED binaries with makensis (every
#      other packed file comes from this repo checkout), then signs it
#   5. Regenerates SHA256SUMS.txt (signing changes every hash)
#   6. Replaces the release's assets on GitHub (asks first)
#
# One-time setup (macOS):
#   brew install osslsigncode makensis jq
#   Repo checkout (git clone, or GitHub's "Download ZIP" of main), and the
#   key from new-signing-cert.sh.
#
# Usage:
#   scripts/signing/sign-release.sh v4.0.0-arricks.7
#   options: --pfx PATH (default ~/DraftHorse-signing/DraftHorse-signing.pfx)
#            --no-upload (sign + verify only; leaves files in the work dir)
#            --yes       (skip the replace-assets confirmation)
# Token: $GITHUB_TOKEN, else `gh auth token` if gh is installed, else a prompt.
# Fine-grained token on this repo with Contents: Read and write.
set -euo pipefail

REPO=ArricksPropane/DraftHorse
# RFC 3161 timestamp servers, tried in order. DH_TS_URLS overrides; set it
# to "none" only for an offline test run (never for a release: an untimestamped
# signature stops validating when the certificate expires).
TS_URLS=${DH_TS_URLS:-"http://timestamp.digicert.com http://timestamp.sectigo.com"}
PFX="$HOME/DraftHorse-signing/DraftHorse-signing.pfx"
UPLOAD=1
YES=0
TAG=""
while [ $# -gt 0 ]; do
  case "$1" in
    --pfx) PFX="$2"; shift 2 ;;
    --no-upload) UPLOAD=0; shift ;;
    --yes) YES=1; shift ;;
    -h|--help) sed -n '2,30p' "$0"; exit 0 ;;
    *) TAG="$1"; shift ;;
  esac
done
[ -n "$TAG" ] || { echo "usage: $0 <tag> [--pfx PATH] [--no-upload] [--yes]" >&2; exit 2; }

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
die() { echo "ERROR: $*" >&2; exit 1; }
for t in osslsigncode makensis jq curl; do
  command -v "$t" >/dev/null || die "$t not found. Run: brew install osslsigncode makensis jq"
done
if command -v sha256sum >/dev/null; then sha() { sha256sum "$1" | cut -d' ' -f1; }
else sha() { shasum -a 256 "$1" | cut -d' ' -f1; }; fi
[ -f "$PFX" ] || die "signing key not found at $PFX (pass --pfx PATH)"
[ -f "$ROOT/src/installer/go-mapi.nsi" ] || die "run this from a DraftHorse repo checkout"

# ---- secrets (kept in a private temp dir, removed on exit) -----------------
umask 077
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
read -r -s -p "PFX password: " pw; echo
printf '%s' "$pw" > "$tmp/pass"; unset pw
# Fail fast on a wrong password, before downloading anything.
if command -v brew >/dev/null && [ -x "$(brew --prefix openssl@3 2>/dev/null)/bin/openssl" ]; then
  OSSL="$(brew --prefix openssl@3)/bin/openssl"
else OSSL=openssl; fi
"$OSSL" pkcs12 -in "$PFX" -passin "file:$tmp/pass" -nokeys -clcerts -out "$tmp/cert.pem" 2>/dev/null \
  || die "could not open $PFX: wrong password?"
subject=$("$OSSL" x509 -in "$tmp/cert.pem" -noout -subject)
thumb=$("$OSSL" x509 -in "$tmp/cert.pem" -noout -fingerprint -sha1 | sed 's/.*=//; s/://g')
echo "Signing with $subject thumbprint $thumb"

TOKEN="${GITHUB_TOKEN:-}"
[ -n "$TOKEN" ] || TOKEN=$(command -v gh >/dev/null && gh auth token 2>/dev/null || true)
if [ -z "$TOKEN" ]; then read -r -s -p "GitHub token (Contents: read and write on $REPO): " TOKEN; echo; fi
printf 'header "Authorization: token %s"\n' "$TOKEN" > "$tmp/curlauth"; unset TOKEN
api() { curl -fsSL -K "$tmp/curlauth" -H "Accept: application/vnd.github+json" "$@"; }

# ---- download + verify CI's build ------------------------------------------
rel=$(api "https://api.github.com/repos/$REPO/releases/tags/$TAG") || die "release $TAG not found (published yet?)"
work="${TMPDIR:-/tmp}/drafthorse-sign-${TAG//[^A-Za-z0-9._-]/_}"
rm -rf "$work"; mkdir -p "$work"
binaries=(DraftHorse.exe DraftHorse-x64.dll DraftHorse-x86.dll)
for f in "${binaries[@]}" SHA256SUMS.txt; do
  id=$(jq -r --arg n "$f" '.assets[] | select(.name == $n) | .id' <<<"$rel" | head -n1)
  [ -n "$id" ] || die "release $TAG has no asset $f. Has CI finished?"
  echo "downloading $f"
  curl -fsSL -K "$tmp/curlauth" -H "Accept: application/octet-stream" \
    -o "$work/$f" "https://api.github.com/repos/$REPO/releases/assets/$id"
done
for f in "${binaries[@]}"; do
  want=$(awk -v n="$f" '$2 == n { print $1 }' "$work/SHA256SUMS.txt" | tr -d '\r')
  [ -n "$want" ] || die "SHA256SUMS.txt has no entry for $f"
  got=$(sha "$work/$f")
  [ "$got" = "$want" ] || die "HASH MISMATCH for $f: got $got, CI published $want. Refusing to sign."
  echo "verified $f"
done

sign() {
  local u
  for u in $TS_URLS; do
    local ts=(-ts "$u"); [ "$u" = none ] && ts=()
    rm -f "$1.signed"
    if osslsigncode sign -pkcs12 "$PFX" -readpass "$tmp/pass" -h sha256 \
         -n "DraftHorse" -i "https://github.com/$REPO" ${ts[@]+"${ts[@]}"} \
         -in "$1" -out "$1.signed" >"$tmp/sign.log" 2>&1; then
      mv -f "$1.signed" "$1"; return 0
    fi
    echo "  timestamp server $u failed; trying the next one" >&2
  done
  sed 's/^/    /' "$tmp/sign.log" >&2
  die "signing $1 failed (no timestamp server worked; check the network)"
}

# ---- sign binaries, rebuild installer from them, sign it -------------------
for f in "${binaries[@]}"; do echo "signing $f"; sign "$work/$f"; done

mkdir -p "$ROOT/src/app/build/bin" "$ROOT/src/interceptor/build-x64/bin" "$ROOT/src/interceptor/build-x86/bin"
cp -f "$work/DraftHorse.exe"     "$ROOT/src/app/build/bin/DraftHorse.exe"
cp -f "$work/DraftHorse-x64.dll" "$ROOT/src/interceptor/build-x64/bin/DraftHorse.dll"
cp -f "$work/DraftHorse-x86.dll" "$ROOT/src/interceptor/build-x86/bin/DraftHorse.dll"
version="${TAG#v}"
echo "building installer $version"
( cd "$ROOT/src/installer" && makensis -V2 "-DGOMAPI_VERSION=$version" go-mapi.nsi ) || die "makensis failed"
mv -f "$ROOT/src/installer/DraftHorse-setup.exe" "$work/DraftHorse-setup.exe"
echo "signing DraftHorse-setup.exe"; sign "$work/DraftHorse-setup.exe"

# ---- new manifest (every hash changed) -------------------------------------
assets=(DraftHorse-setup.exe "${binaries[@]}")
: > "$work/SHA256SUMS.txt"
for f in "${assets[@]}"; do printf '%s  %s\n' "$(sha "$work/$f")" "$f" >> "$work/SHA256SUMS.txt"; done

echo; echo "Signature check:"
ok=1
for f in "${assets[@]}"; do
  if osslsigncode verify -in "$work/$f" -CAfile "$tmp/cert.pem" >"$tmp/verify.log" 2>&1 \
     || grep -q "Signature verification: ok" "$tmp/verify.log"; then
    printf '  %-22s signed\n' "$f"
  else
    printf '  %-22s NOT VERIFIED (see below)\n' "$f"; ok=0; sed 's/^/    /' "$tmp/verify.log" | tail -n 15
  fi
done
[ "$ok" = 1 ] || die "a signature did not verify; nothing uploaded. Files are in $work"

if [ "$UPLOAD" = 0 ]; then
  echo; echo "--no-upload: signed files are in $work"; exit 0
fi

# ---- replace release assets -------------------------------------------------
n=$(jq '.assets | length' <<<"$rel")
if [ "$YES" != 1 ]; then
  read -r -p "Replace the $n assets on release $TAG with the signed set? (yes/no) " ans
  [ "$ans" = yes ] || { echo "Aborted. Signed files remain in $work"; exit 0; }
fi
rel_id=$(jq -r '.id' <<<"$rel")
replace=("${assets[@]}" SHA256SUMS.txt)
for f in "${replace[@]}"; do
  id=$(jq -r --arg n "$f" '.assets[] | select(.name == $n) | .id' <<<"$rel" | head -n1)
  if [ -n "$id" ]; then
    echo "deleting old asset $f"
    api -X DELETE "https://api.github.com/repos/$REPO/releases/assets/$id" >/dev/null
  fi
done
for f in "${replace[@]}"; do
  echo "uploading signed $f"
  api -X POST -H "Content-Type: application/octet-stream" --data-binary "@$work/$f" \
    "https://uploads.github.com/repos/$REPO/releases/$rel_id/assets?name=$f" >/dev/null
done
echo; echo "Done: $TAG now serves signed assets. Working copies kept in $work"
echo "Archive DraftHorse-setup.exe + SHA256SUMS.txt from there with the release record."
