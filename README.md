# Lumichera 图文转向量插件

本项目提供独立部署的图文向量服务和注册管理面板。插件以 `external` 模式接入 Lumichera，能力类型为 `ImageTextToVector`。

- [部署与模型准备](src/DEPLOYMENT.md)
- [服务 API](src/API.md)
- [登记包说明](src/README.md)
- [官方 Registry 收录操作手册](docs/official-registry-release.md)
- [迁移与回滚](docs/migration-managed-to-external.md)
- [Apache-2.0 许可证](LICENSE)及[授权范围](LICENSE-STATUS.md)
- [版本变更](CHANGELOG.md)

Python 服务依赖 Python 3.10–3.13 和本地 Chinese-CLIP 模型；管理面板使用 Go。环境安装、构建和启动命令见部署指南。登记包可使用 `python scripts/build_candidate.py` 构建，输出为候选制品。

当前尚未完成目标宿主与真实模型验收、正式 Release 和 Registry 审批。旧登记若使用 `LumicheraPluginImgTextToVector` 类型，须先与宿主及 Registry 确认类型切换方案。
