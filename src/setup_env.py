"""为图文转向量扩展包创建、升级并校验可复现的 Python 虚拟环境。

默认把虚拟环境放在扩展目录之外的持久化目录（避免主程序 Installer 升级替换扩展目录时删除 .venv，
并在 Windows 上避开 Microsoft Store Python 对 %LOCALAPPDATA% 的 MSIX 虚拟化重定向）：
  - Windows: %USERPROFILE%\\.lumichera\\venvs\\lumichera_plugin_imgtext_to_vector
  - Linux/macOS: $XDG_DATA_HOME/lumichera/venvs/lumichera_plugin_imgtext_to_vector
                 或 ~/.local/share/lumichera/venvs/lumichera_plugin_imgtext_to_vector
  - 可通过 --venv-dir 或环境变量 LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_VENV_DIR 覆盖
  - 传入 --local 可在扩展包目录内创建 <pkg_dir>/.venv（用于构建平台专用预打包 ZIP）

设备选择策略（--device / LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_TORCH_DEVICE）：
  - 默认 auto：探测 nvidia-smi 的 CUDA Driver 版本，按兼容矩阵选择最高可用 CUDA wheel：
      CUDA >= 12.9 -> cu129
      CUDA >= 12.8 -> cu128
      CUDA >= 12.6 -> cu126
      CUDA >= 12.4 -> cu124
      无 NVIDIA GPU / 驱动 < 12.4 -> cpu
    在 auto 模式下若 CUDA wheel 安装失败会自动回退到 cpu；显式指定 cu12x 时失败直接报错不静默降级。

锁与两阶段原子切换崩溃恢复：
  1. 锁文件记录持有者 PID 与时间戳；等待前先检查 PID 存活，确认已死亡的陈旧锁立即清理；
     若存在存活持有者，最多短等待（默认 15s，可用 LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_ENV_LOCK_TIMEOUT 调整）
     后明确报错退出，交由 Supervisor 退避调度，不长时间阻塞。
  2. 进入任何清理或复用前先执行 recover_interrupted_swap()：
     - 若 target 缺失但 .prev 有效，自动将 .prev 恢复为 target；
     - 若 target 与 .prev 共存，校验 target 后再决定清理 .prev 或用有效 .prev 回滚损坏的 target；
     - 严禁在完成恢复判断前直接删除 .prev。

用法示例：
  python setup_env.py                  # auto 探测设备并准备持久化 venv
  python setup_env.py --device cpu
  python setup_env.py --device cu128
  python setup_env.py --device cu129 --local
  python setup_env.py --find-links ./wheels --device cpu
  python setup_env.py --check
"""

import argparse
import ctypes
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import time
import uuid
from pathlib import Path

PKG_DIR = Path(__file__).resolve().parent
LOCAL_VENV_DIR = PKG_DIR / ".venv"
LOCK_FILE = PKG_DIR / "requirements.lock.txt"
FINGERPRINT_NAME = ".env-fingerprint.json"
TORCH_LOCK_VERSION = "2.8.0"
APP_ID = "lumichera_plugin_imgtext_to_vector"

VENV_DIR_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_VENV_DIR"
DEVICE_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_TORCH_DEVICE"
WHEEL_DIR_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_WHEEL_DIR"
LOCK_TIMEOUT_ENV = "LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_ENV_LOCK_TIMEOUT"

DEFAULT_LOCK_WAIT_SECONDS = 15.0
STALE_LOCK_MAX_AGE_SECONDS = 1800.0
CORRUPT_LOCK_GRACE_SECONDS = 1.0

SUPPORTED_PYTHON_MIN = (3, 10)
SUPPORTED_PYTHON_MAX_EXCL = (3, 14)

PYTORCH_INDEX_URLS = {
    "cpu": "https://download.pytorch.org/whl/cpu",
    "cu124": "https://download.pytorch.org/whl/cu124",
    "cu126": "https://download.pytorch.org/whl/cu126",
    "cu128": "https://download.pytorch.org/whl/cu128",
    "cu129": "https://download.pytorch.org/whl/cu129",
}

# 按优先顺序从高到低排列的 CUDA 驱动兼容矩阵：(目标 wheel 标签, 最低 CUDA Driver 主次版本)
CUDA_DRIVER_COMPAT_MATRIX: tuple[tuple[str, tuple[int, int]], ...] = (
    ("cu129", (12, 9)),
    ("cu128", (12, 8)),
    ("cu126", (12, 6)),
    ("cu124", (12, 4)),
)

VALID_DEVICE_MODES = ("auto",) + tuple(sorted(PYTORCH_INDEX_URLS.keys()))
# 兼容经典 "CUDA Version: 12.8" 与新版驱动 "CUDA UMD Version: 13.3"
_CUDA_VERSION_RE = re.compile(r"CUDA(?:\s+\w+)?\s+Version:\s*(\d+)\.(\d+)", re.IGNORECASE)
_LOCK_LINE_RE = re.compile(r"^\s*([A-Za-z0-9_.-]+)\s*==\s*([^\s#;]+)")


class EnvironmentLockBusyError(RuntimeError):
    """当前已有存活进程正在准备或升级虚拟环境。"""


def default_persistent_venv_dir() -> Path:
    override = (os.environ.get(VENV_DIR_ENV) or "").strip()
    if override:
        return Path(override).expanduser().resolve()
    if os.name == "nt":
        # 避开 %LOCALAPPDATA%：Microsoft Store (MSIX) Python 会虚拟化 %LOCALAPPDATA% 导致 venv 找不到 pyvenv.cfg
        return Path.home() / ".lumichera" / "venvs" / APP_ID
    xdg = (os.environ.get("XDG_DATA_HOME") or "").strip()
    if xdg:
        return Path(xdg) / "lumichera" / "venvs" / APP_ID
    return Path.home() / ".local" / "share" / "lumichera" / "venvs" / APP_ID


def venv_python_for(venv_dir: Path) -> Path:
    return venv_dir / ("Scripts/python.exe" if os.name == "nt" else "bin/python")


def parse_lock_requirements(lock_file: Path = LOCK_FILE) -> dict[str, str]:
    """解析 requirements.lock.txt 中的精确 pkg==version 映射（包名归一为小写）。"""
    pinned: dict[str, str] = {}
    if not lock_file.is_file():
        return pinned
    for line in lock_file.read_text(encoding="utf-8").splitlines():
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        m = _LOCK_LINE_RE.match(stripped)
        if m:
            pinned[m.group(1).lower()] = m.group(2)
    return pinned


def parse_nvidia_smi_cuda_version(output: str) -> tuple[int, int] | None:
    m = _CUDA_VERSION_RE.search(output or "")
    if not m:
        return None
    return int(m.group(1)), int(m.group(2))


def detect_cuda_driver_version() -> tuple[int, int] | None:
    """通过 nvidia-smi 检测本机驱动支持的最高 CUDA 版本；不可用时返回 None。"""
    exe = shutil.which("nvidia-smi")
    if exe is None and os.name == "nt":
        for candidate in (
            Path(os.environ.get("SystemRoot", r"C:\Windows")) / "System32" / "nvidia-smi.exe",
            Path(os.environ.get("ProgramFiles", r"C:\Program Files")) / "NVIDIA Corporation" / "NVSMI" / "nvidia-smi.exe",
        ):
            if candidate.is_file():
                exe = str(candidate)
                break
    if not exe:
        return None
    try:
        proc = subprocess.run(
            [exe],
            capture_output=True,
            text=True,
            timeout=8.0,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if proc.returncode != 0:
        return None
    return parse_nvidia_smi_cuda_version(proc.stdout or "")


def select_device_for_cuda_version(cuda_version: tuple[int, int] | None) -> str:
    if cuda_version is None:
        return "cpu"
    for tag, min_ver in CUDA_DRIVER_COMPAT_MATRIX:
        if cuda_version >= min_ver:
            return tag
    return "cpu"


def resolve_device_plan(
    cli_device: str | None = None,
    *,
    cuda_version_fn=detect_cuda_driver_version,
) -> tuple[str, bool]:
    """返回 (目标设备标签, 是否允许失败回退至 cpu)。"""
    raw = (cli_device if cli_device is not None else (os.environ.get(DEVICE_ENV) or "auto")).strip().lower()
    if not raw:
        raw = "auto"
    if raw == "auto":
        selected = select_device_for_cuda_version(cuda_version_fn())
        return selected, selected != "cpu"
    if raw not in PYTORCH_INDEX_URLS:
        raise ValueError(f"Unsupported device {raw!r}; expected one of {', '.join(VALID_DEVICE_MODES)}")
    return raw, False


def compute_env_fingerprint(device: str, lock_file: Path = LOCK_FILE) -> dict:
    raw = lock_file.read_bytes() if lock_file.is_file() else b""
    return {
        "schema": 1,
        "python": f"{sys.version_info.major}.{sys.version_info.minor}",
        "torch": TORCH_LOCK_VERSION,
        "device": device,
        "dependency_lock_sha256": hashlib.sha256(raw).hexdigest(),
    }


def read_fingerprint(venv_dir: Path) -> dict | None:
    fp_file = venv_dir / FINGERPRINT_NAME
    if not fp_file.is_file():
        return None
    try:
        return json.loads(fp_file.read_text(encoding="utf-8"))
    except Exception:
        return None


def write_fingerprint(venv_dir: Path, fp: dict) -> None:
    (venv_dir / FINGERPRINT_NAME).write_text(
        json.dumps(fp, indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )


def fingerprint_matches(venv_dir: Path, expected: dict) -> bool:
    actual = read_fingerprint(venv_dir)
    if not isinstance(actual, dict):
        return False
    return (
        actual.get("schema") == expected.get("schema")
        and actual.get("python") == expected.get("python")
        and actual.get("torch") == expected.get("torch")
        and actual.get("device") == expected.get("device")
        and actual.get("dependency_lock_sha256") == expected.get("dependency_lock_sha256")
    )


def _check_python_version() -> None:
    v = sys.version_info[:2]
    if not (SUPPORTED_PYTHON_MIN <= v < SUPPORTED_PYTHON_MAX_EXCL):
        print(
            f"Unsupported Python {sys.version_info.major}.{sys.version_info.minor}; requires Python 3.10–3.13.",
            file=sys.stderr,
            flush=True,
        )
        raise SystemExit(1)


def _run(cmd: list[str]) -> None:
    print("+", " ".join(cmd), flush=True)
    subprocess.run(cmd, check=True)


def _verify_venv(venv_dir: Path) -> bool:
    vpy = venv_python_for(venv_dir)
    if not vpy.is_file():
        return False
    proc = subprocess.run(
        [str(vpy), str(PKG_DIR / "ai.py"), "--check-env"],
        capture_output=True,
        text=True,
    )
    return proc.returncode == 0


def is_pid_alive(pid: int) -> bool:
    """跨平台检查给定 PID 对应进程是否存活，不依赖第三方包。"""
    if not isinstance(pid, int) or pid <= 0:
        return False
    if os.name == "nt":
        PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
        STILL_ACTIVE = 259
        ERROR_ACCESS_DENIED = 5
        kernel32 = ctypes.windll.kernel32
        handle = kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, pid)
        if not handle:
            err = ctypes.get_last_error() or kernel32.GetLastError()
            return err == ERROR_ACCESS_DENIED
        try:
            exit_code = ctypes.c_ulong(0)
            if not kernel32.GetExitCodeProcess(handle, ctypes.byref(exit_code)):
                return False
            return exit_code.value == STILL_ACTIVE
        finally:
            kernel32.CloseHandle(handle)
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    except OSError:
        return False


def _read_lock_info(lock_path: Path) -> tuple[int | None, str | None, str]:
    """读取锁文件信息，返回 (pid, token, raw_text)。"""
    try:
        raw = lock_path.read_text(encoding="utf-8")
    except OSError:
        return None, None, ""
    stripped = raw.strip()
    if not stripped:
        return None, None, raw
    try:
        data = json.loads(stripped)
        if isinstance(data, dict):
            pid = data.get("pid") if isinstance(data.get("pid"), int) else None
            token = data.get("token") if isinstance(data.get("token"), str) else None
            return pid, token, raw
    except ValueError:
        pass
    try:
        return int(stripped.splitlines()[0].strip()), None, raw
    except ValueError:
        return None, None, raw


def _resolve_lock_timeout(timeout: float | None) -> float:
    if timeout is not None:
        return max(0.0, float(timeout))
    raw = (os.environ.get(LOCK_TIMEOUT_ENV) or "").strip()
    if raw:
        try:
            parsed = float(raw)
            if parsed >= 0.0:
                return parsed
        except ValueError:
            pass
    return DEFAULT_LOCK_WAIT_SECONDS


def _try_reclaim_stale_lock(
    lock_path: Path,
    expected_pid: int | None,
    expected_token: str | None,
    expected_raw: str,
    *,
    pid_alive_fn=is_pid_alive,
) -> bool:
    """通过独立回收保护锁 + 重读内容比对 + 原子重命名回收陈旧锁，避免并发误删新持有者锁。"""
    reclaim_guard = lock_path.parent / f"{lock_path.name}.reclaim"
    try:
        guard_fd = os.open(str(reclaim_guard), os.O_CREAT | os.O_EXCL | os.O_RDWR)
        os.write(guard_fd, json.dumps({"pid": os.getpid(), "created_at": time.time()}).encode("utf-8"))
    except FileExistsError:
        guard_pid, _, _ = _read_lock_info(reclaim_guard)
        if guard_pid is not None and not pid_alive_fn(guard_pid):
            try:
                reclaim_guard.unlink(missing_ok=True)
            except OSError:
                pass
        return False

    try:
        cur_pid, cur_token, cur_raw = _read_lock_info(lock_path)
        if not cur_raw and not lock_path.exists():
            return False
        # 二次核验：锁标识或内容已发生变化，说明其他进程已先一步回收并建立了新锁，绝不误删
        if expected_token is not None:
            if cur_token != expected_token or cur_pid != expected_pid:
                return False
        elif cur_raw != expected_raw or cur_pid != expected_pid:
            return False

        # 二次核验：若持有者 PID 仍存活，绝不删除
        if cur_pid is not None and pid_alive_fn(cur_pid):
            return False

        stale_tmp = lock_path.parent / f"{lock_path.name}.stale.{os.getpid()}.{uuid.uuid4().hex[:8]}"
        try:
            os.replace(lock_path, stale_tmp)
        except FileNotFoundError:
            return False
        except OSError:
            return False
        try:
            stale_tmp.unlink(missing_ok=True)
        except OSError:
            pass
        return True
    finally:
        try:
            os.close(guard_fd)
        finally:
            try:
                reclaim_guard.unlink(missing_ok=True)
            except OSError:
                pass


def _acquire_dir_lock(
    lock_path: Path,
    timeout: float | None = None,
    *,
    pid_alive_fn=is_pid_alive,
    on_before_reclaim=None,
) -> tuple[int, str]:
    """获取环境目录独占锁：
    - 仅回收已确认死亡的 PID 或损坏空锁；绝不因锁龄删除仍存活持有者的锁；
    - 回收通过独立 .reclaim 保护锁 + 重读 token 比对 + 原子重命名执行，消除并发误删竞态；
    - 活跃锁短等待（默认 15s）后抛出 EnvironmentLockBusyError 交由 Supervisor 接管。
    """
    lock_path.parent.mkdir(parents=True, exist_ok=True)
    wait_sec = _resolve_lock_timeout(timeout)
    deadline = time.monotonic() + wait_sec
    last_holder_pid: int | None = None
    my_token = uuid.uuid4().hex

    while True:
        try:
            fd = os.open(str(lock_path), os.O_CREAT | os.O_EXCL | os.O_RDWR)
            payload = json.dumps({"pid": os.getpid(), "token": my_token, "created_at": time.time()}) + "\n"
            os.write(fd, payload.encode("utf-8"))
            return fd, my_token
        except FileExistsError:
            holder_pid, holder_token, holder_raw = _read_lock_info(lock_path)
            last_holder_pid = holder_pid
            try:
                age = time.time() - lock_path.stat().st_mtime
            except OSError:
                continue

            stale_reason = ""
            if holder_pid is not None:
                if not pid_alive_fn(holder_pid):
                    stale_reason = f"dead PID {holder_pid}"
                # 注意：只要持有者 PID 仍存活，无论持锁时间多久均不视作过期，防止慢网速安装被破坏互斥
            elif age >= CORRUPT_LOCK_GRACE_SECONDS:
                stale_reason = "corrupt/empty lock file"

            if stale_reason:
                if on_before_reclaim is not None:
                    on_before_reclaim()
                reclaimed = _try_reclaim_stale_lock(
                    lock_path,
                    holder_pid,
                    holder_token,
                    holder_raw,
                    pid_alive_fn=pid_alive_fn,
                )
                if reclaimed:
                    print(f"Removing stale environment lock {lock_path} ({stale_reason})", file=sys.stderr, flush=True)
                    continue

            if time.monotonic() >= deadline:
                holder_desc = f"PID {last_holder_pid}" if last_holder_pid is not None else "another process"
                raise EnvironmentLockBusyError(
                    f"Environment setup lock {lock_path} is held by active {holder_desc}; "
                    f"waited {wait_sec:.1f}s. Let Supervisor retry later."
                )
            time.sleep(min(0.05, max(0.01, deadline - time.monotonic())))


def _release_dir_lock(fd: int, lock_path: Path, my_token: str) -> None:
    try:
        os.close(fd)
    finally:
        cur_pid, cur_token, _ = _read_lock_info(lock_path)
        if cur_token == my_token and cur_pid == os.getpid():
            try:
                lock_path.unlink(missing_ok=True)
            except OSError:
                pass


def _swap_paths(target_dir: Path) -> tuple[Path, Path, Path]:
    target_dir = target_dir.resolve()
    lock_path = target_dir.parent / f".{target_dir.name}.lock"
    staging_dir = target_dir.parent / f".{target_dir.name}.staging"
    backup_dir = target_dir.parent / f".{target_dir.name}.prev"
    return lock_path, staging_dir, backup_dir


def recover_interrupted_swap(
    target_dir: Path,
    *,
    verify_fn=_verify_venv,
    expected_fp: dict | None = None,
) -> str:
    """恢复两阶段目录切换中因进程崩溃遗留的状态，严禁在恢复判断前直接删除 .prev。

    返回恢复结果标记：'clean' | 'restored_from_prev' | 'promoted_from_staging' | 'cleaned_prev'
    """
    target_dir = target_dir.resolve()
    _, staging_dir, backup_dir = _swap_paths(target_dir)

    target_exists = target_dir.exists()
    backup_exists = backup_dir.exists()
    staging_exists = staging_dir.exists()

    if not backup_exists:
        return "clean"

    if not target_exists:
        # 崩溃窗口：target -> .prev 已完成，但 .staging -> target 尚未完成
        if verify_fn(backup_dir):
            print(f"Recovering interrupted venv swap: restoring {backup_dir} -> {target_dir}", file=sys.stderr, flush=True)
            os.replace(backup_dir, target_dir)
            if staging_exists:
                shutil.rmtree(staging_dir, ignore_errors=True)
            return "restored_from_prev"
        if staging_exists and verify_fn(staging_dir):
            if expected_fp is None or fingerprint_matches(staging_dir, expected_fp):
                print(f"Recovering interrupted venv swap: promoting {staging_dir} -> {target_dir}", file=sys.stderr, flush=True)
                os.replace(staging_dir, target_dir)
                shutil.rmtree(backup_dir, ignore_errors=True)
                return "promoted_from_staging"
        shutil.rmtree(backup_dir, ignore_errors=True)
        return "cleaned_prev"

    # target 与 .prev 共存：先验证 target 是否可用，再决定保留 target 还是回滚 .prev
    if verify_fn(target_dir):
        shutil.rmtree(backup_dir, ignore_errors=True)
        return "cleaned_prev"

    if verify_fn(backup_dir):
        print(f"Target venv {target_dir} is invalid; restoring healthy backup {backup_dir}", file=sys.stderr, flush=True)
        broken_dir = target_dir.parent / f".{target_dir.name}.broken.{os.getpid()}"
        if broken_dir.exists():
            shutil.rmtree(broken_dir, ignore_errors=True)
        os.replace(target_dir, broken_dir)
        os.replace(backup_dir, target_dir)
        shutil.rmtree(broken_dir, ignore_errors=True)
        return "restored_from_prev"

    shutil.rmtree(backup_dir, ignore_errors=True)
    return "cleaned_prev"


def _install_into_staging(staging_dir: Path, *, device: str, find_links: str) -> None:
    _run([sys.executable, "-m", "venv", str(staging_dir)])
    vpy = venv_python_for(staging_dir)
    pip_base = [str(vpy), "-m", "pip", "install"]
    if find_links:
        _run([*pip_base, "--no-index", "--find-links", find_links, f"torch=={TORCH_LOCK_VERSION}"])
        _run([*pip_base, "--no-index", "--find-links", find_links, "-r", str(LOCK_FILE)])
    else:
        _run([*pip_base, "--upgrade", "pip"])
        _run([*pip_base, f"torch=={TORCH_LOCK_VERSION}", "--index-url", PYTORCH_INDEX_URLS[device]])
        _run([*pip_base, "-r", str(LOCK_FILE)])
    _run([str(vpy), str(PKG_DIR / "ai.py"), "--check-env"])


def provision_venv_atomic(
    target_dir: Path,
    *,
    device: str = "auto",
    find_links: str = "",
    force: bool = False,
    lock_timeout: float | None = None,
    installer=_install_into_staging,
    verify_fn=_verify_venv,
    pid_alive_fn=is_pid_alive,
    cuda_version_fn=detect_cuda_driver_version,
) -> Path:
    """带 PID 陈旧锁清理、崩溃恢复、暂存构建、验收与回滚的原子环境创建/升级。"""
    target_dir = target_dir.resolve()
    resolved_device, allow_cpu_fallback = resolve_device_plan(device, cuda_version_fn=cuda_version_fn)
    expected_fp = compute_env_fingerprint(resolved_device)
    lock_path, staging_dir, backup_dir = _swap_paths(target_dir)

    fd, lock_token = _acquire_dir_lock(lock_path, timeout=lock_timeout, pid_alive_fn=pid_alive_fn)
    try:
        # 1. 先恢复任何中断的两阶段目录切换，绝不在恢复前删除 .prev
        recover_interrupted_swap(target_dir, verify_fn=verify_fn, expected_fp=expected_fp)

        # 2. 若恢复后目标环境已可用且指纹匹配，则直接复用
        if not force and target_dir.is_dir() and fingerprint_matches(target_dir, expected_fp):
            if verify_fn(target_dir):
                return target_dir

        if staging_dir.exists():
            shutil.rmtree(staging_dir, ignore_errors=True)

        target_dir.parent.mkdir(parents=True, exist_ok=True)
        active_device = resolved_device
        active_fp = expected_fp

        try:
            installer(staging_dir, device=active_device, find_links=find_links)
            write_fingerprint(staging_dir, active_fp)
        except Exception as first_err:
            if staging_dir.exists():
                shutil.rmtree(staging_dir, ignore_errors=True)
            if not allow_cpu_fallback:
                raise
            print(
                f"Auto-selected CUDA device {active_device!r} setup failed ({first_err}); falling back to 'cpu'",
                file=sys.stderr,
                flush=True,
            )
            active_device = "cpu"
            active_fp = compute_env_fingerprint(active_device)
            try:
                installer(staging_dir, device=active_device, find_links=find_links)
                write_fingerprint(staging_dir, active_fp)
            except Exception:
                if staging_dir.exists():
                    shutil.rmtree(staging_dir, ignore_errors=True)
                raise

        had_previous = target_dir.exists()
        try:
            if had_previous:
                os.replace(target_dir, backup_dir)
            os.replace(staging_dir, target_dir)
        except Exception:
            if not target_dir.exists() and backup_dir.exists():
                try:
                    os.replace(backup_dir, target_dir)
                except OSError:
                    pass
            if staging_dir.exists():
                shutil.rmtree(staging_dir, ignore_errors=True)
            raise
        finally:
            if target_dir.exists() and backup_dir.exists():
                shutil.rmtree(backup_dir, ignore_errors=True)
        return target_dir
    finally:
        _release_dir_lock(fd, lock_path, lock_token)


def main(argv: list[str] | None = None) -> int:
    _check_python_version()
    parser = argparse.ArgumentParser(description="Prepare reproducible .venv for lumichera_plugin_imgtext_to_vector extension")
    parser.add_argument(
        "--device",
        choices=list(VALID_DEVICE_MODES),
        default=None,
        help=f"Target PyTorch wheel variant (overrides {DEVICE_ENV}; default: auto)",
    )
    parser.add_argument(
        "--find-links",
        default=None,
        help=f"Optional local wheel directory for offline installation (overrides {WHEEL_DIR_ENV})",
    )
    parser.add_argument(
        "--venv-dir",
        default="",
        help=f"Explicit virtual environment directory (overrides {VENV_DIR_ENV})",
    )
    parser.add_argument(
        "--local",
        action="store_true",
        help="Install into package-local <pkg_dir>/.venv instead of persistent external venv directory",
    )
    parser.add_argument(
        "--force",
        action="store_true",
        help="Rebuild virtual environment even if lock fingerprint matches",
    )
    parser.add_argument(
        "--check",
        action="store_true",
        help="Only verify the active environment using ai.py --check-env",
    )
    args = parser.parse_args(argv)

    if args.venv_dir:
        target_dir = Path(args.venv_dir).expanduser().resolve()
    elif args.local:
        target_dir = LOCAL_VENV_DIR
    else:
        target_dir = default_persistent_venv_dir()

    if args.check:
        recover_interrupted_swap(target_dir)
        candidates = [venv_python_for(LOCAL_VENV_DIR), venv_python_for(target_dir)]
        target_py = next((str(p) for p in candidates if p.is_file()), sys.executable)
        _run([target_py, str(PKG_DIR / "ai.py"), "--check-env"])
        return 0

    device_arg = args.device if args.device is not None else (os.environ.get(DEVICE_ENV) or "auto")
    find_links = args.find_links if args.find_links is not None else (os.environ.get(WHEEL_DIR_ENV) or "").strip()
    provision_venv_atomic(target_dir, device=device_arg, find_links=find_links, force=args.force)
    print(f"ENV_READY {target_dir}", flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
