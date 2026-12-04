# Blu-ray Java runtime release

Ether ships DVD and standard Blu-ray (HDMV) menus in the normal server build. Native packages use the optional Blu-ray Java (BD-J) runtime release attachment, fetched only when an owner turns on **Playback → Streams & transcoding → Disc menus → Blu-ray Java menus**. The official Linux Docker images instead contain the matching runtime at `/usr/lib/ether/bdj` and set `ETHER_BDJ_BUNDLE`, so a container never needs a runtime download.

## Build the bundles

Build on each target with a full OpenJDK 17 and `tools/bdj-sidecar/build.sh`. The sidecar recipes support `linux-amd64`, `linux-arm64` and `darwin-arm64` (`tools/bdj-sidecar/build.sh`, built natively on each target) and `windows-amd64` (`tools/bdj-sidecar/build-windows.sh`, cross-built on Linux x86_64). Other platforms stay unavailable in the console. Each archive must be named `ether-bdj-<os>-<arch>.tar.gz` and retain the bundle root layout produced by the script (`ether-bdj-sidecar`, `jre/`, `lib/`, `jars/`, `fonts/`, `licenses/`, and source/license notices).

The Dockerfiles build this same bundle in a target-architecture stage. All downloaded libbluray, FreeType, font, and Ant inputs are pinned and SHA-256 verified by `build-inputs.sha256`; GoReleaser only needs the existing Docker build and does not require a separate workflow artifact.

## Linux sandbox selection

Ether probes Bubblewrap with the same user/mount namespace operations the real sandbox needs. When the probe succeeds, BD-J runs in Bubblewrap's user, network, mount, and PID namespaces. When Bubblewrap is absent or the probe is rejected (including a default unprivileged Docker container), Ether uses the native sidecar's Landlock mode instead.

Landlock is installed before libbluray starts HotSpot. It grants read/execute access to the verified bundle, read access to the selected disc path, and read/write access only to a private per-session temp directory (plus the narrow `/dev/null`, `/dev/random`, and `/dev/urandom` access HotSpot needs). The sidecar refuses to start if the kernel has no usable Landlock ABI. In both modes the native host sets `no_new_privs`, CPU/address-space/file/descriptor rlimits, and a seccomp filter that denies sockets, execution of other binaries, non-thread process creation, ptrace/process inspection, namespace/mount operations, kernel keyrings, BPF, perf, userfaultfd, and io_uring setup.

## Publish the archives

The archives are not listed on the versioned release page, which shows only files people download. They live on the rolling `channels` pre-release next to the signed update feed, under names that carry the runtime version: `ether-bdj-<runtime version>-<os>-<arch>.tar.gz`. A runtime is uploaded once, when its version changes, and every Ether build that embeds that version downloads the same asset. Never delete or replace a published `ether-bdj-*` asset: released Ether builds keep the URL and SHA-256 baked in. A new build of the runtime gets a new runtime version.

Do not put the archives inside normal native Ether packages; the official Docker images are the deliberate exception described above.

v0.3.29 and earlier embed URLs on their own versioned release (`releases/download/v0.3.29/ether-bdj-*.tar.gz`). Leave those assets in place.

## Bake the manifest into Ether

Before tagging the Ether release, run:

```sh
python3 scripts/generate-bdj-manifest.py \
  --version 1.3.4-ether.1 \
  --dist dist/bdj \
  --stage dist/bdj-upload
gh release upload channels dist/bdj-upload/ether-bdj-1.3.4-ether.1-*.tar.gz
```

The script validates the archive paths and required runtime members, then writes `internal/disc/bdj/manifest.json` with each asset URL on the `channels` release (`https://github.com/braedonsaunders/ether/releases/download/channels/ether-bdj-<version>-<platform>.tar.gz`), compressed and unpacked sizes, and SHA-256. `--stage` copies the archives under those published names, ready to upload. Skip the upload when the runtime version is already published. `--base-url` overrides the location for a fork. Commit the generated manifest as part of the release preparation; release builds embed it.

The release workflow downloads every URL in the embedded manifest before it builds anything. It fails the release if an archive is missing from the `channels` release or its size or SHA-256 differs from the manifest. Upload first, then tag. If the check fails, upload the archives and re-run the failed job.

When a later Ether build embeds a different runtime version, servers with Java menus enabled download and atomically install that version. Servers with the setting off do nothing. Downloads use Ether's normal outbound HTTP transport and are verified before the new immutable version directory becomes active.

`ETHER_BDJ_BUNDLE` remains the operator escape hatch for a trusted, externally managed bundle. When set, Ether does not download or remove a runtime and shows the setting as **Provided by the host**.

The Linux archives are built in the Docker `bdj` stage (`packaging/docker/Dockerfile.goreleaser.<arch>`), whose `eclipse-temurin:17-jdk-noble` base is pinned by image-index digest so the bundled JRE is reproducible (Temurin 17.0.21.1+2 at the pinned digest). Bump the digest deliberately, together with the runtime version in the manifest, when updating the JRE.
