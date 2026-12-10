# Lumichera 图文转向量插件

[English](README.en.md)

本项目提供独立部署的图文向量服务和注册管理面板。插件以 `external` 模式接入 Lumichera，能力类型为 `ImageTextToVector`。

- [部署与模型准备](src/DEPLOYMENT.md)
- [服务 API](src/API.md)
- [登记包说明](src/README.md)
- [Apache-2.0 许可证](LICENSE)及[授权范围](LICENSE-STATUS.md)
- [版本变更](CHANGELOG.zh-CN.md)

Python 服务依赖 Python 3.10–3.13 和本地 Chinese-CLIP 模型；管理面板使用 Go。环境安装、构建和启动命令见部署指南。登记包可使用 `python scripts/build_candidate.py` 构建；正式发布需加 `--include-license` 以在 ZIP 中附带 `LICENSE`（见[授权范围](LICENSE-STATUS.md)）。构建输出到 `dist/`，Release 仅上传 ZIP 与 `release-assets.json` 两个附件；`candidate-metadata.json` 仅为本地留档。

本项目已发布并经 Registry 收录，具体版本号以 `manifest.json` 和 Release 页面为准。宿主与真实模型验收的结论以 Release 说明和验收记录为准；在补充可复现的验收证据前，不声明具体平台或宿主版本兼容范围。若曾用已废弃类型（`LumicheraPluginImgTextToVector`）安装或注册过候选包，须先注销并确认宿主侧无残留，再按 `manifest.json` 声明的身份安装并注册；面板在加载 `manifest.json` 时会直接拒绝该类型。
