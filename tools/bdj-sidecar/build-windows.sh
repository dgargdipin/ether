#!/bin/sh
# Cross-build the Windows amd64 runtime on Linux x86_64 without root.
set -eu
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
if [ "$(uname -s)-$(uname -m)" != Linux-x86_64 ]; then
  echo "Windows BD-J cross-build requires Linux x86_64" >&2
  exit 1
fi
out=${1:-"$here/../../dist/bdj"}
scratch=${BDJ_SCRATCH:-${TMPDIR:-$HOME/.scratch/tmp}}
mkdir -p "$out" "$scratch"
out=$(cd "$out" && pwd)
work=$(mktemp -d "$scratch/bdj-build-windows.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
cd "$work"

# Prove the build JDK and Windows jmods are from the same pinned release.
# The JRE recipe fetches and verifies Ant separately.
. "$here/fetch-input.sh"
for input in libbluray-1.3.4.tar.bz2 freetype-2.14.2.tar.xz dejavu-fonts-ttf-2.37.tar.bz2 \
  llvm-mingw-*-ucrt-ubuntu-22.04-x86_64.tar.xz \
  OpenJDK17U-jdk_x64_linux_hotspot_*.tar.gz OpenJDK17U-jdk_x64_windows_hotspot_*.zip; do
  file=$(awk -F/ '{ print $NF }' "$here/build-inputs.sha256" | while read -r name; do
    case "$name" in $input) printf '%s\n' "$name" ;; esac
  done)
  fetch_bdj_input "$file" "$work/$file"
done

mkdir linux-jdk windows-jdk stage
tar xf OpenJDK17U-jdk_x64_linux_hotspot_*.tar.gz -C linux-jdk --strip-components=1
unzip -q OpenJDK17U-jdk_x64_windows_hotspot_*.zip -d windows-jdk
tar xf llvm-mingw-*.tar.xz
export JAVA_HOME="$work/linux-jdk"
export BDJ_WINDOWS_JDK="$(echo "$work"/windows-jdk/*)"
export PATH="$(echo "$work"/llvm-mingw-*/bin):$PATH"
host=x86_64-w64-mingw32
export CC="$host-gcc" AR="$host-ar" RANLIB="$host-ranlib" STRIP="$host-strip" WINDRES="$host-windres"

tar xf freetype-2.14.2.tar.xz
tar xf dejavu-fonts-ttf-2.37.tar.bz2
(
  cd freetype-2.14.2
  ./configure --host="$host" CFLAGS="-O2" --prefix="$work/freetype" --disable-shared \
    --without-zlib --without-bzip2 --without-png --without-harfbuzz --without-brotli
  make -j "${BDJ_JOBS:-2}"
  make install
)

tar xf libbluray-1.3.4.tar.bz2
cd libbluray-1.3.4
python3 "$here/prepare.py"
python3 "$here/prepare-windows.py"
# Pass the archive directly to the PE linker. Libtool drops a bare .a
# dependency when linking a Windows DLL.
FT2_CFLAGS="-I$work/freetype/include/freetype2" \
FT2_LIBS="-Wl,$work/freetype/lib/libfreetype.a" \
  ./configure --host="$host" --prefix="$work/install" --without-external-libudfread \
    --without-libxml2 --without-fontconfig --disable-examples --disable-bdjava-jar
make -j "${BDJ_JOBS:-2}"
make install

stage="$work/stage"
cp "$work/install/bin/libbluray-2.dll" "$stage/"
"$WINDRES" -i "$here/host-windows.rc" -I "$here" -O coff -o "$work/host-windows.o"
"$CC" -std=c11 -Wall -Wextra -Werror -O2 -municode \
  -I"$work/install/include" "$here/host.c" "$work/host-windows.o" \
  "$work/install/lib/libbluray.dll.a" -lpsapi -o "$stage/ether-bdj-sidecar.exe"

mkdir -p "$stage/fonts" "$stage/licenses" "$stage/source"
fonts="$work/dejavu-fonts-ttf-2.37"
for family in Sans Serif SansMono; do
  cp "$fonts/ttf/DejaVu$family.ttf" "$fonts/ttf/DejaVu$family-"*.ttf "$stage/fonts/"
done
cp "$fonts/LICENSE" "$stage/licenses/DejaVu-LICENSE.txt"
cp "$work/freetype-2.14.2/docs/FTL.TXT" "$stage/licenses/FreeType-FTL.txt"
cp COPYING "$stage/licenses/libbluray-LGPL-2.1.txt"
cp contrib/asm/LICENSE.txt "$stage/licenses/ASM-LICENSE.txt"
cp contrib/asm/SOURCE "$stage/licenses/ASM-SOURCE.txt"
cp "$BDJ_WINDOWS_JDK/release" "$stage/licenses/OpenJDK-release"
cp "$here/NOTICE" "$here/build-inputs.sha256" "$stage/"
cp "$here/../../LICENSE" "$stage/licenses/Ether-GPL-3.0.txt"
cp "$work/libbluray-1.3.4.tar.bz2" "$work/freetype-2.14.2.tar.xz" "$here"/prepare*.py \
  "$here"/touch-support.inc "$here"/host.c "$here"/host-windows.rc "$here"/host-windows.manifest \
  "$here"/build-windows*.sh "$here"/fetch-input.sh "$here"/jre-windows.sh "$stage/source/"

sh "$here/build-windows-jre.sh" "$stage"
for member in jre/bin/java.exe jre/bin/server/jvm.dll \
  jars/libbluray-j2se-1.3.4.jar jars/libbluray-awt-j2se-1.3.4.jar; do
  test -s "$stage/$member" || { echo "Missing Windows BD-J bundle member: $member" >&2; exit 1; }
done
archive=ether-bdj-windows-amd64.tar.gz
# This bundle reports a mouse device and dispatches pointer input by location.
touch "$stage/pointer-input-v1" "$stage/touch-state-v1"
tar -czf "$out/$archive" -C "$stage" .
(cd "$out" && sha256sum "$archive" > "$archive.sha256")
