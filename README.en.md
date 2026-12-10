# Lumichera Image and Text Embedding Plugin

[简体中文](README.md)

This project provides a standalone image and text embedding service and a registration management panel. The plugin integrates with Lumichera in `external` mode and exposes the `ImageTextToVector` capability.

- [Deployment and model setup](src/DEPLOYMENT.en.md)
- [Service API](src/API.en.md)
- [Registration package](src/README.en.md)
- [Apache-2.0 license](LICENSE) and [license scope](LICENSE-STATUS.en.md)
- [Changelog](CHANGELOG.md)

The service requires Python 3.10–3.13 and a local Chinese-CLIP model. The management panel uses Go. See the deployment guide for environment setup, build, and startup commands. Run `python scripts/build_candidate.py` to build the registration package; a formal release also needs `--include-license` so the ZIP carries `LICENSE` (see [license scope](LICENSE-STATUS.en.md)). Artifacts go to `dist/`; a release uploads only the ZIP and `release-assets.json`, while `candidate-metadata.json` stays local.

This project is released and published in the Registry; the concrete version is defined by `manifest.json` and the Release page. Host and real-model acceptance results follow the release notes and acceptance records; no specific platform or host version compatibility range is claimed here until reproducible acceptance evidence is added. If a candidate package was previously installed or registered with the deprecated `LumicheraPluginImgTextToVector` type, unregister it and confirm no residue remains on the host, then install and register using the identity declared by `manifest.json`; the panel rejects that type when loading `manifest.json`.
