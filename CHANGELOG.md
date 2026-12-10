# Changelog

[简体中文](CHANGELOG.zh-CN.md)

## Unreleased

### Changed & Fixed

- Emptied the default `token` in `panel-config.example.json` (the panel auto-generates a 64-hex random token when empty) and updated `Config.Normalize()` in `panel/config.go` to reject the `REPLACE_WITH_64_HEX_RANDOM_TOKEN` placeholder (case-insensitive) at startup.
- Expanded the deployment guide in [README.md](README.md) and [README.en.md](README.en.md), and synchronized [models.example.json](models.example.json), [src/DEPLOYMENT.md](src/DEPLOYMENT.md), and [src/DEPLOYMENT.en.md](src/DEPLOYMENT.en.md) (aligned default `weight_file` to `pytorch_model.bin`, defaulted standalone `--host` to `127.0.0.1`, and added Windows PowerShell commands and troubleshooting notes).

## 1.0.1 (Released)

> **Release notice**: `1.0.1` is a maintenance release on top of `1.0.0`. Host and real-model acceptance results follow the release notes and acceptance records; no specific platform or host version compatibility range is claimed until reproducible evidence is added.

### Changed

- Unregistration now uses `POST /appstore/expand/register/delete` with the frozen old snapshot, while registration remains `POST /appstore/expand/register`.
- Removed the panel `/api/lumichera_service/{i}/cleanup-orphans` endpoint. Orphan snapshots are cleaned during explicit unregistration and shutdown, and a failed removal now reports `can_force` for explicit local record deletion.
- Panel error messages and UI copy now describe removal as deleting the local record (with manual remote verification when forced).
- `scripts/build_candidate.py` now emits the official `release-assets.json` filename (previously `candidate-release-assets.json`) to match the release asset name; `candidate-metadata.json` is local-only and no longer a release asset.
- Registration packages are now byte-reproducible across platforms: text entries are forced to LF and ZIP entries use fixed POSIX metadata (`create_system=3`, `mode=0600`). A new `.gitattributes` pins line endings so Windows builds no longer produce digests that differ from Linux.

### Added

- English documentation: `README.en.md`, `CHANGELOG.md`, `LICENSE-STATUS.en.md`, and the `*.en.md` API, deployment, and registration package guides.

### Docs

- Deployment guide now documents the `register/delete` unregistration flow and requires `LICENSE` in formal registration packages built with `--include-license`.

## 1.0.0 (Released)

> **Release notice**: `1.0.0` is released and published in the Registry (tag `v1.0.0`). Any outstanding acceptance items follow the release notes and acceptance records; no specific platform or host version compatibility range is claimed until reproducible evidence is added.

### Changed / Added

- Licensed the project-owned code, documentation, and plugin icon under Apache-2.0 and added the license to the repository and registration package source.
- Corrected the external manifest, registration panel, and candidate builder to use the standard `ImageTextToVector` capability type. No release before `1.0.0` ever used the previous type; environments that installed an old candidate package must unregister it before installing `1.0.0`.

- **Manifest & Identity Single Source of Truth**:
  - Switched `lumichera_plugin_imgtext_to_vector/manifest.json` from `managed` to `external` and removed the `runtime` block.
  - Added strict fail-closed Go manifest validation in `panel/manifest.go` (schema, identity, SemVer without `v`/`+build`, PNG icon containment, forbidden `runtime`).
  - Removed plugin identity override fields from panel config and UI.
- **Python External Service Contract (`lumichera_plugin_imgtext_to_vector/ai.py`)**:
  - Enforced mandatory Bearer authentication on all HTTP endpoints (empty `--token` fails startup except `--check-env`; middleware fails closed with `401`).
  - Standardized `GET /model/status` to always return 4 string fields (`status`, `error`, `error_code`, `model_version`) with sanitized error summaries.
  - Kept HTTP process alive on model auto-load failure (`failed`) and enabled recovery via `POST /model/load`.
  - Extended `POST /model/load` with `sha256`, `model_version`, and 8 stable model error codes.
  - Enforced strict input/output validation on `/text_to_vector` and `/image_to_vector` (Content-Type, blank text, non-string text, fake images, oversized payloads, 512-dim finite vectors with L2 error `<= 1e-4`).
- **Controlled Local Model Binding (`lumichera_plugin_imgtext_to_vector/model_registry.py`)**:
  - Added deployment-side alias-to-local-dir mapping (`models.json`), rejecting path traversal, symlink escapes, dual weight files, format conflicts, and sharded indexes.
  - Bound `model_weight_sha256` directly to the local weight loaded with `local_files_only=True` and re-verified post-load for TOCTOU protection.
  - Separated three SHA-256 names: `dependency_lock_sha256`, `model_weight_sha256`, `artifact_sha256`.
- **Go Panel Registration State Machine (`panel/registration.go`, `panel/server.go`, `main.go`)**:
  - Implemented per-target `desired/current/generation/applied_generation` coordinator with immutable `active_snapshot`/`pending_snapshot` and persisted `orphan_snapshots`.
  - Enforced `old DELETE -> new POST` on Token/URL/Manifest changes, preserving `active_snapshot` on failed unregister; deferred Token/URL registration when service is stopped via `MarkPendingConfigChange()` until `OnServiceStarted()`.
  - Unified cancellable worker context and added compensating `DELETE` for stale-generation `POST` across success, cancel, timeout, connection drop, and unknown remote outcomes, persisting failed compensations as `orphan_snapshots` with `POST /api/lumichera_service/{i}/cleanup-orphans`.
  - **Breaking Panel API & Host Naming Alignment (`lumichera_service`)**:
    - Replaced legacy `/api/nas/*` routes with `POST /api/lumichera_service/register`, `POST /api/lumichera_service/{i}/register`, `POST /api/lumichera_service/{i}/unregister`, `POST /api/lumichera_service/{i}/cleanup-orphans`, and `DELETE /api/lumichera_service/{i}` (legacy `/api/nas/*` routes now return `404`; callers must switch to the new URLs).
    - Migrated panel config and `/api/state` fields from `nas_targets` / `nas_url` to `lumichera_service_targets` / `lumichera_service_url`, and removed legacy config compatibility. Panel startup now performs strict JSON decoding and rejects unknown or legacy fields (`nas_targets`, `nas_url` in any snapshot, `plugin_id`/`plugin_name`/`description`/`author`/`homepage`, `registered`, `legacy_registered`, `legacy_confirmation_required`). Operators upgrading from legacy configs with non-empty targets must clean up old remote registrations first or migrate usable snapshots to the current schema before starting the panel.
  - Implemented classified bounded cancellable retries (no auto-retry on 400/401/403/mode conflict/500 health failure).
  - Removed legacy `registered`, `legacy_registered`, and `legacy_confirmation_required` persistence, API fields, UI prompts, and fallback unregistration; registration lifecycle relies exclusively on `desired_state`, `current_state`, `auto_restore`, and persisted registration snapshots.
  - Added unified-timeout shutdown unregistration that waits for active workers/compensations before re-reading active/orphan snapshots and finalizing cleanup.
  - Masked Bearer Token in `/api/state` (`has_token`/`token_masked`), added one-time `token_once` on rotation, enforced `--panel-auth-token` for non-loopback listening, and removed hardcoded `/icon.png` fallback.
- **Candidate Packaging & Documentation**:
  - Added `scripts/build_candidate.py` dynamic manifest-icon whitelist candidate ZIP builder, strict official V1 `candidate-release-assets.json` (`artifacts/file/os/arch`), independent `candidate-metadata.json`, 32 UTF-8 byte `name` & 1024px PNG checks, and secret/structure scanner.
  - Added `lumichera_plugin_imgtext_to_vector/README.md`, `lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md`, `docs/migration-managed-to-external.md`, `docs/external-architecture-implementation.md`, `models.example.json`, `panel-config.example.json`, and `LICENSE-STATUS.md`.
