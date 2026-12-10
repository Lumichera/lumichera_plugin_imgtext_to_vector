# 变更日志

[English](CHANGELOG.md)

## 未发布（Unreleased）

### 变更与修复

- 将 `panel-config.example.json` 中的 `token` 默认置空（留空由面板自动生成 64 位随机十六进制 Token），并在 `panel/config.go` 的 `Config.Normalize()` 中显式拒绝 `REPLACE_WITH_64_HEX_RANDOM_TOKEN` 占位字符串（含大小写变体），避免误用公开占位凭据启动服务。
- 完善根目录 [README.md](README.md)、[README.en.md](README.en.md) 部署教程，并同步更新 [models.example.json](models.example.json) 与 [src/DEPLOYMENT.md](src/DEPLOYMENT.md) / [src/DEPLOYMENT.en.md](src/DEPLOYMENT.en.md)（统一默认 `weight_file` 为 `pytorch_model.bin`、默认监听 `127.0.0.1`、补充 Windows PowerShell 命令写法与故障排查说明）。

## 1.0.1（已发布）

> **发布说明**：`1.0.1` 是在 `1.0.0` 基础上的维护版本。宿主与真实模型验收的结论以 Release 说明和验收记录为准；在补充可复现证据前，不声明具体平台或宿主版本兼容范围。

### 变更

- 注销改用 `POST /appstore/expand/register/delete` 并发送冻结的旧快照；注册仍使用 `POST /appstore/expand/register`。
- 移除面板 `/api/lumichera_service/{i}/cleanup-orphans` 接口。孤立快照改在显式注销与关闭流程中清理；删除失败时返回 `can_force`，允许显式强制删除本地记录。
- 面板错误提示与界面文案统一改为“删除本地记录”（强制删除时提示需人工核查远端残留）。
- `scripts/build_candidate.py` 输出官方文件名 `release-assets.json`（原为 `candidate-release-assets.json`），与 Release 附件命名一致；`candidate-metadata.json` 仅本地留档，不再作为发布附件。
- 登记包改为跨平台字节可复现：文本条目统一 LF、ZIP 使用固定 POSIX 元数据（`create_system=3`、`mode=0600`）。新增 `.gitattributes` 固定换行，Windows 构建不再产生与 Linux 不同的摘要。

### 新增

- 英文文档：`README.en.md`、`CHANGELOG.md`、`LICENSE-STATUS.en.md`，以及 `*.en.md` 版本的服务 API、部署指南和登记包说明。

### 文档

- 部署指南补充 `register/delete` 注销流程说明，并要求正式登记包通过 `--include-license` 附带 `LICENSE`。

## 1.0.0（已发布）

> **发布说明**：`1.0.0` 已发布并由 Registry 收录（tag `v1.0.0`）。未完成的验收项以 Release 说明与验收记录为准；在补充可复现证据前，不声明具体平台或宿主版本兼容范围。

### 变更与新增

- 项目自有代码、文档和插件图标采用 Apache-2.0 许可，并将许可证加入仓库与登记包源目录。
- 修正 External Manifest、登记面板和候选包构建器，统一使用标准能力类型 `ImageTextToVector`。该类型从未以 `1.0.0` 之前的版本发布；曾安装旧候选包的环境须先注销，再安装 `1.0.0`。

- **Manifest 与插件身份的唯一数据源**
  - 将 `lumichera_plugin_imgtext_to_vector/manifest.json` 由 `managed` 改为 `external`，并移除 `runtime` 区块。
  - 在 `panel/manifest.go` 中加入严格的 Go Manifest 校验，校验失败时拒绝继续。检查范围包括结构、身份、SemVer（禁止 `v` 前缀和 `+build` 元数据）、PNG 图标路径边界，并禁止 `runtime` 字段。
  - 移除面板配置和界面中可覆盖插件身份的字段。
- **Python 外部服务契约（`lumichera_plugin_imgtext_to_vector/ai.py`）**
  - 所有 HTTP 接口均强制 Bearer 鉴权。除 `--check-env` 外，空 `--token` 会导致启动失败。中间件鉴权失败时拒绝请求并返回 `401`。
  - 统一 `GET /model/status`，始终返回四个字符串字段（`status`、`error`、`error_code`、`model_version`），错误摘要经过脱敏。
  - 模型自动加载失败（`failed`）时保持 HTTP 进程监听，并支持通过 `POST /model/load` 恢复。
  - 扩展 `POST /model/load`，加入 `sha256`、`model_version` 和 8 个稳定的模型错误码。
  - 对 `/text_to_vector` 和 `/image_to_vector` 实施严格的输入输出校验，包括 Content-Type、空白文本、非字符串文本、伪图片、超限请求体，以及 512 个有限浮点数、L2 范数误差 `<= 1e-4` 的向量输出。
- **受控本地模型绑定（`lumichera_plugin_imgtext_to_vector/model_registry.py`）**
  - 通过部署侧的 `models.json` 将别名映射到本地目录，并拒绝路径穿越、符号链接逃逸、双权重文件、格式冲突及分片索引。
  - 将 `model_weight_sha256` 直接绑定到以 `local_files_only=True` 加载的本地权重，并在加载后再次校验以防范 TOCTOU 篡改。
  - 区分 `dependency_lock_sha256`、`model_weight_sha256` 和 `artifact_sha256` 三类摘要。
- **Go 面板登记状态机（`panel/registration.go`、`panel/server.go`、`main.go`）**
  - 为每个目标实现基于 `desired/current/generation/applied_generation` 的协调器，使用不可变的 `active_snapshot` 和 `pending_snapshot`，并持久化 `orphan_snapshots`。
  - Token、URL 或 Manifest 变更时先对旧绑定执行 `DELETE`，再对新绑定执行 `POST`。注销失败时保留 `active_snapshot`。服务停止期间，Token 或 URL 变更通过 `MarkPendingConfigChange()` 记为待处理，等到 `OnServiceStarted()` 时再登记。
  - 统一可取消的工作任务上下文，并为旧代次的 `POST` 增加补偿性 `DELETE`，覆盖成功、取消、超时、连接断开和远端结果未知的情况。补偿失败时持久化为 `orphan_snapshots`，可通过 `POST /api/lumichera_service/{i}/cleanup-orphans` 清理。
  - **面板 API 的破坏性变更及宿主命名统一（`lumichera_service`）**
    - 以 `POST /api/lumichera_service/register`、`POST /api/lumichera_service/{i}/register`、`POST /api/lumichera_service/{i}/unregister`、`POST /api/lumichera_service/{i}/cleanup-orphans` 及 `DELETE /api/lumichera_service/{i}` 替换旧的 `/api/nas/*` 路由。旧路由现返回 `404`，调用方须切换到新 URL。
    - 将面板配置和 `/api/state` 的 `nas_targets` / `nas_url` 字段迁移为 `lumichera_service_targets` / `lumichera_service_url`，并移除旧配置兼容。面板启动时严格解码 JSON，拒绝未知或旧字段，包括任意快照中的 `nas_targets`、`nas_url`，以及 `plugin_id` / `plugin_name` / `description` / `author` / `homepage`、`registered`、`legacy_registered`、`legacy_confirmation_required`。从带有非空目标列表的旧配置升级时，须先清理远端旧登记或将可用快照迁移至现行结构，再启动面板。
  - 按错误类别执行有界、可取消的重试。`400`、`401`、`403`、模式冲突或返回 `500` 的健康检查失败均不会自动重试。
  - 移除旧的 `registered`、`legacy_registered` 和 `legacy_confirmation_required` 持久化记录、API 字段、界面提示及回退注销逻辑。登记生命周期统一使用 `desired_state`、`current_state`、`auto_restore` 和持久化登记快照。
  - 关闭时采用统一超时完成注销，先等待运行中的任务和补偿操作，再重新读取活动和孤立快照并完成清理。
  - 在 `/api/state` 中以 `has_token` 和 `token_masked` 隐藏 Bearer Token，轮换时仅一次返回 `token_once`。非回环地址监听必须提供 `--panel-auth-token`，并移除硬编码的 `/icon.png` 回退路径。
- **候选包构建与文档**
  - 新增 `scripts/build_candidate.py`。构建器按 Manifest 声明的图标动态生成候选 ZIP 白名单，严格生成官方 V1 `candidate-release-assets.json`（`artifacts/file/os/arch`）及独立的 `candidate-metadata.json`，检查 `name` 的 32 字节 UTF-8 长度限制和 PNG 的 1024 像素限制，并扫描敏感值和包结构。
  - 新增 `lumichera_plugin_imgtext_to_vector/README.md`、`lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md`、`docs/migration-managed-to-external.md`、`docs/external-architecture-implementation.md`、`models.example.json`、`panel-config.example.json` 和 `LICENSE-STATUS.md`。
