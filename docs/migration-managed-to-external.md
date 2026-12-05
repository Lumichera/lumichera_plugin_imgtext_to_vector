# 同 ID `managed -> external` 迁移、备份与回滚操作手册

> **状态声明**：本手册记录 `lumichera_plugin_imgtext_to_vector` 从旧 `managed` 模式切换为 `external` 模式的阻断门槛、备份步骤、正向迁移与完整回滚流程。旧包可能使用 `type=LumicheraPluginImgTextToVector`；新登记包使用 `type=ImageTextToVector`，`protocol_version=1`。在所有前置阻断条件满足并完成签核前，**禁止修改生产或目标宿主的运行状态**。

---

## 1. 前置阻断条件（全部满足前禁止切换）

- [ ] 目标 Lumichera 宿主与官方 Registry 均已明确批准同 ID（`lumichera_plugin_imgtext_to_vector`）的类型切换为 `ImageTextToVector`、模式切换为 `external`，并确认旧类型登记的注销和回滚方案。
- [ ] 已确认目标 Lumichera 宿主版本支持同 ID 模式切换，并确认官方卸载、安装与回滚流程。
- [ ] 已核实当前线上 `managed` 版本、历史 Release 附件是否已发布、以及可用于回滚的旧制品和摘要。
- [ ] 已确定且尚未占用的新 SemVer（无 `v` 前缀、无 `+build`；若 `1.0.0` 已进入 Release/Registry，禁止覆盖复用），并确认 Git Tag 与制品版本一致。
- [ ] 已确认真实本地模型目录、唯一权重文件、`model_weight_sha256` 与独立 `model_version`。
- [ ] 已核对部署使用的第三方依赖和模型权重授权。登记包随附项目的 [Apache-2.0 许可证](../src/LICENSE)，适用范围见 [授权说明](../LICENSE-STATUS.md)。
- [ ] 已轮换开发/测试阶段暴露或存留于本地配置的真实 Bearer Token 与 `lumichera_service` 地址。
- [ ] 已完成配置、旧安装包、模型映射及持久化数据的完整备份，并已演练/核验备份可恢复。
- [ ] 已登记维护窗口、回滚窗口与操作责任人。

---

## 2. 迁移前备份清单

在维护窗口内、停止旧服务后执行以下备份（建议落盘到带时间戳的只读备份目录）：

1. **旧 `managed` 安装包与 Manifest**：备份当前已安装的扩展目录、`manifest.json` 及历史发行 ZIP 与其 `artifact_sha256`。
2. **面板配置**：备份本地 `panel-config.json`（注意权限保护，严禁纳入版本库或公开制品）。
3. **模型目录映射与权重校验记录**：备份 `models.json`、本地模型根目录路径说明、`model_weight_sha256` 与 `model_version`。
4. **Python 依赖环境信息**：备份 `requirements.lock.txt`、持久化 venv 路径及 `.env-fingerprint.json`（含 `dependency_lock_sha256`）。
5. **宿主侧持久化数据**：按目标 Lumichera 宿主文档备份该插件相关的向量索引或扩展状态记录。

校验备份目录可读、文件完整且与原件摘要一致后，方可进入正向迁移。

---

## 3. 正向迁移流程（`managed -> external`）

1. **进入维护窗口**：暂停新的业务图文检索/入库请求，记录开始时间与操作人。
2. **停止旧 `managed` 服务**：通过目标宿主停止旧 `lumichera_plugin_imgtext_to_vector` 托管实例，确认对应 Python 进程已完全退出且监听端口已释放。
3. **完成备份**：按第 2 节完成全部备份并核验可恢复性。
4. **卸载旧 `managed` 包**：在目标宿主卸载或彻底停用同 ID（`lumichera_plugin_imgtext_to_vector`）的旧 `managed` 扩展包。
5. **核对残留清理**：确认宿主内旧安装记录、托管进程及动态图标/运行态状态均已清除。
6. **安装 `external` 登记包**：安装与本次发布版本一致的 `lumichera_plugin_imgtext_to_vector-<version>-any-any.zip`，在宿主侧核对 `id=lumichera_plugin_imgtext_to_vector`、`type=ImageTextToVector`、`mode=external`、`version` 与图标。
7. **独立部署并启动 Python external 服务**：
   - 使用受控本地模型目录与 `models.json`（参见 `models.example.json`）启动服务；
   - 通过 `--token` 传入已轮换的高强度 Bearer Token；
   - 验证无 Token/错 Token 返回 `401`；
   - 验证 `GET /model/status` 返回四个字符串字段（`status`/`error`/`error_code`/`model_version`）并达到 `ready`；
   - 验证真实本地权重离线加载、`model_weight_sha256` 校验与 `/text_to_vector`、`/image_to_vector` 512 维单位向量推理。
8. **通过 Go 管理面板发起 external 注册**：
   - 核对面板加载的 `manifest.json` 校验通过，且 `panel-config.json` 已使用现行配置结构（不含 `nas_targets`、`nas_url`、旧身份覆盖字段或旧注册布尔字段）；
   - 若历史配置存在非空旧目标列表，先清理旧远端注册，或保留原始绑定信息并将可用快照转换为现行结构后再启动面板；
   - 执行注册，验证宿主内已登记的包身份、运行服务版本与健康检查均一致；
   - 验证 Token 或上报 URL 变更时按“先旧快照 `DELETE` -> 再新快照 `POST`”执行且无旧注册残留。
9. **退出维护窗口**：抽检真实图文检索业务正常后恢复流量并记录验收数据（平台、Lumichera 版本、模型版本、`artifact_sha256`）。

---

## 4. 回滚流程（`external -> managed`）

当迁移验证失败或在回滚窗口内出现不可接受异常时执行：

1. **冻结切换**：立即停止一切新的注册、重试或配置变更操作。
2. **注销 `external` 实例**：使用最近成功注册时冻结的 `active_snapshot`（旧 `lumichera_service` URL、旧服务 URL、旧 Token 与旧身份）向目标宿主发送 `DELETE /appstore/expand/register`。
   - **关键约束**：若 `DELETE` 注销失败，**必须记录宿主残留并将回滚标记为“未完成”**，严禁声称已完全恢复。
3. **停止并卸载 `external` 组件**：停止独立 Python external 服务并确认端口释放；在目标宿主卸载 `external` 登记包。
4. **恢复旧 `managed` 制品**：重新安装已备份的旧版 `managed` 扩展包并核对版本与摘要。
5. **恢复配置与数据**：恢复备份的面板配置、模型目录映射、依赖配置与宿主持久化数据。
6. **启动并验证旧服务**：通过宿主拉起旧 `managed` 服务，验证健康检查通过且真实图文业务调用正常。
7. **归档回滚结论**：仅在“无 external 注销残留 + 旧服务健康 + 真实业务通过”三项同时成立时，方可标记回滚完成。
