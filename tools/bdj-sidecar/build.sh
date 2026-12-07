#!/bin/sh
# Build on the target OS and architecture with a full JDK 17.
set -eu
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
: "${JAVA_HOME:?set JAVA_HOME to a full OpenJDK 17}"
case "$("$JAVA_HOME/bin/javac" -version 2>&1)" in
  'javac 17.'*) ;;
  *) echo "BD-J requires JDK 17" >&2; exit 1 ;;
esac
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) platform=linux-amd64; rpath='$ORIGIN/lib'; lib=libbluray.so.2 ;;
  Linux-aarch64) platform=linux-arm64; rpath='$ORIGIN/lib'; lib=libbluray.so.2 ;;
  Darwin-arm64) platform=darwin-arm64; rpath='@loader_path/lib'; lib=libbluray.2.dylib ;;
  *) echo "Unsupported BD-J build platform" >&2; exit 1 ;;
esac
out=${1:-"$here/../../dist/bdj"}
mkdir -p "$out" "${BDJ_SCRATCH:-$HOME/.scratch/tmp}"
out=$(cd "$out" && pwd)
work=$(mktemp -d "${BDJ_SCRATCH:-$HOME/.scratch/tmp}/bdj-build.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
cd "$work"
awk '$2 !~ /\/OpenJDK17U-jdk_/' "$here/build-inputs.sha256" > build-inputs.sha256
check_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -c -
  else
    shasum -a 256 -c -
  fi
}
# Upstream hosts (Maven Central, Savannah) rate-limit or time out on shared
# CI runners: retry each location, then fall back to the pinned mirrors in
# build-input-mirrors.txt. The checksum after each download decides.
fetch_with_mirrors() {
  urls="$2 $(awk -v name="$1" '$1 == name { print $2 }' "$here/build-input-mirrors.txt" 2>/dev/null)"
  for _ in 1 2; do
    for u in $urls; do
      if curl -fsSL --retry 3 --retry-delay 10 --retry-all-errors --connect-timeout 20 --max-time 900 "$u" -o "$1"; then
        return 0
      fi
      echo "BD-J input $1: download from $u failed, trying the next location" >&2
    done
  done
  echo "BD-J input $1: every download location failed" >&2
  return 1
}
while read -r sum url; do
  file=${url##*/}
  case "$file" in llvm-mingw-*|OpenJDK17U-*) continue ;; esac
  if [ -n "${BDJ_INPUT_DIR:-}" ] && [ -f "$BDJ_INPUT_DIR/$file" ]; then
    cp "$BDJ_INPUT_DIR/$file" "$file"
  else
    fetch_with_mirrors "$file" "$url"
  fi
  printf '%s  %s\n' "$sum" "$file" | check_sha256
done < build-inputs.sha256
mkdir bin stage
cat > bin/ant <<'ANT'
#!/bin/sh
exec "$JAVA_HOME/bin/java" -cp "$BDJ_ANT_HOME/ant-1.10.15.jar:$BDJ_ANT_HOME/ant-launcher-1.10.15.jar" org.apache.tools.ant.launch.Launcher "$@"
ANT
chmod +x bin/ant
export BDJ_ANT_HOME="$work" PATH="$work/bin:$JAVA_HOME/bin:$PATH"
tar xf freetype-2.14.2.tar.xz
tar xf dejavu-fonts-ttf-2.37.tar.bz2
(
  cd freetype-2.14.2
  ./configure CFLAGS="-O2 -fPIC" --prefix="$work/freetype" --disable-shared \
    --without-zlib --without-bzip2 --without-png --without-harfbuzz --without-brotli
  make -j "${BDJ_JOBS:-2}"
  make install
)
tar xf libbluray-1.3.4.tar.bz2
cd libbluray-1.3.4
python3 "$here/prepare.py"
# Directory inside each bundle is known by the Go launcher. Relocatable dylib on macOS.
FT2_CFLAGS="-I$work/freetype/include/freetype2" FT2_LIBS="$work/freetype/lib/libfreetype.a" \
  ./configure --prefix="$work/install" --without-external-libudfread \
    --without-libxml2 --without-fontconfig --disable-examples
make -j "${BDJ_JOBS:-2}"
make install
stage="$work/stage"
mkdir -p "$stage/lib" "$stage/jars" "$stage/licenses" "$stage/fonts"
fonts="$work/dejavu-fonts-ttf-2.37"
for family in Sans Serif SansMono; do
  cp "$fonts/ttf/DejaVu$family.ttf" "$fonts/ttf/DejaVu$family-"*.ttf "$stage/fonts/"
done
cp "$fonts/LICENSE" "$stage/licenses/DejaVu-LICENSE.txt"
cp "$work/freetype-2.14.2/docs/FTL.TXT" "$stage/licenses/FreeType-FTL.txt"
cp -L "$work/install/lib/$lib" "$stage/lib/"
cp "$work/install/share/java/"*.jar "$stage/jars/"
cp COPYING "$stage/licenses/libbluray-LGPL-2.1.txt"
cp contrib/asm/LICENSE.txt "$stage/licenses/ASM-LICENSE.txt"
cp contrib/asm/SOURCE "$stage/licenses/ASM-SOURCE.txt"
cp "$here/NOTICE" "$stage/NOTICE"
cp "$here/../../LICENSE" "$stage/licenses/Ether-GPL-3.0.txt"
cp "$work/build-inputs.sha256" "$stage/"
if [ "$platform" = darwin-arm64 ]; then
  install_name_tool -id "@rpath/$lib" "$stage/lib/$lib"
  codesign --force --sign - "$stage/lib/$lib"
fi
"${CC:-cc}" -std=c11 -Wall -Wextra -Werror -O2 -pthread \
  -I"$work/install/include" "$here/host.c" "$stage/lib/$lib" \
  -Wl,-rpath,"$rpath" -o "$stage/ether-bdj-sidecar"
# The patched BD toolkit renders offscreen. Do not set java.awt.headless=true.
"$JAVA_HOME/bin/jlink" --add-modules java.desktop,java.rmi,jdk.charsets \
  --strip-debug --no-man-pages --no-header-files --compress=2 --output "$stage/jre"
# jlink links per-module legal notices to java.base on Linux. Bundles must hold
# regular files only (the installer refuses links), so replace each link with a copy.
find "$stage/jre" -type l | while IFS= read -r link; do
  target=$(cd "$(dirname "$link")" && cd "$(dirname "$(readlink "$link")")" && pwd)/$(basename "$(readlink "$link")")
  case "$target" in "$stage"/*) ;; *) echo "BD-J bundle link escapes the bundle: $link" >&2; exit 1 ;; esac
  rm "$link" && cp "$target" "$link"
done
cp "$JAVA_HOME/release" "$stage/licenses/OpenJDK-release"
# Ship the exact libbluray source and the recipe for the distributed modifications.
mkdir -p "$stage/source"
cp "$work/libbluray-1.3.4.tar.bz2" "$work/freetype-2.14.2.tar.xz" \
  "$here/prepare.py" "$here/touch-support.inc" "$here/host.c" "$stage/source/"
# This bundle reports a mouse device and dispatches pointer input by location.
touch "$stage/pointer-input-v1" "$stage/touch-state-v1"
tar -czf "$out/ether-bdj-$platform.tar.gz" -C "$stage" .
(cd "$out" && if command -v sha256sum >/dev/null 2>&1; then
  sha256sum "ether-bdj-$platform.tar.gz" > "ether-bdj-$platform.tar.gz.sha256"
else
  shasum -a 256 "ether-bdj-$platform.tar.gz" > "ether-bdj-$platform.tar.gz.sha256"
fi)
