# Lumichera Image and Text Embedding Plugin

[简体中文](README.md)

This project provides a standalone image and text embedding service and a local management panel for starting the service and registering it with Lumichera. The plugin integrates with Lumichera in `external` mode and exposes the `ImageTextToVector` capability.

## Documentation

- [Detailed deployment and model setup](src/DEPLOYMENT.en.md)
- [Service API](src/API.en.md)
- [Registration package](src/README.en.md)
- [Apache-2.0 license](LICENSE) and [license scope](LICENSE-STATUS.en.md)
- [Changelog](CHANGELOG.md)

---

## Requirements

- **Python 3.10–3.13**: runs the external inference service (`src/bootstrap.py` / `src/ai.py`). On Windows, use the official Python installer and avoid the Microsoft Store `python` app execution alias.
- **Go 1.24+**: builds or runs the local management panel (`main.go`, required only when using the panel).
- **Network access or offline wheels**: first-time dependency setup downloads packages from the PyTorch official index and PyPI (CUDA PyTorch wheels are several GB). For offline setups, prepare a local `--find-links` directory containing both the matching-device `torch` wheel and all dependencies pinned in `src/requirements.lock.txt`.
- **Hardware & drivers**:
  - Reserve several GB of disk space and RAM/VRAM for PyTorch, dependencies, and local model weights.
  - For GPU acceleration (`cu124`–`cu129`), the NVIDIA driver must support the target CUDA version (`cu124` requires driver support for CUDA >= 12.4). In `auto` mode, CPU is used automatically if the driver requirement is not met; specifying `cu124`–`cu129` explicitly will not fall back to CPU.
- **Local Chinese-CLIP model**: the service loads models strictly from local directories declared in `models.json` (arbitrary paths are rejected and loading never falls back to a remote download).

---

## Quick Deployment Guide

### 1. Prepare the local model and `models.json`

Download the model files (for example, `OFA-Sys/chinese-clip-vit-base-patch16` from Hugging Face) into a local model root directory (such as `./models/chinese-clip-vit-base-patch16/`).

In addition to the weights file, the directory **must include** the configuration and tokenizer files required for inference (such as `config.json`, `preprocessor_config.json`, `vocab.txt`, `tokenizer_config.json`). Keep **exactly one** weights file inside the directory (such as `pytorch_model.bin` or `model.safetensors`); remove any extra weight formats (`.msgpack`, `.h5`, `.onnx`, etc.) or sharded indexes (`*.index.json`), or loading will fail with `model_dir_invalid` (or `model_sha256_unverifiable` when `model_weight_sha256` is configured).

Create `models.json` in the repository root based on [models.example.json](models.example.json):

```json
{
  "models_root": "./models",
  "models": [
    {
      "name": "chinese-clip-vit-base-patch16",
      "local_dir": "chinese-clip-vit-base-patch16",
      "weight_file": "pytorch_model.bin",
      "model_weight_sha256": "",
      "model_version": "1.0.0"
    }
  ]
}
```

Fields:
- `name` (**required**): model alias exposed by the service.
- `local_dir` (**required**): model subdirectory relative to `models_root`.
- `weight_file` (**required**): exact filename of the single weights file in `local_dir` (for example, `pytorch_model.bin` or `model.safetensors`).
- `model_weight_sha256` (optional): 64-character hexadecimal SHA-256 digest of the weights file (case-insensitive). If left empty, the model loads in unverified mode and `/model/status` reports `sha256_verified: false`.
- `model_version` (optional): model version string.

> **Relative path resolution**: `models_root` inside `models.json` is resolved **relative to the directory containing `models.json`**, whereas panel config paths (`models_config`) and CLI flags (`--config`, `--pkg-dir`) are resolved **relative to the panel process working directory**. Run commands from the repository root or use absolute paths.

### 2. (Recommended) Pre-install and verify the Python environment

> This step is recommended to avoid long dependency downloads during the first service startup. If skipped, `bootstrap.py` automatically creates and provisions a persistent virtual environment on startup (unless `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AUTO_BOOTSTRAP=0` is set).

Run from the repository root:

```powershell
python src/setup_env.py --device auto
python src/setup_env.py --check
```

- `--device` accepts `auto`, `cpu`, `cu124`, `cu126`, `cu128`, or `cu129` (`auto` detects CUDA and falls back to CPU if needed).
- **Keep device settings aligned**: `--device` here must match the panel's `torch_device` (or `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_TORCH_DEVICE` when running `bootstrap.py` directly). If they differ (for example, `cu126` installed manually while `auto` detects `cu129`), `bootstrap.py` treats the fingerprint as mismatched and rebuilds the venv. Use `auto` on both sides when unsure.
- Offline installation: pass `--find-links <wheels-dir>` (must include both the matching-device `torch` wheel and all wheels pinned in `src/requirements.lock.txt`).
- **Default venv locations** (stored outside the repository so plugin updates do not erase the environment):
  - Windows: `%USERPROFILE%\.lumichera\venvs\lumichera_plugin_imgtext_to_vector`
  - Linux / macOS: `$XDG_DATA_HOME/lumichera/venvs/lumichera_plugin_imgtext_to_vector` (or `~/.local/share/lumichera/venvs/lumichera_plugin_imgtext_to_vector`)
  - Override with `--venv-dir <path>` (or `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_VENV_DIR`), `--local` (installs into `src/.venv`), or `--force` (rebuilds).
- `--check` probes `ai.py --check-env` in order: package-local `src/.venv` → target persistent venv → current Python interpreter, and outputs JSON containing `"status": "ok"` when ready.

### 3. Start the service (choose one option)

#### Option A: Start and register via the Go management panel (recommended)

1. Optional: copy [panel-config.example.json](panel-config.example.json) to `panel-config.json` and customize as needed (or configure everything in the web UI after starting).
   - When `token` is left empty, the panel automatically generates a 64-character random hex token. If the placeholder string `REPLACE_WITH_64_HEX_RANDOM_TOKEN` is left in place, the panel fails to start and exits with `token must not be the example placeholder`; set `token` to `""` or a random value before starting.
2. Start the panel from the repository root:

**Windows (PowerShell):**

```powershell
# Run directly
go run . --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src

# Or build first and run the binary
go build -o lumichera-panel.exe .
.\lumichera-panel.exe --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src
```

**Linux / macOS (bash / zsh):**

```bash
# Run directly
go run . --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src

# Or build first and run the binary
go build -o lumichera-panel .
./lumichera-panel --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src
```

- Pass `--no-browser` on headless servers.
- Listening on a non-loopback address (such as `0.0.0.0:18090`) requires `--panel-auth-token <token>` or the `LUMICHERA_PANEL_AUTH_TOKEN` environment variable.
- Open `http://127.0.0.1:18090`:
  1. Save your model mapping (`models.json`) and deployment configuration. If Lumichera runs on a different host, set `service_host` to a reachable address (such as `0.0.0.0`) and set `advertise_url` to the base URL Lumichera can use to reach this service.
  2. Start the service and wait for the status card to report `ready` (initial model loading may take up to 600s; if it turns `failed`, check `error_code` and the sanitized error in the status card/logs).
  3. Add your target `lumichera_service` URL (the Lumichera host address, e.g. `http://<lumichera-host>:<port>`) and register. The full token is stored in the `token` field of `panel-config.json`; the panel UI only shows a masked summary, and clicking "轮换 Token" (Rotate Token) displays the new token once for copying (after rotating, click "重启" (Restart) and the panel will automatically unregister the old binding and re-register with the new token).

#### Option B: Run the standalone Python inference service directly (without the panel)

First generate a 64-character random hexadecimal token (`--token` is required; startup exits immediately if empty):

```powershell
python -c "import secrets; print(secrets.token_hex(32))"
```

Start the service from the repository root (binds to `127.0.0.1` by default):

**Windows (PowerShell):**

```powershell
python src/bootstrap.py `
  --host 127.0.0.1 `
  --port 18080 `
  --token "<64-character random hex token>" `
  --models-config models.json `
  --auto-load `
  --model-name chinese-clip-vit-base-patch16
```

**Linux / macOS (bash / zsh):**

```bash
python src/bootstrap.py \
  --host 127.0.0.1 \
  --port 18080 \
  --token "<64-character random hex token>" \
  --models-config models.json \
  --auto-load \
  --model-name chinese-clip-vit-base-patch16
```

> Change `--host` to `0.0.0.0` only when Lumichera needs to reach the service from another host, and ensure your token is kept secret and firewall rules are configured.

### 4. Verify service status

All endpoints require the `Authorization: Bearer <token>` header. Check model status once running:

**Windows (PowerShell):**

```powershell
curl.exe -H "Authorization: Bearer <64-character random hex token>" http://127.0.0.1:18080/model/status
# Or using PowerShell native cmdlet:
Invoke-RestMethod -Headers @{ Authorization = "Bearer <64-character random hex token>" } http://127.0.0.1:18080/model/status
```

**Linux / macOS (bash / zsh):**

```bash
curl -H "Authorization: Bearer <64-character random hex token>" http://127.0.0.1:18080/model/status
```

Status values (`status` field):
- `loading`: the model is currently loading; wait and check again.
- `ready`: the inference service is ready to accept embedding requests.
- `idle`: the HTTP server is running without a loaded model; call `POST /model/load` to load one.
- `failed`: model loading failed; inspect `error_code` and `error`, fix the issue, and call `POST /model/load` to recover without restarting.

See [src/API.en.md](src/API.en.md) for the full API contract and error codes.

---

## Troubleshooting

- **`401 Unauthorized`**: verify the `Authorization: Bearer <token>` header matches the token in `panel-config.json` or `--token`.
- **`model_dir_invalid` / `model_sha256_unverifiable`**: ensure the model directory has only a single weights file (no extra `.bin`, `.safetensors`, `.msgpack`, `.h5`, or `*.index.json` files) and no path traversal or escaping symlinks (reports `model_dir_invalid` without SHA-256 verification, or `model_sha256_unverifiable` when `model_weight_sha256` / `sha256` is configured).
- **`model_weight_missing`**: verify `weight_file` in `models.json` exactly matches the weights filename on disk, and that `models_root` resolves relative to `models.json`.
- **Long pause on first startup**: `bootstrap.py` may be downloading and provisioning the PyTorch venv; run Step 2 manually to monitor progress and device selection.
- **Port already in use / auto-assigned port**: check the service log for the conflicting address/port, choose another `--port` / `service_port` (`0` for auto-assign), or stop the conflicting process. When using auto-assigned port `0`, check the startup log for the actual bound port and update `advertise_url` and the Step 4 verification URL accordingly.

---

## Maintainers: Building the Registration Package

The registration package is a minimal `external` bundle (metadata, icon, and docs only; source code, models, and configs are forbidden):

```powershell
# Candidate package
python scripts/build_candidate.py

# Formal release package (includes LICENSE; see LICENSE-STATUS.en.md)
python scripts/build_candidate.py --include-license
```

Artifacts are written to `dist/` (both candidate and formal builds share the `candidate-<id>-<version>-any-any.zip` filename and differ by whether `LICENSE` is included; a release uploads only the ZIP and `release-assets.json`, while `candidate-metadata.json` stays local).

---

## Release and Compatibility Notes

This project is released and published in the Registry (concrete version is defined by `src/manifest.json` and the [GitHub Releases](https://github.com/Lumichera/lumichera_plugin_imgtext_to_vector/releases) page). Until reproducible acceptance records are added here, no platform or host compatibility matrix is claimed beyond what is stated in the Release notes.

If a candidate package was previously installed or registered with the deprecated `LumicheraPluginImgTextToVector` type, unregister it via the panel or `POST /appstore/expand/register/delete` and confirm no residue remains on the host (see [src/DEPLOYMENT.en.md](src/DEPLOYMENT.en.md) and [CHANGELOG.md](CHANGELOG.md)), then install and register using the identity declared by `src/manifest.json`; the panel rejects that deprecated type when loading `manifest.json`.
