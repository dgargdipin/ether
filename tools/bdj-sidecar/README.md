# Ether BD-J sidecar

The sidecar runs libbluray's BD-J Xlets from clear Blu-ray backups. Ether stays
pure Go. The process produces directory and block requests, overlay updates,
and navigation events over stdio. Ether resolves and reads the disc through
`disc.Source`. The DM7 stream engine composites the overlay with playlist video
and hands off ordinary playback through DM1's playback broker.

## Build and stage

Build on Linux amd64 or macOS arm64 with a C compiler, GNU make, curl, tar,
Python 3, and a full OpenJDK 17 with jmods. Staging uses Python 3.12 or later
for safe archive extraction. The sidecar uses Java 17's
SecurityManager. It builds the two BD-J J2SE JARs and links a reduced Java
runtime with `java.desktop`, `java.rmi`, and extended charsets. The BD toolkit
runs without a display and uses bundled DejaVu logical fonts through FreeType.
The JARs and their original class names must stay together. See [NOTICE](NOTICE)
for source and redistribution requirements.

```sh
export JAVA_HOME=/path/to/openjdk-17
tools/bdj-sidecar/build.sh /path/to/archives
BDJ_ARCHIVE_DIR=/path/to/archives scripts/fetch-bdj.sh
```

The build verifies libbluray, Ant, FreeType, and font downloads against
[build-inputs.sha256](build-inputs.sha256). Use `BDJ_INPUT_DIR` for a local cache
of those exact inputs, `BDJ_JOBS` for build parallelism, and `BDJ_SCRATCH` for
build scratch space. The resulting archive and its SHA-256 file go in the
archive directory. Staging verifies the archive and extracts it to
`dist/bdj/<goos>-<goarch>`. Remote staging uses the pinned HTTPS URL and
SHA-256 in `packaging/bdj.lock.json` after release engineering publishes the
artifact. The publication lock starts empty.

Release builds publish the archive separately and bake its URL, size, and
SHA-256 into Ether's BD-J manifest. The owner enables Blu-ray Java menus in the
console; Ether then verifies and installs the runtime under its data directory.
For a trusted development or operator-managed installation, set
`ETHER_BDJ_BUNDLE` to the selected platform directory. Ether advertises BD-J
when the selected bundle, sandbox launcher, and FFmpeg are available.
On Linux the runtime requires glibc compatible with the native build, Bubblewrap
with unprivileged namespace support and a sized tmpfs, and the OpenJDK
`java.desktop` runtime's system libraries. A release bundle should be compiled
on the oldest supported Linux distribution. On macOS the launcher uses
`sandbox-exec` and a deny-by-default profile. Treat that deprecated launcher as
a development dependency until the packaged application has a supported
sandboxed helper.

Linux arm64 needs a native OpenJDK 17 build, arm64 artifact/staging entries, and
the same tests under Bubblewrap and seccomp on arm64.

Cross-build the Windows amd64 bundle on Linux x86_64 with GNU make, curl,
tar, unzip, Python 3 and sha256sum. The recipe provisions its pinned
compiler and JDKs in the build scratch directory and requires no root access.

```sh
tools/bdj-sidecar/build-windows.sh /path/to/archives
```

`ether-bdj-windows-amd64.tar.gz` contains the native host and its
`libbluray-2.dll` next to one another. FreeType is linked into libbluray.
The host uses binary stdio frames and loads the JVM from the bundled
`jre/bin/server`. Its process limits are set by the Windows launcher.

## Source access and supervision

- With a trusted `Config.LocalPath` resolver, mount a regular ISO or a folder
  read-only. The path can be the disc root or the `BDMV` directory itself.
- Otherwise, use `Disc.Source.OpenImage` as a seekable UDF ISO. Libbluray's
  `bd_open_stream` requests bounded reads of up to 256 2048-byte sectors. The
  Go broker calls `ReadAt` on Ether's source. No FIFO, network client, mount, or
  whole-image copy is required.
- When `OpenImage` returns `fs.ErrNotExist`, use `bd_open_files` and proxy
  read-only opens, seeks, reads and directory enumeration to `Disc.Source`.
  For directory enumeration the source can implement `bdj.DirectorySource`
  or return an `fs.ReadDirFile` from `Open`. This path supports BDMV releases
  whose members are separate assets. The source must scope member lookup to the
  disc and make outstanding reads cancellable with the session context.

The Linux child runs in isolated user, PID, mount, IPC, UTS and network
namespaces with dropped capabilities. Seccomp denies sockets, process
creation and exec while allowing JVM threads. Only runtime resources, system
libraries and any explicitly mounted source are visible. Session storage is
a private 64 MiB tmpfs. The native process has a 3 GiB address-space ceiling,
a cumulative two CPU-minute limit, a 32 MiB per-file ceiling and a 96-descriptor
limit. macOS uses restricted reads and a private temporary directory, CPU and
file limits and JVM heap/off-heap settings. It has no OS-level total address
space or directory quota in this implementation. Both platforms disable
Java socket access in the BD-J SecurityManager and use fresh cache and
persistent-storage roots for each session.

The supervisor allows 20 seconds for startup and sends a local handshake
every five seconds. On a crash, a protocol error, or a missed handshake, the
session ends in error. Automatic restart would replay disc code with a lost
VM state, so a viewer must open a fresh session. Closing gives libbluray up to
500 ms to exit, then terminates it. The decoder loaders in libbluray are
replaced by clear IO stubs.

## Framing

Every message starts with a four-byte little-endian length including the
one-byte opcode. Multi-byte payload values are little-endian. Stderr is
reserved for diagnostics. The worker and host must be built from compatible
protocol code.

| Direction | Opcode | Payload |
| --- | ---: | --- |
| Ether to host | 01 | Disc title u32, optional ISO 639-2/T language (3 bytes) at startup. Zero is top menu and 65535 is first play. |
| Ether to host | 02 | libbluray key code u32, with optional edge flags |
| Ether to host | 03 | x u16, y u16, press u8 |
| Ether to host | 04, 05 | Stop, ping |
| Ether to host | 06 | Broker reply, raw bytes or empty on unavailable read |
| Ether to host | 07 | Playback position u64 in 90 kHz ticks. High bit indicates ended. |
| Ether to host | 08 | Playback rate u8 (0 paused, 1 normal) |
| Host to Ether | 81, 82 | Startup accepted, pong |
| Host to Ether | 83 | libbluray event, title, playlist, parameter (four u32), position and duration (two u64 90 kHz clocks), chapters and menu flags (two u32) |
| Host to Ether | 84 | Overlay command and plane (two u8), dirty x/y/w/h (four u16), signed PTS i64, packed BGRA pixels on draw |
| Host to Ether | 85, 86, 87 | Error text, block request (LBA and count u32), peak native RSS bytes (u64) at shutdown |
| Host to Ether | 88–8b | Virtual file open (relative path), read (handle u32, offset u64, count u32), close (handle u32), directory listing (relative path) |

The NAV stream also carries host events for menu controls (event `0xfffe`)
and menu input results (event `0xfffd`). Menu control flags include Top Menu
present (bit 0), Popup Menu dispatch available (bit 1), Top Menu masked (bit 3),
and Popup Menu masked (bit 4). The menu input result parameter packs the
libbluray key in the upper bits and the result in the low byte (0 dispatched,
1 masked, 2 unavailable, 3 rejected). Authored navigation events and overlay
updates confirm whether the input opened a menu.

Virtual open returns a handle u32 and file size u64. Directory listing returns
a success byte followed by NUL-terminated names. Failed lookups return an
empty payload. Overlay draw operations are accumulated until a flush. The
graphics plane is bounded to 1920×1080. The native navigation process reads
playlist TS near its playback clock to advance authored events. DM7 reads the
media independently for the actual audio/video stream.

## Smoke test

Use the [original fixture](fixture/Menu.java) to exercise the real JRE and an
autostart Xlet whose menu paints text, responds to directional and pointer
input, and verifies that Java denies a loopback socket attempt.

```sh
bundle="$PWD/dist/bdj/linux-amd64"
python3 tools/bdj-sidecar/fixture/generate.py "$bundle" /path/to/fixture
genisoimage -quiet -udf -R -o /path/to/fixture.iso /path/to/fixture
ETHER_BDJ_TEST_BUNDLE="$bundle" ETHER_BDJ_TEST_DISC=/path/to/fixture \
  ETHER_BDJ_TEST_ISO=/path/to/fixture.iso go test -v ./internal/disc/bdj
```

The optional ISO runs the block bridge, while the folder is exercised through
both the OS path and the virtual file bridge. The test logs time until title
startup and first pixels, and peak RSS from the native process.
