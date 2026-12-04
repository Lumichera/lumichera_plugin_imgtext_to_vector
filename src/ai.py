import argparse
import asyncio
import ctypes
import gc
import hmac
import importlib.util
import io
import json
import locale
import math
import os
import signal
import socket
import subprocess
import sys
import threading
from contextlib import asynccontextmanager
from pathlib import Path

PKG_DIR = Path(__file__).resolve().parent
if str(PKG_DIR) not in sys.path:
    sys.path.insert(0, str(PKG_DIR))

import model_registry  # noqa: E402

_AUTO_LOAD_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AUTO_LOAD"
_MODEL_NAME_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_MODEL_NAME"
_MODEL_SHA256_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_MODEL_SHA256"
_MODEL_VERSION_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_MODEL_VERSION"
_MODELS_CONFIG_ENV = model_registry.MODELS_CONFIG_ENV
_MODELS_ROOT_ENV = model_registry.MODELS_ROOT_ENV
_DEVICE_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_DEVICE"
_AUTO_LOAD_RETRIES_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AUTO_LOAD_RETRIES"
_AUTO_LOAD_RETRY_DELAY_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AUTO_LOAD_RETRY_DELAY"
_VENV_ACTIVE_ENV = "_LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_VENV_ACTIVE"

_SUPPORTED_PYTHON_MIN = (3, 10)
_SUPPORTED_PYTHON_MAX_EXCL = (3, 14)

_DEFAULT_AUTO_LOAD_MAX_ATTEMPTS = 3
_DEFAULT_AUTO_LOAD_RETRY_DELAY = 5.0
_AUTO_LOAD_RETRY_MAX_DELAY = 30.0

_EXPECTED_VECTOR_DIM = 512
_VECTOR_NORM_TOLERANCE = 1e-4
_MAX_TEXT_CHARS = 32768
_MAX_TEXT_BODY_BYTES = 256 * 1024
_MAX_IMAGE_BODY_BYTES = 20 * 1024 * 1024
_MAX_IMAGE_PIXELS = 40_000_000

_REQUIRED_PACKAGES = (
    ("torch", "torch"),
    ("transformers", "transformers"),
    ("fastapi", "fastapi"),
    ("uvicorn", "uvicorn"),
    ("pydantic", "pydantic"),
    ("PIL", "Pillow"),
    ("pillow_avif", "pillow-avif-plugin"),
)

_NON_RETRYABLE_MODEL_ERRORS = frozenset(
    {
        model_registry.ERR_MODEL_NOT_CONFIGURED,
        model_registry.ERR_MODEL_DIR_INVALID,
        model_registry.ERR_MODEL_WEIGHT_MISSING,
        model_registry.ERR_MODEL_SHA256_INVALID,
        model_registry.ERR_MODEL_SHA256_MISMATCH,
        model_registry.ERR_MODEL_SHA256_UNVERIFIABLE,
        model_registry.ERR_MODEL_DEVICE_UNAVAILABLE,
    }
)

_MESSAGES = {
    "zh-Hans": {
        "cli_desc": "图文转向量独立推理服务（External 架构）",
        "help_host": "监听地址，默认 127.0.0.1",
        "help_port": "监听端口，0 表示由系统自动分配空闲端口，默认 0",
        "help_token": "必需的 Bearer 鉴权 Token（仅 --check-env 允许省略）",
        "help_auto_load": "启动后在后台自动加载预配置模型别名（也可通过 %s=1 开启）",
        "help_model_name": "自动加载使用的受控模型别名，优先于 %s",
        "help_model_sha256": "自动加载期望的模型权重 SHA-256（可选 64 位十六进制），优先于 %s",
        "help_model_version": "自动加载关联的模型版本（可选），优先于 %s",
        "help_models_config": "受控本地模型映射表 JSON 路径，优先于 %s",
        "help_models_root": "受控本地模型根目录，优先于 %s",
        "help_device": "计算设备（auto | cpu | cuda），优先于 %s，默认 auto",
        "help_auto_load_retries": "自动加载瞬态失败最大尝试次数（1~20），优先于 %s，默认 %d",
        "help_auto_load_retry_delay": "自动加载指数退避初始秒数（0~300），优先于 %s，默认 %.1f",
        "help_check_env": "仅校验 Python 版本与运行依赖后退出",
        "duplicate_arg": "参数 %s 重复传入",
        "unsupported_python": "当前 Python 版本 %s 不在支持范围（需 Python 3.10–3.13）",
        "missing_deps": "缺少必要 Python 依赖: %s。请先执行: python %s 或 pip install -r %s",
        "token_required": "启动 HTTP 服务必须通过 --token 提供非空 Bearer Token（仅 --check-env 例外）",
        "invalid_port": "无效端口: %s",
        "port_range": "端口必须在 0 ~ 65535，0 表示自动分配，当前: %d",
        "invalid_retries": "自动加载尝试次数必须是 1 ~ 20 的整数，当前: %s",
        "invalid_retry_delay": "自动加载退避秒数必须是 0 ~ 300 的数字，当前: %s",
        "invalid_device": "无效计算设备 %s（仅支持 auto | cpu | cuda）",
        "resolve_fail": "无法解析监听地址: %s:%s",
        "listen_fail": "无法监听 %s:%s",
        "closed": "图文转向量服务已关闭",
        "unload_fail": "卸载模型资源失败",
        "unauthorized": "unauthorized",
        "model_not_loaded": "model is not ready; call /model/load first",
        "model_already_loaded": "model is already loaded",
        "model_loading": "model is currently loading",
        "model_name_empty": "model_name must be a non-empty configured alias",
        "loading": "正在从受控本地目录加载模型别名: %s...",
        "device": "CLIP 使用的计算设备: %s",
        "load_done": "模型加载完成并已就绪",
        "unverified_mode": "警告: 模型 %s 未提供 model_weight_sha256，当前以未校验摘要模式加载",
        "autoload_retry": "自动加载模型 %s 第 %d/%d 次失败，将在 %.1fs 后重试（错误码: %s）",
        "autoload_failed_keep_alive": "自动加载模型 %s 失败（错误码: %s），HTTP 服务保持监听，可通过 /model/load 恢复",
        "autoload_aborted": "服务正在关闭，已中止模型 %s 加载",
        "shutdown_message": "服务即将关闭",
        "auth_on": "已强制启用 Bearer 鉴权",
        "started": "图文转向量服务已启动 HTTP: %s:%d，%s，尚未加载模型，请调用 /model/load",
        "started_autoload": "图文转向量服务已启动 HTTP: %s:%d，%s，正在后台自动加载模型别名: %s",
    },
    "en": {
        "cli_desc": "Image/text-to-vector external inference service",
        "help_host": "Listen address, default 127.0.0.1",
        "help_port": "Listen port; 0 lets the system assign a free port (default 0)",
        "help_token": "Required Bearer auth token (omission allowed only with --check-env)",
        "help_auto_load": "Automatically load a configured model alias in background (or set %s=1)",
        "help_model_name": "Configured model alias for auto-load (overrides %s)",
        "help_model_sha256": "Optional 64-hex expected weight SHA-256 for auto-load (overrides %s)",
        "help_model_version": "Optional model version for auto-load (overrides %s)",
        "help_models_config": "Path to deployment model registry JSON (overrides %s)",
        "help_models_root": "Controlled local models root directory (overrides %s)",
        "help_device": "Compute device (auto | cpu | cuda; overrides %s; default auto)",
        "help_auto_load_retries": "Max auto-load attempts for transient failures (1-20; overrides %s; default %d)",
        "help_auto_load_retry_delay": "Initial backoff seconds between auto-load retries (0-300; overrides %s; default %.1f)",
        "help_check_env": "Verify Python version and required dependencies, then exit",
        "duplicate_arg": "Argument %s specified more than once",
        "unsupported_python": "Python %s is not supported (requires Python 3.10-3.13)",
        "missing_deps": "Missing required Python dependencies: %s. Run: python %s or pip install -r %s",
        "token_required": "A non-empty --token is required to start the HTTP service (except with --check-env)",
        "invalid_port": "Invalid port: %s",
        "port_range": "Port must be 0-65535 (0 = auto-assign), got: %d",
        "invalid_retries": "Auto-load attempts must be an integer between 1 and 20, got: %s",
        "invalid_retry_delay": "Auto-load retry delay must be a number between 0 and 300, got: %s",
        "invalid_device": "Invalid compute device %s (expected auto | cpu | cuda)",
        "resolve_fail": "Cannot resolve listen address: %s:%s",
        "listen_fail": "Cannot listen on %s:%s",
        "closed": "Image/text-to-vector service stopped",
        "unload_fail": "Failed to release model resources",
        "unauthorized": "unauthorized",
        "model_not_loaded": "model is not ready; call /model/load first",
        "model_already_loaded": "model is already loaded",
        "model_loading": "model is currently loading",
        "model_name_empty": "model_name must be a non-empty configured alias",
        "loading": "Loading model alias from controlled local directory: %s...",
        "device": "CLIP compute device: %s",
        "load_done": "Model loaded and ready.",
        "unverified_mode": "WARNING: loading model %s without model_weight_sha256 (explicit unverified mode)",
        "autoload_retry": "Auto-load model %s failed (%d/%d), retrying in %.1fs (error_code=%s)",
        "autoload_failed_keep_alive": "Auto-load model %s failed (error_code=%s); HTTP server remains alive for /model/load recovery",
        "autoload_aborted": "Model %s load aborted due to service shutdown",
        "shutdown_message": "Service is shutting down",
        "auth_on": "Bearer auth enforced",
        "started": "Image/text-to-vector service started at HTTP %s:%d, %s; call /model/load first",
        "started_autoload": "Image/text-to-vector service started at HTTP %s:%d, %s; auto-loading alias: %s",
    },
}


def _ui_lang() -> str:
    for key in ("LC_ALL", "LC_MESSAGES", "LANG"):
        val = (os.environ.get(key) or "").replace("_", "-").lower()
        if val.startswith("zh"):
            return "zh-Hans"
    try:
        loc = locale.getlocale()[0] or ""
        if loc.replace("_", "-").lower().startswith("zh"):
            return "zh-Hans"
    except Exception:
        pass
    return "en"


_LANG = _ui_lang()


def _t(key: str, *args) -> str:
    catalog = _MESSAGES.get(_LANG) or _MESSAGES["en"]
    text = catalog.get(key) or _MESSAGES["en"].get(key, key)
    if args:
        return text % args
    return text


class _UniqueStoreAction(argparse.Action):
    """禁止同名参数重复传入，防止配置冲突被静默覆盖。"""

    def __call__(self, parser, namespace, values, option_string=None):
        seen = getattr(namespace, "_seen_flags", None)
        if seen is None:
            seen = set()
            setattr(namespace, "_seen_flags", seen)
        if self.dest in seen:
            raise argparse.ArgumentError(self, _t("duplicate_arg", option_string or self.dest))
        seen.add(self.dest)
        setattr(namespace, self.dest, values)


class _UniqueStoreTrueAction(argparse.Action):
    """禁止布尔开关重复传入。"""

    def __init__(self, option_strings, dest, default=False, required=False, help=None):
        super().__init__(
            option_strings=option_strings,
            dest=dest,
            nargs=0,
            default=default,
            required=required,
            help=help,
        )

    def __call__(self, parser, namespace, values, option_string=None):
        seen = getattr(namespace, "_seen_flags", None)
        if seen is None:
            seen = set()
            setattr(namespace, "_seen_flags", seen)
        if self.dest in seen:
            raise argparse.ArgumentError(self, _t("duplicate_arg", option_string or self.dest))
        seen.add(self.dest)
        setattr(namespace, self.dest, True)


def _parse_port(value: str) -> int:
    try:
        parsed = int(value)
    except ValueError as e:
        raise argparse.ArgumentTypeError(_t("invalid_port", value)) from e
    if not 0 <= parsed <= 65535:
        raise argparse.ArgumentTypeError(_t("port_range", parsed))
    return parsed


def _parse_non_empty_model(value: str) -> str:
    cleaned = value.strip()
    if not cleaned:
        raise argparse.ArgumentTypeError(_t("model_name_empty"))
    return cleaned


def _parse_retries(value: str) -> int:
    try:
        parsed = int(value)
    except ValueError as e:
        raise argparse.ArgumentTypeError(_t("invalid_retries", value)) from e
    if not 1 <= parsed <= 20:
        raise argparse.ArgumentTypeError(_t("invalid_retries", value))
    return parsed


def _parse_retry_delay(value: str) -> float:
    try:
        parsed = float(value)
    except ValueError as e:
        raise argparse.ArgumentTypeError(_t("invalid_retry_delay", value)) from e
    if not 0.0 <= parsed <= 300.0:
        raise argparse.ArgumentTypeError(_t("invalid_retry_delay", value))
    return parsed


def _parse_device(value: str) -> str:
    cleaned = value.strip().lower()
    if cleaned not in ("auto", "cpu", "cuda"):
        raise argparse.ArgumentTypeError(_t("invalid_device", value))
    return cleaned


def _parse_startup_args(argv: list[str] | None = None):
    parser = argparse.ArgumentParser(description=_t("cli_desc"))
    parser.add_argument("--host", action=_UniqueStoreAction, default="127.0.0.1", help=_t("help_host"))
    parser.add_argument("--port", action=_UniqueStoreAction, type=_parse_port, default=0, help=_t("help_port"))
    parser.add_argument("--token", action=_UniqueStoreAction, default="", help=_t("help_token"))
    parser.add_argument(
        "--auto-load",
        action=_UniqueStoreTrueAction,
        default=False,
        help=_t("help_auto_load", _AUTO_LOAD_ENV),
    )
    parser.add_argument(
        "--model-name",
        action=_UniqueStoreAction,
        type=_parse_non_empty_model,
        default=None,
        help=_t("help_model_name", _MODEL_NAME_ENV),
    )
    parser.add_argument(
        "--model-sha256",
        action=_UniqueStoreAction,
        default=None,
        help=_t("help_model_sha256", _MODEL_SHA256_ENV),
    )
    parser.add_argument(
        "--model-version",
        action=_UniqueStoreAction,
        default=None,
        help=_t("help_model_version", _MODEL_VERSION_ENV),
    )
    parser.add_argument(
        "--models-config",
        action=_UniqueStoreAction,
        default=None,
        help=_t("help_models_config", _MODELS_CONFIG_ENV),
    )
    parser.add_argument(
        "--models-root",
        action=_UniqueStoreAction,
        default=None,
        help=_t("help_models_root", _MODELS_ROOT_ENV),
    )
    parser.add_argument(
        "--device",
        action=_UniqueStoreAction,
        type=_parse_device,
        default=None,
        help=_t("help_device", _DEVICE_ENV),
    )
    parser.add_argument(
        "--auto-load-retries",
        action=_UniqueStoreAction,
        type=_parse_retries,
        default=None,
        help=_t("help_auto_load_retries", _AUTO_LOAD_RETRIES_ENV, _DEFAULT_AUTO_LOAD_MAX_ATTEMPTS),
    )
    parser.add_argument(
        "--auto-load-retry-delay",
        action=_UniqueStoreAction,
        type=_parse_retry_delay,
        default=None,
        help=_t("help_auto_load_retry_delay", _AUTO_LOAD_RETRY_DELAY_ENV, _DEFAULT_AUTO_LOAD_RETRY_DELAY),
    )
    parser.add_argument("--check-env", action=_UniqueStoreTrueAction, default=False, help=_t("help_check_env"))
    return parser.parse_args(argv)


def _find_package_venv_python() -> Path | None:
    candidate = PKG_DIR / ".venv" / ("Scripts/python.exe" if os.name == "nt" else "bin/python")
    if candidate.is_file():
        return candidate
    return None


def _maybe_delegate_package_venv() -> None:
    if os.environ.get(_VENV_ACTIVE_ENV) == "1":
        return
    venv_python = _find_package_venv_python()
    if venv_python is None:
        return
    try:
        if os.path.realpath(sys.executable) == os.path.realpath(str(venv_python)):
            return
    except OSError:
        pass
    env = os.environ.copy()
    env[_VENV_ACTIVE_ENV] = "1"
    cmd = [str(venv_python), str(Path(__file__).resolve()), *sys.argv[1:]]
    if os.name != "nt":
        os.execve(str(venv_python), cmd, env)
    proc = subprocess.Popen(cmd, env=env)

    def _forward_signal(signum, _frame):
        try:
            proc.terminate()
        except OSError:
            pass

    for sig_name in ("SIGINT", "SIGTERM"):
        sig = getattr(signal, sig_name, None)
        if sig is not None:
            try:
                signal.signal(sig, _forward_signal)
            except (ValueError, OSError):
                pass
    sys.exit(proc.wait())


def _check_python_version() -> str | None:
    v = sys.version_info[:2]
    if not (_SUPPORTED_PYTHON_MIN <= v < _SUPPORTED_PYTHON_MAX_EXCL):
        return f"{sys.version_info.major}.{sys.version_info.minor}.{sys.version_info.micro}"
    return None


def _check_dependencies() -> list[str]:
    missing: list[str] = []
    for module_name, pip_name in _REQUIRED_PACKAGES:
        if importlib.util.find_spec(module_name) is None:
            missing.append(pip_name)
    return missing


startup_args = None
if __name__ == "__main__":
    _maybe_delegate_package_venv()
    startup_args = _parse_startup_args()

_bad_python = _check_python_version()
if _bad_python is not None:
    print(_t("unsupported_python", _bad_python), file=sys.stderr, flush=True)
    raise SystemExit(1)

_missing_deps = _check_dependencies()
if _missing_deps:
    print(
        _t("missing_deps", ", ".join(_missing_deps), PKG_DIR / "setup_env.py", PKG_DIR / "requirements.txt"),
        file=sys.stderr,
        flush=True,
    )
    raise SystemExit(1)

if __name__ == "__main__" and startup_args is not None and startup_args.check_env:
    import importlib.metadata as _check_meta
    import torch as _check_torch

    _pkg_versions = {}
    for _, _pip_name in _REQUIRED_PACKAGES:
        _norm = _pip_name.lower()
        try:
            _pkg_versions[_norm] = _check_meta.version(_pip_name)
        except _check_meta.PackageNotFoundError:
            try:
                _pkg_versions[_norm] = _check_meta.version(_norm)
            except _check_meta.PackageNotFoundError:
                pass
    print(
        json.dumps(
            {
                "status": "ok",
                "python": f"{sys.version_info.major}.{sys.version_info.minor}.{sys.version_info.micro}",
                "executable": sys.executable,
                "torch": getattr(_check_torch, "__version__", "unknown"),
                "cuda_available": bool(_check_torch.cuda.is_available()),
                "packages": _pkg_versions,
            },
            ensure_ascii=False,
        ),
        flush=True,
    )
    raise SystemExit(0)

import torch
import uvicorn
from fastapi import FastAPI, HTTPException, Request
from fastapi.responses import JSONResponse
from PIL import Image, ImageOps, UnidentifiedImageError
import pillow_avif  # noqa: F401 - 支持 AVIF 格式
from transformers import ChineseCLIPModel, ChineseCLIPProcessor

Image.MAX_IMAGE_PIXELS = _MAX_IMAGE_PIXELS

# ==========================================
# 0. 运行态状态与配置
# ==========================================
processor = None
model = None
device = ""
configured_model_name = ""
loaded_model_name = ""
loaded_model_version = ""
loaded_model_weight_sha256 = ""
loaded_sha256_verified = False
_load_state = "idle"  # idle | loading | ready | failed
_last_error = ""
_last_error_code = ""
_server = None
_load_lock: asyncio.Lock | None = None
_auto_load_task: asyncio.Task | None = None
_active_load_thread: threading.Thread | None = None
_shutdown_abort = threading.Event()
_shutdown_watchdog: threading.Timer | None = None
_SHUTDOWN_GRACEFUL_TIMEOUT_SEC = 2
_SHUTDOWN_HARD_TIMEOUT_SEC = 5.0

_auth_token = ""
_auto_load = False
_auto_load_model_name = ""
_auto_load_model_sha256 = ""
_auto_load_model_version = ""
_models_config_path = ""
_models_root_override = ""
_requested_device = "auto"
_auto_load_max_attempts = _DEFAULT_AUTO_LOAD_MAX_ATTEMPTS
_auto_load_retry_delay = _DEFAULT_AUTO_LOAD_RETRY_DELAY
_model_registry_override: model_registry.ModelRegistry | None = None


def _get_load_lock() -> asyncio.Lock:
    global _load_lock
    if _load_lock is None:
        _load_lock = asyncio.Lock()
    return _load_lock


def _run_in_daemon_thread(fn, *args, **kwargs) -> asyncio.Future:
    """在 daemon 线程中执行阻塞模型加载，确保 /shutdown 退出阶段不被卡死。"""
    global _active_load_thread
    loop = asyncio.get_running_loop()
    future = loop.create_future()

    def _finish_ok(result):
        if not future.done():
            future.set_result(result)

    def _finish_err(exc):
        if not future.done():
            future.set_exception(exc)

    def _worker():
        try:
            result = fn(*args, **kwargs)
        except BaseException as exc:
            if not loop.is_closed():
                try:
                    loop.call_soon_threadsafe(_finish_err, exc)
                except RuntimeError:
                    pass
        else:
            if not loop.is_closed():
                try:
                    loop.call_soon_threadsafe(_finish_ok, result)
                except RuntimeError:
                    pass

    thread = threading.Thread(target=_worker, name="lumichera-model-loader", daemon=True)
    _active_load_thread = thread
    thread.start()
    return future


def _start_shutdown_watchdog() -> None:
    global _shutdown_watchdog
    if _shutdown_watchdog is not None:
        return

    def _force_exit():
        print(
            f"[shutdown] hard timeout ({_SHUTDOWN_HARD_TIMEOUT_SEC:.1f}s) exceeded; forcing os._exit(0)",
            file=sys.stderr,
            flush=True,
        )
        sys.stdout.flush()
        sys.stderr.flush()
        os._exit(0)

    timer = threading.Timer(_SHUTDOWN_HARD_TIMEOUT_SEC, _force_exit)
    timer.daemon = True
    timer.start()
    _shutdown_watchdog = timer


def _cancel_shutdown_watchdog() -> None:
    global _shutdown_watchdog
    timer = _shutdown_watchdog
    _shutdown_watchdog = None
    if timer is not None:
        timer.cancel()


class TokenAuthMiddleware:
    """纯 ASGI 强制 Bearer Token 校验中间件（常量时间比较，空 Token fail-closed）。"""

    def __init__(self, app):
        self.app = app

    async def __call__(self, scope, receive, send):
        if scope["type"] != "http":
            await self.app(scope, receive, send)
            return

        if not _auth_token:
            await self._send_unauthorized(send)
            return

        headers = {
            k.decode("latin-1").lower(): v.decode("latin-1")
            for k, v in scope.get("headers", [])
        }
        provided = headers.get("authorization", "")
        expected = f"Bearer {_auth_token}"
        if len(provided) != len(expected) or not hmac.compare_digest(provided, expected):
            await self._send_unauthorized(send)
            return

        await self.app(scope, receive, send)

    @staticmethod
    async def _send_unauthorized(send):
        body = json.dumps({"detail": _t("unauthorized"), "error_code": "unauthorized"}, ensure_ascii=False).encode("utf-8")
        await send(
            {
                "type": "http.response.start",
                "status": 401,
                "headers": [
                    (b"content-type", b"application/json"),
                    (b"content-length", str(len(body)).encode()),
                ],
            }
        )
        await send({"type": "http.response.body", "body": body})


def _resolve_active_registry() -> model_registry.ModelRegistry:
    if _model_registry_override is not None:
        return _model_registry_override
    if not _models_config_path:
        return model_registry.ModelRegistry.empty()
    root_override = Path(_models_root_override) if _models_root_override else None
    return model_registry.ModelRegistry.from_file(Path(_models_config_path), models_root_override=root_override)


def _select_compute_device() -> str:
    req = (_requested_device or "auto").strip().lower()
    if req == "cpu":
        return "cpu"
    if req == "cuda":
        if not torch.cuda.is_available():
            raise model_registry.ModelBindingError(model_registry.ERR_MODEL_DEVICE_UNAVAILABLE)
        return "cuda"
    return "cuda" if torch.cuda.is_available() else "cpu"


def _normalize_binding_error(exc: Exception) -> model_registry.ModelBindingError:
    if isinstance(exc, model_registry.ModelBindingError):
        return exc
    return model_registry.ModelBindingError(model_registry.ERR_MODEL_LOAD_FAILED)


async def _run_auto_load(
    name: str,
    abort_event: threading.Event,
    *,
    requested_sha256: str = "",
    requested_model_version: str = "",
):
    global configured_model_name, _load_state, _last_error, _last_error_code
    configured_model_name = name
    max_attempts = max(1, int(_auto_load_max_attempts))
    base_delay = max(0.0, float(_auto_load_retry_delay))
    lock = _get_load_lock()

    for attempt in range(1, max_attempts + 1):
        if abort_event.is_set():
            return
        try:
            async with lock:
                if abort_event.is_set():
                    return
                if _load_state == "ready" or (model is not None and processor is not None):
                    return
                await _run_in_daemon_thread(
                    _load_model,
                    name,
                    requested_sha256=requested_sha256,
                    requested_model_version=requested_model_version,
                    mark_failed_on_error=False,
                    abort_event=abort_event,
                )
            return
        except asyncio.CancelledError:
            raise
        except Exception as e:
            if abort_event.is_set():
                return
            err = _normalize_binding_error(e)
            if err.code not in _NON_RETRYABLE_MODEL_ERRORS and attempt < max_attempts:
                delay = min(base_delay * (2 ** (attempt - 1)), _AUTO_LOAD_RETRY_MAX_DELAY)
                _load_state = "loading"
                _last_error_code = err.code
                _last_error = err.public_message
                print(_t("autoload_retry", name, attempt, max_attempts, delay, err.code), file=sys.stderr, flush=True)
                await asyncio.sleep(delay)
                continue

            # External 架构关键语义：自动加载失败后保留 HTTP 进程监听，允许后续 /model/load 恢复
            _load_state = "failed"
            _last_error_code = err.code
            _last_error = err.public_message
            print(_t("autoload_failed_keep_alive", name, err.code), file=sys.stderr, flush=True)
            return


@asynccontextmanager
async def lifespan(_app: FastAPI):
    global _load_lock, _auto_load_task, _shutdown_abort
    global configured_model_name, _load_state, _last_error, _last_error_code
    _load_lock = asyncio.Lock()
    abort_event = threading.Event()
    _shutdown_abort = abort_event
    if _auto_load and (model is None or processor is None):
        target = _auto_load_model_name
        configured_model_name = target
        _load_state = "loading"
        _last_error = ""
        _last_error_code = ""
        _auto_load_task = asyncio.create_task(
            _run_auto_load(
                target,
                abort_event,
                requested_sha256=_auto_load_model_sha256,
                requested_model_version=_auto_load_model_version,
            )
        )
    try:
        yield
    finally:
        abort_event.set()
        if _auto_load_task is not None and not _auto_load_task.done():
            _auto_load_task.cancel()
            try:
                await asyncio.wait_for(_auto_load_task, timeout=0.5)
            except (asyncio.CancelledError, asyncio.TimeoutError, Exception):
                pass
        _auto_load_task = None
        _release_resources()
        _load_state = "idle"
        print(_t("closed"), flush=True)


app = FastAPI(
    title="AI Image/Text-to-Vector External Service (Chinese-CLIP)",
    lifespan=lifespan,
)


def _listen_socket(host: str, port: int) -> socket.socket:
    addr_infos = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
    if not addr_infos:
        raise OSError(_t("resolve_fail", host, port))
    last_err: OSError | None = None
    for family, socktype, proto, _, addr in addr_infos:
        sock = socket.socket(family, socktype, proto)
        try:
            # Windows allows a second listener on the same address with SO_REUSEADDR.
            option = socket.SO_EXCLUSIVEADDRUSE if os.name == "nt" else socket.SO_REUSEADDR
            sock.setsockopt(socket.SOL_SOCKET, option, 1)
            sock.bind(addr)
            sock.listen(2048)
            return sock
        except OSError as e:
            last_err = e
            sock.close()
    if last_err is not None:
        raise last_err
    raise OSError(_t("listen_fail", host, port))


def _resolve_auth_token(cli_token: str | None) -> str:
    return (cli_token or "").strip()


def _resolve_auto_load(cli_auto_load: bool) -> bool:
    if cli_auto_load:
        return True
    raw = (os.environ.get(_AUTO_LOAD_ENV) or "").strip().lower()
    return raw in ("1", "true", "yes", "on")


def _resolve_model_name(cli_model_name: str | None) -> str:
    name = (cli_model_name or "").strip()
    if name:
        return name
    return (os.environ.get(_MODEL_NAME_ENV) or "").strip()


def _resolve_optional_str(cli_val: str | None, env_key: str) -> str:
    if cli_val is not None:
        return cli_val.strip()
    return (os.environ.get(env_key) or "").strip()


def _resolve_device(cli_device: str | None) -> str:
    val = (cli_device if cli_device is not None else (os.environ.get(_DEVICE_ENV) or "auto")).strip().lower()
    if val not in ("auto", "cpu", "cuda"):
        return "auto"
    return val


def _resolve_auto_load_retries(cli_retries: int | None) -> int:
    if cli_retries is not None:
        return cli_retries
    raw = (os.environ.get(_AUTO_LOAD_RETRIES_ENV) or "").strip()
    if raw:
        try:
            parsed = int(raw)
            if 1 <= parsed <= 20:
                return parsed
        except ValueError:
            pass
    return _DEFAULT_AUTO_LOAD_MAX_ATTEMPTS


def _resolve_auto_load_retry_delay(cli_delay: float | None) -> float:
    if cli_delay is not None:
        return cli_delay
    raw = (os.environ.get(_AUTO_LOAD_RETRY_DELAY_ENV) or "").strip()
    if raw:
        try:
            parsed = float(raw)
            if 0.0 <= parsed <= 300.0:
                return parsed
        except ValueError:
            pass
    return _DEFAULT_AUTO_LOAD_RETRY_DELAY


def _configure_runtime(args=None) -> None:
    global _auth_token, _auto_load, _auto_load_model_name, _auto_load_model_sha256, _auto_load_model_version
    global _models_config_path, _models_root_override, _requested_device
    global _auto_load_max_attempts, _auto_load_retry_delay
    cli_token = getattr(args, "token", "") if args is not None else ""
    cli_auto_load = bool(getattr(args, "auto_load", False)) if args is not None else False
    cli_model_name = getattr(args, "model_name", None) if args is not None else None
    cli_model_sha = getattr(args, "model_sha256", None) if args is not None else None
    cli_model_ver = getattr(args, "model_version", None) if args is not None else None
    cli_models_cfg = getattr(args, "models_config", None) if args is not None else None
    cli_models_root = getattr(args, "models_root", None) if args is not None else None
    cli_device = getattr(args, "device", None) if args is not None else None
    cli_retries = getattr(args, "auto_load_retries", None) if args is not None else None
    cli_delay = getattr(args, "auto_load_retry_delay", None) if args is not None else None

    _auth_token = _resolve_auth_token(cli_token)
    _auto_load = _resolve_auto_load(cli_auto_load)
    _auto_load_model_name = _resolve_model_name(cli_model_name)
    _auto_load_model_sha256 = _resolve_optional_str(cli_model_sha, _MODEL_SHA256_ENV)
    _auto_load_model_version = _resolve_optional_str(cli_model_ver, _MODEL_VERSION_ENV)
    _models_config_path = _resolve_optional_str(cli_models_cfg, _MODELS_CONFIG_ENV)
    _models_root_override = _resolve_optional_str(cli_models_root, _MODELS_ROOT_ENV)
    _requested_device = _resolve_device(cli_device)
    _auto_load_max_attempts = _resolve_auto_load_retries(cli_retries)
    _auto_load_retry_delay = _resolve_auto_load_retry_delay(cli_delay)


_configure_runtime(startup_args)
app.add_middleware(TokenAuthMiddleware)


def _release_resources():
    """快速释放模型引用与显存缓存，避免退出阶段执行耗时的 model.to('cpu') 拷贝。"""
    global model, processor, device, loaded_model_name, loaded_model_version
    global loaded_model_weight_sha256, loaded_sha256_verified
    had_model = model is not None
    model = None
    processor = None
    device = ""
    loaded_model_name = ""
    loaded_model_version = ""
    loaded_model_weight_sha256 = ""
    loaded_sha256_verified = False
    if had_model:
        gc.collect()
    try:
        if torch.cuda.is_available() and torch.cuda.is_initialized():
            torch.cuda.empty_cache()
    except Exception:
        print(_t("unload_fail"), file=sys.stderr, flush=True)


def _schedule_shutdown():
    _shutdown_abort.set()
    if _server is not None:
        print(
            f"[shutdown] initiating uvicorn exit (graceful={_SHUTDOWN_GRACEFUL_TIMEOUT_SEC}s, hard_fallback={_SHUTDOWN_HARD_TIMEOUT_SEC:.1f}s)",
            flush=True,
        )
        _start_shutdown_watchdog()
        _server.should_exit = True
        return
    os.kill(os.getpid(), signal.SIGTERM)


def _model_status() -> dict:
    """严格保证 status/error/error_code/model_version 四个字符串字段始终为 str。"""
    return {
        "status": str(_load_state or "idle"),
        "error": str(_last_error or ""),
        "error_code": str(_last_error_code or ""),
        "model_version": str(loaded_model_version or ""),
        "configured_model_name": str(configured_model_name or ""),
        "loaded_model_name": str(loaded_model_name or ""),
        "device": str(device or ""),
        "model_weight_sha256": str(loaded_model_weight_sha256 or ""),
        "sha256_verified": bool(loaded_sha256_verified),
        "memory": _memory_status(),
    }


def _model_param_bytes() -> int:
    if model is None:
        return 0
    total = 0
    for p in model.parameters():
        total += p.numel() * p.element_size()
    for b in model.buffers():
        total += b.numel() * b.element_size()
    return int(total)


def _process_rss_bytes() -> int | None:
    try:
        if os.name == "nt":
            class PROCESS_MEMORY_COUNTERS(ctypes.Structure):
                _fields_ = [
                    ("cb", ctypes.c_ulong),
                    ("PageFaultCount", ctypes.c_ulong),
                    ("PeakWorkingSetSize", ctypes.c_size_t),
                    ("WorkingSetSize", ctypes.c_size_t),
                    ("QuotaPeakPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaPeakNonPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaNonPagedPoolUsage", ctypes.c_size_t),
                    ("PagefileUsage", ctypes.c_size_t),
                    ("PeakPagefileUsage", ctypes.c_size_t),
                ]

            counters = PROCESS_MEMORY_COUNTERS()
            counters.cb = ctypes.sizeof(counters)
            handle = ctypes.windll.kernel32.GetCurrentProcess()
            if ctypes.windll.psapi.GetProcessMemoryInfo(handle, ctypes.byref(counters), counters.cb):
                return int(counters.WorkingSetSize)
            return None
        with open("/proc/self/statm", encoding="utf-8") as f:
            resident_pages = int(f.read().split()[1])
        return resident_pages * int(os.sysconf("SC_PAGE_SIZE"))
    except Exception:
        return None


def _memory_status() -> dict:
    model_bytes = _model_param_bytes()
    allocated = 0
    reserved = 0
    device_total = None
    if device == "cuda" and torch.cuda.is_available():
        try:
            allocated = int(torch.cuda.memory_allocated())
            reserved = int(torch.cuda.memory_reserved())
            device_total = int(torch.cuda.get_device_properties(0).total_memory)
        except Exception:
            allocated = model_bytes
            reserved = model_bytes
    else:
        allocated = model_bytes
        rss = _process_rss_bytes()
        reserved = int(rss) if rss is not None else model_bytes
    return {
        "model_bytes": model_bytes,
        "allocated_bytes": allocated,
        "reserved_bytes": reserved,
        "device_total_bytes": device_total,
    }


def _ensure_model_ready():
    if _load_state != "ready" or model is None or processor is None or not device:
        raise HTTPException(status_code=503, detail=_t("model_not_loaded"))


def _ensure_model_not_loaded():
    if _load_state == "ready" or (model is not None and processor is not None):
        raise HTTPException(status_code=409, detail=_t("model_already_loaded"))


def _load_model(
    name: str,
    *,
    requested_sha256: str = "",
    requested_model_version: str = "",
    mark_failed_on_error: bool = True,
    abort_event: threading.Event | None = None,
):
    global processor, model, device, loaded_model_name, loaded_model_version
    global loaded_model_weight_sha256, loaded_sha256_verified
    global _load_state, _last_error, _last_error_code

    abort = abort_event if abort_event is not None else _shutdown_abort
    if abort.is_set():
        raise RuntimeError(_t("autoload_aborted", name))

    _load_state = "loading"
    _last_error = ""
    _last_error_code = ""
    print(_t("loading", name), flush=True)

    try:
        _release_resources()
        registry = _resolve_active_registry()
        binding = registry.verify_before_load(
            name,
            requested_sha256=requested_sha256,
            requested_model_version=requested_model_version,
        )
        if not binding.sha256_verified:
            print(_t("unverified_mode", binding.name), file=sys.stderr, flush=True)

        selected_device = _select_compute_device()
        print(_t("device", selected_device), flush=True)

        if abort.is_set():
            raise RuntimeError(_t("autoload_aborted", name))

        # 严格从已校验受控本地目录离线加载，禁止通过远程别名回退下载
        local_dir_str = str(binding.resolved_dir)
        loaded_processor = ChineseCLIPProcessor.from_pretrained(
            local_dir_str,
            local_files_only=True,
        )
        if abort.is_set():
            raise RuntimeError(_t("autoload_aborted", name))

        model_kwargs = {"local_files_only": True}
        if binding.use_safetensors is not None:
            model_kwargs["use_safetensors"] = binding.use_safetensors
        loaded_model = ChineseCLIPModel.from_pretrained(local_dir_str, **model_kwargs).to(selected_device)
        loaded_model.eval()
        if abort.is_set():
            del loaded_model, loaded_processor
            raise RuntimeError(_t("autoload_aborted", name))

        # 加载完成后复核实际权重布局与 SHA-256，控制 TOCTOU
        registry.verify_after_load(binding)

        processor = loaded_processor
        model = loaded_model
        device = selected_device
        loaded_model_name = binding.name
        loaded_model_version = binding.model_version
        loaded_model_weight_sha256 = binding.actual_sha256 if binding.sha256_verified else ""
        loaded_sha256_verified = binding.sha256_verified
        _load_state = "ready"
        _last_error = ""
        _last_error_code = ""
        print(_t("load_done"), flush=True)
    except Exception as e:
        if not abort.is_set():
            _release_resources()
            err = _normalize_binding_error(e)
            if mark_failed_on_error:
                _load_state = "failed"
                _last_error_code = err.code
                _last_error = err.public_message
            raise err from e
        raise


def _validate_unit_vector(vec: list[float]) -> list[float]:
    if not isinstance(vec, list) or len(vec) != _EXPECTED_VECTOR_DIM:
        raise ValueError("invalid vector dimension")
    out: list[float] = []
    sq_sum = 0.0
    for item in vec:
        if isinstance(item, bool) or not isinstance(item, (int, float)):
            raise ValueError("non-numeric vector element")
        val = float(item)
        if not math.isfinite(val):
            raise ValueError("non-finite vector element")
        sq_sum += val * val
        out.append(val)
    norm = math.sqrt(sq_sum)
    if not math.isfinite(norm) or abs(norm - 1.0) > _VECTOR_NORM_TOLERANCE:
        raise ValueError("vector L2 norm out of tolerance")
    return out


def _media_type(request: Request) -> str:
    raw = request.headers.get("content-type", "")
    return raw.split(";", 1)[0].strip().lower()


# ==========================================
# 1. 健康检查与模型加载
# ==========================================
@app.get("/model/status")
async def model_status_api():
    return _model_status()


@app.post("/model/load")
async def load_model_api(request: Request):
    global configured_model_name

    if _media_type(request) != "application/json":
        return JSONResponse(
            status_code=415,
            content={"detail": "Content-Type must be application/json", "error_code": "invalid_content_type"},
        )
    try:
        payload = await request.json()
    except Exception:
        return JSONResponse(
            status_code=400,
            content={"detail": "invalid JSON request body", "error_code": "invalid_json"},
        )
    if not isinstance(payload, dict):
        return JSONResponse(
            status_code=400,
            content={"detail": "JSON body must be an object", "error_code": "invalid_json"},
        )

    raw_name = payload.get("model_name")
    raw_sha = payload.get("sha256", "")
    raw_ver = payload.get("model_version", "")

    if not isinstance(raw_name, str) or not raw_name.strip():
        return JSONResponse(
            status_code=400,
            content={"detail": _t("model_name_empty"), "error_code": model_registry.ERR_MODEL_NOT_CONFIGURED},
        )
    if raw_sha is not None and not isinstance(raw_sha, str):
        return JSONResponse(
            status_code=400,
            content={
                "detail": model_registry.SANITIZED_ERROR_MESSAGES[model_registry.ERR_MODEL_SHA256_INVALID],
                "error_code": model_registry.ERR_MODEL_SHA256_INVALID,
            },
        )
    if raw_ver is not None and not isinstance(raw_ver, str):
        return JSONResponse(
            status_code=400,
            content={"detail": "model_version must be a string", "error_code": "invalid_model_version"},
        )

    try:
        clean_sha = model_registry.validate_sha256_hex(raw_sha or "")
    except model_registry.ModelBindingError as err:
        return JSONResponse(status_code=err.http_status, content={"detail": err.public_message, "error_code": err.code})

    name = raw_name.strip()
    clean_ver = (raw_ver or "").strip()

    _ensure_model_not_loaded()
    lock = _get_load_lock()
    if lock.locked() or _load_state == "loading":
        raise HTTPException(status_code=409, detail=_t("model_loading"))

    configured_model_name = name
    abort_event = _shutdown_abort
    async with lock:
        try:
            await _run_in_daemon_thread(
                _load_model,
                name,
                requested_sha256=clean_sha,
                requested_model_version=clean_ver,
                mark_failed_on_error=True,
                abort_event=abort_event,
            )
        except model_registry.ModelBindingError as err:
            return JSONResponse(
                status_code=err.http_status,
                content={"detail": err.public_message, "error_code": err.code},
            )
        except Exception:
            return JSONResponse(
                status_code=500,
                content={
                    "detail": model_registry.SANITIZED_ERROR_MESSAGES[model_registry.ERR_MODEL_LOAD_FAILED],
                    "error_code": model_registry.ERR_MODEL_LOAD_FAILED,
                },
            )

    return _model_status()


# ==========================================
# 2. 文字转向量（512 维 L2 归一化特征向量）
# ==========================================
@app.post("/text_to_vector")
async def extract_text_vector(request: Request):
    """仅接受 JSON，text 须为 Trim 后非空字符串，仅返回 512 维 vector。"""
    _ensure_model_ready()

    if _media_type(request) != "application/json":
        raise HTTPException(status_code=415, detail="Content-Type must be application/json")

    raw_body = await request.body()
    if len(raw_body) > _MAX_TEXT_BODY_BYTES:
        raise HTTPException(status_code=413, detail="request body exceeds maximum size")
    try:
        payload = json.loads(raw_body.decode("utf-8"))
    except Exception:
        raise HTTPException(status_code=400, detail="invalid JSON body")
    if not isinstance(payload, dict) or "text" not in payload:
        raise HTTPException(status_code=400, detail="field 'text' is required")
    text = payload.get("text")
    if not isinstance(text, str):
        raise HTTPException(status_code=400, detail="field 'text' must be a string")
    trimmed = text.strip()
    if not trimmed:
        raise HTTPException(status_code=400, detail="field 'text' must not be blank")
    if len(trimmed) > _MAX_TEXT_CHARS:
        raise HTTPException(status_code=413, detail="field 'text' exceeds maximum length")

    try:
        inputs = processor(text=[trimmed], return_tensors="pt", padding=True).to(device)
        with torch.no_grad():
            text_features = model.get_text_features(**inputs)
            if not isinstance(text_features, torch.Tensor):
                text_features = (
                    text_features.pooler_output
                    if hasattr(text_features, "pooler_output")
                    else text_features[0]
                )
            if text_features.shape[-1] != _EXPECTED_VECTOR_DIM and hasattr(model, "text_projection"):
                text_features = model.text_projection(text_features)

            norm = text_features.norm(p=2, dim=-1, keepdim=True)
            text_features = text_features / norm
            vector_array = _validate_unit_vector(text_features.cpu().numpy()[0].tolist())
        return {"vector": vector_array}
    except HTTPException:
        raise
    except Exception:
        raise HTTPException(status_code=500, detail="text vector extraction failed")


# ==========================================
# 3. 图片转向量（纯二进制流 -> 512 维 L2 归一化特征向量）
# ==========================================
@app.post("/image_to_vector")
async def extract_image_vector(request: Request):
    """仅接受 application/octet-stream，拒绝空体、伪图片与超限输入，仅返回 512 维 vector。"""
    _ensure_model_ready()

    if _media_type(request) != "application/octet-stream":
        raise HTTPException(status_code=415, detail="Content-Type must be application/octet-stream")

    cl = request.headers.get("content-length")
    if cl is not None:
        try:
            if int(cl) > _MAX_IMAGE_BODY_BYTES:
                raise HTTPException(status_code=413, detail="image payload exceeds maximum size")
        except ValueError:
            raise HTTPException(status_code=400, detail="invalid content-length header")

    image_bytes = await request.body()
    if not image_bytes:
        raise HTTPException(status_code=400, detail="request body is empty")
    if len(image_bytes) > _MAX_IMAGE_BODY_BYTES:
        raise HTTPException(status_code=413, detail="image payload exceeds maximum size")

    try:
        with Image.open(io.BytesIO(image_bytes)) as opened:
            image_pil = opened.convert("RGB")
        image_pil = ImageOps.pad(image_pil, (224, 224), color=(0, 0, 0), centering=(0.5, 0.5))
    except (UnidentifiedImageError, Image.DecompressionBombError, OSError, ValueError):
        raise HTTPException(status_code=400, detail="invalid or unsupported image payload")

    try:
        inputs = processor(images=image_pil, return_tensors="pt").to(device)
        with torch.no_grad():
            image_features = model.get_image_features(**inputs)
            if not isinstance(image_features, torch.Tensor):
                image_features = (
                    image_features.pooler_output
                    if hasattr(image_features, "pooler_output")
                    else image_features[0]
                )
            if image_features.shape[-1] != _EXPECTED_VECTOR_DIM and hasattr(model, "visual_projection"):
                image_features = model.visual_projection(image_features)

            norm = image_features.norm(p=2, dim=-1, keepdim=True)
            image_features = image_features / norm
            vector_array = _validate_unit_vector(image_features.cpu().numpy()[0].tolist())
        return {"vector": vector_array}
    except HTTPException:
        raise
    except Exception:
        raise HTTPException(status_code=500, detail="image vector extraction failed")


# ==========================================
# 4. 优雅关闭服务
# ==========================================
@app.post("/shutdown")
async def shutdown_api():
    loop = asyncio.get_running_loop()
    loop.call_later(0.05, _schedule_shutdown)
    return {"status": "success", "message": _t("shutdown_message")}


# ==========================================
# 5. 服务启动入口
# ==========================================
if __name__ == "__main__":
    if startup_args is None:
        startup_args = _parse_startup_args()
        _configure_runtime(startup_args)
    if not _auth_token:
        print(_t("token_required"), file=sys.stderr, flush=True)
        raise SystemExit(2)

    try:
        sock = _listen_socket(startup_args.host, startup_args.port)
    except OSError as exc:
        print(f"{_t('listen_fail', startup_args.host, startup_args.port)}: {exc}", file=sys.stderr, flush=True)
        raise SystemExit(1) from None
    actual_port = sock.getsockname()[1]
    print(f"LUMICHERA_LISTEN {actual_port}", flush=True)
    auth_hint = _t("auth_on")
    if _auto_load:
        print(_t("started_autoload", startup_args.host, actual_port, auth_hint, _auto_load_model_name or "<unset>"), flush=True)
    else:
        print(_t("started", startup_args.host, actual_port, auth_hint), flush=True)
    config = uvicorn.Config(
        app,
        host=startup_args.host,
        port=actual_port,
        timeout_graceful_shutdown=_SHUTDOWN_GRACEFUL_TIMEOUT_SEC,
        timeout_keep_alive=2,
    )
    _server = uvicorn.Server(config)
    try:
        _server.run(sockets=[sock])
    finally:
        sock.close()

    if _active_load_thread is not None and _active_load_thread.is_alive():
        _active_load_thread.join(timeout=0.1)
        if _active_load_thread.is_alive():
            _cancel_shutdown_watchdog()
            sys.stdout.flush()
            sys.stderr.flush()
            os._exit(0)
    _cancel_shutdown_watchdog()
