# Image and Text Embedding Inference Service API (External Protocol v1)

[简体中文](API.md)

This document defines the HTTP contract for the standalone Python inference service `lumichera_plugin_imgtext_to_vector` (`type=ImageTextToVector`, `mode=external`, `protocol_version=1`).

---

## 1. Required authentication

All HTTP endpoints (`/model/status`, `/model/load`, `/text_to_vector`, `/image_to_vector`, `/shutdown`) require the following header.

```http
Authorization: Bearer <token>
```

- Starting the service requires a nonempty `--token`. The `--check-env` command is exempt because it does not listen for HTTP requests.
- A missing, malformed, or incorrect token always yields **`401 Unauthorized`**.

---

## 2. Endpoints

### 2.1 Health and model status

```http
GET /model/status
```

The endpoint returns promptly. The four core fields are always strings, and diagnostic fields provide additional detail.

```json
{
  "status": "ready",
  "error": "",
  "error_code": "",
  "model_version": "1.0.0",
  "configured_model_name": "chinese-clip-vit-base-patch16",
  "loaded_model_name": "chinese-clip-vit-base-patch16",
  "device": "cuda",
  "model_weight_sha256": "<64-hex or empty>",
  "sha256_verified": true,
  "memory": {
    "model_bytes": 188000000,
    "allocated_bytes": 256000000,
    "reserved_bytes": 512000000,
    "device_total_bytes": 8589934592
  }
}
```

- `status` is one of `idle`, `loading`, `ready`, or `failed`.
- `error` is `""` during normal operation. On failure it contains a sanitized summary with local paths, tokens, and stack traces omitted.
- `error_code` is `""` during normal operation and a stable error code on failure.
- `model_version` is the independent version string for the model. The plugin retains its own version.
- If automatic loading fails or retries are exhausted, the HTTP process **keeps listening** and reports `failed`. Use `POST /model/load` to recover.

---

### 2.2 Load or recover a model

```http
POST /model/load
Content-Type: application/json
```

Request body

```json
{
  "model_name": "chinese-clip-vit-base-patch16",
  "sha256": "",
  "model_version": ""
}
```

- `model_name` must be a nonempty alias defined in the deployment's `models.json`. Arbitrary paths and remote model names are rejected.
- `sha256` must be empty or contain 64 hexadecimal digits. When supplied, the service binds it to the single actual weights file in the controlled local directory and verifies the digest before and after loading to guard against time-of-check to time-of-use (TOCTOU) changes.
- `model_version` is reported by `/model/status`. The plugin retains its own version.
- A model in `ready` or `loading` state yields **`409 Conflict`**. Loading is allowed in `failed` or `idle` state.

| Stable `error_code` | HTTP | Meaning |
| --- | --- | --- |
| `model_not_configured` | 400 | The alias is empty or missing from the deployment registry. |
| `model_sha256_invalid` | 400 | The supplied `sha256` is nonempty and does not contain exactly 64 hexadecimal digits. |
| `model_dir_invalid` | 422 | The directory is missing or out of bounds, a symlink escapes the directory, two weights files are present, or a sharded index is present. |
| `model_weight_missing` | 422 | The configured weights file is missing. |
| `model_sha256_mismatch` | 422 | The actual digest differs from the expected digest or the weights changed during loading (TOCTOU). |
| `model_sha256_unverifiable` | 422 | Digest verification was requested but could not be bound to a single local weights file. |
| `model_device_unavailable` | 503 | The requested compute device is unavailable. |
| `model_load_failed` | 500 | Offline loading of the controlled local model failed. |

---

### 2.3 Convert text to a vector

```http
POST /text_to_vector
Content-Type: application/json
```

Example request body is `{"text": "红色连衣裙"}`.

- Any content type other than `application/json` yields `415`.
- `text` must be a string and remain nonempty after trimming, otherwise the service returns `400`. Text exceeding the length limit yields `413`.
- A successful response contains only `{"vector": [...]}`. It has 512 finite floating-point values with an L2 norm error of `<= 1e-4`.

---

### 2.4 Convert an image to a vector

```http
POST /image_to_vector
Content-Type: application/octet-stream
```

- Any content type other than `application/octet-stream` yields `415`.
- An empty body or invalid or corrupt image yields `400`. A body exceeding the size limit yields `413`.
- A successful response contains only `{"vector": [...]}`. It has 512 finite floating-point values with an L2 norm error of `<= 1e-4`.

---

### 2.5 Shut down the service gracefully

```http
POST /shutdown
```

The endpoint returns `200` and initiates graceful shutdown and resource cleanup within a bounded time.
