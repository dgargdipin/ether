#!/usr/bin/env python3
"""Generate an original, graphics-only Blu-ray title with one auto-start Xlet."""
import os
from pathlib import Path
import struct
import subprocess
import sys
import tempfile


def u16(n):
    return struct.pack(">H", n)


def u32(n):
    return struct.pack(">I", n)


def section(data):
    return u32(len(data)) + data


def app_string(data):
    return bytes([len(data)]) + data + bytes((len(data) + 1) % 2)


def main():
    bundle = Path(sys.argv[1]).resolve()
    root = Path(sys.argv[2]).resolve() / "BDMV"
    for subdir in ("BDJO", "JAR", "PLAYLIST", "CLIPINF", "STREAM"):
        (root / subdir).mkdir(parents=True, exist_ok=True)

    # One numbered title plus top menu and first play, all pointing at BDJO 00000.
    title = bytes.fromhex("80000000 c000") + b"00000\0"
    app_info = section(bytes.fromhex("0061") + bytes(32))
    index = b"INDX0200" + u32(40 + len(app_info)) + bytes(28)
    (root / "index.bdmv").write_bytes(index + app_info + section(title * 2 + u16(1) + title))

    # Mask the Top Menu user operation once the fixture Xlet is running.
    graphics_1080 = b"00000" + bytes.fromhex("1800000000")
    jar_cache = u16(0x0100) + b"\x01" + b"00000eng" + bytes(3)
    play_list_access = u32(0x00100000)
    autostart_app = bytes.fromhex("0110") + u32(1) + u16(0x4000)
    app_descriptor = (bytes(10) + u16(0x1000) + bytes.fromhex("0000 01000000")
                      + bytes.fromhex("80 00") + u16(0) + app_string(b"") + u16(0)
                      + app_string(b"00000") + app_string(b"") + app_string(b"Menu")
                      + bytes(2))
    app_table = u16(0x0100) + autostart_app + app_descriptor
    bdjo = (b"BDJO0200" + bytes(40) + section(graphics_1080) + section(jar_cache)
            + section(play_list_access) + section(app_table) + u32(0) + u16(0))
    (root / "BDJO/00000.bdjo").write_bytes(bdjo)

    jdk = Path(os.environ["JAVA_HOME"]) / "bin"
    api = next((bundle / "jars").glob("libbluray-j2se-*.jar"))
    with tempfile.TemporaryDirectory() as classes:
        subprocess.run([jdk / "javac", "--release", "8", "-cp", api, "-d", classes,
                        Path(__file__).with_name("Menu.java")], check=True)
        subprocess.run([jdk / "jar", "--create", "--file", root / "JAR/00000.jar",
                        "-C", classes, "."], check=True)


if __name__ == "__main__":
    main()
