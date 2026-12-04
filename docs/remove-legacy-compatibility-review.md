# 移除旧接口与旧属性的审阅意见

审阅依据为[移除旧接口与旧属性兼容计划](./remove-legacy-compatibility-plan.md)。旧 `/api/nas/*` 路由已返回 `404`，面板启动时会拒绝旧配置字段。保存配置接口仍有一处可能覆盖现有设置的问题。

## P1 · 保存配置接口接受旧字段并覆盖现有设置

**复现。** 在临时配置中设置 `service_port=19235`、非空 `model_name`，并开启 `auto_start` 和 `auto_load`。向 `POST /api/config` 提交 `{"plugin_id":"old-id"}`。

**实际结果。** 接口返回 `200`，将 `service_port` 写为 `0`，清空 `model_name`，并关闭自动启动和自动加载。请求解码忽略未知字段，随后处理器将请求结构体的零值写入配置。[配置处理器](../panel/server.go#L184) · [请求解码](../panel/server.go#L597)

**建议修复。** 在保存前拒绝含旧字段或其他未知字段的请求并返回 `400`。增加回归测试，确认这类请求既不改变内存配置，也不改写落盘文件。

## P2 · 回归测试依赖本机私有配置

测试在本机配置文件存在时直接加载它。开发者保留含旧字段的本地配置时，仓库测试会因该私有文件而失败。建议仓库回归测试使用示例配置和临时测试数据，本机配置可单独验证。[配置往返测试](../panel/panel_test.go#L816)

## P3 · 架构实施文档仍描述旧行为

架构实施文档仍描述旧 `registered=true` 的自动迁移，并列出 `/api/nas/{i}/cleanup-orphans`。建议注明这些段落记录的是历史行为，并链接当前部署说明，方便读者查到现行配置规则及 `/api/lumichera_service/{i}/cleanup-orphans`。[旧状态迁移说明](./external-architecture-implementation.md#L24) · [旧清理路由](./external-architecture-implementation.md#L369) · [当前部署说明](../src/DEPLOYMENT.md)

## 已完成的验证

- `go test ./...` 和 `go test -race ./panel` 均通过。回归测试覆盖旧路由 `404`、旧配置字段拒绝、现行配置往返，以及使用冻结快照执行注销。注册生命周期使用模拟宿主验证。
- 使用模拟 DOM 验证了注册状态渲染及注册、注销、清理和强制删除的请求路径。
- 打包泄漏扫描回归通过，仍能识别历史配置中的敏感地址。
