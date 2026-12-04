# 移除旧接口与旧属性兼容计划

## 1. 范围与影响

删除 Go 管理面板中仍在读取旧配置、补写旧注册状态或用当前配置推导旧注册记录的代码。旧 `/api/nas/*` 路由已经返回 `404`，保留现有回归测试。现行面板路由使用 `/api/lumichera_service/*`，推理服务继续遵循 [External v1 API 契约](../src/API.md)。发布打包对历史配置中的敏感值检测继续生效。

| 层面 | 删除的行为或字段 | 现行依据 |
| --- | --- | --- |
| 目标列表和注册快照 | 从 `nas_targets` 或 `nas_url` 回退读取 | `lumichera_service_targets` 和 `lumichera_service_url` |
| 插件身份 | 提取旧面板配置的 `plugin_id`、`plugin_name`、`description`、`author`、`homepage` 并检查冲突 | [manifest.json](../src/manifest.json) 和现有 Manifest 校验 |
| 注册状态 | 持久化与输出 `registered`、`legacy_registered`、`legacy_confirmation_required`，根据这些字段推断或恢复注册 | `desired_state`、`current_state`、`auto_restore` 及注册快照 |

面板启动时拒绝含未知字段的配置，错误应指出字段名。使用非空旧目标列表时，需要先清理旧远端注册，或确认保留原始绑定信息并将可用快照转换为现行结构。旧记录只有布尔值时，不能根据当前 URL、Token 或 Manifest 重建历史远端绑定。本机配置的 `nas_targets` 是空数组，实施时只需改键名，保留原有配置值。

## 2. 设计

- 在 [config.go](../panel/config.go) 使用标准 JSON 结构体解码、未知字段校验和尾部多余数据校验，覆盖根配置、目标和嵌套快照（`active_snapshot`、`pending_snapshot`、`orphan_snapshots[].snapshot`）。删除两个兼容解码器、旧身份提取和旧注册状态字段。保留现行配置默认值，以及目标地址和状态的规范化。
- 在 [manifest.go](../panel/manifest.go)、[registration.go](../panel/registration.go)、[lumichera_service.go](../panel/lumichera_service.go) 和 [server.go](../panel/server.go) 删除旧身份冲突类型、错误映射和检查逻辑。注册流程继续校验 Manifest 和版本。
- 在 [registration.go](../panel/registration.go) 删除按旧布尔值拼装注销请求的分支以及各处对 `Registered`、`LegacyRegistered`、`LegacyConfirmationRequired` 的读写。注销先取消在途任务并保留其快照，再按已保存的活动快照和待清理快照发出 `DELETE`。保留重试、并发补偿和非强制删除前的快照检查。仅在快照清理完毕后标记为已注销。
- 在 [index.html](../panel/static/index.html) 按 `current_state` 显示状态，按快照的存在情况（`has_active_snapshot`、`pending_snapshot`、`orphan_count`）和现有错误状态控制操作入口。移除历史确认提示、卡片旧配置说明和对旧布尔字段的依赖。

## 3. 实施顺序

- [x] **配置与身份**。改用现行配置键，移除旧字段的读写和 Manifest 冲突检查。同步更新本机空目标列表的键名。
- [x] **注册与界面**。调整注册、注销、自动恢复、清理和删除逻辑，更新状态响应和界面引用。
- [x] **说明与回归测试**。在 [CHANGELOG.md](../CHANGELOG.md)、[DEPLOYMENT.md](../src/DEPLOYMENT.md) 和 [migration-managed-to-external.md](./migration-managed-to-external.md) 更新配置升级说明。在 [panel_test.go](../panel/panel_test.go)、[manifest_test.go](../panel/manifest_test.go) 和 [registration_test.go](../panel/registration_test.go) 将旧兼容测试替换为对应的拒绝或现行行为测试。
- [x] **验证**。先运行受影响的面板测试，再运行 `go test ./...`。核对本机 `panel-config.json` 与 `panel-config.example.json` 均可严格加载，检查 `/api/state` 和落盘 JSON 只输出当前字段，并在面板中核对注册状态、注销和清理操作。

## 4. 验收条件

- 旧 `/api/nas/*` 路由返回 `404`，现行注册路由正常工作。
- 旧配置字段触发加载错误，包括活动、待应用和待清理快照中的 `nas_url`。现行配置能加载、保存和重新加载。
- 正常注册、注销、自动恢复和失败快照清理通过现有回归测试。注销请求使用历史快照保存的绑定信息。
- 状态响应、配置文件和界面均移除旧注册属性。

已完成实施与验证。
