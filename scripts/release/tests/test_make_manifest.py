import hashlib
import importlib.util
import json
import tempfile
import unittest
from pathlib import Path

SPEC = importlib.util.spec_from_file_location(
    "make_manifest", Path(__file__).resolve().parents[1] / "make-manifest.py")
make_manifest = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(make_manifest)


def populate(directory: Path, names=make_manifest.ASSET_NAMES):
    for name in names:
        (directory / name).write_bytes(f"binary:{name}".encode())


class NormalizeVersionTest(unittest.TestCase):
    def test_strips_the_tag_prefix(self):
        self.assertEqual("2.6.0", make_manifest.normalize_version("v2.6.0"))
        self.assertEqual("2.6.0", make_manifest.normalize_version(" 2.6.0 "))
        self.assertEqual("2.6.0-rc.1", make_manifest.normalize_version("v2.6.0-rc.1"))

    def test_rejects_non_versions(self):
        for bad in ("", "latest", "v2", "tokamak-v2.6.0", "2.6", "2.6.0 evil", "../2.6.0"):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                make_manifest.normalize_version(bad)


class BuildTest(unittest.TestCase):
    def test_manifest_has_version_and_a_checksum_per_binary(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            populate(directory)
            manifest, sums = make_manifest.build(directory, "v2.6.0", "2.1.321")
        self.assertEqual("2.6.0", manifest["version"])
        self.assertEqual("2.1.321", manifest["claude_code_version"])
        for name in make_manifest.ASSET_NAMES:
            expected = hashlib.sha256(f"binary:{name}".encode()).hexdigest()
            self.assertEqual(expected, manifest[f"sha256_{name}"])
            self.assertIn(f"{expected}  {name}\n", sums)
        self.assertEqual(len(make_manifest.ASSET_NAMES), len(sums.splitlines()))

    def test_a_release_needs_every_binary(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            populate(directory, make_manifest.ASSET_NAMES[:3])
            with self.assertRaisesRegex(ValueError, "missing release binaries"):
                make_manifest.build(directory, "2.6.0")
            manifest, _ = make_manifest.build(directory, "2.6.0", allow_partial=True)
        self.assertNotIn("sha256_tokamak-darwin-x64", manifest)
        self.assertIn("sha256_tokamak-linux-x64", manifest)

    def test_rejects_empty_directories_and_empty_binaries(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            with self.assertRaisesRegex(ValueError, "no release binaries"):
                make_manifest.build(directory, "2.6.0", allow_partial=True)
            populate(directory)
            (directory / "tokamak-linux-x64").write_bytes(b"")
            with self.assertRaisesRegex(ValueError, "empty release binary"):
                make_manifest.build(directory, "2.6.0")


class CommandLineTest(unittest.TestCase):
    def test_writes_manifest_json_and_sha256sums(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            populate(directory)
            self.assertEqual(0, make_manifest.main([str(directory), "--version", "v2.6.0"]))
            manifest = json.loads((directory / "manifest.json").read_text())
            sums = (directory / "SHA256SUMS").read_text()
        self.assertEqual("2.6.0", manifest["version"])
        self.assertNotIn("claude_code_version", manifest)
        self.assertEqual(len(make_manifest.ASSET_NAMES), len(sums.splitlines()))

    def test_fails_without_writing_on_bad_input(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            populate(directory)
            self.assertEqual(1, make_manifest.main([str(directory), "--version", "latest"]))
            self.assertFalse((directory / "manifest.json").exists())


if __name__ == "__main__":
    unittest.main()
