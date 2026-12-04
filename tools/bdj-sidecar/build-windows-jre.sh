#!/bin/sh
# Run from the patched libbluray source tree. Pass the bundle staging directory.
set -eu
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
if [ "$#" -ne 1 ]; then
  echo "Usage: $0 STAGE" >&2
  exit 1
fi
if [ -z "${JAVA_HOME:-}" ] || [ -z "${BDJ_WINDOWS_JDK:-}" ]; then
  exec "$here/jre-windows.sh" "$1"
fi
case "$(uname -s):$("$JAVA_HOME/bin/javac" -version 2>&1)" in
  'Linux:javac 17.'*) ;;
  *) echo "JAVA_HOME must point to a Linux JDK 17" >&2; exit 1 ;;
esac
if [ ! -f "$BDJ_WINDOWS_JDK/bin/server/jvm.dll" ] ||
   [ ! -f "$BDJ_WINDOWS_JDK/jmods/java.base.jmod" ]; then
  echo "BDJ_WINDOWS_JDK must point to an expanded Windows JDK 17" >&2
  exit 1
fi

. "$here/fetch-input.sh"
mkdir -p "$1"
stage=$(CDPATH='' cd -- "$1" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/bdj-windows-jre.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
for jar in ant-1.10.15.jar ant-launcher-1.10.15.jar; do
  fetch_bdj_input "$jar" "$work/$jar"
done

# Match the j2se all-local target in libbluray 1.3.4's Makefile.am.
"$JAVA_HOME/bin/java" -cp "$work/ant-1.10.15.jar:$work/ant-launcher-1.10.15.jar" \
  org.apache.tools.ant.launch.Launcher -f src/libbluray/bdj/build.xml \
  "-Dbuild=$work/classes" "-Ddist=$stage/jars" -Dsrc_awt=:java-j2se:java-build-support \
  -Djava_version_asm=1.7 -Djava_version_bdj=1.7 -Dbootclasspath= -Dversion=j2se-1.3.4

# Match build.sh's module set and options, but resolve modules from the target JDK.
"$JAVA_HOME/bin/jlink" --module-path "$BDJ_WINDOWS_JDK/jmods" \
  --add-modules java.desktop,java.rmi,jdk.charsets \
  --strip-debug --no-man-pages --no-header-files --compress=2 --output "$stage/jre"
test -f "$stage/jre/bin/java.exe"
test -f "$stage/jre/bin/server/jvm.dll"
