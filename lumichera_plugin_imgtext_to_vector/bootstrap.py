"""受控、自包含的托管模式启动器（仅依赖 Python 标准库）。

职责：
  1. 启动前先对持久化 venv 执行两阶段目录切换崩溃恢复（recover_interrupted_swap），
     避免上次升级在两次 os.replace() 之间崩溃导致丢失可用旧环境；
  2. 按优先级定位可用且严格符合锁定版本的 Python 运行环境（包内 .venv、外置持久化 venv
     与系统 Python 统一执行指纹 / 精确包版本 / Torch 设备类型校验，杜绝任何过期或篡改环境绕过）：
     (a) 扩展包内置 .venv（必须包含有效 .env-fingerprint.json 且通过精确版本与 Torch 类型校验）；
     (b) 扩展目录之外的持久化 venv（指纹匹配且通过精确版本与 Torch 类型校验）；
     (c) 当前解释器（仅在未开启 LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_FORCE_VENV=1，且所有锁定依赖精确版本
         及 Torch 主版本/设备类型均与 requirements.lock.txt + 目标设备一致时才复用）；
  3. 若上述环境均不满足，在受控条件下调用 setup_env.provision_venv_atomic() 创建/升级持久化 venv
     （默认 auto 按 CUDA 驱动兼容矩阵选择 cu129/cu128/cu126/cu124 或 cpu，失败自动回退 cpu；
      可通过 LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AUTO_BOOTSTRAP=0 关闭自动安装）；
  4. 透明转发全部 CLI 参数、信号、stdout/stderr 与退出码给 ai.py。
"""

import importlib.metadata
import importlib.util
import json
import os
import signal
import subprocess
import sys
from pathlib import Path

PKG_DIR = Path(__file__).resolve().parent
if str(PKG_DIR) not in sys.path:
    sys.path.insert(0, str(PKG_DIR))

import setup_env  # noqa: E402

AUTO_BOOTSTRAP_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AUTO_BOOTSTRAP"
FORCE_VENV_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_FORCE_VENV"
_BOOTSTRAPPED_ENV = "_LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_BOOTSTRAPPED"

_REQUIRED_MODULES = (
    "torch",
    "transformers",
    "fastapi",
    "uvicorn",
    "pydantic",
    "PIL",
    "pillow_avif",
)


def _auto_bootstrap_enabled() -> bool:
    raw = (os.environ.get(AUTO_BOOTSTRAP_ENV) or "1").strip().lower()
    return raw not in ("0", "false", "no", "off")


def _force_venv_enabled() -> bool:
    raw = (os.environ.get(FORCE_VENV_ENV) or "").strip().lower()
    return raw in ("1", "true", "yes", "on")


def _torch_version_matches(installed_torch: str, expected_device: str) -> bool:
    """校验 torch 主版本及 wheel 设备标签是否与目标设备匹配。"""
    base, sep, local = installed_torch.partition("+")
    if base != setup_env.TORCH_LOCK_VERSION:
        return False
    local_lower = local.lower()
    if expected_device == "cpu":
        return (not sep) or local_lower == "cpu"
    return local_lower == expected_device.lower()


def _env_info_matches_lock(info: dict, expected_device: str, lock_file: Path) -> bool:
    """校验 ai.py --check-env 输出的 JSON 是否与锁定版本及目标 Torch 设备一致。"""
    if not isinstance(info, dict) or info.get("status") != "ok":
        return False
    torch_ver = info.get("torch")
    if not isinstance(torch_ver, str) or not _torch_version_matches(torch_ver, expected_device):
        return False
    packages = info.get("packages")
    if not isinstance(packages, dict):
        return False
    normalized_pkgs = {str(k).lower(): str(v) for k, v in packages.items()}
    pinned = setup_env.parse_lock_requirements(lock_file)
    if not pinned:
        return False
    for pkg_name, want_ver in pinned.items():
        if normalized_pkgs.get(pkg_name) != want_ver:
            return False
    return True


def _current_python_matches_lock(
    expected_device: str,
    lock_file: Path = setup_env.LOCK_FILE,
    *,
    version_fn=importlib.metadata.version,
    find_spec_fn=importlib.util.find_spec,
) -> bool:
    """严格校验当前解释器：所有模块可导入、requirements.lock.txt 精确版本一致且 torch 设备类型匹配。"""
    if any(find_spec_fn(mod) is None for mod in _REQUIRED_MODULES):
        return False
    try:
        installed_torch = version_fn("torch")
    except importlib.metadata.PackageNotFoundError:
        return False
    if not _torch_version_matches(installed_torch, expected_device):
        return False

    pinned = setup_env.parse_lock_requirements(lock_file)
    if not pinned:
        return False
    for pkg_name, want_ver in pinned.items():
        try:
            got_ver = version_fn(pkg_name)
        except importlib.metadata.PackageNotFoundError:
            return False
        if got_ver != want_ver:
            return False
    return True


def _probe_python_env(python_exe: Path) -> dict | None:
    """运行目标解释器的 ai.py --check-env 并解析返回的精确环境信息 JSON。"""
    if not python_exe.is_file():
        return None
    proc = subprocess.run(
        [str(python_exe), str(PKG_DIR / "ai.py"), "--check-env"],
        capture_output=True,
        text=True,
    )
    if proc.returncode != 0:
        return None
    try:
        return json.loads((proc.stdout or "").strip())
    except ValueError:
        return None


def _python_check_env(python_exe: Path) -> bool:
    info = _probe_python_env(python_exe)
    return isinstance(info, dict) and info.get("status") == "ok"


def _verify_venv_strict(
    venv_dir: Path,
    *,
    expected_device: str,
    allow_cpu_fallback: bool,
    lock_file: Path,
    probe_fn=_probe_python_env,
) -> Path | None:
    """对任意 venv（包内 .venv 或外置持久化 venv）统一执行指纹 + 精确锁定版本 + Torch 类型验收。"""
    py = setup_env.venv_python_for(venv_dir)
    if not py.is_file():
        return None

    candidate_devices = [expected_device]
    if allow_cpu_fallback and expected_device != "cpu":
        candidate_devices.append("cpu")

    matched_device: str | None = None
    for dev in candidate_devices:
        fp = setup_env.compute_env_fingerprint(dev, lock_file=lock_file)
        if setup_env.fingerprint_matches(venv_dir, fp):
            matched_device = dev
            break
    if matched_device is None:
        return None

    info = probe_fn(py)
    if info is None or not _env_info_matches_lock(info, matched_device, lock_file):
        return None
    return py


def resolve_target_python(
    *,
    pkg_dir: Path = PKG_DIR,
    persistent_venv_dir: Path | None = None,
    device: str | None = None,
    find_links: str | None = None,
    auto_bootstrap: bool | None = None,
    force_venv: bool | None = None,
    current_matches_lock_fn=_current_python_matches_lock,
    probe_fn=_probe_python_env,
    provision_fn=setup_env.provision_venv_atomic,
    cuda_version_fn=setup_env.detect_cuda_driver_version,
) -> Path:
    setup_env._check_python_version()
    raw_device = device if device is not None else (os.environ.get(setup_env.DEVICE_ENV) or "auto")
    resolved_device, allow_cpu_fallback = setup_env.resolve_device_plan(raw_device, cuda_version_fn=cuda_version_fn)
    wheels = find_links if find_links is not None else (os.environ.get(setup_env.WHEEL_DIR_ENV) or "").strip()
    allow_bootstrap = _auto_bootstrap_enabled() if auto_bootstrap is None else auto_bootstrap
    prefer_venv = _force_venv_enabled() if force_venv is None else force_venv
    lock_file = pkg_dir / "requirements.lock.txt"

    # 1. 优先检查扩展包内置 .venv，但必须严格通过指纹 + 锁定版本 + Torch 设备类型校验
    local_venv = pkg_dir / ".venv"
    if local_venv.is_dir():
        local_py = _verify_venv_strict(
            local_venv,
            expected_device=resolved_device,
            allow_cpu_fallback=allow_cpu_fallback,
            lock_file=lock_file,
            probe_fn=probe_fn,
        )
        if local_py is not None:
            return local_py
        print(
            f"Ignoring package-local venv {local_venv}: missing/mismatched fingerprint, locked versions, or device ({resolved_device})",
            file=sys.stderr,
            flush=True,
        )

    # 2. 对外置持久化 venv 先执行崩溃恢复判断，再执行与包内相同的严格指纹 + 锁定版本验收
    ext_venv = persistent_venv_dir.resolve() if persistent_venv_dir is not None else setup_env.default_persistent_venv_dir()
    expected_fp = setup_env.compute_env_fingerprint(resolved_device, lock_file=lock_file)
    setup_env.recover_interrupted_swap(
        ext_venv,
        verify_fn=lambda d: _verify_venv_strict(
            d,
            expected_device=resolved_device,
            allow_cpu_fallback=allow_cpu_fallback,
            lock_file=lock_file,
            probe_fn=probe_fn,
        )
        is not None,
        expected_fp=expected_fp,
    )
    ext_py = _verify_venv_strict(
        ext_venv,
        expected_device=resolved_device,
        allow_cpu_fallback=allow_cpu_fallback,
        lock_file=lock_file,
        probe_fn=probe_fn,
    )
    if ext_py is not None:
        return ext_py

    # 3. 未强制隔离时，仅当当前解释器精确匹配锁文件与目标设备 Torch 类型才复用
    if not prefer_venv and current_matches_lock_fn(resolved_device, lock_file):
        return Path(sys.executable)

    # 4. 受控自动准备/升级持久化 venv
    if not allow_bootstrap:
        raise RuntimeError(
            "Python environment does not match locked dependencies and auto-bootstrap is disabled "
            f"({AUTO_BOOTSTRAP_ENV}=0). Run: python {pkg_dir / 'setup_env.py'} --device {resolved_device}"
        )

    print(
        f"Bootstrapping reproducible Python environment at {ext_venv} (requested={raw_device}, target={resolved_device})...",
        flush=True,
    )
    ready_dir = provision_fn(ext_venv, device=raw_device, find_links=wheels)
    ready_py = setup_env.venv_python_for(ready_dir)
    if not ready_py.is_file():
        raise RuntimeError(f"Provisioned venv missing python executable: {ready_py}")
    return ready_py


def _exec_ai(target_python: Path, argv: list[str]) -> int:
    ai_script = PKG_DIR / "ai.py"
    cmd = [str(target_python), str(ai_script), *argv]
    env = os.environ.copy()
    env[_BOOTSTRAPPED_ENV] = "1"
    env["_LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_VENV_ACTIVE"] = "1"

    if os.name != "nt":
        os.execve(str(target_python), cmd, env)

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
    return proc.wait()


def main(argv: list[str] | None = None) -> int:
    args = list(sys.argv[1:] if argv is None else argv)
    try:
        target_py = resolve_target_python()
    except SystemExit as e:
        return int(e.code) if isinstance(e.code, int) else 1
    except Exception as e:
        print(f"Bootstrap failed: {e}", file=sys.stderr, flush=True)
        return 1
    return _exec_ai(target_py, args)


if __name__ == "__main__":
    raise SystemExit(main())
