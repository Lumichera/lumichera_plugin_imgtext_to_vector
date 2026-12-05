# 图文转向量外部推理服务 API（External 协议 v1）

[English](API.en.md)

本文档定义 `lumichera_plugin_imgtext_to_vector`（`type=ImageTextToVector`、`mode=external`、`protocol_version=1`）独立 Python 推理服务的 HTTP 契约。

---

## 1. 强制鉴权

所有 HTTP 接口（`/model/status`、`/model/load`、`/text_to_vector`、`/image_to_vector`、`/shutdown`）均强制校验：

```http
Authorization: Bearer <token>
```

- 服务启动必须提供非空 `--token`（仅 `--check-env` 为不监听 HTTP 的例外）。
- 缺失、格式错误或错误 Token 一律返回 **`401 Unauthorized`**，永不放行。

---

## 2. 接口契约

### 2.1 查询健康与模型状态

```http
GET /model/status
```

快速返回以下核心四字符串字段（任何时候均保证为字符串，不为 `null`）及诊断字段：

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

- `status`: `idle | loading | ready | failed`
- `error`: 正常时为 `""`；失败时为脱敏摘要（不含本地路径、Token 或堆栈）。
- `error_code`: 正常时为 `""`；失败时为稳定错误码。
- `model_version`: 独立模型版本字符串（不替代插件版本）。
- 自动加载失败或重试耗尽后，HTTP 进程**保持监听**并返回 `failed`，可通过 `POST /model/load` 恢复。

---

### 2.2 加载 / 恢复模型

```http
POST /model/load
Content-Type: application/json
```

请求体：

```json
{
  "model_name": "chinese-clip-vit-base-patch16",
  "sha256": "",
  "model_version": ""
}
```

规则：

- `model_name` 必须非空且匹配部署侧 `models.json` 预配置别名，不接受任意路径或远程模型名。
- `sha256` 为空或 64 位十六进制；提供时强制绑定并校验受控本地目录中的唯一实际权重，并在加载前后复核 TOCTOU。
- `model_version` 回填至 `/model/status`，不覆盖插件版本。
- 已加载（`ready`）或加载中（`loading`）返回 **`409 Conflict`**；处于 `failed` 或 `idle` 时允许加载恢复。

稳定错误码：

| `error_code` | HTTP | 说明 |
| --- | --- | --- |
| `model_not_configured` | 400 | 模型别名为空或未在部署注册表配置 |
| `model_sha256_invalid` | 400 | 提供的 `sha256` 非空且不是 64 位十六进制 |
| `model_dir_invalid` | 422 | 目录不存在、路径越界、符号链接逃逸、双权重或分片索引 |
| `model_weight_missing` | 422 | 配置的权重文件缺失 |
| `model_sha256_mismatch` | 422 | 实际权重摘要与期望不一致或加载期间发生篡改（TOCTOU） |
| `model_sha256_unverifiable` | 422 | 请求要求校验摘要但无法绑定唯一本地权重 |
| `model_device_unavailable` | 503 | 指定的计算设备不可用 |
| `model_load_failed` | 500 | 离线加载受控本地模型失败 |

---

### 2.3 文本转向量

```http
POST /text_to_vector
Content-Type: application/json
```

请求体：`{"text": "红色连衣裙"}`

- 仅接受 `application/json`（否则 `415`）。
- `text` 必须为严格字符串且 Trim 后非空（否则 `400`），超长返回 `413`。
- 成功响应仅包含 `{"vector": [...]}`：512 个有限浮点数，L2 范数误差 `<= 1e-4`。

---

### 2.4 图片转向量

```http
POST /image_to_vector
Content-Type: application/octet-stream
```

- 仅接受 `application/octet-stream`（否则 `415`）。
- 拒绝空体（`400`）、伪图片/损坏图片（`400`）与超限体（`413`）。
- 成功响应仅包含 `{"vector": [...]}`：512 个有限浮点数，L2 范数误差 `<= 1e-4`。

---

### 2.5 优雅关闭服务

```http
POST /shutdown
```

返回 `200` 并触发有界优雅关闭与资源释放。
