#!/usr/bin/env bash
# One-time: generate the Arrick's Propane self-signed code-signing certificate
# on macOS (or Linux). Bash twin of new-signing-cert.ps1 (ARRICKS-34): Dave's
# signing machine is a Mac.
#
# Run it ONCE, in an empty folder, on the machine that will keep the key.
# Produces:
#   DraftHorse-signing.pfx   private key + cert, password-protected. This IS
#                            the signing key: keep it on this machine plus an
#                            offline backup. Never put it (or the password)
#                            in GitHub, email, or chat.
#   DraftHorse-signing.cer   PUBLIC certificate (DER). Safe to share; what
#                            trust-signing-cert.ps1 installs on fleet PCs.
# and prints the SHA-1 thumbprint (what Windows shows as "Thumbprint").
#
# Same certificate profile as the PowerShell script: CN=Arrick's Propane,
# RSA 3072, SHA-256, code signing, 10 years. No unencrypted key ever touches
# disk: the key is generated straight into an AES-256-encrypted PEM, which is
# deleted once the PFX exists.
#
# Requires: OpenSSL 3 (brew install openssl@3; installing osslsigncode pulls
# it in). macOS's built-in LibreSSL is not used.
set -euo pipefail

SUBJECT_CN="Arrick's Propane"
DAYS=3650

find_openssl() {
  local c
  for c in "${OPENSSL:-}" "$(command -v brew >/dev/null && brew --prefix openssl@3 2>/dev/null)/bin/openssl" openssl; do
    [ -n "$c" ] && [ -x "$(command -v "$c" 2>/dev/null)" ] || continue
    if "$c" version 2>/dev/null | grep -q '^OpenSSL 3'; then echo "$c"; return; fi
  done
  echo "OpenSSL 3 not found. Run: brew install openssl@3" >&2
  exit 1
}
OSSL=$(find_openssl)

for f in DraftHorse-signing.pfx DraftHorse-signing.cer; do
  if [ -e "$f" ]; then echo "$f already exists here. Refusing to overwrite a signing key." >&2; exit 1; fi
done

read -r -s -p "Choose a PFX password (12+ characters; store it in your password manager): " PW1; echo
read -r -s -p "Confirm the password: " PW2; echo
[ "$PW1" = "$PW2" ] || { echo "Passwords do not match." >&2; exit 1; }
[ "${#PW1}" -ge 12 ] || { echo "Use at least 12 characters." >&2; exit 1; }
export DH_PW="$PW1"
unset PW1 PW2

umask 077
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

cat > "$tmp/req.cnf" <<EOF
[req]
distinguished_name = dn
prompt = no
x509_extensions = ext
[dn]
CN = "$SUBJECT_CN"
[ext]
keyUsage = critical, digitalSignature
extendedKeyUsage = codeSigning
subjectKeyIdentifier = hash
EOF

echo "Generating CN=$SUBJECT_CN (RSA 3072, SHA-256, 10 years)..."
"$OSSL" genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 \
  -aes-256-cbc -pass env:DH_PW -out "$tmp/key.pem" 2>/dev/null
"$OSSL" req -new -x509 -sha256 -days "$DAYS" -config "$tmp/req.cnf" \
  -key "$tmp/key.pem" -passin env:DH_PW -out "$tmp/cert.pem"
"$OSSL" pkcs12 -export -name "DraftHorse code signing" \
  -inkey "$tmp/key.pem" -passin env:DH_PW -in "$tmp/cert.pem" \
  -passout env:DH_PW -out DraftHorse-signing.pfx
"$OSSL" x509 -in "$tmp/cert.pem" -outform DER -out DraftHorse-signing.cer
chmod 600 DraftHorse-signing.pfx
chmod 644 DraftHorse-signing.cer
unset DH_PW

thumb=$("$OSSL" x509 -in "$tmp/cert.pem" -noout -fingerprint -sha1 | sed 's/.*=//; s/://g')
expires=$("$OSSL" x509 -in "$tmp/cert.pem" -noout -enddate | sed 's/notAfter=//')

echo
echo "Thumbprint: $thumb"
echo "Expires:    $expires"
echo
echo "Next steps:"
echo "  1. Back up DraftHorse-signing.pfx + its password OFFLINE (e.g. encrypted USB in the safe)."
echo "  2. Leave the .pfx in this folder; sign-release.sh reads it from here."
echo "  3. Give DraftHorse-signing.cer to fleet PCs via trust-signing-cert.ps1."
echo "  Never put the .pfx or the password in GitHub."
