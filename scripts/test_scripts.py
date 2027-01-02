#!/usr/bin/env python3
"""MaesGate 脚本自测：build-all.sh 交叉编译、build-release.sh 发布打包与 bump-version.sh 版本递增。"""

from __future__ import annotations

import hashlib
import json
import pathlib
import subprocess
import tarfile
import tempfile
import unittest

REPO_ROOT = pathlib.Path(__file__).resolve().parents[1]
BUILD_SCRIPT = REPO_ROOT / "scripts" / "build-all.sh"
RELEASE_SCRIPT = REPO_ROOT / "scripts" / "build-release.sh"
BUMP_SCRIPT = REPO_ROOT / "scripts" / "bump-version.sh"
BINARIES = (
    "maesgate-linux-amd64",
    "maesgate-windows-amd64.exe",
    "maesgate-darwin-arm64",
    "maesgate-darwin-amd64",
)
RELEASE_HOST_ROLES = {
    "antigravity": "architect",
    "dsh": "executor",
    "codex": "executor",
    "opencode": "executor",
    "claude-code": "architect",
}


def run_script(
    script: pathlib.Path,
    *args: str,
    env: dict[str, str] | None = None,
    timeout: int = 900,
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["bash", str(script), *args],
        cwd=str(REPO_ROOT),
        env=env,
        text=True,
        encoding="utf-8",
        errors="replace",
        capture_output=True,
        timeout=timeout,
        check=False,
    )


def parse_checksum_manifest(out_dir: pathlib.Path) -> dict[str, str]:
    """解析 SHA256SUMS.txt 为 {文件名: 摘要}，格式非法直接断言失败。"""
    manifest = out_dir / "SHA256SUMS.txt"
    if not manifest.is_file():
        raise AssertionError(f"missing checksum manifest: {manifest}")
    entries: dict[str, str] = {}
    for raw_line in manifest.read_text(encoding="utf-8").splitlines():
        line = raw_line.strip()
        if not line:
            continue
        parts = line.split()
        if len(parts) != 2:
            raise AssertionError(f"malformed SHA256SUMS line: {raw_line!r}")
        digest, name = parts
        entries[name] = digest.lower()
    return entries


def verify_checksum_manifest(out_dir: pathlib.Path, expected_names: tuple[str, ...] | list[str]) -> None:
    """校验产物存在，且 SHA256SUMS.txt 与独立复算结果逐一一致。"""
    entries = parse_checksum_manifest(out_dir)
    if set(entries) != set(expected_names):
        raise AssertionError(f"unexpected manifest entries: {sorted(entries)}")
    for name in expected_names:
        artifact = out_dir / name
        if not artifact.is_file():
            raise AssertionError(f"missing artifact: {name}")
        actual = hashlib.sha256(artifact.read_bytes()).hexdigest()
        if entries[name] != actual:
            raise AssertionError(f"checksum mismatch for {name}")


def archive_entry_names(archive: pathlib.Path) -> set[str]:
    """返回 tar.gz 归档中所有成员名（去掉前导 ./ 与尾部 /）。"""
    names: set[str] = set()
    with tarfile.open(archive, "r:gz") as bundle:
        for member in bundle.getmembers():
            name = member.name
            if name.startswith("./"):
                name = name[2:]
            names.add(name.rstrip("/"))
    return names


def archive_json(archive: pathlib.Path, wanted: str) -> dict:
    """读取 tar.gz 归档内指定 JSON 文件并解析。"""
    with tarfile.open(archive, "r:gz") as bundle:
        for member in bundle.getmembers():
            name = member.name
            if name.startswith("./"):
                name = name[2:]
            if name != wanted:
                continue
            extracted = bundle.extractfile(member)
            if extracted is None:
                raise AssertionError(f"cannot read archive member {member.name}")
            return json.loads(extracted.read().decode("utf-8"))
    raise AssertionError(f"archive {archive.name} missing {wanted}")


class BuildScriptTests(unittest.TestCase):
    def test_build_all_into_temp_output_dir(self) -> None:
        with tempfile.TemporaryDirectory(prefix="maesgate-build-all-test-") as tmp:
            out_dir = pathlib.Path(tmp) / "out"
            proc = run_script(BUILD_SCRIPT, "--out-dir", str(out_dir))
            self.assertEqual(
                proc.returncode,
                0,
                msg=f"build-all.sh failed\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}",
            )
            verify_checksum_manifest(out_dir, BINARIES)
            expected_magics = {
                "maesgate-linux-amd64": b"\x7fELF",
                "maesgate-windows-amd64.exe": b"MZ",
                "maesgate-darwin-arm64": b"\xcf\xfa\xed\xfe",
                "maesgate-darwin-amd64": b"\xcf\xfa\xed\xfe",
            }
            for name in BINARIES:
                binary = out_dir / name
                size = binary.stat().st_size
                self.assertGreater(size, 1_000_000, msg=f"{name} too small: {size}")
                with binary.open("rb") as handle:
                    magic = handle.read(4)
                self.assertTrue(
                    magic.startswith(expected_magics[name]),
                    msg=f"{name} unexpected binary magic: {magic!r}",
                )

    def test_checksum_verifier_rejects_tampered_manifest(self) -> None:
        with tempfile.TemporaryDirectory(prefix="maesgate-checksum-bad-") as tmp:
            out_dir = pathlib.Path(tmp)
            for name in BINARIES:
                (out_dir / name).write_bytes(b"not-a-real-binary")
            lines = [f"{'0' * 64}  {name}" for name in BINARIES]
            (out_dir / "SHA256SUMS.txt").write_text(
                "\n".join(lines) + "\n", encoding="utf-8"
            )
            with self.assertRaises(AssertionError):
                verify_checksum_manifest(out_dir, BINARIES)


class ReleaseScriptTests(unittest.TestCase):
    def test_build_release_linux_amd64_emits_server_and_four_host_plugins(self) -> None:
        version = "9.9.9"
        with tempfile.TemporaryDirectory(prefix="maesgate-release-test-") as tmp:
            out_dir = pathlib.Path(tmp) / "out"
            proc = run_script(
                RELEASE_SCRIPT,
                "--targets",
                "linux/amd64",
                "--out-dir",
                str(out_dir),
                "--version",
                version,
            )
            self.assertEqual(
                proc.returncode,
                0,
                msg=f"build-release.sh failed\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}",
            )
            expected = [f"maesgate-server-{version}-linux-amd64.tar.gz"] + [
                f"maesgate-plugin-{host}-{version}-linux-amd64.tar.gz"
                for host in RELEASE_HOST_ROLES
            ]
            verify_checksum_manifest(out_dir, expected)

            server = out_dir / expected[0]
            server_names = archive_entry_names(server)
            self.assertIn("maesgate", server_names)
            self.assertIn("manifest.json", server_names)
            self.assertIn("INSTALL_FOR_AGENT.md", server_names)
            server_manifest = archive_json(server, "manifest.json")
            self.assertEqual(server_manifest["package_type"], "server")
            self.assertEqual(server_manifest["package_name"], "maesgate-server")
            self.assertEqual(server_manifest["version"], version)
            self.assertEqual(server_manifest["os"], "linux")
            self.assertEqual(server_manifest["arch"], "amd64")
            self.assertEqual(server_manifest["binary"], "maesgate")
            self.assertTrue(server_manifest["build_commit"])
            self.assertEqual(
                server_manifest["contents"],
                ["maesgate", "manifest.json", "INSTALL_FOR_AGENT.md"],
            )

            expected_sources = {
                "antigravity": ["plugins/antigravity"],
                "dsh": ["plugins/dsh-maesgate-bridge", "dsh-kit/skills/maesgate"],
                "codex": [
                    "plugins/codex-maesgate-bridge",
                    "executor-kit/skills/maesgate",
                    "packages/maesgate-executor-sdk",
                ],
                "opencode": [
                    "plugins/opencode-maesgate-bridge",
                    "executor-kit/skills/maesgate",
                    "packages/maesgate-executor-sdk",
                    "architect-kit/core",
                ],
                "claude-code": ["architect-kit/core"],
            }
            for host, role in RELEASE_HOST_ROLES.items():
                archive = out_dir / f"maesgate-plugin-{host}-{version}-linux-amd64.tar.gz"
                names = archive_entry_names(archive)
                self.assertIn("maesgate-agent", names)
                self.assertIn("manifest.json", names)
                self.assertIn("INSTALL_FOR_AGENT.md", names)
                for source in expected_sources[host]:
                    self.assertTrue(
                        any(n == source or n.startswith(source + "/") for n in names),
                        msg=f"archive {archive.name} missing source tree {source}",
                    )
                manifest = archive_json(archive, "manifest.json")
                self.assertEqual(manifest["package_type"], "plugin")
                self.assertEqual(manifest["package_name"], f"maesgate-plugin-{host}")
                self.assertEqual(manifest["host"], host)
                self.assertEqual(manifest["default_role"], role)
                self.assertEqual(manifest["binary"], "maesgate-agent")
                self.assertEqual(manifest["version"], version)
                self.assertEqual(manifest["mcp_config"]["entry"]["command"], "maesgate-agent")
                self.assertTrue(manifest["files"])
                self.assertIn("manifest.json", manifest["contents"])
                self.assertIn("INSTALL_FOR_AGENT.md", manifest["contents"])

    def test_build_release_rejects_invalid_target_without_artifacts(self) -> None:
        with tempfile.TemporaryDirectory(prefix="maesgate-release-bad-") as tmp:
            out_dir = pathlib.Path(tmp) / "out"
            proc = run_script(RELEASE_SCRIPT, "--targets", "linux", "--out-dir", str(out_dir))
            self.assertEqual(proc.returncode, 2)
            self.assertIn("非法目标", proc.stderr)
            self.assertEqual(list(out_dir.iterdir()) if out_dir.exists() else [], [])

    def test_build_release_rejects_unknown_option_without_artifacts(self) -> None:
        with tempfile.TemporaryDirectory(prefix="maesgate-release-opt-") as tmp:
            out_dir = pathlib.Path(tmp) / "out"
            proc = run_script(RELEASE_SCRIPT, "--not-a-real-option", "--out-dir", str(out_dir))
            self.assertEqual(proc.returncode, 2)
            self.assertIn("未知参数", proc.stderr)
            self.assertFalse(out_dir.exists())

    def test_checksum_verifier_rejects_tampered_release_manifest(self) -> None:
        with tempfile.TemporaryDirectory(prefix="maesgate-checksum-bad-release-") as tmp:
            out_dir = pathlib.Path(tmp)
            names = ("maesgate-server-1.0.0-linux-amd64.tar.gz",)
            (out_dir / names[0]).write_bytes(b"not-a-real-archive")
            (out_dir / "SHA256SUMS.txt").write_text(
                f"{'0' * 64}  {names[0]}\n", encoding="utf-8"
            )
            with self.assertRaises(AssertionError):
                verify_checksum_manifest(out_dir, names)

    def test_powershell_release_and_build_scripts_parity(self) -> None:
        ps_release = (REPO_ROOT / "scripts" / "build-release.ps1").read_text(encoding="utf-8")
        ps_build_all = (REPO_ROOT / "scripts" / "build-all.ps1").read_text(encoding="utf-8")
        for token in (
            "maesgate-server-",
            "maesgate-plugin-",
            "SHA256SUMS.txt",
            "cmd/maesgate",
            "cmd/maesgate-agent",
            "plugins/antigravity",
            "plugins/dsh-maesgate-bridge",
            "dsh-kit/skills/maesgate",
            "plugins/codex-maesgate-bridge",
            "executor-kit/skills/maesgate",
            "packages/maesgate-executor-sdk",
            "architect-kit/core",
            "'antigravity'",
            "'dsh'",
            "'codex'",
            "'claude-code'",
        ):
            self.assertIn(token, ps_release)
        for token in (
            "maesgate-linux-amd64",
            "maesgate-windows-amd64.exe",
            "maesgate-darwin-arm64",
            "maesgate-darwin-amd64",
            "SHA256SUMS.txt",
            "./cmd/maesgate",
        ):
            self.assertIn(token, ps_build_all)

    def test_release_scripts_do_not_reference_removed_installers(self) -> None:
        for name in ("build-release.sh", "build-release.ps1"):
            text = (REPO_ROOT / "scripts" / name).read_text(encoding="utf-8")
            self.assertNotIn("install-executors", text)
            self.assertNotIn("scripts/install.sh", text)
            self.assertNotIn("scripts/install.ps1", text)


class VersionBumpTests(unittest.TestCase):
    def make_isolated_repo(self, tmp: str, version_text: str) -> tuple[pathlib.Path, pathlib.Path]:
        root = pathlib.Path(tmp)
        scripts = root / "scripts"
        scripts.mkdir(parents=True)
        target = scripts / "bump-version.sh"
        target.write_bytes(BUMP_SCRIPT.read_bytes())
        target.chmod(0o755)
        version_file = root / "VERSION"
        version_file.write_text(version_text, encoding="utf-8")
        return target, version_file

    def test_bump_version_dry_run_patch_and_minor_do_not_touch_version_file(self) -> None:
        with tempfile.TemporaryDirectory(prefix="maesgate-bump-dry-") as tmp:
            script, version_file = self.make_isolated_repo(tmp, "2.0.1\n")
            patch = run_script(script, "--patch", "--dry-run", timeout=30)
            self.assertEqual(patch.returncode, 0)
            self.assertEqual(patch.stdout.strip(), "2.0.2")
            minor = run_script(script, "--minor", "--dry-run", timeout=30)
            self.assertEqual(minor.returncode, 0)
            self.assertEqual(minor.stdout.strip(), "2.1.0")
            self.assertEqual(version_file.read_text(encoding="utf-8"), "2.0.1\n")

    def test_bump_version_writes_next_patch_in_isolated_repo(self) -> None:
        with tempfile.TemporaryDirectory(prefix="maesgate-bump-write-") as tmp:
            script, version_file = self.make_isolated_repo(tmp, "1.2.3\n")
            proc = run_script(script, timeout=30)
            self.assertEqual(proc.returncode, 0)
            self.assertEqual(proc.stdout.strip(), "1.2.4")
            self.assertEqual(version_file.read_text(encoding="utf-8"), "1.2.4\n")

    def test_bump_version_rejects_invalid_version_and_unknown_option(self) -> None:
        with tempfile.TemporaryDirectory(prefix="maesgate-bump-bad-") as tmp:
            script, version_file = self.make_isolated_repo(tmp, "1.2\n")
            bad_version = run_script(script, timeout=30)
            self.assertEqual(bad_version.returncode, 1)
            self.assertIn("VERSION 内容非法", bad_version.stderr)
            self.assertEqual(version_file.read_text(encoding="utf-8"), "1.2\n")
        with tempfile.TemporaryDirectory(prefix="maesgate-bump-opt-") as tmp:
            script, _ = self.make_isolated_repo(tmp, "1.2.3\n")
            bad_option = run_script(script, "--not-a-real-option", timeout=30)
            self.assertEqual(bad_option.returncode, 2)
            self.assertIn("未知参数", bad_option.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
