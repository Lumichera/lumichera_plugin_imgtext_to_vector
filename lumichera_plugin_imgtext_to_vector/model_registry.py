"""受控本地模型别名映射、目录边界校验与实际权重 SHA-256 绑定模块（纯标准库）。

职责：
1. 将外部请求的逻辑模型别名解析为部署侧预配置的受控本地目录与唯一权重文件；
2. 拒绝路径穿越、绝对路径、符号链接逃逸、双权重文件、格式冲突及分片索引；
3. 将 model_weight_sha256 严格绑定到实际传入模型加载器的权重文件，并在加载前后复核以控制 TOCTOU；
4. 所有对外错误均使用稳定错误码与脱敏摘要，不泄露宿主机绝对路径。
"""

from __future__ import annotations

import hashlib
import json
import os
import re
from dataclasses import dataclass
from pathlib import Path

MODELS_CONFIG_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_MODELS_CONFIG"
MODELS_ROOT_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_MODELS_ROOT"

_SHA256_HEX_RE = re.compile(r"^[0-9a-fA-F]{64}$")
_SHARD_FILE_RE = re.compile(r"-\d{5}-of-\d{5}\.(?:safetensors|bin|pt|pth|ckpt)$", re.IGNORECASE)
_WEIGHT_EXTENSIONS = (".safetensors", ".bin", ".pt", ".pth", ".ckpt", ".onnx", ".msgpack", ".h5")
_HASH_CHUNK_BYTES = 1024 * 1024

# 稳定错误码集合（与 external 契约保持一致）
ERR_MODEL_NOT_CONFIGURED = "model_not_configured"
ERR_MODEL_DIR_INVALID = "model_dir_invalid"
ERR_MODEL_WEIGHT_MISSING = "model_weight_missing"
ERR_MODEL_SHA256_INVALID = "model_sha256_invalid"
ERR_MODEL_SHA256_MISMATCH = "model_sha256_mismatch"
ERR_MODEL_SHA256_UNVERIFIABLE = "model_sha256_unverifiable"
ERR_MODEL_LOAD_FAILED = "model_load_failed"
ERR_MODEL_DEVICE_UNAVAILABLE = "model_device_unavailable"

# 对外脱敏错误摘要映射（不包含本地路径或敏感信息）
SANITIZED_ERROR_MESSAGES = {
    ERR_MODEL_NOT_CONFIGURED: "requested model alias is not configured in deployment model registry",
    ERR_MODEL_DIR_INVALID: "configured model directory or weight layout is invalid",
    ERR_MODEL_WEIGHT_MISSING: "configured model weight file is missing",
    ERR_MODEL_SHA256_INVALID: "provided model sha256 must be empty or a 64-character hex string",
    ERR_MODEL_SHA256_MISMATCH: "model weight sha256 verification failed",
    ERR_MODEL_SHA256_UNVERIFIABLE: "model sha256 cannot be verified against a unique local weight file",
    ERR_MODEL_LOAD_FAILED: "failed to load model from controlled local directory",
    ERR_MODEL_DEVICE_UNAVAILABLE: "requested compute device is unavailable",
}


class ModelBindingError(RuntimeError):
    """带稳定错误码、HTTP 状态码与脱敏对外摘要的模型绑定异常。"""

    def __init__(self, code: str, public_message: str | None = None, http_status: int | None = None):
        self.code = code
        self.public_message = public_message or SANITIZED_ERROR_MESSAGES.get(code, "model binding error")
        if http_status is None:
            if code in (ERR_MODEL_NOT_CONFIGURED, ERR_MODEL_SHA256_INVALID):
                http_status = 400
            elif code in (
                ERR_MODEL_DIR_INVALID,
                ERR_MODEL_WEIGHT_MISSING,
                ERR_MODEL_SHA256_MISMATCH,
                ERR_MODEL_SHA256_UNVERIFIABLE,
            ):
                http_status = 422
            elif code == ERR_MODEL_DEVICE_UNAVAILABLE:
                http_status = 503
            else:
                http_status = 500
        self.http_status = http_status
        super().__init__(self.public_message)


@dataclass(frozen=True)
class ModelEntry:
    name: str
    local_dir: str
    weight_file: str
    model_weight_sha256: str = ""
    model_version: str = ""


@dataclass(frozen=True)
class VerifiedWeightBinding:
    name: str
    resolved_dir: Path
    resolved_weight: Path
    use_safetensors: bool | None
    actual_sha256: str
    expected_sha256: str
    sha256_verified: bool
    model_version: str
    stat_signature: tuple[int, int, int, int]


def validate_sha256_hex(value: str | None) -> str:
    """校验可选的 SHA-256 字符串；空值返回 ''，非空必须为 64 位十六进制。"""
    if value is None:
        return ""
    if not isinstance(value, str):
        raise ModelBindingError(ERR_MODEL_SHA256_INVALID)
    cleaned = value.strip().lower()
    if not cleaned:
        return ""
    if not _SHA256_HEX_RE.match(cleaned):
        raise ModelBindingError(ERR_MODEL_SHA256_INVALID)
    return cleaned


def is_safe_relative_subpath(rel: str) -> bool:
    """拒绝空路径、绝对路径、盘符前缀、路径穿越 '..' 与空段。"""
    if not isinstance(rel, str):
        return False
    if not rel or rel.strip() != rel:
        return False
    if rel.startswith(("/", "\\")) or os.path.isabs(rel):
        return False
    parts = re.split(r"[/\\]", rel)
    if not parts:
        return False
    if ":" in parts[0]:
        return False
    for part in parts:
        if part in ("", ".", ".."):
            return False
    return True


def _is_within(child: Path, parent: Path) -> bool:
    try:
        child.relative_to(parent)
        return True
    except ValueError:
        return False


def _compute_file_sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        while True:
            chunk = f.read(_HASH_CHUNK_BYTES)
            if not chunk:
                break
            h.update(chunk)
    return h.hexdigest().lower()


def _stat_signature(path: Path) -> tuple[int, int, int, int]:
    st = path.stat()
    return (int(st.st_dev), int(st.st_ino), int(st.st_size), int(st.st_mtime_ns))


def _is_weight_filename(name: str) -> bool:
    low = name.lower()
    if low.endswith(".index.json"):
        return True
    return any(low.endswith(ext) for ext in _WEIGHT_EXTENSIONS)


def _use_safetensors_for_weight(weight_path: Path) -> bool | None:
    low = weight_path.name.lower()
    if low.endswith(".safetensors"):
        return True
    if low.endswith(".bin"):
        return False
    return None


class ModelRegistry:
    """部署侧受控模型别名注册表。"""

    def __init__(self, models_root: Path, entries: dict[str, ModelEntry]):
        self.models_root = models_root
        self._entries = dict(entries)

    @property
    def aliases(self) -> tuple[str, ...]:
        return tuple(self._entries.keys())

    def get(self, alias: str) -> ModelEntry | None:
        return self._entries.get(alias)

    @classmethod
    def empty(cls) -> "ModelRegistry":
        return cls(Path("."), {})

    @classmethod
    def from_file(cls, config_path: Path, models_root_override: Path | None = None) -> "ModelRegistry":
        cfg_file = config_path.expanduser().resolve()
        if not cfg_file.is_file():
            raise ModelBindingError(ERR_MODEL_DIR_INVALID, "model registry config file not found")
        try:
            raw = json.loads(cfg_file.read_text(encoding="utf-8"))
        except Exception as e:
            raise ModelBindingError(ERR_MODEL_DIR_INVALID, "invalid model registry JSON") from e

        root_value = ""
        if isinstance(raw, dict):
            root_value = str(raw.get("models_root") or "").strip()
            items = raw.get("models")
            if not isinstance(items, list):
                raise ModelBindingError(ERR_MODEL_DIR_INVALID, "model registry missing models list")
        elif isinstance(raw, list):
            items = raw
        else:
            raise ModelBindingError(ERR_MODEL_DIR_INVALID, "model registry JSON must be object or array")

        if models_root_override is not None:
            root_path = models_root_override.expanduser()
        elif root_value:
            candidate = Path(root_value).expanduser()
            root_path = candidate if candidate.is_absolute() else (cfg_file.parent / candidate)
        else:
            root_path = cfg_file.parent

        entries: dict[str, ModelEntry] = {}
        for item in items:
            if not isinstance(item, dict):
                raise ModelBindingError(ERR_MODEL_DIR_INVALID, "model registry entry must be an object")
            name = str(item.get("name") or "").strip()
            local_dir = str(item.get("local_dir") or "").strip()
            weight_file = str(item.get("weight_file") or "").strip()
            declared_sha = validate_sha256_hex(item.get("model_weight_sha256", ""))
            model_version = str(item.get("model_version") or "").strip()
            if not name:
                raise ModelBindingError(ERR_MODEL_DIR_INVALID, "model registry entry missing name")
            if name in entries:
                raise ModelBindingError(ERR_MODEL_DIR_INVALID, "duplicate model alias in registry")
            entries[name] = ModelEntry(
                name=name,
                local_dir=local_dir,
                weight_file=weight_file,
                model_weight_sha256=declared_sha,
                model_version=model_version,
            )

        return cls(root_path, entries)

    def _resolve_root(self) -> Path:
        try:
            real_root = Path(os.path.realpath(str(self.models_root)))
        except OSError as e:
            raise ModelBindingError(ERR_MODEL_DIR_INVALID) from e
        if not real_root.is_dir():
            raise ModelBindingError(ERR_MODEL_DIR_INVALID)
        return real_root

    def _resolve_and_check_layout(
        self,
        entry: ModelEntry,
        *,
        require_sha256_binding: bool,
    ) -> tuple[Path, Path]:
        real_root = self._resolve_root()

        if not is_safe_relative_subpath(entry.local_dir):
            raise ModelBindingError(ERR_MODEL_DIR_INVALID)

        candidate_dir = real_root / Path(entry.local_dir)
        # 拒绝目录本身或其父路径通过符号链接逃逸受控根目录
        if candidate_dir.is_symlink():
            raise ModelBindingError(ERR_MODEL_DIR_INVALID)
        real_dir = Path(os.path.realpath(str(candidate_dir)))
        if not _is_within(real_dir, real_root) or real_dir == real_root or not real_dir.is_dir():
            raise ModelBindingError(ERR_MODEL_DIR_INVALID)

        if not entry.weight_file:
            if require_sha256_binding:
                raise ModelBindingError(ERR_MODEL_SHA256_UNVERIFIABLE)
            raise ModelBindingError(ERR_MODEL_WEIGHT_MISSING)
        if not is_safe_relative_subpath(entry.weight_file):
            raise ModelBindingError(ERR_MODEL_DIR_INVALID)

        candidate_weight = real_dir / Path(entry.weight_file)
        if candidate_weight.is_symlink():
            raise ModelBindingError(ERR_MODEL_DIR_INVALID)
        real_weight = Path(os.path.realpath(str(candidate_weight)))
        if not _is_within(real_weight, real_dir):
            raise ModelBindingError(ERR_MODEL_DIR_INVALID)

        # 扫描目录中所有权重/分片索引文件，确保唯一可辨识权重布局
        discovered_weights: list[Path] = []
        has_shard_or_index = False
        for walk_root, dirs, files in os.walk(real_dir, followlinks=False):
            walk_path = Path(walk_root)
            for d in dirs:
                if (walk_path / d).is_symlink():
                    raise ModelBindingError(ERR_MODEL_DIR_INVALID)
            for fname in files:
                fpath = walk_path / fname
                low = fname.lower()
                if low.endswith(".index.json") or _SHARD_FILE_RE.search(fname):
                    has_shard_or_index = True
                    continue
                if _is_weight_filename(fname):
                    if fpath.is_symlink():
                        raise ModelBindingError(ERR_MODEL_DIR_INVALID)
                    discovered_weights.append(Path(os.path.realpath(str(fpath))))

        if has_shard_or_index:
            raise ModelBindingError(
                ERR_MODEL_SHA256_UNVERIFIABLE if require_sha256_binding else ERR_MODEL_DIR_INVALID
            )

        if not real_weight.is_file():
            raise ModelBindingError(ERR_MODEL_WEIGHT_MISSING)

        if len(discovered_weights) != 1 or discovered_weights[0] != real_weight:
            raise ModelBindingError(
                ERR_MODEL_SHA256_UNVERIFIABLE if require_sha256_binding else ERR_MODEL_DIR_INVALID
            )

        return real_dir, real_weight

    def verify_before_load(
        self,
        alias: str,
        *,
        requested_sha256: str = "",
        requested_model_version: str = "",
    ) -> VerifiedWeightBinding:
        clean_alias = (alias or "").strip()
        if not clean_alias:
            raise ModelBindingError(ERR_MODEL_NOT_CONFIGURED)

        req_sha = validate_sha256_hex(requested_sha256)
        entry = self.get(clean_alias)
        if entry is None:
            raise ModelBindingError(ERR_MODEL_NOT_CONFIGURED)

        decl_sha = validate_sha256_hex(entry.model_weight_sha256)
        if req_sha and decl_sha and req_sha != decl_sha:
            raise ModelBindingError(ERR_MODEL_SHA256_MISMATCH)

        expected_sha = req_sha or decl_sha
        real_dir, real_weight = self._resolve_and_check_layout(
            entry,
            require_sha256_binding=bool(expected_sha),
        )

        use_safetensors = _use_safetensors_for_weight(real_weight)
        if expected_sha and use_safetensors is None:
            # 无法确定 transformers 是否会严格加载此格式，fail-closed
            raise ModelBindingError(ERR_MODEL_SHA256_UNVERIFIABLE)

        stat_sig = _stat_signature(real_weight)
        actual_sha = _compute_file_sha256(real_weight)

        if expected_sha:
            if actual_sha != expected_sha:
                raise ModelBindingError(ERR_MODEL_SHA256_MISMATCH)
            sha256_verified = True
        else:
            sha256_verified = False

        effective_version = (requested_model_version or "").strip() or entry.model_version

        return VerifiedWeightBinding(
            name=entry.name,
            resolved_dir=real_dir,
            resolved_weight=real_weight,
            use_safetensors=use_safetensors,
            actual_sha256=actual_sha,
            expected_sha256=expected_sha,
            sha256_verified=sha256_verified,
            model_version=effective_version,
            stat_signature=stat_sig,
        )

    def verify_after_load(self, binding: VerifiedWeightBinding) -> None:
        """加载完成后复核目录布局与权重文件 SHA-256，控制 TOCTOU 风险。"""
        entry = self.get(binding.name)
        if entry is None:
            raise ModelBindingError(ERR_MODEL_NOT_CONFIGURED)
        real_dir, real_weight = self._resolve_and_check_layout(
            entry,
            require_sha256_binding=bool(binding.expected_sha256),
        )
        if real_dir != binding.resolved_dir or real_weight != binding.resolved_weight:
            raise ModelBindingError(ERR_MODEL_SHA256_MISMATCH)
        after_sha = _compute_file_sha256(real_weight)
        if after_sha != binding.actual_sha256:
            raise ModelBindingError(ERR_MODEL_SHA256_MISMATCH)
        if binding.expected_sha256 and after_sha != binding.expected_sha256:
            raise ModelBindingError(ERR_MODEL_SHA256_MISMATCH)
