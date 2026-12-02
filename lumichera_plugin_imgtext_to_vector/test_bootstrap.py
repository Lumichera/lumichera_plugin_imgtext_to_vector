import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
from pathlib import Path

PKG_DIR = Path(__file__).resolve().parent
if str(PKG_DIR) not in sys.path:
    sys.path.insert(0, str(PKG_DIR))

import bootstrap  # noqa: E402
import setup_env  # noqa: E402


def _create_fake_venv(venv_dir: Path, marker: str) -> Path:
    py = setup_env.venv_python_for(venv_dir)
    py.parent.mkdir(parents=True, exist_ok=True)
    py.write_text(f"# fake python {marker}\n", encoding="utf-8")
    (venv_dir / "marker.txt").write_text(marker, encoding="utf-8")
    return py


def _fake_verify(venv_dir: Path) -> bool:
    return setup_env.venv_python_for(venv_dir).is_file() and (venv_dir / "marker.txt").is_file()


def _valid_probe_info(device: str = "cpu", lock_file: Path = PKG_DIR / "requirements.lock.txt", overrides: dict | None = None) -> dict:
    pinned = setup_env.parse_lock_requirements(lock_file)
    torch_ver = f"{setup_env.TORCH_LOCK_VERSION}+cpu" if device == "cpu" else f"{setup_env.TORCH_LOCK_VERSION}+{device}"
    pkgs = {"torch": torch_ver, **pinned}
    if overrides:
        if "torch" in overrides:
            torch_ver = overrides["torch"]
        pkgs.update(overrides)
    return {
        "status": "ok",
        "python": f"{sys.version_info.major}.{sys.version_info.minor}.{sys.version_info.micro}",
        "torch": torch_ver,
        "cuda_available": device != "cpu",
        "packages": pkgs,
    }


def _spawn_dead_pid() -> int:
    proc = subprocess.Popen([sys.executable, "-c", "pass"])
    pid = proc.pid
    proc.wait(timeout=10)
    return pid


class TestPersistentVenvAndBootstrap(unittest.TestCase):
    def test_atomic_provision_creates_and_reuses_matching_fingerprint(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "venv"
            calls = []

            def fake_installer(staging_dir: Path, *, device: str, find_links: str):
                calls.append((device, find_links))
                _create_fake_venv(staging_dir, "v1")

            out1 = setup_env.provision_venv_atomic(
                target, device="cpu", installer=fake_installer, verify_fn=_fake_verify
            )
            self.assertEqual(out1, target.resolve())
            self.assertEqual(len(calls), 1)
            self.assertEqual((target / "marker.txt").read_text(encoding="utf-8"), "v1")
            self.assertTrue((target / setup_env.FINGERPRINT_NAME).is_file())

            out2 = setup_env.provision_venv_atomic(
                target, device="cpu", installer=fake_installer, verify_fn=_fake_verify
            )
            self.assertEqual(out2, target.resolve())
            self.assertEqual(len(calls), 1)

    def test_atomic_upgrade_swaps_and_cleans_staging_and_backup(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            target = root / "venv"
            _create_fake_venv(target, "v1")

            setup_env.provision_venv_atomic(
                target,
                device="cpu",
                force=True,
                installer=lambda d, *, device, find_links: _create_fake_venv(d, "v2"),
                verify_fn=_fake_verify,
            )
            self.assertEqual((target / "marker.txt").read_text(encoding="utf-8"), "v2")
            self.assertFalse((root / ".venv.staging").exists())
            self.assertFalse((root / ".venv.prev").exists())

    def test_atomic_upgrade_failure_preserves_existing_venv(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            target = root / "venv"
            _create_fake_venv(target, "v1-good")

            def failing_installer(staging_dir: Path, *, device: str, find_links: str):
                _create_fake_venv(staging_dir, "v2-broken")
                raise RuntimeError("pip install failed")

            with self.assertRaisesRegex(RuntimeError, "pip install failed"):
                setup_env.provision_venv_atomic(
                    target, device="cpu", force=True, installer=failing_installer, verify_fn=_fake_verify
                )

            self.assertEqual((target / "marker.txt").read_text(encoding="utf-8"), "v1-good")
            self.assertFalse((root / ".venv.staging").exists())
            self.assertFalse((root / ".venv.prev").exists())

    def test_stale_lock_from_dead_pid_recovered_immediately(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            target = root / "venv"
            lock_path = root / ".venv.lock"

            dead_pid = _spawn_dead_pid()
            self.assertFalse(setup_env.is_pid_alive(dead_pid))
            lock_path.write_text(
                json.dumps({"pid": dead_pid, "token": "dead-tok-0", "created_at": time.time()}),
                encoding="utf-8",
            )

            t0 = time.monotonic()
            setup_env.provision_venv_atomic(
                target,
                device="cpu",
                lock_timeout=5.0,
                installer=lambda d, *, device, find_links: _create_fake_venv(d, "recovered"),
                verify_fn=_fake_verify,
            )
            self.assertLess(time.monotonic() - t0, 2.0)
            self.assertEqual((target / "marker.txt").read_text(encoding="utf-8"), "recovered")
            self.assertFalse(lock_path.exists())

    def test_active_lock_from_live_pid_fails_fast_with_clear_error(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            target = root / "venv"
            lock_path = root / ".venv.lock"
            live_pid = os.getpid()
            lock_path.write_text(
                json.dumps({"pid": live_pid, "token": "live-tok-1", "created_at": time.time()}),
                encoding="utf-8",
            )

            t0 = time.monotonic()
            with self.assertRaises(setup_env.EnvironmentLockBusyError) as ctx:
                setup_env.provision_venv_atomic(
                    target,
                    device="cpu",
                    lock_timeout=0.2,
                    installer=lambda d, *, device, find_links: _create_fake_venv(d, "never"),
                    verify_fn=_fake_verify,
                )
            self.assertLess(time.monotonic() - t0, 2.0)
            self.assertIn(str(live_pid), str(ctx.exception))
            self.assertTrue(lock_path.exists())

    def test_live_pid_lock_older_than_1800s_is_never_deleted(self):
        """活跃进程持锁超过 1800 秒（慢速网络安装）时绝不能因年龄被误删，应快速报错交由 Supervisor 接管。"""
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            target = root / "venv"
            lock_path = root / ".venv.lock"
            live_pid = os.getpid()
            old_ts = time.time() - 7200  # 2 小时前
            lock_path.write_text(
                json.dumps({"pid": live_pid, "token": "long-live-tok", "created_at": old_ts}),
                encoding="utf-8",
            )
            os.utime(lock_path, (old_ts, old_ts))

            with self.assertRaises(setup_env.EnvironmentLockBusyError):
                setup_env.provision_venv_atomic(
                    target,
                    device="cpu",
                    lock_timeout=0.2,
                    installer=lambda d, *, device, find_links: _create_fake_venv(d, "never"),
                    verify_fn=_fake_verify,
                )

            # 原活跃锁必须丝毫未动
            pid_after, tok_after, _ = setup_env._read_lock_info(lock_path)
            self.assertEqual(pid_after, live_pid)
            self.assertEqual(tok_after, "long-live-tok")

    def test_concurrent_stale_lock_reclamation_never_deletes_new_holders_lock(self):
        """模拟进程 A 读到陈旧锁尚未回收时，进程 B 先回收旧锁并建立新活跃锁，A 绝不得误删 B 的新锁。"""
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            lock_path = root / ".venv.lock"
            dead_pid = _spawn_dead_pid()
            live_pid = os.getpid()
            lock_path.write_text(
                json.dumps({"pid": dead_pid, "token": "old-dead-tok", "created_at": time.time()}),
                encoding="utf-8",
            )

            swapped_by_b = {"done": False}

            def simulate_process_b_reclaiming_first():
                if not swapped_by_b["done"]:
                    swapped_by_b["done"] = True
                    # 进程 B 先一步把死锁替换成了自己的新活跃锁
                    lock_path.write_text(
                        json.dumps({"pid": live_pid, "token": "process-b-live-tok", "created_at": time.time()}),
                        encoding="utf-8",
                    )

            with self.assertRaises(setup_env.EnvironmentLockBusyError):
                setup_env._acquire_dir_lock(
                    lock_path,
                    timeout=0.2,
                    on_before_reclaim=simulate_process_b_reclaiming_first,
                )

            # 进程 B 的新锁必须完好保留，未被 A 误删
            pid_after, tok_after, _ = setup_env._read_lock_info(lock_path)
            self.assertEqual(pid_after, live_pid)
            self.assertEqual(tok_after, "process-b-live-tok")

    def test_two_threads_racing_stale_lock_maintain_mutual_exclusion(self):
        """两个并发调用者同时回收同一陈旧锁，只有一个成功持锁，另一个快速报 EnvironmentLockBusyError。"""
        with tempfile.TemporaryDirectory() as tmp:
            lock_path = Path(tmp) / ".venv.lock"
            dead_pid = _spawn_dead_pid()
            lock_path.write_text(
                json.dumps({"pid": dead_pid, "token": "race-dead-tok", "created_at": time.time()}),
                encoding="utf-8",
            )

            barrier = threading.Barrier(2)
            hold_event = threading.Event()
            results = []
            results_lock = threading.Lock()

            def worker(idx: int):
                barrier.wait()
                try:
                    fd, tok = setup_env._acquire_dir_lock(lock_path, timeout=0.25)
                except setup_env.EnvironmentLockBusyError:
                    with results_lock:
                        results.append(("busy", idx))
                    return
                with results_lock:
                    results.append(("acquired", idx))
                hold_event.wait(timeout=0.6)
                setup_env._release_dir_lock(fd, lock_path, tok)

            t1 = threading.Thread(target=worker, args=(1,))
            t2 = threading.Thread(target=worker, args=(2,))
            t1.start()
            t2.start()
            t1.join(timeout=5.0)
            t2.join(timeout=5.0)

            kinds = sorted(r[0] for r in results)
            self.assertEqual(kinds, ["acquired", "busy"], f"unexpected race results: {results}")
            self.assertFalse(lock_path.exists())

    def test_crash_between_two_replaces_restores_prev_without_deleting_it(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            pkg_dir = root / "pkg"
            pkg_dir.mkdir()
            shutil.copy2(PKG_DIR / "requirements.lock.txt", pkg_dir / "requirements.lock.txt")

            target = root / "venv"
            backup = root / ".venv.prev"
            staging = root / ".venv.staging"
            _create_fake_venv(backup, "healthy-prev")
            fp = setup_env.compute_env_fingerprint("cpu", lock_file=pkg_dir / "requirements.lock.txt")
            setup_env.write_fingerprint(backup, fp)
            staging.mkdir()
            (staging / "partial.tmp").write_text("incomplete", encoding="utf-8")

            resolved = bootstrap.resolve_target_python(
                pkg_dir=pkg_dir,
                persistent_venv_dir=target,
                device="cpu",
                force_venv=True,
                current_matches_lock_fn=lambda _d, _l: False,
                probe_fn=lambda p: _valid_probe_info("cpu", pkg_dir / "requirements.lock.txt")
                if p.is_file() and (p.parent.parent / "marker.txt").is_file()
                else None,
                provision_fn=lambda *_a, **_kw: (_ for _ in ()).throw(AssertionError("should not reinstall")),
            )
            self.assertEqual(resolved, setup_env.venv_python_for(target.resolve()))
            self.assertEqual((target / "marker.txt").read_text(encoding="utf-8"), "healthy-prev")
            self.assertFalse(backup.exists())
            self.assertFalse(staging.exists())

    def test_crash_leaving_corrupt_target_and_valid_prev_restores_prev(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            target = root / "venv"
            backup = root / ".venv.prev"
            target.mkdir()
            _create_fake_venv(backup, "prev-healthy")

            action = setup_env.recover_interrupted_swap(target, verify_fn=_fake_verify)
            self.assertEqual(action, "restored_from_prev")
            self.assertEqual((target / "marker.txt").read_text(encoding="utf-8"), "prev-healthy")
            self.assertFalse(backup.exists())

    def test_crash_after_second_replace_keeps_valid_target_and_cleans_prev(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            target = root / "venv"
            backup = root / ".venv.prev"
            _create_fake_venv(target, "new-healthy")
            _create_fake_venv(backup, "old-prev")

            action = setup_env.recover_interrupted_swap(target, verify_fn=_fake_verify)
            self.assertEqual(action, "cleaned_prev")
            self.assertEqual((target / "marker.txt").read_text(encoding="utf-8"), "new-healthy")
            self.assertFalse(backup.exists())

    def test_local_venv_validation_rejects_missing_stale_wrong_device_and_tampered(self):
        """包内 .venv 若缺少指纹、指纹过期、设备不匹配或包版本被篡改，绝不得静默复用。"""
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            pkg_dir = root / "pkg"
            pkg_dir.mkdir()
            lock_file = pkg_dir / "requirements.lock.txt"
            shutil.copy2(PKG_DIR / "requirements.lock.txt", lock_file)
            local_venv = pkg_dir / ".venv"
            local_py = _create_fake_venv(local_venv, "local-venv")
            ext_venv = root / "ext_venv"

            def _try_resolve(device: str, probe_info: dict):
                provisioned = []

                def fake_provision(target: Path, *, device: str, find_links: str):
                    provisioned.append(target)
                    _create_fake_venv(target, "ext-new")
                    return target

                resolved = bootstrap.resolve_target_python(
                    pkg_dir=pkg_dir,
                    persistent_venv_dir=ext_venv,
                    device=device,
                    auto_bootstrap=True,
                    force_venv=True,
                    current_matches_lock_fn=lambda _d, _l: False,
                    probe_fn=lambda p: probe_info if p == local_py else None,
                    provision_fn=fake_provision,
                )
                return resolved, provisioned

            # 1) 缺失 .env-fingerprint.json -> 拒绝，转向准备外置 venv
            resolved, prov = _try_resolve("cpu", _valid_probe_info("cpu", lock_file))
            self.assertEqual(len(prov), 1)
            self.assertNotEqual(resolved, local_py)

            # 2) 指纹过期（dependency_lock_sha256 不一致）-> 拒绝
            stale_fp = setup_env.compute_env_fingerprint("cpu", lock_file=lock_file)
            stale_fp["dependency_lock_sha256"] = "0" * 64
            setup_env.write_fingerprint(local_venv, stale_fp)
            resolved, prov = _try_resolve("cpu", _valid_probe_info("cpu", lock_file))
            self.assertEqual(len(prov), 1)
            self.assertNotEqual(resolved, local_py)

            # 3) 设备类型不匹配（包内 cu124，目标 cu129）-> 拒绝
            wrong_dev_fp = setup_env.compute_env_fingerprint("cu124", lock_file=lock_file)
            setup_env.write_fingerprint(local_venv, wrong_dev_fp)
            resolved, prov = _try_resolve("cu129", _valid_probe_info("cu124", lock_file))
            self.assertEqual(len(prov), 1)
            self.assertNotEqual(resolved, local_py)

            # 4) 指纹看似合法但内部 transformers 版本被篡改 -> 拒绝
            valid_fp = setup_env.compute_env_fingerprint("cu129", lock_file=lock_file)
            setup_env.write_fingerprint(local_venv, valid_fp)
            tampered_info = _valid_probe_info("cu129", lock_file, {"transformers": "4.38.0"})
            resolved, prov = _try_resolve("cu129", tampered_info)
            self.assertEqual(len(prov), 1)
            self.assertNotEqual(resolved, local_py)

            # 5) 指纹看似合法但内部 torch wheel 类型被篡改 -> 拒绝
            wrong_torch_info = _valid_probe_info("cu129", lock_file, {"torch": "2.8.0+cpu"})
            resolved, prov = _try_resolve("cu129", wrong_torch_info)
            self.assertEqual(len(prov), 1)
            self.assertNotEqual(resolved, local_py)

            # 6) 指纹、精确包版本与 Torch 设备类型完全匹配 -> 正常复用包内 .venv
            resolved, prov = _try_resolve("cu129", _valid_probe_info("cu129", lock_file))
            self.assertEqual(len(prov), 0)
            self.assertEqual(resolved, local_py)

    def test_system_python_exact_lock_and_torch_flavor_verification(self):
        pinned = setup_env.parse_lock_requirements(PKG_DIR / "requirements.lock.txt")
        self.assertGreater(len(pinned), 0)

        def _make_versions(torch_ver: str, overrides: dict[str, str] | None = None):
            table = {"torch": torch_ver, **pinned}
            if overrides:
                table.update(overrides)
            return lambda name: table[name.lower()]

        self.assertTrue(
            bootstrap._current_python_matches_lock(
                "cu129",
                PKG_DIR / "requirements.lock.txt",
                version_fn=_make_versions("2.8.0+cu129"),
                find_spec_fn=lambda _m: object(),
            )
        )
        self.assertTrue(
            bootstrap._current_python_matches_lock(
                "cpu",
                PKG_DIR / "requirements.lock.txt",
                version_fn=_make_versions("2.8.0+cpu"),
                find_spec_fn=lambda _m: object(),
            )
        )
        self.assertFalse(
            bootstrap._current_python_matches_lock(
                "cu129",
                PKG_DIR / "requirements.lock.txt",
                version_fn=_make_versions("2.8.0+cu129", {"transformers": "4.38.0"}),
                find_spec_fn=lambda _m: object(),
            )
        )
        self.assertFalse(
            bootstrap._current_python_matches_lock(
                "cu129",
                PKG_DIR / "requirements.lock.txt",
                version_fn=_make_versions("2.8.0+cu124"),
                find_spec_fn=lambda _m: object(),
            )
        )
        self.assertFalse(
            bootstrap._current_python_matches_lock(
                "cpu",
                PKG_DIR / "requirements.lock.txt",
                version_fn=_make_versions("2.8.0+cu129"),
                find_spec_fn=lambda _m: object(),
            )
        )
        self.assertFalse(
            bootstrap._current_python_matches_lock(
                "cpu",
                PKG_DIR / "requirements.lock.txt",
                version_fn=_make_versions("2.5.0+cpu"),
                find_spec_fn=lambda _m: object(),
            )
        )

    def test_cuda_driver_matrix_and_explicit_override(self):
        self.assertEqual(
            setup_env.parse_nvidia_smi_cuda_version("| NVIDIA-SMI 560.94  Driver Version: 560.94  CUDA Version: 12.8 |"),
            (12, 8),
        )
        self.assertEqual(
            setup_env.parse_nvidia_smi_cuda_version("| NVIDIA-SMI 610.62  KMD Version: 610.62  CUDA UMD Version: 13.3 |"),
            (13, 3),
        )
        self.assertIsNone(setup_env.parse_nvidia_smi_cuda_version("no gpu here"))

        cases = [
            ((12, 9), "cu129"),
            ((13, 0), "cu129"),
            ((12, 8), "cu128"),
            ((12, 7), "cu126"),
            ((12, 6), "cu126"),
            ((12, 4), "cu124"),
            ((12, 3), "cpu"),
            ((11, 8), "cpu"),
            (None, "cpu"),
        ]
        for driver_ver, want in cases:
            with self.subTest(driver_ver=driver_ver):
                dev, fallback = setup_env.resolve_device_plan("auto", cuda_version_fn=lambda v=driver_ver: v)
                self.assertEqual(dev, want)
                self.assertEqual(fallback, want != "cpu")

        self.assertEqual(setup_env.resolve_device_plan("cpu", cuda_version_fn=lambda: (12, 9)), ("cpu", False))
        self.assertEqual(setup_env.resolve_device_plan("cu128", cuda_version_fn=lambda: None), ("cu128", False))

    def test_auto_mode_cuda_failure_falls_back_to_cpu(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "venv"
            tried = []

            def flaky_cuda_installer(staging_dir: Path, *, device: str, find_links: str):
                tried.append(device)
                if device != "cpu":
                    raise RuntimeError("cuda wheel unavailable")
                _create_fake_venv(staging_dir, "cpu-fallback")

            setup_env.provision_venv_atomic(
                target,
                device="auto",
                installer=flaky_cuda_installer,
                verify_fn=_fake_verify,
                cuda_version_fn=lambda: (12, 8),
            )
            self.assertEqual(tried, ["cu128", "cpu"])
            self.assertEqual(setup_env.read_fingerprint(target)["device"], "cpu")
            self.assertEqual((target / "marker.txt").read_text(encoding="utf-8"), "cpu-fallback")

    def test_explicit_cuda_failure_does_not_silently_downgrade(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "venv"
            tried = []

            def fail_installer(staging_dir: Path, *, device: str, find_links: str):
                tried.append(device)
                raise RuntimeError("cuda install failed")

            with self.assertRaisesRegex(RuntimeError, "cuda install failed"):
                setup_env.provision_venv_atomic(
                    target,
                    device="cu128",
                    installer=fail_installer,
                    verify_fn=_fake_verify,
                )
            self.assertEqual(tried, ["cu128"])

    def test_cuda_target_venvs_cu124_to_cu129_fingerprints_and_index_urls(self):
        for tag in ("cu124", "cu126", "cu128", "cu129"):
            with self.subTest(device=tag):
                self.assertEqual(setup_env.PYTORCH_INDEX_URLS[tag], f"https://download.pytorch.org/whl/{tag}")
                with tempfile.TemporaryDirectory() as tmp:
                    target = Path(tmp) / f"venv_{tag}"
                    setup_env.provision_venv_atomic(
                        target,
                        device=tag,
                        installer=lambda d, *, device, find_links: _create_fake_venv(d, device),
                        verify_fn=_fake_verify,
                    )
                    fp = setup_env.read_fingerprint(target)
                    self.assertEqual(fp["device"], tag)
                    self.assertEqual(fp["torch"], setup_env.TORCH_LOCK_VERSION)

    def test_upgrade_persists_external_venv_across_package_dir_replacement(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            pkg_v1 = root / "expand" / "lumichera_plugin_imgtext_to_vector"
            pkg_v1.mkdir(parents=True)
            shutil.copy2(PKG_DIR / "requirements.lock.txt", pkg_v1 / "requirements.lock.txt")

            ext_venv = root / "persistent_venvs" / "lumichera_plugin_imgtext_to_vector"
            expected_py = _create_fake_venv(ext_venv, "persistent-v1")
            fp = setup_env.compute_env_fingerprint("cpu", lock_file=pkg_v1 / "requirements.lock.txt")
            setup_env.write_fingerprint(ext_venv, fp)

            shutil.rmtree(pkg_v1)
            pkg_v2 = root / "expand" / "lumichera_plugin_imgtext_to_vector"
            pkg_v2.mkdir(parents=True)
            shutil.copy2(PKG_DIR / "requirements.lock.txt", pkg_v2 / "requirements.lock.txt")

            resolved = bootstrap.resolve_target_python(
                pkg_dir=pkg_v2,
                persistent_venv_dir=ext_venv,
                device="cpu",
                force_venv=True,
                current_matches_lock_fn=lambda _d, _l: False,
                probe_fn=lambda p: _valid_probe_info("cpu", pkg_v2 / "requirements.lock.txt") if p == expected_py else None,
                provision_fn=lambda *_a, **_kw: (_ for _ in ()).throw(AssertionError("should reuse persistent venv")),
            )
            self.assertEqual(resolved, expected_py)

    def test_auto_bootstrap_disabled_fails_fast_with_clear_error(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            pkg_dir = root / "pkg"
            pkg_dir.mkdir()
            shutil.copy2(PKG_DIR / "requirements.lock.txt", pkg_dir / "requirements.lock.txt")

            with self.assertRaises(RuntimeError) as ctx:
                bootstrap.resolve_target_python(
                    pkg_dir=pkg_dir,
                    persistent_venv_dir=root / "ext_venv",
                    device="cpu",
                    auto_bootstrap=False,
                    force_venv=True,
                    current_matches_lock_fn=lambda _d, _l: False,
                    probe_fn=lambda _p: None,
                )
            msg = str(ctx.exception)
            self.assertIn(bootstrap.AUTO_BOOTSTRAP_ENV, msg)
            self.assertIn("setup_env.py", msg)

    def test_auto_bootstrap_provisions_when_system_python_mismatches_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            pkg_dir = root / "pkg"
            pkg_dir.mkdir()
            shutil.copy2(PKG_DIR / "requirements.lock.txt", pkg_dir / "requirements.lock.txt")
            ext_venv = root / "ext_venv"
            seen = []

            def fake_provision(target: Path, *, device: str, find_links: str):
                seen.append((target, device, find_links))
                _create_fake_venv(target, "bootstrapped")
                return target

            resolved = bootstrap.resolve_target_python(
                pkg_dir=pkg_dir,
                persistent_venv_dir=ext_venv,
                device="auto",
                find_links="/wheels",
                auto_bootstrap=True,
                force_venv=False,
                current_matches_lock_fn=lambda _d, _l: False,
                probe_fn=lambda _p: None,
                provision_fn=fake_provision,
                cuda_version_fn=lambda: None,
            )
            self.assertEqual(len(seen), 1)
            self.assertEqual(seen[0], (ext_venv.resolve(), "auto", "/wheels"))
            self.assertEqual(resolved, setup_env.venv_python_for(ext_venv.resolve()))

    def test_real_bootstrap_subprocess_auth_and_shutdown(self):
        token = "boot-live-token-456"
        env = os.environ.copy()
        env["PYTHONUNBUFFERED"] = "1"
        env["PYTHONUTF8"] = "1"
        env.pop("LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AUTO_LOAD", None)

        proc = subprocess.Popen(
            [
                sys.executable,
                str(PKG_DIR / "bootstrap.py"),
                "--host",
                "127.0.0.1",
                "--port",
                "0",
                "--token",
                token,
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            encoding="utf-8",
            env=env,
        )
        lines: list[str] = []
        lines_lock = threading.Lock()
        port_holder = {"port": 0}
        port_ready = threading.Event()
        eof_event = threading.Event()

        def _drain():
            try:
                assert proc.stdout is not None
                for raw in proc.stdout:
                    line = raw.rstrip("\r\n")
                    with lines_lock:
                        lines.append(line)
                    if not port_ready.is_set() and line.startswith("LUMICHERA_LISTEN "):
                        port_holder["port"] = int(line.split()[1])
                        port_ready.set()
            finally:
                eof_event.set()

        reader = threading.Thread(target=_drain, daemon=True)
        reader.start()

        def _dump() -> str:
            with lines_lock:
                return "\n".join(lines)

        try:
            deadline = time.monotonic() + 45.0
            while time.monotonic() < deadline:
                if port_ready.wait(timeout=0.1):
                    break
                if proc.poll() is not None and eof_event.is_set():
                    break
            port = port_holder["port"]
            self.assertGreater(port, 0, f"bootstrap failed to start ai.py, output:\n{_dump()}")

            base = f"http://127.0.0.1:{port}"
            ready = False
            while time.monotonic() < deadline:
                try:
                    urllib.request.urlopen(f"{base}/model/status", timeout=2)
                    self.fail("expected 401 without token")
                except urllib.error.HTTPError as e:
                    self.assertEqual(e.code, 401)
                    ready = True
                    break
                except OSError:
                    time.sleep(0.1)
            self.assertTrue(ready, f"bootstrap service did not become ready:\n{_dump()}")

            headers = {"Authorization": f"Bearer {token}"}
            req_ok = urllib.request.Request(f"{base}/model/status", headers=headers)
            with urllib.request.urlopen(req_ok, timeout=5) as resp:
                self.assertEqual(resp.status, 200)
                self.assertEqual(json.loads(resp.read().decode("utf-8"))["status"], "idle")

            req_shut = urllib.request.Request(f"{base}/shutdown", data=b"", method="POST", headers=headers)
            with urllib.request.urlopen(req_shut, timeout=5) as resp:
                self.assertEqual(resp.status, 200)

            try:
                rc = proc.wait(timeout=8.0)
            except subprocess.TimeoutExpired as e:
                raise AssertionError(f"bootstrap process did not exit within 8s:\n{_dump()}") from e
            reader.join(timeout=2.0)
            self.assertEqual(rc, 0, f"rc={rc}, output:\n{_dump()}")
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
                s.settimeout(0.5)
                self.assertNotEqual(s.connect_ex(("127.0.0.1", port)), 0)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=5)
            reader.join(timeout=1.0)
            if proc.stdout is not None:
                proc.stdout.close()

    def test_real_bootstrap_subprocess_forwards_unknown_arg_exit_code(self):
        proc = subprocess.run(
            [sys.executable, str(PKG_DIR / "bootstrap.py"), "--bogus-arg", "1"],
            capture_output=True,
            text=True,
            timeout=15,
        )
        self.assertEqual(proc.returncode, 2)
        self.assertIn("unrecognized arguments", proc.stderr)


if __name__ == "__main__":
    unittest.main()
