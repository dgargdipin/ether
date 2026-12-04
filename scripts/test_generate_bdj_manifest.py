import hashlib
import io
import json
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest


GENERATOR = Path(__file__).with_name("generate-bdj-manifest.py")
WINDOWS_MEMBERS = (
    "ether-bdj-sidecar.exe",
    "libbluray-2.dll",
    "jre/bin/java.exe",
    "jre/bin/server/jvm.dll",
    "jars/libbluray-j2se-1.3.4.jar",
    "jars/libbluray-awt-j2se-1.3.4.jar",
    "fonts/DejaVuSans.ttf",
    "licenses/OpenJDK-release",
    "source/prepare.py",
    "NOTICE",
    "build-inputs.sha256",
)


class ManifestTest(unittest.TestCase):
    def generate(self, directory, platform, members, mode=0o644, extra=None):
        path = directory / f"ether-bdj-{platform}.tar.gz"
        with tarfile.open(path, "w:gz") as archive:
            for name in members:
                info = tarfile.TarInfo(f"./{name}")
                info.mode = mode
                info.size = 1
                archive.addfile(info, io.BytesIO(b"x"))
        output = directory / "manifest.json"
        args = extra if extra is not None else ["--base-url", "https://example.invalid/release"]
        result = subprocess.run(
            [sys.executable, GENERATOR, "--dist", directory, "--version", "test.1",
             "--output", output, *args],
            capture_output=True, text=True,
        )
        return result, output

    def test_windows_root_dll_and_windows_binaries_without_unix_mode(self):
        with tempfile.TemporaryDirectory() as work:
            result, output = self.generate(Path(work), "windows-amd64", WINDOWS_MEMBERS)
            self.assertEqual(result.returncode, 0, result.stderr)
            artifact = json.loads(output.read_text())["artifacts"]["windows-amd64"]
            self.assertEqual(artifact["unpackedSize"], len(WINDOWS_MEMBERS))
            self.assertEqual(
                artifact["url"], "https://example.invalid/release/ether-bdj-test.1-windows-amd64.tar.gz")

    def test_defaults_to_channels_release_and_stages_published_names(self):
        with tempfile.TemporaryDirectory() as work:
            stage = Path(work) / "upload"
            result, output = self.generate(
                Path(work), "windows-amd64", WINDOWS_MEMBERS, extra=["--stage", str(stage)])
            self.assertEqual(result.returncode, 0, result.stderr)
            artifact = json.loads(output.read_text())["artifacts"]["windows-amd64"]
            self.assertEqual(
                artifact["url"],
                "https://github.com/braedonsaunders/ether/releases/download/channels/"
                "ether-bdj-test.1-windows-amd64.tar.gz")
            staged = stage / "ether-bdj-test.1-windows-amd64.tar.gz"
            self.assertEqual(
                hashlib.sha256(staged.read_bytes()).hexdigest(), artifact["sha256"])

    def test_windows_requires_host_dll_jvm_and_awt_jar(self):
        for missing in (WINDOWS_MEMBERS[0], WINDOWS_MEMBERS[1], WINDOWS_MEMBERS[3], WINDOWS_MEMBERS[5]):
            with self.subTest(missing=missing), tempfile.TemporaryDirectory() as work:
                members = [name for name in WINDOWS_MEMBERS if name != missing]
                members.append(f"lib/{missing}")
                result, _ = self.generate(Path(work), "windows-amd64", members)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"is missing: {missing}", result.stderr)

    def test_unix_still_requires_executable_mode(self):
        members = (
            "ether-bdj-sidecar", "jre/bin/java", "jars/libbluray-j2se-1.3.4.jar",
            "lib/libbluray.so.2", "fonts/font.ttf", "licenses/LICENSE", "source/prepare.py",
        )
        with tempfile.TemporaryDirectory() as work:
            result, _ = self.generate(Path(work), "linux-amd64", members)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("contains a non-executable", result.stderr)
            result, _ = self.generate(Path(work), "linux-amd64", members, mode=0o755)
            self.assertEqual(result.returncode, 0, result.stderr)


if __name__ == "__main__":
    unittest.main()
