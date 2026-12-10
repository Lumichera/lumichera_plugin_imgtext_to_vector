"""构建并静态检查 Lumichera external 最小候选登记包（纯标准库）。

严格边界：
1. 固定白名单打包：仅包含 manifest.json、icon.png、DEPLOYMENT.md、README.md，
   以及仅在许可依据确认后通过 --include-license 引入的 LICENSE；
2. 严禁包含 Python/Go 源码、测试、venv、wheel、模型权重、日志、缓存、panel-config.json、
   models.json、真实 Token 或 lumichera_service 地址；
3. 严格输出官方 V1 release-assets.json（schema_version=1 + 非空 artifacts[{file, os, arch}]），
   同时将候选标记、artifact_sha256、pending_release_gates 写入独立的 candidate-metadata.json（仅本地留档，不上传 Release）；
4. name 按 UTF-8 字节数 <= 32 校验，icon.png 校验 IHDR 尺寸 <= 1024x1024；
5. 仅使用 artifact_sha256 命名 ZIP 附件摘要，严禁与 dependency_lock_sha256 或 model_weight_sha256 混用。
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import struct
import sys
import zipfile
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
PKG_DIR = REPO_ROOT / "src"
DEFAULT_OUT_DIR = REPO_ROOT / "dist"

EXPECTED_ID = "lumichera_plugin_imgtext_to_vector"
EXPECTED_TYPE = "ImageTextToVector"
EXPECTED_KIND = "expand"
EXPECTED_MODE = "external"
EXPECTED_PROTOCOL = "1"
PNG_MAGIC = b"\x89PNG\r\n\x1a\n"

MAX_NAME_UTF8_BYTES = 32
MAX_ICON_DIMENSION = 1024
MAX_ICON_BYTES = 1024 * 1024  # 1 MiB

SEMVER_STRICT_RE = re.compile(
    r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?$"
)
HEX64_RE = re.compile(r"\b[0-9a-fA-F]{64}\b")

STATIC_DOC_WHITELIST = (
    "manifest.json",
    "DEPLOYMENT.md",
    "README.md",
)

BINARY_ARTIFACT_SUFFIXES = (".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico")
RELEASE_ASSETS_FILE = "release-assets.json"
CANDIDATE_METADATA_FILE = "candidate-metadata.json"

# 固定 zip 元数据，保证跨平台（Windows/Linux）字节可复现
ZIP_FIXED_DATE_TIME = (2026, 1, 1, 0, 0, 0)
ZIP_FILE_MODE = 0o600
ZIP_CREATE_SYSTEM_UNIX = 3

MAX_ZIP_FILES = 16
MAX_UNPACKED_BYTES = 5 * 1024 * 1024  # 5 MiB

FORBIDDEN_EXTENSIONS = (
    ".py",
    ".pyc",
    ".pyo",
    ".go",
    ".exe",
    ".dll",
    ".so",
    ".whl",
    ".safetensors",
    ".bin",
    ".pt",
    ".pth",
    ".ckpt",
    ".onnx",
    ".log",
)

FORBIDDEN_NAMES = (
    "panel-config.json",
    "models.json",
    "requirements.txt",
    "requirements.lock.txt",
    ".env",
    ".venv",
)


def _is_safe_rel_path(path_str: str) -> bool:
    if not path_str or path_str.startswith(("/", "\\")) or os.path.isabs(path_str):
        return False
    parts = re.split(r"[/\\]", path_str)
    if not parts or ":" in parts[0]:
        return False
    if any(p in ("", ".", "..") for p in parts):
        return False
    return True


def _normalize_text_bytes(data: bytes) -> bytes:
    """将 CRLF 归一为 LF，避免 Windows (core.autocrlf) 产出与 Linux 不同的制品摘要。"""
    return data.replace(b"\r\n", b"\n")


def _read_artifact_bytes(src: Path, *, is_binary: bool) -> bytes:
    data = src.read_bytes()
    return data if is_binary else _normalize_text_bytes(data)


def _write_deterministic_zip(zip_path: Path, entries: list[tuple[str, bytes]]) -> None:
    """写出跨平台字节一致的 ZIP：固定时间戳、POSIX 权限位与 create_system。"""
    with zipfile.ZipFile(zip_path, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        for rel, payload in entries:
            zi = zipfile.ZipInfo(filename=rel, date_time=ZIP_FIXED_DATE_TIME)
            zi.compress_type = zipfile.ZIP_DEFLATED
            zi.create_system = ZIP_CREATE_SYSTEM_UNIX
            zi.external_attr = ZIP_FILE_MODE << 16
            zf.writestr(zi, payload)


def _parse_png_dimensions(data: bytes) -> tuple[int, int]:
    """解析 PNG IHDR 宽高并校验 PNG 魔数与尺寸上限。"""
    if len(data) < 24 or not data.startswith(PNG_MAGIC):
        raise ValueError("not a valid PNG file (bad magic or truncated header)")
    if len(data) > MAX_ICON_BYTES:
        raise ValueError(f"PNG size {len(data)} exceeds {MAX_ICON_BYTES} bytes")
    chunk_len = struct.unpack(">I", data[8:12])[0]
    chunk_type = data[12:16]
    if chunk_type != b"IHDR" or chunk_len != 13:
        raise ValueError("PNG missing valid IHDR chunk")
    width, height = struct.unpack(">II", data[16:24])
    if width <= 0 or height <= 0:
        raise ValueError(f"PNG dimensions must be positive, got {width}x{height}")
    if width > MAX_ICON_DIMENSION or height > MAX_ICON_DIMENSION:
        raise ValueError(f"PNG dimensions {width}x{height} exceed {MAX_ICON_DIMENSION}x{MAX_ICON_DIMENSION}")
    return width, height


def _validate_manifest_dict(m: dict) -> list[str]:
    errs: list[str] = []
    if m.get("schema_version") != 1:
        errs.append(f"schema_version must be 1, got {m.get('schema_version')!r}")
    if m.get("kind") != EXPECTED_KIND:
        errs.append(f"kind must be {EXPECTED_KIND!r}, got {m.get('kind')!r}")
    if m.get("type") != EXPECTED_TYPE:
        errs.append(f"type must be {EXPECTED_TYPE!r}, got {m.get('type')!r}")
    if m.get("id") != EXPECTED_ID:
        errs.append(f"id must be {EXPECTED_ID!r}, got {m.get('id')!r}")
    if m.get("mode") != EXPECTED_MODE:
        errs.append(f"mode must be {EXPECTED_MODE!r}, got {m.get('mode')!r}")
    if m.get("protocol_version") != EXPECTED_PROTOCOL:
        errs.append(f"protocol_version must be {EXPECTED_PROTOCOL!r}, got {m.get('protocol_version')!r}")
    if "runtime" in m and m["runtime"] is not None:
        errs.append("external manifest must not include runtime")

    version = str(m.get("version") or "").strip()
    if not SEMVER_STRICT_RE.match(version) or version.startswith(("v", "V")) or "+" in version:
        errs.append(f"invalid semver version {version!r}")

    name = str(m.get("name") or "").strip()
    name_utf8_len = len(name.encode("utf-8"))
    if not (1 <= name_utf8_len <= MAX_NAME_UTF8_BYTES):
        errs.append(f"name must be 1..{MAX_NAME_UTF8_BYTES} UTF-8 bytes, got {name_utf8_len}")
    if not str(m.get("author") or "").strip():
        errs.append("author is required")
    if not str(m.get("description") or "").strip():
        errs.append("description is required")

    icon = str(m.get("icon") or "")
    if not _is_safe_rel_path(icon):
        errs.append(f"unsafe icon path {icon!r}")

    health = m.get("health")
    if isinstance(health, dict):
        if health.get("path") != "/model/status":
            errs.append(f"health.path must be /model/status, got {health.get('path')!r}")
    return errs


def _append_sensitive_url(secrets: list[str], seen: set[str], raw_url: object) -> None:
    if not isinstance(raw_url, str):
        return
    u = raw_url.strip()
    if not u or u.startswith("http://127.0.0.1:18080") or u in seen:
        return
    seen.add(u)
    secrets.append(u)


def _collect_snapshot_sensitive_urls(secrets: list[str], seen: set[str], snap: object) -> None:
    if not isinstance(snap, dict):
        return
    for key, val in snap.items():
        if isinstance(key, str) and key.lower() in ("lumichera_service_url", "nas_url"):
            _append_sensitive_url(secrets, seen, val)


def _load_local_sensitive_values(panel_config_path: Path | None = None) -> list[str]:
    """从本地未入库的 panel-config.json 读取真实 Token 及新旧格式 lumichera_service 地址用于泄漏扫描（绝不打印原值）。"""
    secrets: list[str] = []
    seen: set[str] = set()
    local_cfg = panel_config_path if panel_config_path is not None else (REPO_ROOT / "panel-config.json")
    if not local_cfg.is_file():
        return secrets
    try:
        data = json.loads(local_cfg.read_text(encoding="utf-8"))
    except Exception:
        return secrets
    if not isinstance(data, dict):
        return secrets
    for key, val in data.items():
        if isinstance(key, str) and key.lower() == "token":
            tok = str(val or "").strip()
            if len(tok) >= 16 and tok not in seen:
                seen.add(tok)
                secrets.append(tok)
    # 无论面板加载时会忽略哪一套顶层键（含大小写变体），泄漏扫描均同时检查新旧两套目标数组及其三类嵌套快照中的两种 URL 键。
    for key, raw_targets in data.items():
        if not isinstance(key, str) or key.lower() not in ("lumichera_service_targets", "nas_targets"):
            continue
        if not isinstance(raw_targets, list):
            continue
        for tgt in raw_targets:
            if not isinstance(tgt, dict):
                continue
            for tkey, tval in tgt.items():
                if not isinstance(tkey, str):
                    continue
                low_tkey = tkey.lower()
                if low_tkey == "url":
                    _append_sensitive_url(secrets, seen, tval)
                elif low_tkey in ("active_snapshot", "pending_snapshot"):
                    _collect_snapshot_sensitive_urls(secrets, seen, tval)
                elif low_tkey == "orphan_snapshots" and isinstance(tval, list):
                    for orphan in tval:
                        if isinstance(orphan, dict):
                            for okey, oval in orphan.items():
                                if isinstance(okey, str) and okey.lower() == "snapshot":
                                    _collect_snapshot_sensitive_urls(secrets, seen, oval)
    return secrets


def build_candidate(
    pkg_dir: Path,
    out_dir: Path,
    *,
    include_license: bool = False,
    expected_version: str = "",
) -> tuple[Path, Path, Path]:
    manifest_path = pkg_dir / "manifest.json"
    if not manifest_path.is_file():
        raise RuntimeError(f"missing manifest.json in {pkg_dir}")
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    errs = _validate_manifest_dict(manifest)
    if errs:
        raise RuntimeError("manifest validation failed: " + "; ".join(errs))

    version = str(manifest["version"]).strip()
    if expected_version and expected_version.strip() != version:
        raise RuntimeError(f"manifest version {version!r} != expected version {expected_version!r}")

    icon_name = str(manifest["icon"]).replace("\\", "/")
    if not _is_safe_rel_path(icon_name) or not icon_name.lower().endswith(".png"):
        raise RuntimeError(f"invalid icon path {icon_name!r}")
    real_pkg = Path(os.path.realpath(str(pkg_dir)))
    icon_path = pkg_dir / Path(icon_name)
    if not icon_path.is_file():
        raise RuntimeError(f"missing icon file {icon_name!r}")
    real_icon = Path(os.path.realpath(str(icon_path)))
    try:
        real_icon.relative_to(real_pkg)
    except ValueError as e:
        raise RuntimeError(f"icon path {icon_name!r} escapes package directory") from e
    _parse_png_dimensions(icon_path.read_bytes())

    whitelist = list(STATIC_DOC_WHITELIST)
    if icon_name not in whitelist:
        whitelist.append(icon_name)
    if include_license:
        lic = pkg_dir / "LICENSE"
        if not lic.is_file():
            raise RuntimeError("--include-license specified but LICENSE file not found in package dir")
        whitelist.append("LICENSE")

    missing = [rel for rel in whitelist if not (pkg_dir / Path(rel)).is_file()]
    if missing:
        raise RuntimeError(f"missing required whitelist files: {missing}")

    out_dir.mkdir(parents=True, exist_ok=True)
    zip_name = f"candidate-{EXPECTED_ID}-{version}-any-any.zip"
    zip_path = out_dir / zip_name

    # Deterministic zip creation (sorted entries, fixed timestamp, POSIX metadata, LF text)
    entries: list[tuple[str, bytes]] = []
    for rel in sorted(whitelist):
        src = pkg_dir / Path(rel)
        is_binary = Path(rel).suffix.lower() in BINARY_ARTIFACT_SUFFIXES
        entries.append((rel, _read_artifact_bytes(src, is_binary=is_binary)))
    _write_deterministic_zip(zip_path, entries)

    zip_bytes = zip_path.read_bytes()
    artifact_sha256 = hashlib.sha256(zip_bytes).hexdigest()

    # 严格符合官方 release-assets.json V1 结构（不混入非规范候选扩展字段，避免 strict 解码失败）
    v1_assets_doc = {
        "schema_version": 1,
        "artifacts": [
            {
                "file": zip_name,
                "os": "any",
                "arch": "any",
            }
        ],
    }
    assets_path = out_dir / RELEASE_ASSETS_FILE
    assets_path.write_text(
        json.dumps(v1_assets_doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8", newline="\n"
    )

    # 候选阶段补充元数据写入独立文件
    meta_doc = {
        "candidate": True,
        "prerelease": "-" in version,
        "plugin_id": EXPECTED_ID,
        "type": EXPECTED_TYPE,
        "mode": EXPECTED_MODE,
        "protocol_version": EXPECTED_PROTOCOL,
        "version": version,
        "release_assets_file": assets_path.name,
        "artifact": {
            "file": zip_name,
            "os": "any",
            "arch": "any",
            "artifact_sha256": artifact_sha256,
            "size": len(zip_bytes),
        },
        "pending_release_gates": [
            "target_lumichera_and_registry_same_id_switch_approval",
            "git_repository_and_matching_release_tag",
            "confirmed_unused_semver_release_version",
            "confirmed_license_and_authorization_source",
            "offline_real_model_weight_and_sha256_acceptance",
            "target_lumichera_host_install_register_migration_rollback_acceptance",
        ],
    }
    meta_path = out_dir / CANDIDATE_METADATA_FILE
    meta_path.write_text(
        json.dumps(meta_doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8", newline="\n"
    )

    return zip_path, assets_path, meta_path


def inspect_candidate(
    zip_path: Path,
    assets_path: Path | None = None,
    meta_path: Path | None = None,
    *,
    panel_config_path: Path | None = None,
) -> dict:
    if not zip_path.is_file():
        raise RuntimeError(f"ZIP not found: {zip_path}")

    zip_bytes = zip_path.read_bytes()
    actual_sha = hashlib.sha256(zip_bytes).hexdigest()
    local_secrets = _load_local_sensitive_values(panel_config_path)

    findings: list[str] = []
    unpacked_total = 0
    icon_dims: tuple[int, int] | None = None
    manifest: dict = {}

    with zipfile.ZipFile(zip_path, "r") as zf:
        infos = zf.infolist()
        if len(infos) == 0 or len(infos) > MAX_ZIP_FILES:
            findings.append(f"file count {len(infos)} outside 1..{MAX_ZIP_FILES}")

        names = [i.filename for i in infos]
        if "manifest.json" not in names:
            findings.append("manifest.json missing at ZIP root")
            allowed = set(STATIC_DOC_WHITELIST) | {"LICENSE"}
            icon_name = ""
        else:
            manifest = json.loads(zf.read("manifest.json").decode("utf-8"))
            findings.extend(_validate_manifest_dict(manifest))
            icon_name = str(manifest.get("icon") or "").replace("\\", "/")
            allowed = set(STATIC_DOC_WHITELIST) | {"LICENSE"}
            if _is_safe_rel_path(icon_name) and icon_name.lower().endswith(".png"):
                allowed.add(icon_name)
            if icon_name not in names:
                findings.append(f"manifest icon {icon_name!r} missing from ZIP")

        for info in infos:
            name = info.filename
            if not _is_safe_rel_path(name):
                findings.append(f"unsafe ZIP entry path: {name!r}")
                continue
            low = name.lower()
            if low.endswith(FORBIDDEN_EXTENSIONS) or any(f in low for f in FORBIDDEN_NAMES):
                findings.append(f"forbidden file in registration ZIP: {name!r}")
            if name not in allowed:
                findings.append(f"non-whitelisted file in registration ZIP: {name!r}")

            data = zf.read(name)
            unpacked_total += len(data)
            if icon_name and name == icon_name:
                try:
                    icon_dims = _parse_png_dimensions(data)
                except ValueError as e:
                    findings.append(f"invalid icon {icon_name!r}: {e}")
            else:
                if (
                    Path(name).suffix.lower() not in BINARY_ARTIFACT_SUFFIXES
                    and b"\r\n" in data
                ):
                    findings.append(f"CRLF line endings in text entry {name!r}; build must use LF for reproducible artifacts")
                text = data.decode("utf-8", errors="replace")
                for secret in local_secrets:
                    if secret in text:
                        findings.append(f"sensitive value from local panel-config.json leaked in {name!r}")
                if HEX64_RE.search(text):
                    findings.append(f"potential 64-hex token/hash literal detected in {name!r}")

        if unpacked_total > MAX_UNPACKED_BYTES:
            findings.append(f"unpacked size {unpacked_total} exceeds {MAX_UNPACKED_BYTES}")

    if assets_path is not None:
        if not assets_path.is_file():
            findings.append(f"release-assets.json missing: {assets_path}")
        else:
            if assets_path.name != RELEASE_ASSETS_FILE:
                findings.append(
                    f"release assets file must be named {RELEASE_ASSETS_FILE!r}, got {assets_path.name!r}"
                )
            raw_assets = assets_path.read_bytes()
            if b"\r\n" in raw_assets:
                findings.append(f"{RELEASE_ASSETS_FILE} must use LF line endings")
            doc = json.loads(raw_assets.decode("utf-8"))
            if doc.get("schema_version") != 1:
                findings.append(f"release-assets schema_version must be 1, got {doc.get('schema_version')!r}")
            artifacts = doc.get("artifacts")
            if not isinstance(artifacts, list) or len(artifacts) == 0:
                findings.append("release-assets.json artifacts must be a non-empty array")
            else:
                a = artifacts[0]
                if not isinstance(a, dict):
                    findings.append("release-assets artifact entry must be an object")
                else:
                    if a.get("file") != zip_path.name:
                        findings.append(f"artifact file {a.get('file')!r} != actual file {zip_path.name!r}")
                    if a.get("os") != "any" or a.get("arch") != "any":
                        findings.append(f"expected os=any, arch=any; got os={a.get('os')!r}, arch={a.get('arch')!r}")

    if meta_path is not None:
        if not meta_path.is_file():
            findings.append(f"candidate metadata missing: {meta_path}")
        else:
            meta = json.loads(meta_path.read_text(encoding="utf-8"))
            if meta.get("candidate") is not True:
                findings.append("candidate-metadata.json must mark candidate=true")
            if meta.get("version") != manifest.get("version"):
                findings.append("candidate-metadata version mismatches manifest.version")
            art = meta.get("artifact") or {}
            if art.get("file") != zip_path.name:
                findings.append("candidate-metadata artifact.file mismatches actual ZIP filename")
            if art.get("artifact_sha256") != actual_sha:
                findings.append("candidate-metadata artifact_sha256 mismatches actual ZIP digest")
            if art.get("size") != len(zip_bytes):
                findings.append("candidate-metadata artifact.size mismatches actual ZIP size")

    if findings:
        raise RuntimeError("candidate inspection FAILED:\n- " + "\n- ".join(findings))

    return {
        "status": "ok",
        "candidate": True,
        "zip": str(zip_path),
        "version": manifest["version"],
        "files": sorted(names),
        "file_count": len(names),
        "icon_dimensions": f"{icon_dims[0]}x{icon_dims[1]}" if icon_dims else "",
        "zip_size": len(zip_bytes),
        "unpacked_size": unpacked_total,
        "artifact_sha256": actual_sha,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Build and inspect minimal external candidate ZIP artifact")
    parser.add_argument("--pkg-dir", default=str(PKG_DIR), help="Package directory containing manifest.json")
    parser.add_argument("--out-dir", default=str(DEFAULT_OUT_DIR), help="Output directory for candidate artifacts")
    parser.add_argument("--expected-version", default="", help="Optional expected SemVer to verify against manifest.json")
    parser.add_argument("--include-license", action="store_true", help="Include confirmed LICENSE file")
    parser.add_argument("--inspect-only", default="", help="Only inspect an existing candidate ZIP path")
    parser.add_argument("--assets-json", default="", help="Path to release-assets.json when using --inspect-only")
    parser.add_argument("--meta-json", default="", help="Path to candidate-metadata.json when using --inspect-only")
    args = parser.parse_args(argv)

    try:
        if args.inspect_only:
            zip_p = Path(args.inspect_only)
            assets_p = Path(args.assets_json) if args.assets_json else zip_p.parent / RELEASE_ASSETS_FILE
            if not args.assets_json and not assets_p.is_file():
                assets_p = None
            meta_p = Path(args.meta_json) if args.meta_json else None
            report = inspect_candidate(zip_p, assets_p, meta_p)
        else:
            zip_path, assets_path, meta_path = build_candidate(
                Path(args.pkg_dir),
                Path(args.out_dir),
                include_license=args.include_license,
                expected_version=args.expected_version,
            )
            report = inspect_candidate(zip_path, assets_path, meta_path)
            report["release_assets"] = str(assets_path)
            report["candidate_metadata"] = str(meta_path)
    except Exception as e:
        print(f"ERROR: {e}", file=sys.stderr, flush=True)
        return 1

    print(json.dumps(report, indent=2, ensure_ascii=False), flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
