# Standalone Deployment Guide for the Image and Text Embedding Service

[简体中文](DEPLOYMENT.md)

This guide covers standalone deployment, verification, and registration of the external inference service `lumichera_plugin_imgtext_to_vector` (`type=ImageTextToVector`, `mode=external`, `protocol_version=1`).

---

## 1. Deployment scope

- The Lumichera host installs a minimal `external` registration ZIP containing `manifest.json`, `icon.png`, `README.md`, `DEPLOYMENT.md`, and `LICENSE`. A formal package must include `LICENSE`; build it with `--include-license`.
- Operators maintain the Python inference service, virtual environment, local model weights, and Go management panel separately from the registration ZIP.
- Keep real tokens, `lumichera_service` addresses, `panel-config.json`, and model paths out of logs and artifacts.

---

## 2. Controlled local model directories and `models.json`

The inference service loads models by preconfigured alias from controlled local directories. It rejects arbitrary file system paths and remote model names, and loading never falls back to a remote download.

Create a controlled model root directory (for example, `./models/`) and the `models.json` mapping file in your deployment directory.

```json
{
  "models_root": "./models",
  "models": [
    {
      "name": "chinese-clip-vit-base-patch16",
      "local_dir": "chinese-clip-vit-base-patch16",
      "weight_file": "pytorch_model.bin",
      "model_weight_sha256": "<64 lowercase hexadecimal SHA-256 digits>",
      "model_version": "1.0.0"
    }
  ]
}
```

> `weight_file` must exactly match the single weights file present in `local_dir` (for example, `pytorch_model.bin` or `model.safetensors`).

### Choose and switch models in the management panel

Enter and save the model mapping configuration (「模型映射配置」) in the panel. The model dropdown lists the aliases from that file. Select one and click 「保存部署配置」 (Save deployment configuration) to set the model to load automatically at the next startup.

With the inference service running, select a model and click 「加载所选模型」 (Load selected model). If a model is already loaded, the button reads 「重启并加载所选模型」 (Restart and load selected model). Inference is briefly interrupted while switching. Check the status card for the loading result. This action applies to the current run only. For each model, you can use the digest and version from the mapping file or enter overrides in the panel.

### Model directory layout requirements

1. `local_dir` and `weight_file` must be relative paths. Path traversal (`..`), absolute paths, and symlinks that escape the controlled directory are forbidden.
2. Each `local_dir` must contain exactly one identifiable weights file, such as `model.safetensors` or `pytorch_model.bin`. Multiple weights files, conflicting formats, and sharded indexes (`*.index.json`) are rejected.
3. If the request or `models.json` supplies a model weights digest, the service verifies the actual file before loading. It uses `local_files_only=True` to load from the same controlled directory in the verified weights format and checks the digest again afterward to guard against time-of-check to time-of-use (TOCTOU) changes.
4. If the request supplies `sha256` and the service cannot bind it to a single local weights file, it rejects the load with `model_sha256_unverifiable`.
5. If neither the request nor `models.json` supplies a model weights digest, the service allows an explicitly unverified load. It logs a warning and reports `sha256_verified: false` and an empty `model_weight_sha256` in `/model/status`. It still enforces the single-file layout and checks for changes during loading.

---

## 3. SHA-256 fields and their purposes

| Digest field | File verified | Purpose |
| --- | --- | --- |
| `dependency_lock_sha256` | `requirements.lock.txt` | Python virtual environment fingerprint |
| `model_weight_sha256` | Actual model weights file in the controlled local directory | Model integrity verification and binding to the file loaded |
| `artifact_sha256` | Registration ZIP or release attachment | Registry and release artifact identity verification |

Each digest applies only to its designated file.

---

## 4. Install and start the standalone Python service

### 4.1 Set up the Python environment (Python 3.10–3.13)

> The commands below assume `src/` as the working directory (if running from the repository root, use `src/setup_env.py` and `src/bootstrap.py`).

```bash
python setup_env.py --device auto
python setup_env.py --check
```

### 4.2 Start the external inference service

`--token` is required. The service exits immediately if the token is empty, except when using `--check-env`.

**Linux / macOS (bash / zsh):**

```bash
python bootstrap.py \
  --host 127.0.0.1 \
  --port 18080 \
  --token "<64-character random hexadecimal token>" \
  --models-config /path/to/models.json \
  --auto-load \
  --model-name chinese-clip-vit-base-patch16
```

**Windows (PowerShell):**

```powershell
python bootstrap.py `
  --host 127.0.0.1 `
  --port 18080 `
  --token "<64-character random hexadecimal token>" `
  --models-config C:\path\to\models.json `
  --auto-load `
  --model-name chinese-clip-vit-base-patch16
```

- Change `--host` to `0.0.0.0` only when Lumichera needs to reach the service from another host, and ensure the token stays secret with proper firewall rules.
- If the listening port is in use, startup exits and the service log identifies the conflicting address and port. On Windows, only one instance can bind each listening address and port.
- If model loading fails, the HTTP process **keeps listening**. `/model/status` returns `status="failed"`, a stable `error_code`, and a sanitized `error`.
- After fixing the model directory or `models.json`, call `POST /model/load` to recover to `ready` while keeping the process running.

---

## 5. Manage the registration lifecycle in the Go panel

```bash
go run . --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src
```

- While the inference service is running, the 「启动服务」 (Start service) button displays 「服务运行中」 (Service running) and is disabled. Use 「重启」 (Restart) or 「先注销并停止」 (Unregister and stop). The status card shows whether the model is ready.
- The panel uses `src/manifest.json` as the sole source of plugin identity. An invalid manifest produces an error and blocks registration.
- At startup, the panel decodes `panel-config.json` strictly. It rejects unknown or removed fields, including `nas_targets`, `nas_url`, `plugin_id`, `plugin_name`, `description`, `author`, `homepage`, `registered`, `legacy_registered`, and `legacy_confirmation_required`, and reports the offending field name.
- If upgrading from a configuration with a nonempty legacy target list, first clean up the old remote registrations or preserve the original binding information and manually convert usable snapshots to the current schema (`lumichera_service_targets`, `lumichera_service_url`, `desired_state`, `current_state`, `auto_restore`). Records containing only old Boolean flags and no frozen snapshots cannot reconstruct past remote bindings automatically from the current URL, token, or manifest.
- When the token, advertised address, or manifest changes, the panel uses the old frozen snapshot to unregister via `POST /appstore/expand/register/delete`. After that succeeds, it registers via `POST /appstore/expand/register` using the new snapshot.
- Before stopping the service or exiting, the panel cancels retries and unregisters every registered `lumichera_service` target using its old snapshot within a shared deadline.
- If graceful shutdown of the local inference service times out, the panel attempts to terminate the process forcibly. On Windows, the panel uses a Job Object to clean up the launcher and its child processes. If it still cannot confirm process exit before the deadline, it releases the shutdown restrictions and reports an error. A restart request also stops at this stage.

---

## 6. Upgrades, migration, and rollback

Migrating an existing plugin ID from `managed` to `external` mode is a breaking change. Before migrating, obtain host and Registry approval, use a new unused SemVer version, make backups, and rehearse rollback.
