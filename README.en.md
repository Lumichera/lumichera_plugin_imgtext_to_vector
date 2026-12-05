# Lumichera Image and Text Embedding Plugin

[简体中文](README.md)

This project provides a standalone image and text embedding service and a registration management panel. The plugin integrates with Lumichera in `external` mode and exposes the `ImageTextToVector` capability.

- [Deployment and model setup](src/DEPLOYMENT.en.md)
- [Service API](src/API.en.md)
- [Registration package](src/README.en.md)
- [Apache-2.0 license](LICENSE) and [license scope](LICENSE-STATUS.en.md)
- [Changelog](CHANGELOG.md)

The service requires Python 3.10–3.13 and a local Chinese-CLIP model. The management panel uses Go. See the deployment guide for environment setup, build, and startup commands. Run `python scripts/build_candidate.py` to build a candidate registration package.

Acceptance testing with the target host and real model weights, the official release, and Registry approval are pending. If an existing registration uses the `LumicheraPluginImgTextToVector` type, confirm the migration plan with the host and Registry first.
