# 图文转向量插件 External 化实施文档

本文档记录 `lumichera_plugin_imgtext_to_vector`（`id = "lumichera_plugin_imgtext_to_vector"`、`type = "LumicheraPluginImgTextToVector"`、`protocol_version = "1"`）从“managed 安装包 + 面板反向注册”混合实现全面整改为规范 **`external` 架构**的完整实施流程、架构设计、关键改动、复审整改闭环、自动化验证结果与剩余发布门禁。

- **对应实施方案**：`plan.md`（图文转向量插件 external 化完整实施方案）
- **迁移与回滚操作手册**：[docs/migration-managed-to-external.md](./migration-managed-to-external.md)
- **外部 API 契约**：[lumichera_plugin_imgtext_to_vector/API.md](../lumichera_plugin_imgtext_to_vector/API.md)
- **独立部署指南**：[lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md](../lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md)
- **当前制品阶段**：**候选制品（Candidate）**
  - **本地官方 CLI 静态验包**：**通过**（`inspect` 与本地 `verify-release` 返回 `ok: true`、0 错误、0 警告，仅验证候选 ZIP 白名单、Manifest、PNG 及 V1 `artifacts/file/os/arch` 静态合规）。
  - **GitHub Release / Registry 身份验包**：**待执行**（尚未取得 GitHub Asset ID、线上 Release 附件身份清单、Registry 审批、License 确认、离线真实权重与目标 Lumichera 宿主全链路验收，不产生正式发布结论）。

---

## 1. 整改目标与边界

### 1.1 核心目标

1. **固定身份沿用**：保持 `id = "lumichera_plugin_imgtext_to_vector"`、`kind = "expand"`、`type = "LumicheraPluginImgTextToVector"`、`protocol_version = "1"`，运行模式规范切换为 `mode = "external"`。
2. **登记包与运行服务彻底解耦**：Lumichera 安装包收敛为最小白名单 `external` 登记 ZIP；Python 推理服务由部署方独立安装、启动和维护；Go 管理面板仅管理独立服务与 external 注册生命周期。
3. **Manifest 单一数据源（Fail-Closed）**：`lumichera_plugin_imgtext_to_vector/manifest.json` 是注册身份、类型、版本、协议、名称（`<= 32` UTF-8 字节）、作者、描述、主页和图标（PNG `<= 1024×1024`）的唯一数据源；面板配置不可覆盖插件身份，`/icon.png` 亦不回退硬编码路径，校验失败或旧配置冲突时严格阻断注册。
4. **可恢复的 External 服务契约**：强制全接口 Bearer 鉴权（空 Token 拒绝启动，仅 `--check-env` 例外）；`/model/status` 恒定返回四个字符串字段；模型加载失败时 HTTP 进程保持监听并返回 `failed`，修复后可通过 `POST /model/load` 恢复至 `ready`。
5. **受控本地模型绑定与三类摘要隔离**：模型别名仅映射到受控本地目录与唯一权重文件，强制离线加载（`local_files_only=True`）；提供 `model_weight_sha256`（请求或部署配置任一侧声明）时强制绑定并在加载前后复核控制 TOCTOU，未提供时以显式未校验模式加载并标记 `sha256_verified=false`；严格隔离 `dependency_lock_sha256`、`model_weight_sha256`、`artifact_sha256`。
6. **状态机驱动的注册协调与旧配置安全迁移**：每个 NAS 目标维护独立 `desired/current/generation/applied_generation` 与冻结快照；Token/URL/Manifest 变更严格执行 `旧 DELETE -> 新 POST`；过期 generation 的远端 POST 成功或中途被取代时自动执行补偿 `DELETE` 并在失败时持久化 `orphan_snapshots`；旧配置中的 `registered=true` 迁移后默认 `auto_restore=false` 并要求人工确认。

### 1.2 范围边界

- **范围内**：`managed -> external` 迁移门槛与回滚手册、Manifest 单一数据源、Python external HTTP 契约、受控本地模型绑定、Go 面板注册状态机与补偿注销、面板脱敏与非回环鉴权、旧配置迁移、UI 更新、白名单候选 ZIP、官方 V1 结构 `candidate-release-assets.json` + 独立 `candidate-metadata.json` 及自动化验证。
- **范围外**：修改 Lumichera 宿主或官方 Registry 代码；未经确认自动执行同 ID 线上切换或提交正式 Release；将源码、venv、模型权重、真实 Token 或 NAS 地址打入登记包；声明未经实测的宿主/平台兼容范围。

---

## 2. 架构与协同流程

```mermaid
flowchart TB
    subgraph Pkg["最小 External 登记包 (Candidate ZIP 白名单)"]
        M["manifest.json\n(单一身份源, mode=external, 无 runtime)"]
        IC["icon.png (PNG <= 1024x1024)"]
        RD["README.md / DEPLOYMENT.md"]
    end

    subgraph Panel["Go 本地管理面板 (main.go + panel/)"]
        MP["manifest.go\n严格解析 · 32B UTF-8 · PNG 尺寸 · 旧身份冲突检测\n(Fail-Closed)"]
        CF["config.go\n纯部署参数 · 令牌脱敏视图 · 旧 registered=true 迁移"]
        RM["registration.go\n每目标 desired/current/generation 状态机\n旧 DELETE -> 新 POST · 过期 POST 补偿 DELETE & orphan 持久化"]
        SM["manager.go\n子进程启停 & 4 字符串状态同步"]
    end

    subgraph PySvc["独立 Python External 服务 (lumichera_plugin_imgtext_to_vector/)"]
        BT["bootstrap.py / setup_env.py\ndependency_lock_sha256 环境校验"]
        AI["ai.py\n强制 Bearer 鉴权 · 4 字符串状态 · 失败保活"]
        MR["model_registry.py\n别名映射 · 唯一权重布局 · model_weight_sha256 加载前后复核"]
    end

    subgraph Host["目标 Lumichera NAS / Lumichera 宿主"]
        REG["POST / DELETE /appstore/expand/register\n(RSA-OAEP-SHA256 + AES-128-CBC)"]
        PROBE["回调探测 GET /model/status\n业务调用 /text_to_vector & /image_to_vector"]
    end

    M --> MP
    IC --> MP
    MP --> RM
    CF --> RM
    CF --> SM
    SM -- "--token / --models-config / --auto-load" --> BT
    BT --> AI
    AI --> MR
    RM -- "冻结快照加密注册/注销/补偿清理" --> REG
    REG --> PROBE
    PROBE --> AI
```

---

## 3. 分阶段实施流程与执行记录

### 阶段 0：发布与迁移证据准备（已完成本地手册与脱敏模板；外部签核待补齐）

1. 编写 [docs/migration-managed-to-external.md](./migration-managed-to-external.md)，明确同 ID `managed -> external` 切换的 9 项阻断门槛、5 类迁移前备份清单、9 步正向迁移流程以及 7 步回滚流程（含“注销失败必须标记回滚未完成”的硬性规则）。
2. 提供零真实敏感值的配置模板：
   - [models.example.json](../models.example.json)：受控本地模型映射配置模板。
   - [panel-config.example.json](../panel-config.example.json)：仅保留部署参数的面板配置模板。
3. 创建 [LICENSE-STATUS.md](../LICENSE-STATUS.md)，明确在授权来源未确认前不自动伪造 `LICENSE`。
4. 更新 [.gitignore](../.gitignore)，确保 `panel-config.json`、`models.json`、`dist/` 与构建产物不进入版本库。

---

### 阶段 1：Manifest 与身份单一数据源（已完成并验证）

1. **切换 Manifest 为 External 规范**（[lumichera_plugin_imgtext_to_vector/manifest.json](../lumichera_plugin_imgtext_to_vector/manifest.json)）：
   - 将 `mode` 由 `"managed"` 切换为 `"external"`；
   - 完整删除 `runtime` 块（确保不包含 `runtime.env_type` 或任何托管启动命令）；
   - 保留 `schema_version=1`、`id="lumichera_plugin_imgtext_to_vector"`、`kind="expand"`、`type="LumicheraPluginImgTextToVector"`、`protocol_version="1"`、`health.path="/model/status"` 及标准元数据。
2. **实现 Go 严格解析与 Fail-Closed 校验层**（[panel/manifest.go](../panel/manifest.go)）：
   - 校验 `schema_version`、`kind`、`type`、`id`（含 `ValidateAppID`）、`mode="external"`、`protocol_version="1"`；
   - `name` 严格按 **UTF-8 字节数 `1..32`** 校验（`len(m.Name) <= 32` 且 `utf8.ValidString`），与 Python 打包器及 Manifest 测试保持一致；
   - 严格校验无 `v` 前缀、无 `+build` 后缀的 SemVer（`ValidateSemVer`）；
   - 拒绝存在非空 `runtime` 字段的 external 清单；
   - 校验 `icon` 为包内安全相对路径（拒绝 `..`、绝对路径、盘符、符号链接逃逸），验证文件大小（`<= 1 MiB`）、PNG 魔数、`png.DecodeConfig` 及宽高上限 **`<= 1024×1024`**；
   - [panel/server.go](../panel/server.go) 的 `/icon.png` 严格只返回经 `ResolveManifest()` 校验通过的图标字节，Manifest 失败时直接返回 `404`（移除硬编码文件回退）；
   - 实现 `CheckLegacyIdentityConflict()` 与 `CheckVersionMatch()`，对旧配置身份冲突和版本不匹配一律 fail-closed。
3. **移除面板配置与客户端回退默认值**：
   - [panel/config.go](../panel/config.go) 移除 `PluginID/PluginName/Description/Author/Homepage` 配置项，仅在加载旧文件时提取用于冲突检测；
   - [panel/nas.go](../panel/nas.go) 移除缺失 `version`/`type`/`protocol_version` 时的默认值回退，同时按 UTF-8 字节数校验 `req.Name <= 32`。
4. **单元测试**：[panel/manifest_test.go](../panel/manifest_test.go) 与 [lumichera_plugin_imgtext_to_vector/test_manifest.py](../lumichera_plugin_imgtext_to_vector/test_manifest.py) 覆盖非法字段、33 字节中文名拒绝、32 字节名通过及 `1025×16` / `1025×256` 超尺寸 PNG 拒绝。

---

### 阶段 2：Python External 服务协议改造（已完成并验证）

改造 [lumichera_plugin_imgtext_to_vector/ai.py](../lumichera_plugin_imgtext_to_vector/ai.py) 并同步 [panel/manager.go](../panel/manager.go)：

1. **全接口强制 Bearer 鉴权**：
   - 启动 HTTP 服务时 `--token` 为必填项，空 Token 直接退出（仅 `--check-env` 例外）；
   - `TokenAuthMiddleware` 取消空 Token 放行逻辑，对缺失、格式错误或错误 Token 一律常量时间比对后返回 `401`。
2. **四字符串健康状态契约**：
   - `GET /model/status` 始终返回字符串类型的 `status`（`idle | loading | ready | failed`）、`error`（脱敏摘要，正常为 `""`）、`error_code`（稳定错误码，正常为 `""`）、`model_version`（独立模型版本，不覆盖插件版本），绝不返回 `null`。
3. **可恢复失败语义（取消自动加载耗尽退出）**：
   - 自动加载遇到确定性配置/校验错误或瞬态重试耗尽后，**不再调用致命退出**，HTTP 进程保持监听并持续返回 `status="failed"`、`error_code` 与脱敏 `error`；
   - 操作者修复模型文件或配置后，可直接调用 `POST /model/load` 从 `failed` 恢复至 `loading -> ready`。
4. **扩展 `POST /model/load`**：
   - 接收 `{"model_name": "...", "sha256": "", "model_version": ""}`；
   - 仅接受 `application/json` 与预配置模型别名，校验 `sha256` 为空或 64 位十六进制；
   - `ready` 或 `loading` 期间返回 `409 Conflict`；`idle` 或 `failed` 允许加载并重新读取部署注册表以即时生效修复结果。
5. **业务接口严格输入/输出校验**：
   - `POST /text_to_vector`：强制 `Content-Type: application/json`，要求 `text` 为严格字符串且 Trim 后非空（超限返回 `413`）；
   - `POST /image_to_vector`：强制 `Content-Type: application/octet-stream`，限制最大体积 `20 MiB` 与最大像素数，拒绝空体、伪图片与损坏图片（`400`）；
   - 成功响应**仅**返回 `{"vector": [...]}`，输出前校验 512 维、全部元素为有限浮点数（拒绝 NaN/Infinity）且 L2 范数误差 `<= 1e-4`。
6. **面板状态同步**：[panel/manager.go](../panel/manager.go) 的 `ModelStatus` 同步新增 `error_code`、`model_version`、`model_weight_sha256`、`sha256_verified`，并将 `--models-config`、`--models-root`、`--model-sha256`、`--model-version` 透传给推理进程。

---

### 阶段 3：受控本地模型绑定与三类摘要隔离（已完成并验证）

1. **新增 [lumichera_plugin_imgtext_to_vector/model_registry.py](../lumichera_plugin_imgtext_to_vector/model_registry.py)**：
   - 从部署侧 `models.json` 加载逻辑别名到受控目录的映射（`name`、`local_dir`、`weight_file`、`model_weight_sha256`、`model_version`）；
   - 路径安全边界：拒绝空路径、绝对路径、盘符前缀、`..` 穿越以及 `os.path.realpath` 逃逸 `models_root`/`local_dir` 的符号链接；
   - 唯一权重布局检查：扫描目录下全部权重扩展名及分片索引（`*.index.json`、`*-00001-of-*`），拒绝双权重文件、格式冲突和分片布局；
   - 加载绑定与离线强制：`ai.py` 仅将校验后的本地目录传给 `from_pretrained(local_dir, local_files_only=True, use_safetensors=...)`，禁止以远程别名回退下载；
   - **摘要策略与 TOCTOU 复核**：
     - 当请求或 `models.json` 任一侧提供 `model_weight_sha256` 时，加载前强制校验实际权重摘要并在加载完成后再次复核（`verify_before_load` + `verify_after_load`）控制 TOCTOU；
     - 当请求要求校验摘要但无法绑定唯一本地权重时，fail-closed 返回 `model_sha256_unverifiable`；
     - 当请求与 `models.json` 均未提供 `model_weight_sha256` 时，允许以显式未校验模式加载：输出警告日志、将 `/model/status` 中的 `sha256_verified` 置为 `false`、`model_weight_sha256` 置为 `""`，绝不伪造摘要（仍执行唯一布局与加载期 TOCTOU 防篡改复核）；
   - 完整实现全部 8 个稳定错误码：`model_not_configured`、`model_dir_invalid`、`model_weight_missing`、`model_sha256_invalid`、`model_sha256_mismatch`、`model_sha256_unverifiable`、`model_load_failed`、`model_device_unavailable`。
2. **三类 SHA-256 严格区分**：
   - 更新 [lumichera_plugin_imgtext_to_vector/setup_env.py](../lumichera_plugin_imgtext_to_vector/setup_env.py) 与 [lumichera_plugin_imgtext_to_vector/test_bootstrap.py](../lumichera_plugin_imgtext_to_vector/test_bootstrap.py)，将 venv 环境指纹摘要字段规范命名为 `dependency_lock_sha256`；
   - 模型权重摘要统一命名为 `model_weight_sha256`；
   - 登记包附件摘要统一命名为 `artifact_sha256`。

---

### 阶段 4：Go 面板注册状态机、补偿注销、安全加固与 UI 更新（已完成并验证）

1. **独立目标状态机协调器与过期补偿注销**（[panel/registration.go](../panel/registration.go)）：
   - 持久化状态字段：`auto_restore`、`legacy_confirmation_required`、`desired_state`、`current_state`、`generation`、`applied_generation`、`active_snapshot`、`pending_snapshot`、`orphan_snapshots`、`retry_attempt`、`next_retry_at`、`last_error`、`last_sync`；
   - **管理器级生命周期上下文（与调用方 HTTP Context 解耦）**：`RegistrationManager` 持有独立 `lifeCtx`，所有目标 Worker（首次 `POST`、重试与补偿）均运行在 `lifeCtx` 派生上下文下并纳入 `WaitGroup` 追踪；浏览器断开或调用方 HTTP Context 取消不会中断在途注册 Worker；
   - **Generation 严格防乱序、全量未知结果防护与写前持久化（WAL）**：
     - 每次用户操作或 Token/URL/端口/Manifest 变更均递增 `generation`，且在覆写/取消在途 `PendingSnapshot` 前先将其写前持久化至 `orphan_snapshots`；
     - 一旦 `POST` 已实际发出且 `generation` 失效，**无论客户端收到成功、取消、超时（`DeadlineExceeded`）、连接中断（EOF/重置）还是其他远端状态未知错误**，本地绝不覆写新 generation 状态，同时立即使用冻结的旧 `pending_snapshot` 执行补偿 `DELETE`；补偿成功则清除对应 WAL 候选，失败则保留 `orphan_snapshots` 并禁止声明干净注销；
     - 若 `generation` 未变化但 `POST` 返回超时、连接中断等远端结果未知错误，**绝不误标为 `unregistered`**，立即保持 `unknown` 并将冻结快照写入 `orphan_snapshots` 候选，待重试确认成功或后续清理注销完成后才清除；
   - **显式注销等待在途 Worker**：`UnregisterTarget()` 先写前持久化在途 `PendingSnapshot` 并递增 `generation`，随后取消并**等待该目标关联 Worker 完全退出**（超时则返回“注销未完成”并保留目标与全部快照），待 Worker 退出后重读最新 active/pending/orphan 快照并全部清理完成后才返回成功；
   - **停服态配置/Token 变更延迟协调**：当服务处于停止状态时，轮换 Token 或修改上报地址仅通过 `MarkPendingConfigChange()` 保存新值、递增 `generation` 并记录待协调快照，**绝不发送新 `POST`**，仅在服务启动触发 `OnServiceStarted()` 后执行 `旧 DELETE -> 新 POST`；
   - **停服与面板退出关停门控及重启恢复**（[panel/server.go](../panel/server.go)、[main.go](../main.go)）：
     - 新增 `BeginShutdown()` / `AcquireStopGate()` / `IsStopping()` 关停准入门控：关停期间拒绝所有新 `AddAndRegister`/`RegisterTarget`/`OnConfigOrManifestChanged`/`MarkPendingConfigChange` 及配置/Token 变更请求（HTTP 返回 `409 Conflict`），仅保留只读查询（`/api/state`）与清理操作；
     - 面板退出（`SIGINT/SIGTERM`）时**先调用 `BeginShutdown()` 并关闭管理 HTTP Server 停止接收新请求**，再执行 `UnregisterAllBeforeStop()`：在统一共享总超时内写前持久化所有在途 `PendingSnapshot`、推进 generation、取消并等待活跃 worker 完成补偿写入、重读 active/orphan 快照并发清理，最后停止 Python 推理进程；
     - 即使统一停服超时早于补偿完成，快照已落盘于 `orphan_snapshots`，面板重启后可通过 `RecoverPendingCleanups()` / `CleanupOrphans()` 继续完成远端注销。
2. **旧配置安全迁移**（[panel/config.go](../panel/config.go)）：
   - 读取旧版 `registered=true`（无状态机字段）时，保留原值（`legacy_registered=true`、`registered=true`）供界面展示，强制设 `auto_restore=false`、`legacy_confirmation_required=true`、`desired_state=unregistered`、`current_state=unknown`，启动/重启期间不自动发起注册。
3. **面板 API 脱敏与非回环鉴权**（[panel/config.go](../panel/config.go)、[panel/server.go](../panel/server.go)、[main.go](../main.go)）：
   - `GET /api/state` 不再暴露完整 Bearer Token，仅返回 `has_token` 与脱敏提示 `token_masked`（如 `24ba…aa3d`）；
   - `POST /api/token/regenerate` 仅在当次响应中返回一次性 `token_once` 供操作者复制；
   - `main.go` 新增 `--panel-auth-token`（支持 `LUMICHERA_PANEL_AUTH_TOKEN`）：当 `--listen` 绑定非回环地址（非 `127.0.0.1`/`::1`/`localhost`）且未配置面板鉴权令牌时，启动阶段 fail-closed 拒绝监听；启用后所有 `/api/*` 强制校验 `X-Panel-Token` 或 `Authorization: Bearer`。
4. **面板 UI 更新**（[panel/static/index.html](../panel/static/index.html)）：
   - 只读展示 Manifest 身份卡片与校验失败红框阻断提示；
   - 展示脱敏令牌摘要与轮换后一次性复制框，支持在启用面板鉴权时输入 `X-Panel-Token`；
   - 展示 `/model/status` 全部四字符串字段及 SHA-256 校验状态；
   - NAS 目标列表展示状态机、`generation`、冻结快照、过期残留快照提醒与“清理残留快照”按钮、旧配置“恢复注册 / 注销 / 删除记录”及注销失败时的“强制清理”。

---

### 阶段 5：候选制品构建与文档更新（已完成并验证）

1. **白名单候选打包与官方 V1 结构生成**（[scripts/build_candidate.py](../scripts/build_candidate.py)）：
   - 仅从动态白名单打包：`manifest.json`、`DEPLOYMENT.md`、`README.md`、Manifest 声明的安全相对图标路径（默认 `icon.png`，亦支持如 `assets/brand-icon.png` 等受控包内安全 PNG 路径）以及仅在确认授权并通过 `--include-license` 时加入的 `LICENSE`；
   - 生成严格符合官方 V1 结构的 `dist/candidate-release-assets.json`：
     ```json
     {
       "schema_version": 1,
       "artifacts": [
         {
           "file": "candidate-lumichera_plugin_imgtext_to_vector-1.0.0-any-any.zip",
           "os": "any",
           "arch": "any"
         }
       ]
     }
     ```
   - 将候选标记、版本、`artifact_sha256`、`size` 与 `pending_release_gates` 拆分写入独立文件 `dist/candidate-metadata.json`，避免非规范字段影响官方 `verify-release` 严格解码；
   - 内置静态检查与敏感信息扫描：校验 ZIP 根目录 `manifest.json`、`name` UTF-8 字节数 `<= 32`、PNG IHDR 尺寸 `<= 1024×1024`、禁止一切源码/模型/venv/wheel/日志/本地配置文件、校验文件数与解压大小、扫描本地 `panel-config.json` 真实 Token/NAS 地址与 64 位十六进制敏感字面量。
2. **文档同步**：
   - 更新 [lumichera_plugin_imgtext_to_vector/README.md](../lumichera_plugin_imgtext_to_vector/README.md)、[lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md](../lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md)、[lumichera_plugin_imgtext_to_vector/API.md](../lumichera_plugin_imgtext_to_vector/API.md) 与 [CHANGELOG.md](../CHANGELOG.md)。

---

### 阶段 6：自动化验证与复审修复记录（本地自动化与官方 `verify-release` 通过）

在本地开发环境中执行全量验证命令：

```powershell
go build ./...
go vet ./...
go test -v -timeout 20s ./...
python -m unittest discover -s .\lumichera_plugin_imgtext_to_vector -p "test_*.py" -v
python .\scripts\build_candidate.py
```

#### 验证与复审期间发现并修复的问题

1. **`RegisterTarget` 写锁重入死锁**：已改为在 `ConfigStore.Update` 写锁外完成目标地址读取与快照构造。
2. **面板重启恢复判定缺陷**：已改为以内存活跃 worker 表（`hasActiveWorker(url, gen)`）判定是否已有运行协程，确保重启后恢复已确认的待处理 generation。
3. **官方 V1 `release-assets.json` 结构不兼容（P0）**：已修正 `scripts/build_candidate.py` 输出严格 V1 `schema_version: 1` + 非空 `artifacts[{file, os, arch}]`，候选元数据拆分至 `dist/candidate-metadata.json`。
4. **过期 generation 的远端 POST 残留风险（P0）**：已统一首次 POST 与重试的可取消 worker context，在 POST 成功或中途被取代且 generation 过期时自动用冻结旧快照补偿 `DELETE`，补偿失败则持久化 `orphan_snapshots` 并禁止声明注销完成。
5. **`/api/state` 令牌暴露与非回环鉴权（中优先级）**：`/api/state` 改为仅返回 `has_token`/`token_masked`，轮换仅一次性返回 `token_once`，非回环监听强制 `--panel-auth-token`。
6. **`name` UTF-8 字节数与 PNG `1024×1024` 上限及 `/icon.png` 硬编码回退（中优先级）**：Go、Python 打包器与测试统一按 `<= 32` UTF-8 字节与 PNG `<= 1024×1024` 校验；`/icon.png` 在 Manifest 失败时直接返回 `404`。
7. **模型摘要文档表述一致性（中优先级）**：[lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md](../lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md) 与本文档已与实际实现完全对齐。

#### 最新实测结果摘要

| 验证类别 | 覆盖内容 | 结果 |
| --- | --- | --- |
| Go 构建与静态检查 | `go build ./...`、`go vet ./...` | **通过** |
| Go Manifest 与安全单元测试 | 合法清单加载、16 类非法清单（含 33B UTF-8 名称、1025px PNG、runtime、SemVer、图标路径越界）、`/icon.png` 失败 404、`/api/state` 令牌脱敏与非回环面板鉴权 | **通过** |
| Go 状态机与 Mock NAS 回归测试（含 `-race`） | 旧 `registered=true` 不自动恢复、Token/URL 变更严格 `旧 DELETE -> 新 POST`、旧 DELETE 失败阻断新 POST、401/403/冲突不重试、可重放 409/503 有界重试、过期 generation 全量补偿（成功/取消/超时/TCP 断连）、调用方 Context 取消不中断 Worker 且未知结果持久化 orphan 候选、显式注销等待目标 Worker 及超时保留快照、停服前 WAL 持久化与重启后 `RecoverPendingCleanups` 恢复、关停期间并发注册返回 `409 Conflict`、服务停止期轮换 Token 不发 POST、多目标停服共享统一总超时、面板重启恢复 | **29/29 项测试全部通过（0 数据竞态）** |
| Python 模型绑定、打包与契约测试 | 强制 `--token`、四字符串状态、失败保活恢复、本地模型绑定与 TOCTOU、严格图文校验、venv `dependency_lock_sha256`、官方 V1 `artifacts/file/os/arch` 校验、33B UTF-8 名与 1025px PNG 拒绝、自定义安全图标路径动态白名单校验 | **39/39 项测试全部通过** |
| 本地官方 CLI 静态验包 | 仅 4 个白名单文件、`icon_dimensions=256x256`、V1 `candidate-release-assets.json` 与 `candidate-metadata.json` 一致性、本地真实 Token/NAS 地址零泄漏、本地官方 CLI `inspect` 与 `verify-release` 返回 `ok: true`（0 错误、0 警告） | **本地静态验包：通过** |
| GitHub Release / Registry 身份验包 | GitHub Asset ID、线上 Release 附件身份校验、Registry 工作流审批、目标宿主与真实模型联调 | **待执行（阻断正式发布）** |

最新候选制品记录：
- 候选包：`dist/candidate-lumichera_plugin_imgtext_to_vector-1.0.0-any-any.zip`（`111,810` 字节，解压 `114,235` 字节，PNG `256×256`）
- `artifact_sha256`：`e22c8a8ccb3c57dc23325fd8f814790870efe04ca4babc45cbfb55f8b81479f9`
- V1 资产清单：`dist/candidate-release-assets.json`（严格 V1 `schema_version=1` + `artifacts[{file, os, arch}]`）
- 候选元数据：`dist/candidate-metadata.json`（`candidate: true`）

---

### 阶段 7：真实模型、目标宿主与回滚验收流程（待外部环境执行）

在满足第 6 节全部前置阻断条件后，按以下顺序在目标环境执行最终验收：

1. **官方 CLI 复跑 `inspect` 与 `verify-release`**：
   - 使用修订后的 `dist/candidate-lumichera_plugin_imgtext_to_vector-1.0.0-any-any.zip` 与严格 V1 `dist/candidate-release-assets.json` 重新执行官方 `inspect` 与 `verify-release`；
   - 确认正式 SemVer、Git Tag、已确认 `LICENSE` 后构建正式附件与 V1 `release-assets.json`，运行：
     ```bash
     verify-release \
       --plugin-id lumichera_plugin_imgtext_to_vector \
       --expected-type LumicheraPluginImgTextToVector \
       --expected-mode external \
       --expected-version <version> \
       --tag <tag>
     ```
     并按宿主 CLI 规范显式传入正式/预发布标记与报告输出路径。
2. **真实模型离线加载与恢复验收**：
   - 在受控模型根目录放置真实 Chinese-CLIP 权重并计算 `model_weight_sha256`，写入 `models.json`；
   - 断网条件下启动服务，确认仅离线加载受控目录权重、`/model/status` 返回 `ready` 与正确 `model_version`、图文推理 512 维 L2 范数达标；
   - 构造摘要不匹配或损坏权重触发 `failed`，验证 HTTP 保持监听并返回稳定错误码；恢复正确权重后调用 `POST /model/load` 验证恢复为 `ready`。
3. **目标 Lumichera 宿主全链路验收**：
   - 按 [docs/migration-managed-to-external.md](./migration-managed-to-external.md) 完成同 ID `managed -> external` 正向迁移；
   - 验证登记包安装、首次 external 注册、网络/服务掉线后恢复、Token 与对外 URL 变更无旧注册残留、以及显式注销与停服注销；
   - 演练完整回滚至旧 `managed` 制品并核对配置、模型与持久数据恢复，确认无任何未注销残留；
   - 仅将实际验证通过的 OS/架构、Lumichera 版本、模型版本与 `artifact_sha256` 写入正式兼容范围文档。

---

## 4. 仓库文件清单

| 路径 | 职责 |
| --- | --- |
| `lumichera_plugin_imgtext_to_vector/manifest.json` | External 模式插件清单（身份、类型、版本、协议、图标唯一数据源，无 `runtime`） |
| `lumichera_plugin_imgtext_to_vector/icon.png` | 合规 PNG 图标（`256×256`） |
| `lumichera_plugin_imgtext_to_vector/README.md` | External 最小登记包说明与候选兼容声明 |
| `lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md` | 独立 Python 服务部署、受控模型目录、摘要策略、三类 SHA-256 与面板使用指南 |
| `lumichera_plugin_imgtext_to_vector/API.md` | External 协议 v1 HTTP 接口与稳定错误码规范 |
| `lumichera_plugin_imgtext_to_vector/model_registry.py` | 模型别名注册表、路径与唯一权重布局校验、加载前后 SHA-256 TOCTOU 复核 |
| `lumichera_plugin_imgtext_to_vector/ai.py` | 独立 Python 推理服务（强制鉴权、四字符串状态、失败保活恢复、离线加载、严格图文校验） |
| `lumichera_plugin_imgtext_to_vector/bootstrap.py` / `setup_env.py` | 可复现持久化 Python venv 引导与 `dependency_lock_sha256` 环境指纹校验 |
| `lumichera_plugin_imgtext_to_vector/test_manifest.py` / `test_ai.py` / `test_bootstrap.py` | Python 契约、模型绑定、子进程保活、V1 资产结构与边界校验自动化测试 |
| `panel/manifest.go` / `panel/manifest_test.go` | Go Manifest 严格解析（32B UTF-8 名称、PNG `1024×1024` 上限）、旧配置身份冲突检测与单元测试 |
| `panel/config.go` | 纯部署参数存储、`OrphanSnapshot` 持久化、脱敏 `ConfigView`（`has_token`/`token_masked`）与旧 `registered=true` 迁移 |
| `panel/nas.go` | 混合加密 NAS 客户端、32B UTF-8 名称校验、禁止缺失版本回退与结构化可重试错误分类 |
| `panel/registration.go` / `panel/registration_test.go` | 每目标 `desired/current/generation` 状态机协调器、过期 POST 补偿 `DELETE`、遗留快照持久化与清理、有界重试、统一超时停服注销与 Mock NAS 测试 |
| `panel/manager.go` / `panel/server.go` / `panel/panel_test.go` / `main.go` | 推理子进程管理、四字段状态同步、`/icon.png` fail-closed 404、非回环面板鉴权、残留快照清理接口与优雅退出注销 |
| `panel/static/index.html` | 本地管理面板 Web UI（Manifest 只读卡片、脱敏令牌与一次性展示框、面板鉴权提示、残留快照清理操作） |
| `scripts/build_candidate.py` | 白名单候选登记 ZIP 构建器、严格官方 V1 `candidate-release-assets.json` 与独立 `candidate-metadata.json` 生成及敏感信息扫描器 |
| `docs/migration-managed-to-external.md` | 同 ID `managed -> external` 阻断门槛、备份、正向迁移与回滚手册 |
| `docs/external-architecture-implementation.md` | 本完整实施文档 |
| `models.example.json` / `panel-config.example.json` / `LICENSE-STATUS.md` / `CHANGELOG.md` | 脱敏模板、许可状态声明与变更记录 |

---

## 5. 验收断言闭环状态

### 5.1 Manifest 与静态制品
- [x] Manifest 为 `external`，不含托管 `runtime`。
- [x] 注册身份全部来自 `manifest.json`，旧配置身份冲突 fail-closed 阻断，`/icon.png` 无硬编码回退。
- [x] `name` 按 UTF-8 字节数 `<= 32`、图标按 PNG `<= 1024×1024` 在 Go、Python 打包器与测试中统一校验。
- [x] 候选 ZIP 根目录含 `manifest.json`，仅含白名单文件，不含源码、模型、venv、Token、真实 NAS 地址或面板配置。
- [x] `candidate-release-assets.json` 已切换为严格官方 V1 `schema_version=1` + `artifacts[{file, os, arch}]`，候选元数据拆分至 `candidate-metadata.json` 且与真实附件摘要一致，且动态支持 Manifest 声明的安全图标路径。
- [x] **本地官方 CLI 静态验包：通过**（`inspect` 与本地 `verify-release` 返回 `ok: true`、0 错误、0 警告，确认候选 ZIP、Manifest、PNG 与 V1 `artifacts/file/os/arch` 静态合规）。
- [ ] **GitHub Release / Registry 身份验包：待执行**（需补齐 Git/Tag、GitHub Asset ID、线上 Release 附件身份清单、License 与官方 Registry 审批，不可用本地静态验包替代）。

### 5.2 Python 服务与模型绑定
- [x] Token 缺失、畸形或错误时全接口返回 `401`；空 Token 禁止启动 HTTP（仅 `--check-env` 例外）。
- [x] `/model/status` 四字段（`status`/`error`/`error_code`/`model_version`）恒定为字符串。
- [x] 自动加载失败后真实子进程保持监听并返回 `failed`，可通过 `/model/load` 恢复为 `ready`。
- [x] 路径穿越、双权重、分片索引、SHA 不一致、无法绑定及加载期 TOCTOU 篡改均拒绝加载；未提供摘要时明确以 `sha256_verified=false` 未校验模式运行且不伪造摘要。
- [x] 空白文本、非字符串文本、错误 Content-Type、空体、伪图片、超限体与 NaN 向量均被拒绝；正常向量为 512 维有限值且 L2 误差 `<= 1e-4`。

### 5.3 Go 面板与 Mock NAS
- [x] Manifest 无效时面板正常展示具体错误，`/icon.png` 返回 `404`，注册严格阻断。
- [x] `/api/state` 不再暴露完整 Bearer Token（仅返回 `has_token`/`token_masked`），非回环监听强制 `--panel-auth-token` 鉴权。
- [x] 旧 `registered=true` 迁移默认 `auto_restore=false`、`legacy_confirmation_required=true`，不自动恢复。
- [x] Token/URL 变更严格执行 `旧 DELETE -> 新 POST`，旧注销失败时保留 `active_snapshot` 且不发送新注册。
- [x] 401/403、身份/模式冲突与 500 探活异常不自动重试；可重放 409/503/超时/网络错误执行有界可取消重试。
- [x] 调用方 HTTP Context 取消不中断注册 Worker；generation 未变化时的远端未知结果持久化 `orphan_snapshots` 候选且不误标 `unregistered`。
- [x] 过期 generation 的明确成功、取消、超时、连接中断等远端结果未知错误均丢弃本地旧结果并执行补偿 `DELETE(stale snapshot)`；补偿失败时持久化 `orphan_snapshots`、禁止声明注销完成、阻止非强制删除并提供清理接口恢复。
- [x] 显式注销写前持久化在途快照、等待对应目标 Worker 完全退出并重读清理全部 active/orphan 快照后才返回成功；超时返回“注销未完成”并保留快照。
- [x] 停服前启用关停准入门控（新注册返回 `409 Conflict`），写前持久化 `PendingSnapshot` 至 `orphan_snapshots`，在统一总超时内等待活跃 Worker 后执行最终清理；超时后重启面板可从持久化候选继续注销。
- [x] 面板退出先停管理 HTTP Server 再执行最终注销清理；服务停止期间轮换 Token 仅递增 generation 标记待协调，不发送新 POST。
- [x] 注销失败保留目标、旧快照和重试入口；未注销成功的目标默认不可静默删除。
- [x] 多目标停服注销受单一共享总超时控制；面板重启后可恢复已确认的待处理 generation。

### 5.4 真实模型与宿主验收（待执行）
- [ ] 真实本地权重离线加载、SHA-256 绑定与故障恢复实测。
- [ ] 目标 Lumichera 宿主 `verify-release` 正式验包。
- [ ] 同 ID `managed -> external` 正向迁移与完整回滚验收（含无残留核查）。
- [ ] 基于实测记录填写目标平台、Lumichera 版本与模型兼容范围。

---

## 6. 当前发布阻断项

以下 6 项在进入正式 Release / Registry 登记前仍需人工或外部环境确认：

1. 确认目标 Lumichera 宿主与官方 Registry 批准 `lumichera_plugin_imgtext_to_vector` 的同 ID `managed -> external` 模式切换。
2. 确认历史 `1.0.0` 是否已在 Release/Registry 占用，并选定最终未占用 SemVer 及一致的 Git Tag。
3. 提供受控本地真实模型目录、唯一权重文件、`model_weight_sha256` 与 `model_version` 完成离线实测。
4. 初始化/关联正式 Git 仓库并确认开源许可/授权来源，补齐 `lumichera_plugin_imgtext_to_vector/LICENSE`。
5. 轮换本地 `panel-config.json` 中存留的旧 Token 与真实 NAS 地址。
6. 在本地静态验包已通过的基础上，补齐 GitHub Asset 身份以及目标宿主版本/平台的真实安装、注册、轮换、迁移与回滚验收记录。

---

## 7. 审阅问题整改闭环记录（2026-12-02）

### 7.1 总体状态

- **开发实现与多轮审阅代码整改**：全部完成（首轮 2 P0 + 5 中优先级、二轮 1 P0 + 2 P1 + 1 P2、三轮 1 P0 + 3 P1 + 1 P2、三轮复核新增 1 P0 + 1 P1 均已完成代码修复、文档同步与并发压力测试）。
- **本地自动化与竞态压力验证**：通过（Go `30/30` 含 `-race` 零竞态、核心生命周期与启动恢复并发测试 `-race -count=15` 连续 15 轮全通过无临时目录清理失败、Python `39/39`、候选 ZIP 重建与敏感信息扫描通过）。
- **本地官方 CLI 静态验包**：**通过**（`inspect` 与本地 `verify-release` 返回 `ok: true`、0 错误、0 警告）。
- **GitHub Release / Registry 身份验包**：**待执行**（尚未完成 Git/Tag/GitHub Asset ID/License/Registry 审批）。
- **目标宿主与真实模型验收**：**待外部环境执行**（阻断正式发布）。

### 7.2 首轮审阅闭环追踪

| 级别 | 审阅问题 | 修正方案 | 验证状态 |
| --- | --- | --- | --- |
| P0 | 候选资产清单使用 `assets/name` 不符合官方 V1 `release-assets.json` | [scripts/build_candidate.py](../scripts/build_candidate.py) 输出严格 V1 `schema_version=1` + `artifacts[{file, os, arch}]` 至 `dist/candidate-release-assets.json`，候选元数据拆分至 `dist/candidate-metadata.json` | **已闭环**：代码与 Python 单测通过；官方本地 CLI `verify-release` 返回 `ok: true`，无错误和警告 |
| P0 | generation 过期且 POST 结果明确成功或未知时可能残留远端注册 | [panel/registration.go](../panel/registration.go) 统一可取消 worker context，已发出 POST 过期后对成功/取消/超时/断连等所有非本地前置错误均用冻结旧快照补偿 `DELETE`；失败时持久化 `orphan_snapshots`、保持 `unknown` 状态、阻断非强制删除并提供 `/api/nas/{i}/cleanup-orphans` | **已闭环**：Mock NAS 回归测试全部通过 |
| 中 | `/api/state` 暴露完整 Bearer Token 且非回环无鉴权 | [panel/config.go](../panel/config.go) 改为 `has_token`/`token_masked`，轮换一次性返回 `token_once`；[main.go](../main.go) 非回环监听强制 `--panel-auth-token`；[panel/server.go](../panel/server.go) 拦截 `/api/*` | **已闭环**：`TestStateMasksBearerTokenAndPanelAuthEnforced` 通过 |
| 中 | Manifest `name` 按字符数而非 UTF-8 字节数校验 | [panel/manifest.go](../panel/manifest.go)、[panel/nas.go](../panel/nas.go)、[scripts/build_candidate.py](../scripts/build_candidate.py)、[lumichera_plugin_imgtext_to_vector/test_manifest.py](../lumichera_plugin_imgtext_to_vector/test_manifest.py) 统一按 `<= 32` UTF-8 字节校验 | **已闭环**：Go 与 Python 边界测试通过 |
| 中 | PNG 图标未限制 `1024×1024` 尺寸上限 | Go（`png.DecodeConfig`）与 Python（IHDR 解析）统一校验 `1..1024` 宽高 | **已闭环**：Go 与 Python 超尺寸 PNG 测试通过 |
| 中 | `/icon.png` 在 Manifest 失败时存在硬编码文件回退 | [panel/server.go](../panel/server.go) 移除回退，Manifest 校验失败一律返回 `404` | **已闭环**：`TestServerManifestInvalidBlocksRegistrationButExposesErrorInState` 通过 |
| 中 | 模型摘要文档表述与实际可选未校验模式不一致 | 更新 [lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md](../lumichera_plugin_imgtext_to_vector/DEPLOYMENT.md) 与本文档，明确提供摘要强制校验、均未提供时以 `sha256_verified=false` 显式未校验模式运行 | **已闭环**：文档与实现及单测一致 |

### 7.3 二次审阅新增问题闭环追踪

| 级别 | 审阅问题 | 修正方案 | 验证状态 |
| --- | --- | --- | --- |
| P0 | 远端结果未知的 POST（超时、连接中断等）在 generation 失效后未执行补偿注销 | [panel/registration.go](../panel/registration.go) 改为只要 POST 已发出（排除本地参数前置错误）且 generation 失效，无论返回成功、取消、超时或连接中断，均使用冻结 `pending_snapshot` 执行补偿 `DELETE`，失败则持久化 `orphan_snapshots` 并拒绝声明干净注销 | **已闭环**：`TestStaleGenerationTimeoutAndDisconnectTriggerCompensation`（含 `timeout_after_nas_applied_post` 与 `connection_drop_after_nas_applied_post`）通过 |
| P1 | `UnregisterAllBeforeStop()` 未等待活跃 worker 完成补偿写入 | [panel/registration.go](../panel/registration.go) 将同步首次尝试与后台协程统一纳入 `r.wg` 追踪并绑定统一 `shutdownCtx`；停服时先推进 generation、取消 worker 并在共享总超时内等待活跃 worker 完成补偿，随后重读最新 active/orphan 快照执行最终注销清理 | **已闭环**：`TestShutdownWaitsForActiveWorkerCompensationAndPersistsOrphan` 通过 |
| P1 | 服务已停止时轮换 Token 直接调用 `OnConfigOrManifestChanged()` 可能发新 POST | [panel/registration.go](../panel/registration.go) 新增 `MarkPendingConfigChange()`；[panel/server.go](../panel/server.go) 在服务停止期间轮换 Token 或变更上报地址时仅保存配置、递增 generation 并标记待协调，待 `OnServiceStarted()` 启动后再执行 `旧 DELETE -> 新 POST` | **已闭环**：`TestTokenRegenerateWhileServiceStoppedDoesNotSendPost` 通过 |
| P2 | 自定义安全图标路径在构建与自检阶段白名单不一致 | [scripts/build_candidate.py](../scripts/build_candidate.py) 将基础文档白名单收敛为 `manifest.json`/`DEPLOYMENT.md`/`README.md`，构建与检查阶段均从 Manifest 动态解析并校验安全 PNG 图标路径（含可选 `LICENSE`） | **已闭环**：`test_custom_safe_manifest_icon_path_passes_build_and_inspect` 通过 |

### 7.4 三次审阅新增问题闭环追踪（对应 [external-architecture-review-2026-12-02.md](./external-architecture-review-2026-12-02.md)）

| 级别 | 审阅问题 | 修正方案 | 验证状态 |
| --- | --- | --- | --- |
| P0 | 调用方 HTTP Context 取消且 generation 未变化时可能中断 POST 并残留远端登记 | [panel/registration.go](../panel/registration.go) 将 Worker 生命周期彻底解耦至管理器 `lifeCtx`，调用方取消不再中止在途 POST；generation 未变化时的远端未知结果持久化 `orphan_snapshots` 候选且绝不误标 `unregistered` | **已闭环**：`TestCallerContextCanceledDoesNotAbortWorkerOrLeakRemoteState`（双子用例）通过（含 `-race`） |
| P1 | 显式注销未等待在途目标 Worker 完成补偿即返回成功 | [panel/registration.go](../panel/registration.go) 为每目标 Worker 增加 `done` 信号与 `waitTargetWorker()`；`UnregisterTarget()` 先写前持久化在途快照、等待 Worker 退出后重读并清理全部 active/orphan 快照才返回成功，超时返回“注销未完成”并保留快照 | **已闭环**：`TestStaleGenerationCompensatingDeleteFailurePersistsOrphan` 与 `TestExplicitUnregisterTimeoutRetainsTargetAndSnapshots` 通过（含 `-race`） |
| P1 | 停服在补偿持久化前清空 `PendingSnapshot`，超时可能导致重启后丢失清理快照 | `UnregisterAllBeforeStop()` 在取消 Worker 前先将所有在途 `PendingSnapshot` 写前持久化至 `orphan_snapshots`；新增 `RecoverPendingCleanups()` 并在 [main.go](../main.go) 启动时自动恢复清理 | **已闭环**：`TestShutdownTimeoutPreservesPendingSnapshotForRestartRecovery` 通过（含 `-race`） |
| P1 | 关停期间仍可能接受新的注册/配置协调请求 | 新增 `BeginShutdown()` / `AcquireStopGate()` / `IsStopping()`；关停期间拒绝所有新注册与配置/Token 变更（HTTP `409 Conflict`），[main.go](../main.go) 退出时先停管理 HTTP Server 再等待补偿与最终清理 | **已闭环**：`TestShutdownRejectsConcurrentRegistrationOperations` 通过（含 `-race`） |
| P2 | 文档需明确区分本地静态验包与 GitHub Release / Registry 身份验包 | 更新本文档与 [external-architecture-review-2026-12-02.md](./external-architecture-review-2026-12-02.md)，严格分列“本地官方 CLI 静态验包：通过”与“GitHub Release / Registry 身份验包：待执行” | **已闭环** |
| P0（6.1 新增） | 启动 orphan 恢复与 `AutoStart` 自动注册并发可能反向注销新登记 | [main.go](../main.go) 启动时先同步完成 `RecoverPendingCleanups()` 再开启管理服务与 `AutoStart`；[panel/registration.go](../panel/registration.go) 新增每目标可取消互斥 `acquireTargetOp()`，且 `RecoverPendingCleanups()` 对 `desired_state=registered` 的同 binding（active/pending/期望）orphan 不直接 `DELETE`，交由 `reconcileOnce()` 确认 `active_snapshot` 后移除 | **已闭环**：`TestStartupOrphanRecoveryConcurrentWithAutoStartSameBinding`（双子用例）通过且 `-race -count=15` 零失败 |
| P1（6.1 新增） | 显式注销超时测试多轮压力运行时出现 `TempDir` 清理竞争 | [panel/registration_test.go](../panel/registration_test.go) 在 `TestExplicitUnregisterTimeoutRetainsTargetAndSnapshots` 与 `TestShutdownTimeoutPreservesPendingSnapshotForRestartRecovery` 中显式释放 NAS 阻塞、等待 `AddAndRegister` 与 `reg.Wait()` 完成全部配置写入后再进入 `TempDir` 清理 | **已闭环**：核心生命周期测试 `-race -count=15` 连续 15 轮全通过，0 清理失败 |

### 7.5 修订后的正式发布完成标准

- [x] 生成器已输出规范 V1 `artifacts/file/os/arch`（独立 `candidate-metadata.json`），支持自定义安全图标路径。
- [x] **本地官方 CLI 静态验包：通过**（`inspect` 与本地 `verify-release` 返回 `ok: true`、0 错误、0 警告）。
- [x] 调用方 Context 取消不中断 Worker，generation 过期或未变化时的远端未知结果均完成补偿或持久化 orphan 候选。
- [x] 显式注销等待目标 Worker 及全部遗留快照清理完成；停服采用 WAL 持久化并支持重启后恢复清理。
- [x] 启动 orphan 恢复同步优先于 `AutoStart` 且具备每目标互斥，`desired_state=registered` 同绑定 orphan 不被误删而由 `reconcileOnce()` 确认后移除。
- [x] 关停期间拒绝新的注册操作（`409 Conflict`），面板退出先停管理 HTTP 再执行最终清理。
- [x] 服务停止期间轮换 Token 只标记待协调，不发送新注册。
- [x] `/api/state` 不再暴露完整 Bearer Token，非回环监听强制面板鉴权。
- [x] `name` 按 32 UTF-8 字节、PNG 按 `1024×1024` 上限在全链路统一校验，`/icon.png` 无硬编码回退。
- [x] Go 全量回归测试（30/30 含 `-race`）、15 轮生命周期 `-race` 压力测试与 Python 全量测试（39/39）通过。
- [ ] **GitHub Release / Registry 身份验包：待执行**（Git、Tag、GitHub Asset ID、线上 Release 附件身份清单、License 与官方 Registry 审批）。
- [ ] 真实模型离线 SHA-256、目标宿主安装、注册、同 ID 迁移和完整回滚实测完成并归档兼容范围。
