#!/bin/bash
# Assemble a Debian .deb for gpurun from an already built binary. Called by `make pkg-linux-deb`;
# run it by hand with the same environment variables if you like.
#
#   required: BIN (the cgo/Vulkan gpurun executable), OUT (output .deb), VERSION, PKG_ID, ARCH (e.g. amd64)
#   optional: WORK (scratch dir, default build/linux/deb), MAINTAINER
set -eu
: "${BIN:?}" "${OUT:?}" "${VERSION:?}" "${PKG_ID:?}" "${ARCH:?}"
src=$(cd "$(dirname "$0")" && pwd -P)
WORK=${WORK:-build/linux/deb}
MAINTAINER=${MAINTAINER:-gpurun maintainers <gpurun@localhost>}
umask 022

die() { echo "build-deb: $*" >&2; exit 1; }

# PKG_ID and VERSION are substituted into shell assignments in gpurun-service, so reject shell
# metacharacters (and path separators in VERSION) before staging anything.
case $PKG_ID in
  '' | [!A-Za-z0-9]* | *[!A-Za-z0-9._-]*) die "PKG_ID must match [A-Za-z0-9][A-Za-z0-9._-]*, got '$PKG_ID'" ;;
esac
case $VERSION in
  '' | [!A-Za-z0-9]* | *[!A-Za-z0-9._+~:-]*) die "VERSION must start with a letter or digit and contain only A-Za-z0-9 . _ + ~ : -, got '$VERSION'" ;;
esac
[ -f "$BIN" ] || die "BIN not found: $BIN"
[ -x "$BIN" ] || die "BIN is not executable: $BIN"
command -v dpkg-deb >/dev/null 2>&1 || die "dpkg-deb is required (apt install dpkg)"
case $ARCH in
  '' | *[!a-z0-9-]*) die "ARCH must be a Debian architecture such as amd64 or arm64, got '$ARCH'" ;;
esac

# Debian versions must start with a digit and use only A-Za-z0-9.+~- (the file name keeps VERSION
# verbatim). Git tags often look like v1.2.3; drop a leading v when a digit follows it.
PKGVERSION=$(printf '%s' "$VERSION" | LC_ALL=C tr -c 'A-Za-z0-9.+~-' '-')
case $PKGVERSION in
  v[0-9]*) PKGVERSION=${PKGVERSION#v} ;;
esac
case $PKGVERSION in
  '') PKGVERSION=0 ;;
  [0-9]*) ;;
  *) PKGVERSION="0~$PKGVERSION" ;;
esac
if command -v dpkg >/dev/null 2>&1; then
  dpkg --validate-version "$PKGVERSION" >/dev/null 2>&1 || die "invalid Debian version derived from '$VERSION': '$PKGVERSION'"
fi

sed_escape() { printf '%s' "$1" | sed 's/[\\&|]/\\&/g'; }
subst() { # FILE -> stdout
  sed -e "s|@PKG_ID@|$(sed_escape "$PKG_ID")|g" -e "s|@VERSION@|$(sed_escape "$VERSION")|g" "$1"
}

rm -rf "$WORK"
root=$WORK/root
mkdir -p "$root/usr/bin" "$root/usr/lib/systemd/system" "$root/usr/share/gpurun" \
  "$root/usr/share/doc/gpurun" "$root/DEBIAN" "$(dirname "$OUT")"

cp "$BIN" "$root/usr/bin/gpurun"
chmod 755 "$root/usr/bin/gpurun"
for f in gpurun-client-launcher gpurun-service; do
  subst "$src/$f" >"$root/usr/bin/$f"
  chmod 755 "$root/usr/bin/$f"
done
for f in client.conf.example org.gpurun.client.service.in org.gpurun.server.service.in; do
  cp "$src/$f" "$root/usr/share/gpurun/$f"
done
subst "$src/README.txt" >"$root/usr/share/gpurun/README.txt"
chmod 644 "$root/usr/share/gpurun/"*
for f in gpurun-server.service gpurun-worker.service; do
  cp "$src/$f" "$root/usr/lib/systemd/system/$f"
  chmod 644 "$root/usr/lib/systemd/system/$f"
done
for f in postinst prerm postrm; do
  cp "$src/$f" "$root/DEBIAN/$f"
  chmod 755 "$root/DEBIAN/$f"
done

cp "$src/README.md" "$root/usr/share/doc/gpurun/README.md"
chmod 644 "$root/usr/share/doc/gpurun/README.md"
cat >"$root/usr/share/doc/gpurun/copyright" <<'EOF'
This package was built from the gpurun source tree.

Copyright: gpurun authors
License: no explicit license file is present in the gpurun source tree; see the project repository for license terms.
EOF
chmod 644 "$root/usr/share/doc/gpurun/copyright"

bash -n "$root/usr/bin/gpurun-client-launcher"
bash -n "$root/usr/bin/gpurun-service"
if grep -q '@PKG_ID@\|@VERSION@' "$root/usr/bin/gpurun-service"; then
  die "substitution left package metadata placeholders in gpurun-service"
fi
for f in postinst prerm postrm; do
  sh -n "$root/DEBIAN/$f" || die "maintainer script $f has shell syntax errors"
done

# The cgo/Vulkan binary is dynamically linked against glibc. Record the newest GLIBC_x.y symbol it
# needs so Debian/Ubuntu dependency resolution matches the binary that was actually built.
libc_min=2.34
if command -v objdump >/dev/null 2>&1; then
  req=$(objdump -T "$BIN" 2>/dev/null | grep -o 'GLIBC_[0-9][0-9.]*' | sed 's/^GLIBC_//' | sort -Vu | tail -n 1) || true
  case $req in [0-9]*) libc_min=$req ;; esac
fi

( cd "$root" && find usr -type f -print0 | sort -z | xargs -0 md5sum >DEBIAN/md5sums )
installed_size=$(du -sk "$root/usr" | awk '{print $1}')

cat >"$root/DEBIAN/control" <<EOF
Package: gpurun
Version: $PKGVERSION
Architecture: $ARCH
Maintainer: $MAINTAINER
Installed-Size: $installed_size
Depends: libc6 (>= $libc_min), libgcc-s1, passwd
Recommends: libvulkan1, mesa-vulkan-drivers, ca-certificates
Section: utils
Priority: optional
Description: GPU-capable distributed job worker and CLI
 gpurun runs WebAssembly jobs locally and as a worker for a gpurun server.
 On Linux the cgo build uses Vulkan through wgpu-native, with a real GPU
 driver or Mesa's lavapipe/llvmpipe as a software fallback. Install
 libvulkan1 and a Vulkan ICD (for example mesa-vulkan-drivers) to run GPU
 jobs; CPU-only jobs work without them.
EOF
chmod 644 "$root/DEBIAN/control" "$root/DEBIAN/md5sums"

rm -f "$OUT"
dpkg-deb --build --root-owner-group "$root" "$OUT" >/dev/null

# Verify the archive we just produced: metadata fields and the expected FHS payload.
pkg=$(dpkg-deb -f "$OUT" Package)
ver=$(dpkg-deb -f "$OUT" Version)
arch=$(dpkg-deb -f "$OUT" Architecture)
[ "$pkg" = gpurun ] || die "built package has unexpected Package '$pkg'"
[ "$ver" = "$PKGVERSION" ] || die "built package has unexpected Version '$ver'"
[ "$arch" = "$ARCH" ] || die "built package has unexpected Architecture '$arch'"
dpkg-deb -I "$OUT" >/dev/null || die "dpkg-deb -I failed on $OUT"
depends=$(dpkg-deb -f "$OUT" Depends)
case ", $depends," in
  *", passwd,"*) ;;
  *) die "built package Depends is missing passwd: '$depends'" ;;
esac
listing=$(dpkg-deb -c "$OUT") || die "dpkg-deb -c failed on $OUT"
for p in \
  usr/bin/gpurun \
  usr/bin/gpurun-client-launcher \
  usr/bin/gpurun-service \
  usr/lib/systemd/system/gpurun-server.service \
  usr/lib/systemd/system/gpurun-worker.service \
  usr/share/gpurun/client.conf.example \
  usr/share/gpurun/README.txt \
  usr/share/gpurun/org.gpurun.client.service.in \
  usr/share/gpurun/org.gpurun.server.service.in \
  usr/share/doc/gpurun/copyright \
  usr/share/doc/gpurun/README.md; do
  printf '%s\n' "$listing" | grep -Eq "[[:space:]]\./$p$" || die "package payload is missing ./$p"
done
for p in usr/bin/gpurun usr/bin/gpurun-client-launcher usr/bin/gpurun-service; do
  printf '%s\n' "$listing" | grep -Eq "^-rwxr-xr-x[[:space:]].*[[:space:]]\./$p$" || die "package payload ./$p is not executable"
done
for p in usr/lib/systemd/system/gpurun-server.service usr/lib/systemd/system/gpurun-worker.service; do
  printf '%s\n' "$listing" | grep -Eq "^-rw-r--r--[[:space:]].*[[:space:]]\./$p$" || die "package payload ./$p is not mode 644"
done
ctrl_check=$WORK/control-check
rm -rf "$ctrl_check"
dpkg-deb -e "$OUT" "$ctrl_check" || die "dpkg-deb -e failed on $OUT"
for s in postinst prerm postrm; do
  [ -f "$ctrl_check/$s" ] || die "package control archive is missing $s"
  [ -x "$ctrl_check/$s" ] || die "package maintainer script $s is not executable"
done
echo "built $OUT ($pkg $ver $arch, $installed_size KiB, libc6 >= $libc_min)"
