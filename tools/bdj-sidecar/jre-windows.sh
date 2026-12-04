#!/bin/sh
# Run from the patched libbluray source tree. Pass the bundle staging directory.
set -eu
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
if [ "$#" -ne 1 ]; then
  echo "Usage: $0 STAGE" >&2
  exit 1
fi
case "$(uname -s)" in
  Linux) ;;
  *) echo "The Windows BD-J runtime must be cross-linked on Linux" >&2; exit 1 ;;
esac
. "$here/fetch-input.sh"

work=$(mktemp -d "${TMPDIR:-/tmp}/bdj-jdk.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
jdk_release=17.0.21.1_2
jdk_dir=jdk-17.0.21.1+2

if [ -z "${BDJ_WINDOWS_JDK:-}" ]; then
  windows_zip="OpenJDK17U-jdk_x64_windows_hotspot_$jdk_release.zip"
  fetch_bdj_input "$windows_zip" "$work/$windows_zip"
  unzip -q "$work/$windows_zip" -d "$work/windows"
  BDJ_WINDOWS_JDK="$work/windows/$jdk_dir"
fi

is_linux_jdk17() (
  [ -x "$1/bin/jlink" ] && [ -x "$1/bin/javac" ] || exit 1
  case "$("$1/bin/javac" -version 2>&1)" in
    'javac 17.'*) exit 0 ;;
    *) exit 1 ;;
  esac
)

if [ -z "${JAVA_HOME:-}" ]; then
  javac=$(command -v javac || :)
  if [ -n "$javac" ]; then
    JAVA_HOME=$(dirname "$(dirname "$(readlink -f "$javac")")")
    is_linux_jdk17 "$JAVA_HOME" || JAVA_HOME=
  fi
fi
if [ -z "${JAVA_HOME:-}" ]; then
  case "$(uname -m)" in
    x86_64) arch=x64 ;;
    aarch64) arch=aarch64 ;;
    *) echo "No pinned Temurin Linux JDK for $(uname -m)" >&2; exit 1 ;;
  esac
  cache="$HOME/.cache/ether-bdj/temurin-$jdk_release-linux-$arch"
  mkdir -p "$(dirname "$cache")"
  if ! is_linux_jdk17 "$cache"; then
    linux_tar="OpenJDK17U-jdk_${arch}_linux_hotspot_$jdk_release.tar.gz"
    fetch_bdj_input "$linux_tar" "$work/$linux_tar"
    tar -xzf "$work/$linux_tar" -C "$work"
    # Concurrent builders may populate the same pinned cache entry.
    mv -T "$work/$jdk_dir" "$cache" || is_linux_jdk17 "$cache"
  fi
  JAVA_HOME="$cache"
fi
export JAVA_HOME BDJ_WINDOWS_JDK
"$here/build-windows-jre.sh" "$1"
