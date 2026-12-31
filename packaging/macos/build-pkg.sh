#!/bin/bash
# Assemble dist/gpurun-<version>-<arch>.pkg from an already built binary. Called by `make pkg-macos`;
# run it by hand with the same environment variables if you like.
#
#   required: BIN (the gpurun Mach-O), OUT (output .pkg), VERSION, PKG_ID, LAUNCHD_LABEL, ARCH (arm64|x86_64|universal)
#   optional: WORK (scratch dir, default build/macos/<arch>), CODESIGN_IDENTITY (default: ad-hoc "-"),
#             SIGN_IDENTITY_INSTALLER (productsign), NOTARIZE=1 + NOTARY_PROFILE (notarytool + stapler)
set -eu
: "${BIN:?}" "${OUT:?}" "${VERSION:?}" "${PKG_ID:?}" "${LAUNCHD_LABEL:?}" "${ARCH:?}"
src=$(cd "$(dirname "$0")" && pwd)
WORK=${WORK:-build/macos/$ARCH}
CODESIGN_IDENTITY=${CODESIGN_IDENTITY:--}

case $ARCH in
  arm64) host_archs=arm64 ;;
  x86_64) host_archs=x86_64 ;;
  universal) host_archs=arm64,x86_64 ;;
  *) echo "unknown ARCH $ARCH" >&2; exit 2 ;;
esac
# pkgbuild's --version and the receipt compare dotted numbers; keep the full git description in file names
# and scripts, and a sanitised string for the package version.
PKGVERSION=$(printf '%s' "$VERSION" | tr -c 'A-Za-z0-9._-' '_')

subst() { # file -> stdout
  sed -e "s|@LAUNCHD_LABEL@|$LAUNCHD_LABEL|g" -e "s|@PKG_ID@|$PKG_ID|g" -e "s|@VERSION@|$VERSION|g" \
      -e "s|@PKGVERSION@|$PKGVERSION|g" -e "s|@HOST_ARCHS@|$host_archs|g" "$1"
}

rm -rf "$WORK"
root=$WORK/root
app=$root/Library/Application\ Support/gpurun
mkdir -p "$app/bin" "$app/share" "$WORK/scripts" "$WORK/resources" "$(dirname "$OUT")"

cp "$BIN" "$app/bin/gpurun"
chmod 755 "$app/bin/gpurun"
# A Go arm64 binary is already ad-hoc signed by the linker; lipo output and x86_64 slices are not, and
# launchd/Gatekeeper on Apple silicon refuse unsigned arm64 code. Always (re)sign, ad-hoc by default.
if [ "$CODESIGN_IDENTITY" = "-" ]; then
  codesign --force --sign - "$app/bin/gpurun"
else
  codesign --force --sign "$CODESIGN_IDENTITY" --options runtime --timestamp "$app/bin/gpurun"
fi
codesign --verify --strict "$app/bin/gpurun"

for f in gpurun-client-launcher gpurun-service; do
  subst "$src/$f" >"$app/bin/$f"
  chmod 755 "$app/bin/$f"
done
subst "$src/org.gpurun.client.plist.in" >"$app/share/org.gpurun.client.plist.in"
cp "$src/client.conf.example" "$app/share/client.conf.example"
subst "$src/README.txt" >"$app/README.txt"
for f in preinstall postinstall; do
  subst "$src/scripts/$f" >"$WORK/scripts/$f"
  chmod 755 "$WORK/scripts/$f"
done
for f in welcome.html conclusion.html; do subst "$src/resources/$f" >"$WORK/resources/$f"; done
subst "$src/distribution.xml.in" >"$WORK/distribution.xml"
# the plist template itself is rendered at install time; plist is linted after rendering (gpurun-service)
bash -n "$app/bin/gpurun-client-launcher"
bash -n "$app/bin/gpurun-service"
bash -n "$WORK/scripts/preinstall"
bash -n "$WORK/scripts/postinstall"
xmllint --noout "$WORK/distribution.xml" 2>/dev/null || plutil -lint "$WORK/distribution.xml" >/dev/null || true

# no extended attributes (quarantine/provenance) in the payload: they would ship as ._AppleDouble files
xattr -cr "$root" 2>/dev/null || true
export COPYFILE_DISABLE=1

# Component package: payload paths are relative to the user's home in a currentUserHome install.
pkgbuild --root "$root" --identifier "$PKG_ID" --version "$PKGVERSION" --install-location / \
  --scripts "$WORK/scripts" --ownership recommended "$WORK/component.pkg"

# pkgbuild always writes auth="root" into the component's PackageInfo; for a package that is only ever
# installed into the user's home that makes Installer ask for an administrator. auth="none" does not.
rm -rf "$WORK/component.expanded"
pkgutil --expand "$WORK/component.pkg" "$WORK/component.expanded"
sed -i '' 's/ auth="root"/ auth="none"/' "$WORK/component.expanded/PackageInfo"
grep -q 'auth="none"' "$WORK/component.expanded/PackageInfo" || { echo "could not set auth=none in PackageInfo" >&2; exit 1; }
rm -f "$WORK/component.pkg"
pkgutil --flatten "$WORK/component.expanded" "$WORK/component.pkg"

unsigned=$WORK/product.pkg
productbuild --distribution "$WORK/distribution.xml" --resources "$WORK/resources" \
  --package-path "$WORK" --version "$PKGVERSION" "$unsigned"

if [ -n "${SIGN_IDENTITY_INSTALLER:-}" ]; then
  productsign --sign "$SIGN_IDENTITY_INSTALLER" "$unsigned" "$OUT"
else
  cp "$unsigned" "$OUT"
  echo "note: $OUT is UNSIGNED (set SIGN_IDENTITY_INSTALLER to a Developer ID Installer identity to sign it)" >&2
fi

if [ "${NOTARIZE:-}" = 1 ]; then
  : "${SIGN_IDENTITY_INSTALLER:?NOTARIZE=1 needs a signed package: set SIGN_IDENTITY_INSTALLER}"
  : "${NOTARY_PROFILE:?NOTARIZE=1 needs NOTARY_PROFILE (xcrun notarytool store-credentials NAME)}"
  [ "$CODESIGN_IDENTITY" != "-" ] || echo "warning: notarization needs the binary signed with a Developer ID Application identity (CODESIGN_IDENTITY)" >&2
  xcrun notarytool submit "$OUT" --keychain-profile "$NOTARY_PROFILE" --wait
  xcrun stapler staple "$OUT"
fi
echo "built $OUT"
