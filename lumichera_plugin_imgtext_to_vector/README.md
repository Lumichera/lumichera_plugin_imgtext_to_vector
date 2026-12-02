# 图文转向量（`lumichera_plugin_imgtext_to_vector`）External 登记包

本包为 Lumichera / Lumichera NAS 的最小 `external` 登记包，仅声明扩展身份与部署说明，不包含 Python/Go 源码、运行环境、模型权重或任何运行凭据。

## 插件身份（唯一数据源：`manifest.json`）

| 字段 | 值 |
| --- | --- |
| `id` | `lumichera_plugin_imgtext_to_vector` |
| `kind` | `expand` |
| `type` | `LumicheraPluginImgTextToVector` |
| `mode` | `external` |
| `protocol_version` | `1` |
| `health.path` | `/model/status` |

## 架构说明

- **登记包职责**：仅向宿主声明扩展元数据与图标（`manifest.json`、`icon.png`、`README.md`、`DEPLOYMENT.md`；`LICENSE` 仅在授权来源确认后加入）。
- **独立推理服务**：Python Chinese-CLIP 推理服务与 Go 管理面板由部署方从独立源码仓库安装、启动和维护，详见 [DEPLOYMENT.md](./DEPLOYMENT.md)。
- **强制鉴权与可恢复语义**：外部服务强制要求 `Authorization: Bearer <token>`；模型加载失败时 HTTP 保持监听并返回 `status: "failed"`，修复后可通过 `POST /model/load` 恢复为 `ready`。

## 兼容范围声明

> 当前构建为 **候选制品（Candidate）**。在完成目标 Lumichera 宿主版本的真实安装、注册、掉线恢复、Token/URL 轮换、离线真实模型加载与回滚验收前，不声明未经实测的平台或宿主版本兼容范围。
