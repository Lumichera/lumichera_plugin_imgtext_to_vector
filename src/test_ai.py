import hashlib
import io
import json
import math
import os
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
from unittest import mock

import torch
from fastapi.testclient import TestClient
from PIL import Image

PKG_DIR = Path(__file__).resolve().parent
if str(PKG_DIR) not in sys.path:
    sys.path.insert(0, str(PKG_DIR))

import ai  # noqa: E402
import model_registry  # noqa: E402


class _FakeBatch(dict):
    def to(self, _device):
        return self


class _FakeProcessor:
    def __call__(self, text=None, images=None, return_tensors="pt", padding=True):
        return _FakeBatch(text=text, images=images)


class _FakeCLIPModel:
    def __init__(self, fail_on_to=False, nan_output=False):
        self.to_calls = []
        self.fail_on_to = fail_on_to
        self.nan_output = nan_output
        self._param = torch.ones((4, 512), dtype=torch.float32)

    def to(self, target):
        self.to_calls.append(target)
        if self.fail_on_to and target == "cpu":
            raise AssertionError("shutdown should not move model to cpu")
        return self

    def eval(self):
        return self

    def parameters(self):
        return [self._param]

    def buffers(self):
        return []

    def get_text_features(self, **_kwargs):
        if self.nan_output:
            t = torch.ones((1, 512), dtype=torch.float32)
            t[0, 0] = float("nan")
            return t
        return torch.arange(1, 513, dtype=torch.float32).unsqueeze(0)

    def get_image_features(self, **_kwargs):
        return torch.arange(512, 0, -1, dtype=torch.float32).unsqueeze(0)


def _make_test_png() -> bytes:
    buf = io.BytesIO()
    Image.new("RGB", (32, 24), color=(180, 40, 60)).save(buf, format="PNG")
    return buf.getvalue()


def _create_controlled_model_fixture(
    root: Path,
    *,
    alias: str = "chinese-clip-vit-base-patch16",
    local_dir_name: str = "chinese-clip-vit-base-patch16",
    weight_file: str = "model.safetensors",
    weight_bytes: bytes = b"fake-safetensors-weight-content-v1",
    model_version: str = "1.0.0",
    declare_sha: bool = True,
) -> tuple[Path, Path, str]:
    models_root = root / "models"
    model_dir = models_root / local_dir_name
    model_dir.mkdir(parents=True, exist_ok=True)
    weight_path = model_dir / weight_file
    weight_path.write_bytes(weight_bytes)
    (model_dir / "config.json").write_text('{"model_type": "chinese_clip"}\n', encoding="utf-8")
    digest = hashlib.sha256(weight_bytes).hexdigest()

    cfg_path = root / "models.json"
    cfg_path.write_text(
        json.dumps(
            {
                "models_root": str(models_root),
                "models": [
                    {
                        "name": alias,
                        "local_dir": local_dir_name,
                        "weight_file": weight_file,
                        "model_weight_sha256": digest if declare_sha else "",
                        "model_version": model_version,
                    }
                ],
            },
            indent=2,
        ),
        encoding="utf-8",
    )
    return cfg_path, weight_path, digest


class _ProcLogCollector:
    def __init__(self, proc: subprocess.Popen):
        self.proc = proc
        self._lock = threading.Lock()
        self._lines: list[str] = []
        self._port = 0
        self._port_ready = threading.Event()
        self._eof = threading.Event()
        self._thread = threading.Thread(target=self._drain, daemon=True)
        self._thread.start()

    def _drain(self):
        try:
            assert self.proc.stdout is not None
            for raw in self.proc.stdout:
                line = raw.rstrip("\r\n")
                with self._lock:
                    self._lines.append(line)
                if not self._port_ready.is_set() and line.startswith("LUMICHERA_LISTEN "):
                    try:
                        self._port = int(line.split()[1])
                        self._port_ready.set()
                    except (IndexError, ValueError):
                        pass
        finally:
            self._eof.set()

    def wait_port(self, timeout: float = 45.0) -> int:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if self._port_ready.wait(timeout=0.1):
                return self._port
            if self.proc.poll() is not None and self._eof.is_set():
                return self._port
        return self._port

    def wait_exit(self, timeout: float = 8.0) -> int:
        try:
            rc = self.proc.wait(timeout=timeout)
        except subprocess.TimeoutExpired as e:
            raise AssertionError(f"subprocess did not exit within {timeout}s:\n{self.dump()}") from e
        self._thread.join(timeout=2.0)
        return rc

    def dump(self) -> str:
        with self._lock:
            return "\n".join(self._lines)

    def close(self):
        self._thread.join(timeout=1.0)
        if self.proc.stdout is not None:
            try:
                self.proc.stdout.close()
            except OSError:
                pass


class TestCLIAndConfig(unittest.TestCase):
    def test_valid_external_args(self):
        args = ai._parse_startup_args(
            [
                "--host",
                "127.0.0.1",
                "--port",
                "18080",
                "--token",
                "tok-external",
                "--auto-load",
                "--model-name",
                "chinese-clip-vit-base-patch16",
                "--models-config",
                "models.json",
                "--models-root",
                "./models",
                "--device",
                "cpu",
                "--auto-load-retries",
                "4",
                "--auto-load-retry-delay",
                "2.5",
            ]
        )
        self.assertEqual(args.host, "127.0.0.1")
        self.assertEqual(args.port, 18080)
        self.assertEqual(args.token, "tok-external")
        self.assertTrue(args.auto_load)
        self.assertEqual(args.model_name, "chinese-clip-vit-base-patch16")
        self.assertEqual(args.models_config, "models.json")
        self.assertEqual(args.models_root, "./models")
        self.assertEqual(args.device, "cpu")
        self.assertEqual(args.auto_load_retries, 4)
        self.assertAlmostEqual(args.auto_load_retry_delay, 2.5)

    def test_unknown_and_duplicate_args_rejected(self):
        for bad_argv in (
            ["--host", "127.0.0.1", "--unknown-flag", "1"],
            ["--port", "8000", "--port", "8001"],
            ["--token", "a", "--token", "b"],
            ["--auto-load", "--auto-load"],
            ["--model-name", "m1", "--model-name", "m2"],
            ["--device", "tpu"],
        ):
            with self.subTest(argv=bad_argv):
                with self.assertRaises(SystemExit) as ctx:
                    ai._parse_startup_args(bad_argv)
                self.assertEqual(ctx.exception.code, 2)


class TestModelRegistryBinding(unittest.TestCase):
    def test_valid_local_binding_and_toctou_detection(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cfg_path, weight_path, digest = _create_controlled_model_fixture(root)
            reg = model_registry.ModelRegistry.from_file(cfg_path)

            binding = reg.verify_before_load("chinese-clip-vit-base-patch16", requested_sha256=digest)
            self.assertTrue(binding.sha256_verified)
            self.assertEqual(binding.actual_sha256, digest)
            self.assertEqual(binding.model_version, "1.0.0")
            self.assertIs(binding.use_safetensors, True)

            # Unmodified weight passes post-load check
            reg.verify_after_load(binding)

            # Mutating weight file between pre-load and post-load triggers TOCTOU mismatch
            weight_path.write_bytes(b"tampered-mid-load")
            with self.assertRaises(model_registry.ModelBindingError) as ctx:
                reg.verify_after_load(binding)
            self.assertEqual(ctx.exception.code, model_registry.ERR_MODEL_SHA256_MISMATCH)

    def test_rejects_traversal_dual_weights_sharded_and_bad_sha(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            models_root = root / "models"
            models_root.mkdir()

            # 1) Path traversal in local_dir
            bad_dir_reg = model_registry.ModelRegistry(
                models_root,
                {"trav": model_registry.ModelEntry("trav", "../escape", "model.safetensors")},
            )
            with self.assertRaises(model_registry.ModelBindingError) as ctx:
                bad_dir_reg.verify_before_load("trav")
            self.assertEqual(ctx.exception.code, model_registry.ERR_MODEL_DIR_INVALID)

            # 2) Dual weight files (safetensors + bin)
            dual_dir = models_root / "dual"
            dual_dir.mkdir()
            (dual_dir / "model.safetensors").write_bytes(b"a")
            (dual_dir / "pytorch_model.bin").write_bytes(b"b")
            dual_reg = model_registry.ModelRegistry(
                models_root,
                {"dual": model_registry.ModelEntry("dual", "dual", "model.safetensors")},
            )
            with self.assertRaises(model_registry.ModelBindingError) as ctx:
                dual_reg.verify_before_load("dual")
            self.assertEqual(ctx.exception.code, model_registry.ERR_MODEL_DIR_INVALID)

            # Same dual layout with explicit requested sha256 -> sha256_unverifiable
            with self.assertRaises(model_registry.ModelBindingError) as ctx:
                dual_reg.verify_before_load("dual", requested_sha256="a" * 64)
            self.assertEqual(ctx.exception.code, model_registry.ERR_MODEL_SHA256_UNVERIFIABLE)

            # 3) Sharded index layout rejected
            shard_dir = models_root / "sharded"
            shard_dir.mkdir()
            (shard_dir / "model.safetensors").write_bytes(b"a")
            (shard_dir / "model.safetensors.index.json").write_text("{}", encoding="utf-8")
            shard_reg = model_registry.ModelRegistry(
                models_root,
                {"sharded": model_registry.ModelEntry("sharded", "sharded", "model.safetensors")},
            )
            with self.assertRaises(model_registry.ModelBindingError) as ctx:
                shard_reg.verify_before_load("sharded")
            self.assertEqual(ctx.exception.code, model_registry.ERR_MODEL_DIR_INVALID)

            # 4) Missing weight file
            empty_dir = models_root / "empty"
            empty_dir.mkdir()
            miss_reg = model_registry.ModelRegistry(
                models_root,
                {"miss": model_registry.ModelEntry("miss", "empty", "model.safetensors")},
            )
            with self.assertRaises(model_registry.ModelBindingError) as ctx:
                miss_reg.verify_before_load("miss")
            self.assertEqual(ctx.exception.code, model_registry.ERR_MODEL_WEIGHT_MISSING)

            # 5) Invalid sha256 format & unknown alias
            with self.assertRaises(model_registry.ModelBindingError) as ctx:
                miss_reg.verify_before_load("miss", requested_sha256="not-a-sha")
            self.assertEqual(ctx.exception.code, model_registry.ERR_MODEL_SHA256_INVALID)

            with self.assertRaises(model_registry.ModelBindingError) as ctx:
                miss_reg.verify_before_load("unknown-alias")
            self.assertEqual(ctx.exception.code, model_registry.ERR_MODEL_NOT_CONFIGURED)

    def test_unverified_mode_when_no_sha_declared(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cfg_path, _, _ = _create_controlled_model_fixture(root, declare_sha=False)
            reg = model_registry.ModelRegistry.from_file(cfg_path)
            binding = reg.verify_before_load("chinese-clip-vit-base-patch16")
            self.assertFalse(binding.sha256_verified)
            self.assertEqual(binding.expected_sha256, "")


class TestExternalServiceContract(unittest.TestCase):
    def setUp(self):
        self._tmpdir = tempfile.TemporaryDirectory()
        self._root = Path(self._tmpdir.name)
        self._cfg_path, self._weight_path, self._digest = _create_controlled_model_fixture(self._root)

        ai._shutdown_abort.clear()
        ai._release_resources()
        ai.configured_model_name = ""
        ai.loaded_model_name = ""
        ai.loaded_model_version = ""
        ai.loaded_model_weight_sha256 = ""
        ai.loaded_sha256_verified = False
        ai._load_state = "idle"
        ai._last_error = ""
        ai._last_error_code = ""
        ai._auth_token = "secret-ext-token"
        ai._auto_load = False
        ai._auto_load_model_name = ""
        ai._auto_load_model_sha256 = ""
        ai._auto_load_model_version = ""
        ai._models_config_path = str(self._cfg_path)
        ai._models_root_override = ""
        ai._requested_device = "auto"
        ai._auto_load_max_attempts = 2
        ai._auto_load_retry_delay = 0.02
        ai._model_registry_override = None

    def tearDown(self):
        ai._shutdown_abort.clear()
        ai._release_resources()
        ai._load_state = "idle"
        ai._last_error = ""
        ai._last_error_code = ""
        ai._auth_token = ""
        ai._auto_load = False
        ai._models_config_path = ""
        ai._model_registry_override = None
        self._tmpdir.cleanup()

    def _headers(self, token: str = "secret-ext-token") -> dict[str, str]:
        return {"Authorization": f"Bearer {token}"}

    def test_auth_mandatory_and_empty_token_fail_closed(self):
        with TestClient(ai.app) as client:
            for path, method in (
                ("/model/status", "GET"),
                ("/model/load", "POST"),
                ("/text_to_vector", "POST"),
                ("/image_to_vector", "POST"),
                ("/shutdown", "POST"),
            ):
                resp = client.request(method, path)
                self.assertEqual(resp.status_code, 401, f"{method} {path} must reject missing token")
                resp_bad = client.request(method, path, headers={"Authorization": "Bearer wrong"})
                self.assertEqual(resp_bad.status_code, 401, f"{method} {path} must reject wrong token")
                resp_mal = client.request(method, path, headers={"Authorization": "Basic secret-ext-token"})
                self.assertEqual(resp_mal.status_code, 401, f"{method} {path} must reject malformed auth")

            ok = client.get("/model/status", headers=self._headers())
            self.assertEqual(ok.status_code, 200)
            body = ok.json()
            for field in ("status", "error", "error_code", "model_version"):
                self.assertIsInstance(body[field], str)
            self.assertEqual(body["status"], "idle")
            self.assertEqual(body["error"], "")
            self.assertEqual(body["error_code"], "")
            self.assertEqual(body["model_version"], "")

        # Empty configured token MUST still fail-closed (401), never bypass!
        ai._auth_token = ""
        with TestClient(ai.app) as client:
            self.assertEqual(client.get("/model/status").status_code, 401)
            self.assertEqual(client.get("/model/status", headers={"Authorization": "Bearer "}).status_code, 401)

    def test_model_load_local_files_only_and_vectors_validation(self):
        fake_model = _FakeCLIPModel()
        proc_calls = []
        model_calls = []

        def fake_proc(path, **kwargs):
            proc_calls.append((path, kwargs))
            return _FakeProcessor()

        def fake_mod(path, **kwargs):
            model_calls.append((path, kwargs))
            return fake_model

        with (
            mock.patch.object(ai.ChineseCLIPProcessor, "from_pretrained", side_effect=fake_proc),
            mock.patch.object(ai.ChineseCLIPModel, "from_pretrained", side_effect=fake_mod),
            TestClient(ai.app) as client,
        ):
            r = client.post(
                "/model/load",
                json={
                    "model_name": "chinese-clip-vit-base-patch16",
                    "sha256": self._digest,
                    "model_version": "2026.1",
                },
                headers=self._headers(),
            )
            self.assertEqual(r.status_code, 200, r.text)
            st = r.json()
            self.assertEqual(st["status"], "ready")
            self.assertEqual(st["error"], "")
            self.assertEqual(st["error_code"], "")
            self.assertEqual(st["model_version"], "2026.1")
            self.assertEqual(st["model_weight_sha256"], self._digest)
            self.assertTrue(st["sha256_verified"])

            # Verify from_pretrained was called strictly on local controlled directory with local_files_only=True
            self.assertEqual(len(proc_calls), 1)
            self.assertEqual(proc_calls[0][1].get("local_files_only"), True)
            self.assertEqual(Path(proc_calls[0][0]).resolve(), self._weight_path.parent.resolve())
            self.assertEqual(model_calls[0][1].get("local_files_only"), True)
            self.assertEqual(model_calls[0][1].get("use_safetensors"), True)

            # Duplicate load -> 409
            dup = client.post(
                "/model/load",
                json={"model_name": "chinese-clip-vit-base-patch16"},
                headers=self._headers(),
            )
            self.assertEqual(dup.status_code, 409)

            # Text endpoint strict checks
            self.assertEqual(
                client.post("/text_to_vector", content="plain", headers={**self._headers(), "Content-Type": "text/plain"}).status_code,
                415,
            )
            self.assertEqual(client.post("/text_to_vector", json={"text": "   "}, headers=self._headers()).status_code, 400)
            self.assertEqual(client.post("/text_to_vector", json={"text": 123}, headers=self._headers()).status_code, 400)
            self.assertEqual(
                client.post("/text_to_vector", json={"text": "a" * (ai._MAX_TEXT_CHARS + 1)}, headers=self._headers()).status_code,
                413,
            )

            tr = client.post("/text_to_vector", json={"text": "红色连衣裙"}, headers=self._headers())
            self.assertEqual(tr.status_code, 200)
            self.assertEqual(list(tr.json().keys()), ["vector"])
            tvec = tr.json()["vector"]
            self.assertEqual(len(tvec), 512)
            self.assertTrue(all(math.isfinite(x) for x in tvec))
            self.assertLessEqual(abs(math.sqrt(sum(x * x for x in tvec)) - 1.0), 1e-4)

            # Image endpoint strict checks
            self.assertEqual(
                client.post("/image_to_vector", content=_make_test_png(), headers={**self._headers(), "Content-Type": "image/png"}).status_code,
                415,
            )
            octet_headers = {**self._headers(), "Content-Type": "application/octet-stream"}
            self.assertEqual(client.post("/image_to_vector", content=b"", headers=octet_headers).status_code, 400)
            self.assertEqual(client.post("/image_to_vector", content=b"not-a-real-image", headers=octet_headers).status_code, 400)

            ir = client.post("/image_to_vector", content=_make_test_png(), headers=octet_headers)
            self.assertEqual(ir.status_code, 200)
            self.assertEqual(list(ir.json().keys()), ["vector"])
            ivec = ir.json()["vector"]
            self.assertEqual(len(ivec), 512)
            self.assertTrue(all(math.isfinite(x) for x in ivec))
            self.assertLessEqual(abs(math.sqrt(sum(x * x for x in ivec)) - 1.0), 1e-4)

    def test_nan_vector_rejected(self):
        fake_model = _FakeCLIPModel(nan_output=True)
        with (
            mock.patch.object(ai.ChineseCLIPProcessor, "from_pretrained", return_value=_FakeProcessor()),
            mock.patch.object(ai.ChineseCLIPModel, "from_pretrained", return_value=fake_model),
            TestClient(ai.app) as client,
        ):
            r = client.post("/model/load", json={"model_name": "chinese-clip-vit-base-patch16"}, headers=self._headers())
            self.assertEqual(r.status_code, 200)
            tr = client.post("/text_to_vector", json={"text": "测试"}, headers=self._headers())
            self.assertEqual(tr.status_code, 500)

    def test_failed_state_recovers_via_model_load(self):
        ai._auto_load = True
        ai._auto_load_model_name = "chinese-clip-vit-base-patch16"
        ai._auto_load_max_attempts = 2
        ai._auto_load_retry_delay = 0.01

        with (
            mock.patch.object(ai.ChineseCLIPProcessor, "from_pretrained", side_effect=RuntimeError("corrupt local cache")),
            TestClient(ai.app) as client,
        ):
            deadline = time.monotonic() + 5.0
            st = None
            while time.monotonic() < deadline:
                st = client.get("/model/status", headers=self._headers()).json()
                if st["status"] == "failed":
                    break
                time.sleep(0.02)
            self.assertEqual(st["status"], "failed")
            self.assertEqual(st["error_code"], model_registry.ERR_MODEL_LOAD_FAILED)
            self.assertIsInstance(st["error"], str)
            self.assertNotIn(str(self._root), st["error"])

            # Recovery via POST /model/load without restarting app
            with (
                mock.patch.object(ai.ChineseCLIPProcessor, "from_pretrained", return_value=_FakeProcessor()),
                mock.patch.object(ai.ChineseCLIPModel, "from_pretrained", return_value=_FakeCLIPModel()),
            ):
                rec = client.post(
                    "/model/load",
                    json={"model_name": "chinese-clip-vit-base-patch16", "sha256": self._digest},
                    headers=self._headers(),
                )
                self.assertEqual(rec.status_code, 200, rec.text)
                self.assertEqual(rec.json()["status"], "ready")
                self.assertEqual(rec.json()["error"], "")
                self.assertEqual(rec.json()["error_code"], "")

    def test_sha_mismatch_and_device_unavailable_error_codes(self):
        with TestClient(ai.app) as client:
            bad_sha = client.post(
                "/model/load",
                json={"model_name": "chinese-clip-vit-base-patch16", "sha256": "0" * 64},
                headers=self._headers(),
            )
            self.assertEqual(bad_sha.status_code, 422)
            self.assertEqual(bad_sha.json()["error_code"], model_registry.ERR_MODEL_SHA256_MISMATCH)
            st = client.get("/model/status", headers=self._headers()).json()
            self.assertEqual(st["status"], "failed")
            self.assertEqual(st["error_code"], model_registry.ERR_MODEL_SHA256_MISMATCH)

            # Device unavailable
            ai._requested_device = "cuda"
            with mock.patch.object(ai.torch.cuda, "is_available", return_value=False):
                dev_err = client.post(
                    "/model/load",
                    json={"model_name": "chinese-clip-vit-base-patch16"},
                    headers=self._headers(),
                )
                self.assertEqual(dev_err.status_code, 503)
                self.assertEqual(dev_err.json()["error_code"], model_registry.ERR_MODEL_DEVICE_UNAVAILABLE)


class TestListenSocket(unittest.TestCase):
    @unittest.skipUnless(os.name == "nt", "Windows socket sharing regression")
    def test_rejects_port_used_by_legacy_listener(self):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as old_listener:
            old_listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            old_listener.bind(("127.0.0.1", 0))
            old_listener.listen()
            port = old_listener.getsockname()[1]
            with self.assertRaises(OSError), ai._listen_socket("127.0.0.1", port):
                pass


class TestSubprocessE2E(unittest.TestCase):
    def test_check_env_without_token_succeeds(self):
        proc = subprocess.run(
            [sys.executable, str(PKG_DIR / "ai.py"), "--check-env"],
            capture_output=True,
            text=True,
            timeout=30,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        info = json.loads(proc.stdout.strip())
        self.assertEqual(info["status"], "ok")

    def test_start_without_token_fails_immediately(self):
        proc = subprocess.run(
            [sys.executable, str(PKG_DIR / "ai.py"), "--host", "127.0.0.1", "--port", "0"],
            capture_output=True,
            text=True,
            timeout=30,
        )
        self.assertNotEqual(proc.returncode, 0)

    def test_autoload_failure_keeps_http_process_alive_and_returns_failed(self):
        """External 模式关键断言：自动加载失败后 HTTP 进程保持监听返回 failed，且可优雅 /shutdown。"""
        token = "e2e-external-keepalive-tok"
        env = os.environ.copy()
        env["PYTHONUNBUFFERED"] = "1"
        env["PYTHONUTF8"] = "1"

        proc = subprocess.Popen(
            [
                sys.executable,
                str(PKG_DIR / "ai.py"),
                "--host",
                "127.0.0.1",
                "--port",
                "0",
                "--token",
                token,
                "--auto-load",
                "--model-name",
                "unconfigured-alias",
                "--auto-load-retries",
                "1",
                "--auto-load-retry-delay",
                "0.05",
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            encoding="utf-8",
            env=env,
        )
        collector = _ProcLogCollector(proc)
        try:
            port = collector.wait_port(timeout=45.0)
            self.assertGreater(port, 0, f"failed to start:\n{collector.dump()}")

            base = f"http://127.0.0.1:{port}"
            headers = {"Authorization": f"Bearer {token}"}

            # Wait for status == failed and confirm process stays alive
            deadline = time.monotonic() + 15.0
            payload = None
            while time.monotonic() < deadline:
                try:
                    req = urllib.request.Request(f"{base}/model/status", headers=headers)
                    with urllib.request.urlopen(req, timeout=2) as resp:
                        payload = json.loads(resp.read().decode("utf-8"))
                        if payload.get("status") == "failed":
                            break
                except OSError:
                    time.sleep(0.1)
            self.assertIsNotNone(payload)
            self.assertEqual(payload["status"], "failed")
            self.assertEqual(payload["error_code"], model_registry.ERR_MODEL_NOT_CONFIGURED)
            self.assertIsInstance(payload["error"], str)
            self.assertIsInstance(payload["model_version"], str)
            # Process MUST still be running!
            time.sleep(0.3)
            self.assertIsNone(proc.poll(), f"external process must stay alive on failed model load:\n{collector.dump()}")

            # Graceful shutdown
            req_shut = urllib.request.Request(f"{base}/shutdown", data=b"", method="POST", headers=headers)
            with urllib.request.urlopen(req_shut, timeout=5) as resp:
                self.assertEqual(resp.status, 200)
            rc = collector.wait_exit(timeout=8.0)
            self.assertEqual(rc, 0, f"rc={rc}\n{collector.dump()}")
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
                s.settimeout(0.5)
                self.assertNotEqual(s.connect_ex(("127.0.0.1", port)), 0)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=5)
            collector.close()


if __name__ == "__main__":
    unittest.main()
