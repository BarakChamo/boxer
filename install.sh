#!/bin/sh
# Installs the boxer release binary for this OS and architecture into ~/.local/bin.
#   curl -fsSL https://raw.githubusercontent.com/BarakChamo/boxer/main/install.sh | sh
# BOXER_VERSION pins a release (default: latest); BOXER_INSTALL_DIR changes the destination;
# BOXER_BASE_URL points at another asset directory (tests use a local one).
set -eu

REPO=BarakChamo/boxer
VERSION=${BOXER_VERSION:-}
if [ -z "$VERSION" ]; then
  # The page redirects to the latest tag. The API answers the same, 60 times an hour per address.
  VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest" | sed -n 's|.*/releases/tag/||p')
  [ -n "$VERSION" ] || { echo "boxer: could not determine the latest release; set BOXER_VERSION" >&2; exit 1; }
fi
VERSION=${VERSION#v}

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "$ARCH" in x86_64) ARCH=amd64 ;; aarch64|arm64) ARCH=arm64 ;; esac
case "$OS/$ARCH" in
  darwin/arm64|darwin/amd64|linux/amd64|linux/arm64) ;;
  *) echo "boxer: no release binary for $OS/$ARCH; use: go install github.com/$REPO/cmd/boxer@v$VERSION" >&2; exit 1 ;;
esac

FILE="boxer_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE=${BOXER_BASE_URL:-"https://github.com/$REPO/releases/download/v$VERSION"}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL -o "$tmp/$FILE" "$BASE/$FILE"
curl -fsSL -o "$tmp/checksums.txt" "$BASE/checksums.txt"

# The checksums come from where the archive does, so they show a bad download and not a replaced
# release. The signature shows that, for whoever has cosign to check it with.
if [ -z "${BOXER_BASE_URL:-}" ] && command -v cosign >/dev/null 2>&1; then
  curl -fsSL -o "$tmp/checksums.txt.sig" "$BASE/checksums.txt.sig"
  curl -fsSL -o "$tmp/checksums.txt.pem" "$BASE/checksums.txt.pem"
  cosign verify-blob "$tmp/checksums.txt" --certificate "$tmp/checksums.txt.pem" --signature "$tmp/checksums.txt.sig" \
    --certificate-identity-regexp "^https://github.com/$REPO/.github/workflows/release.yml@refs/tags/v" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com >"$tmp/cosign" 2>&1 ||
    { cat "$tmp/cosign" >&2; echo "boxer: the signature of release v$VERSION does not verify; nothing was installed" >&2; exit 1; }
fi

expected=$(grep " $FILE\$" "$tmp/checksums.txt" | cut -d' ' -f1)
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$tmp/$FILE" | cut -d' ' -f1)
else
  actual=$(shasum -a 256 "$tmp/$FILE" | cut -d' ' -f1)
fi
[ -n "$expected" ] && [ "$expected" = "$actual" ] || { echo "boxer: checksum mismatch for $FILE" >&2; exit 1; }

tar -xzf "$tmp/$FILE" -C "$tmp" boxer
DEST=${BOXER_INSTALL_DIR:-"$HOME/.local/bin"}
mkdir -p "$DEST"
install -m 755 "$tmp/boxer" "$DEST/boxer"
echo "boxer $VERSION installed to $DEST/boxer"
case ":$PATH:" in
  *":$DEST:"*) ;;
  *) echo "add it to PATH:  export PATH=\"$DEST:\$PATH\"" ;;
esac
command -v smolvm >/dev/null 2>&1 || echo "smolvm is missing:  curl -sSL https://smolmachines.com/install.sh | bash"
