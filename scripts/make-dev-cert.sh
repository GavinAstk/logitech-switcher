#!/usr/bin/env bash
# One-time setup: self-signed code-signing identity "mxkeysd-dev".
# TCC (Input Monitoring) binds grants to the signing identity, so signing
# every build with this stable identity means rebuilds never invalidate the
# grant again (ad-hoc signing changes the cdhash every build).
set -euo pipefail
DIR="$HOME/.mxkeysd-dev-cert"
if security find-identity -v -p codesigning | grep -q mxkeysd-dev; then
  echo "==> mxkeysd-dev already present"; exit 0
fi
mkdir -p "$DIR"; cd "$DIR"
[ -f key.pem ] || openssl req -x509 -newkey rsa:2048 -keyout key.pem -out cert.pem \
  -days 3650 -nodes -subj "/CN=mxkeysd-dev" \
  -addext "keyUsage=critical,digitalSignature" \
  -addext "extendedKeyUsage=critical,codeSigning" \
  -addext "basicConstraints=critical,CA:FALSE" 2>/dev/null
# -legacy: OpenSSL 3+/4 default PKCS12 KDF (AES-256 + HMAC-SHA256) is not
# always readable by Security.framework; the legacy algorithm imports fine.
openssl pkcs12 -export -legacy -out identity.p12 -inkey key.pem -in cert.pem \
  -passout pass:mxkeysd-dev
security import identity.p12 -k ~/Library/Keychains/login.keychain-db -P mxkeysd-dev -A
security add-trusted-cert -p codeSign -k ~/Library/Keychains/login.keychain-db cert.pem
security find-identity -v -p codesigning | grep mxkeysd-dev
echo "==> done; rebuild with scripts/build-app.sh"
