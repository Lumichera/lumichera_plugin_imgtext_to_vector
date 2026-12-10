"""校验 src/ 外部扩展包满足 external Manifest 契约（schema_version 1）及最小白名单 ZIP 契约。"""

import hashlib
import io
import json
import os
import re
import struct
import sys
import tempfile
import unittest
import zipfile
from pathlib import Path

PKG_DIR = Path(__file__).resolve().parent
REPO_ROOT = PKG_DIR.parent
SCRIPTS_DIR = REPO_ROOT / "scripts"
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import build_candidate  # noqa: E402

MANIFEST_ID_RE = re.compile(r"^[A-Za-z0-9_.-]+$")
SEMVER_STRICT_RE = re.compile(
    r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?$"
)
EXPECTED_ID = "lumichera_plugin_imgtext_to_vector"
EXPECTED_TYPE = "ImageTextToVector"
PNG_MAGIC = b"\x89PNG\r\n\x1a\n"
MAX_NAME_UTF8_BYTES = 32
MAX_ICON_DIMENSION = 1024

REQUIRED_PIP_PACKAGES = (
    "torch",
    "transformers",
    "fastapi",
    "uvicorn",
    "pydantic",
    "Pillow",
    "pillow-avif-plugin",
)

REQUIRED_LOCK_PREFIXES = (
    "transformers==",
    "fastapi==",
    "uvicorn==",
    "pydantic==",
    "pillow==",
    "pillow-avif-plugin==",
)

EXTERNAL_ZIP_WHITELIST = (
    "manifest.json",
    "icon.png",
    "DEPLOYMENT.md",
    "README.md",
)

FORBIDDEN_ZIP_SUFFIXES = (".py", ".pyc", ".go", ".whl", ".safetensors", ".bin", ".log")


def _is_safe_rel_path(path_str: str) -> bool:
    if not path_str or path_str.startswith(("/", "\\")) or os.path.isabs(path_str):
        return False
    if ":" in path_str.split("/")[0].split("\\")[0]:
        return False
    parts = re.split(r"[/\\]", path_str)
    if any(part in ("", ".", "..") for part in parts):
        return False
    norm = os.path.normpath(path_str)
    if norm in (".", "..") or norm.startswith(".." + os.sep):
        return False
    return True


def _validate_png_bytes(tc: unittest.TestCase, icon_bytes: bytes) -> tuple[int, int]:
    tc.assertTrue(icon_bytes.startswith(PNG_MAGIC), "icon.png is not a valid PNG file")
    tc.assertGreaterEqual(len(icon_bytes), 24, "icon.png header truncated")
    chunk_len = struct.unpack(">I", icon_bytes[8:12])[0]
    chunk_type = icon_bytes[12:16]
    tc.assertEqual(chunk_type, b"IHDR", "icon.png missing IHDR")
    tc.assertEqual(chunk_len, 13, "icon.png invalid IHDR length")
    width, height = struct.unpack(">II", icon_bytes[16:24])
    tc.assertTrue(1 <= width <= MAX_ICON_DIMENSION, f"icon width {width} out of 1..{MAX_ICON_DIMENSION}")
    tc.assertTrue(1 <= height <= MAX_ICON_DIMENSION, f"icon height {height} out of 1..{MAX_ICON_DIMENSION}")
    return width, height


def _validate_external_manifest_dir(tc: unittest.TestCase, pkg_dir: Path) -> dict:
    manifest_path = pkg_dir / "manifest.json"
    tc.assertTrue(manifest_path.is_file(), f"missing manifest.json in {pkg_dir}")
    m = json.loads(manifest_path.read_text(encoding="utf-8"))

    tc.assertEqual(m.get("schema_version"), 1)
    app_id = m.get("id", "")
    tc.assertEqual(app_id, EXPECTED_ID)
    tc.assertTrue(
        1 <= len(app_id) <= 128
        and MANIFEST_ID_RE.match(app_id)
        and app_id not in (".", "..")
        and ".." not in app_id,
        f"invalid id={app_id!r}",
    )
    tc.assertEqual(m.get("kind"), "expand")
    tc.assertEqual(m.get("type"), EXPECTED_TYPE)

    name = (m.get("name") or "").strip()
    name_bytes = len(name.encode("utf-8"))
    tc.assertTrue(1 <= name_bytes <= MAX_NAME_UTF8_BYTES, f"name UTF-8 bytes={name_bytes} out of 1..{MAX_NAME_UTF8_BYTES}")

    version = (m.get("version") or "").strip()
    tc.assertTrue(
        bool(SEMVER_STRICT_RE.match(version)) and not version.startswith(("v", "V")) and "+" not in version,
        f"invalid semver version={version!r}",
    )
    tc.assertTrue(bool((m.get("author") or "").strip()), "author is required")
    tc.assertTrue(bool((m.get("description") or "").strip()), "description is required")
    tc.assertEqual(m.get("protocol_version"), "1")
    tc.assertEqual(m.get("mode"), "external")
    tc.assertNotIn("runtime", m, "external manifest must not declare runtime")

    icon_rel = m.get("icon", "")
    tc.assertTrue(_is_safe_rel_path(icon_rel), f"unsafe icon path={icon_rel!r}")
    icon_bytes = (pkg_dir / icon_rel).read_bytes()
    _validate_png_bytes(tc, icon_bytes)

    health = m.get("health") or {}
    tc.assertEqual(health.get("path"), "/model/status")
    tc.assertTrue(1 <= health.get("interval_sec", 0) <= 3600)
    tc.assertTrue(1 <= health.get("timeout_sec", 0) <= 300)
    tc.assertTrue(1 <= health.get("ready_timeout_sec", 0) <= 3600)
    return m


class TestExternalExpandManifest(unittest.TestCase):
    def test_external_manifest_contract_and_service_files(self):
        _validate_external_manifest_dir(self, PKG_DIR)
        self.assertTrue((PKG_DIR / "bootstrap.py").is_file())
        self.assertTrue((PKG_DIR / "ai.py").is_file())
        self.assertTrue((PKG_DIR / "model_registry.py").is_file())
        self.assertTrue((PKG_DIR / "setup_env.py").is_file())

        req_text = (PKG_DIR / "requirements.txt").read_text(encoding="utf-8")
        for pkg in REQUIRED_PIP_PACKAGES:
            self.assertIn(pkg, req_text, f"requirements.txt missing {pkg!r}")

        lock_text = (PKG_DIR / "requirements.lock.txt").read_text(encoding="utf-8").lower()
        for prefix in REQUIRED_LOCK_PREFIXES:
            self.assertIn(prefix, lock_text, f"requirements.lock.txt missing {prefix!r}")

    def test_minimal_external_registration_zip_whitelist_and_v1_release_assets(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            out_dir = Path(tmpdir)
            zip_path, assets_path, meta_path = build_candidate.build_candidate(PKG_DIR, out_dir)
            report = build_candidate.inspect_candidate(zip_path, assets_path, meta_path)
            self.assertEqual(report["status"], "ok")

            # Verify strict official V1 release-assets.json structure
            self.assertEqual(assets_path.name, "release-assets.json")
            self.assertNotIn(b"\r\n", assets_path.read_bytes())
            v1_doc = json.loads(assets_path.read_text(encoding="utf-8"))
            self.assertEqual(v1_doc["schema_version"], 1)
            self.assertIn("artifacts", v1_doc)
            self.assertNotIn("assets", v1_doc)
            self.assertEqual(len(v1_doc["artifacts"]), 1)
            self.assertEqual(v1_doc["artifacts"][0]["file"], zip_path.name)
            self.assertEqual(v1_doc["artifacts"][0]["os"], "any")
            self.assertEqual(v1_doc["artifacts"][0]["arch"], "any")

            # Extract & validate ZIP round-trip
            extract_dir = out_dir / "extracted"
            with zipfile.ZipFile(zip_path, "r") as zf:
                names = zf.namelist()
                self.assertIn("manifest.json", names)
                for name in names:
                    self.assertTrue(_is_safe_rel_path(name), f"unsafe zip entry {name!r}")
                    self.assertFalse(name.lower().endswith(FORBIDDEN_ZIP_SUFFIXES), f"forbidden file in zip: {name}")
                    self.assertNotIn("panel-config.json", name.lower())
                    dst = extract_dir / name
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    dst.write_bytes(zf.read(name))
            _validate_external_manifest_dir(self, extract_dir)

    def test_builder_is_byte_reproducible_with_crlf_sources(self):
        """CRLF 源文件与 LF 源文件必须产出完全相同的 ZIP 摘要（Windows 可复现性）。"""
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            pkg = tmp / "pkg"
            pkg.mkdir()
            for rel in EXTERNAL_ZIP_WHITELIST + ("LICENSE",):
                data = (PKG_DIR / rel).read_bytes()
                if rel.endswith((".md", ".json")) or rel == "LICENSE":
                    data = data.replace(b"\r\n", b"\n").replace(b"\n", b"\r\n")
                (pkg / rel).write_bytes(data)

            lf_dir, crlf_dir = tmp / "lf", tmp / "crlf"
            lf_zip, _, _ = build_candidate.build_candidate(PKG_DIR, lf_dir)
            crlf_zip, crlf_assets, _ = build_candidate.build_candidate(pkg, crlf_dir)
            self.assertEqual(hashlib.sha256(lf_zip.read_bytes()).hexdigest(), hashlib.sha256(crlf_zip.read_bytes()).hexdigest())
            self.assertNotIn(b"\r\n", crlf_assets.read_bytes())

            with zipfile.ZipFile(crlf_zip) as zf:
                for info in zf.infolist():
                    self.assertEqual(info.create_system, 3, f"{info.filename}: expected POSIX create_system")
                    self.assertEqual(info.external_attr >> 16, 0o600, f"{info.filename}: unexpected mode")
                    self.assertEqual(info.date_time, (2026, 1, 1, 0, 0, 0), f"{info.filename}: timestamp not fixed")

    def test_builder_rejects_utf8_name_over_32_bytes_and_oversized_png(self):
        base_manifest = json.loads((PKG_DIR / "manifest.json").read_text(encoding="utf-8"))

        # 11 Chinese chars = 33 UTF-8 bytes (> 32)
        bad_name = dict(base_manifest, name="一二三四五六七八九十甲")
        self.assertGreater(len(bad_name["name"].encode("utf-8")), 32)
        errs = build_candidate._validate_manifest_dict(bad_name)
        self.assertTrue(any("UTF-8 bytes" in e for e in errs), f"expected UTF-8 byte error, got {errs}")

        # 10 Chinese chars + 2 ASCII = 32 UTF-8 bytes (allowed)
        ok_name = dict(base_manifest, name="一二三四五六七八九十ab")
        self.assertEqual(len(ok_name["name"].encode("utf-8")), 32)
        self.assertEqual(build_candidate._validate_manifest_dict(ok_name), [])

        # PNG IHDR 1025x256 rejected; 1024x1024 accepted
        fake_big_png = PNG_MAGIC + struct.pack(">I", 13) + b"IHDR" + struct.pack(">II", 1025, 256) + b"\x08\x02\x00\x00\x00"
        with self.assertRaises(ValueError):
            build_candidate._parse_png_dimensions(fake_big_png)

        fake_max_png = PNG_MAGIC + struct.pack(">I", 13) + b"IHDR" + struct.pack(">II", 1024, 1024) + b"\x08\x02\x00\x00\x00"
        self.assertEqual(build_candidate._parse_png_dimensions(fake_max_png), (1024, 1024))

    def test_custom_safe_manifest_icon_path_passes_build_and_inspect(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            root = Path(tmpdir)
            pkg = root / "pkg"
            (pkg / "assets").mkdir(parents=True)
            base_manifest = json.loads((PKG_DIR / "manifest.json").read_text(encoding="utf-8"))
            base_manifest["icon"] = "assets/brand-icon.png"
            (pkg / "manifest.json").write_text(json.dumps(base_manifest, indent=2, ensure_ascii=False), encoding="utf-8")
            (pkg / "assets" / "brand-icon.png").write_bytes((PKG_DIR / "icon.png").read_bytes())
            (pkg / "README.md").write_text("# Custom Icon Test\n", encoding="utf-8")
            (pkg / "DEPLOYMENT.md").write_text("# Deployment Test\n", encoding="utf-8")

            out_dir = root / "dist"
            zip_path, assets_path, meta_path = build_candidate.build_candidate(pkg, out_dir)
            report = build_candidate.inspect_candidate(zip_path, assets_path, meta_path)
            self.assertEqual(report["status"], "ok")
            self.assertIn("assets/brand-icon.png", report["files"])
            self.assertNotIn("icon.png", report["files"])
            self.assertEqual(report["icon_dimensions"], "256x256")

            # Tampering ZIP with non-whitelisted file must still fail inspection
            with zipfile.ZipFile(zip_path, "a") as zf:
                zf.writestr("extra.txt", "unexpected")
            with self.assertRaises(RuntimeError):
                build_candidate.inspect_candidate(zip_path)

    def test_leak_scanner_detects_token_and_urls_across_new_and_legacy_configs_and_snapshots(self):
        # 构造隔离的脱敏临时配置，同时包含新旧顶层键及三类快照中的两种 URL 键与 Token
        secret_token = "tok_secret_isolation_test_1234567890"
        cases = [
            ("token", secret_token),
            ("new_top_url", "http://10.99.1.10:8962"),
            ("new_active_url", "http://10.99.1.11:8962"),
            ("new_pending_legacy_url", "http://10.99.1.12:8962"),
            ("new_orphan_url", "http://10.99.1.13:8962"),
            ("legacy_top_url", "http://10.99.2.10:8962"),
            ("legacy_active_url", "http://10.99.2.11:8962"),
            ("legacy_pending_new_url", "http://10.99.2.12:8962"),
            ("legacy_orphan_url", "http://10.99.2.13:8962"),
            ("upper_legacy_top_url", "http://10.99.3.10:8962"),
            ("upper_legacy_snap_url", "http://10.99.3.11:8962"),
        ]
        cfg_doc = {
            "token": secret_token,
            "lumichera_service_targets": [
                {
                    "url": "http://10.99.1.10:8962",
                    "active_snapshot": {"lumichera_service_url": "http://10.99.1.11:8962"},
                    "pending_snapshot": {"nas_url": "http://10.99.1.12:8962"},
                    "orphan_snapshots": [
                        {"snapshot": {"lumichera_service_url": "http://10.99.1.13:8962"}}
                    ],
                }
            ],
            "nas_targets": [
                {
                    "url": "http://10.99.2.10:8962",
                    "active_snapshot": {"nas_url": "http://10.99.2.11:8962"},
                    "pending_snapshot": {"lumichera_service_url": "http://10.99.2.12:8962"},
                    "orphan_snapshots": [
                        {"snapshot": {"nas_url": "http://10.99.2.13:8962"}}
                    ],
                }
            ],
            "NAS_TARGETS": [
                {
                    "URL": "http://10.99.3.10:8962",
                    "active_snapshot": {"NAS_URL": "http://10.99.3.11:8962"},
                }
            ],
        }
        with tempfile.TemporaryDirectory() as tmpdir:
            root = Path(tmpdir)
            cfg_path = root / "isolated-panel-config.json"
            cfg_path.write_text(json.dumps(cfg_doc), encoding="utf-8")

            for label, secret_val in cases:
                pkg = root / f"pkg-{label}"
                pkg.mkdir()
                for fname in ("manifest.json", "icon.png", "DEPLOYMENT.md"):
                    (pkg / fname).write_bytes((PKG_DIR / fname).read_bytes())
                (pkg / "README.md").write_text(f"# Leak test\nref: {secret_val}\n", encoding="utf-8")

                out_dir = root / f"out-{label}"
                zip_path, assets_path, meta_path = build_candidate.build_candidate(pkg, out_dir)
                with self.assertRaises(RuntimeError) as ctx:
                    build_candidate.inspect_candidate(
                        zip_path, assets_path, meta_path, panel_config_path=cfg_path
                    )
                err_text = str(ctx.exception)
                self.assertIn("sensitive value from local panel-config.json leaked", err_text)
                self.assertNotIn(secret_val, err_text, f"diagnostic must not print raw secret for {label}")


if __name__ == "__main__":
    unittest.main()
