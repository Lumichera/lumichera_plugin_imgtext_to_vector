# Image and Text Embedding External Registration Package

[简体中文](README.md)

This minimal `external` registration package for Lumichera / `lumichera_service` declares the identity of `lumichera_plugin_imgtext_to_vector` and includes deployment instructions. It contains no Python or Go source code, runtime environment, model weights, or runtime credentials.

## Plugin identity

The manifest is the sole source of plugin identity.

| Field | Value |
| --- | --- |
| `id` | `lumichera_plugin_imgtext_to_vector` |
| `kind` | `expand` |
| `type` | `ImageTextToVector` |
| `mode` | `external` |
| `protocol_version` | `1` |
| `health.path` | `/model/status` |

## Architecture

- **Registration package.** Provides the host with extension metadata, an icon, and deployment documentation. The official registration package includes the [Apache-2.0 license](LICENSE) when built with `--include-license`.
- **Standalone inference service.** Operators install, start, and maintain the Python Chinese-CLIP inference service and the Go management panel from the source repository. See the [deployment guide](DEPLOYMENT.en.md).
- **Required authentication and recovery.** The external service requires `Authorization: Bearer <token>`. If model loading fails, the HTTP process keeps listening and reports `status: "failed"`. After fixing the problem, use `POST /model/load` to return to `ready`.

## Compatibility

> The current build is a **candidate artifact**. Compatibility claims for platforms and host versions require acceptance testing on the target Lumichera host, covering installation, registration, recovery after disconnection, token and URL rotation, offline loading with real model weights, and rollback.
