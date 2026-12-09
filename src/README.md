# 图文转向量（`lumichera_plugin_imgtext_to_vector`）External 登记包

[English](https://github.com/Lumichera/lumichera_plugin_imgtext_to_vector/blob/main/src/README.en.md)

本包为 Lumichera / `lumichera_service` 的最小 `external` 登记包，仅声明扩展身份与部署说明，不包含 Python/Go 源码、运行环境、模型权重或任何运行凭据。

## 插件身份（唯一数据源：`manifest.json`）

| 字段 | 值 |
| --- | --- |
| `id` | `lumichera_plugin_imgtext_to_vector` |
| `kind` | `expand` |
| `type` | `ImageTextToVector` |
| `mode` | `external` |
| `protocol_version` | `1` |
| `health.path` | `/model/status` |

## 架构说明

- **登记包职责**：向宿主提供扩展元数据、图标及部署文档。正式登记包通过 `--include-license` 附带 [Apache-2.0 许可证](LICENSE)。
- **独立推理服务**：Python Chinese-CLIP 推理服务与 Go 管理面板由部署方从独立源码仓库安装、启动和维护，详见 [DEPLOYMENT.md](./DEPLOYMENT.md)。
- **强制鉴权与可恢复语义**：外部服务强制要求 `Authorization: Bearer <token>`；模型加载失败时 HTTP 保持监听并返回 `status: "failed"`，修复后可通过 `POST /model/load` 恢复为 `ready`。

## 兼容范围声明

> 本项目已发布并收录于 Registry，版本号以 `manifest.json` 与 Release 页面为准。本项目不声明未经实测的平台或宿主版本兼容范围；实际兼容结论以 Release 说明与验收记录为准。
