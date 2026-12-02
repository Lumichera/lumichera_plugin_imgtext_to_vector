# External 架构实施三次审阅报告

## 1. 审阅范围

本次审阅基于：

- 实施记录：[external-architecture-implementation.md](./external-architecture-implementation.md)
- 注册协调器：[panel/registration.go](../panel/registration.go)
- 面板 API：[panel/server.go](../panel/server.go)
- Mock NAS 回归测试：[panel/registration_test.go](../panel/registration_test.go)
- 候选构建器：[scripts/build_candidate.py](../scripts/build_candidate.py)

重点复核二次审阅已修正的远端结果未知补偿、停服等待 Worker、服务停止时 Token 轮换以及自定义图标路径白名单。

## 2. 总体结论

二次审阅的主要修复已生效：

- `generation` 失效后的 POST 明确成功、超时和连接中断均有补偿测试。
- 停服流程会等待受 `WaitGroup` 跟踪的 Worker。
- 服务停止期间轮换 Token 不再直接发送注册 POST。
- 候选构建器支持 Manifest 声明的自定义安全图标路径。
- Go build/vet、Race Detector、Go 回归测试和 Python 测试通过。
- 本地官方 CLI `verify-release` 返回 `ok: true`、0 错误、0 警告。

但远端注册一致性在“调用方 Context 取消且 generation 未变化”、显式注销等待以及停服期间快照持久化方面仍有未闭环路径。因此目前不宜将“两轮审阅问题全部完成”作为最终状态。

## 3. 已验证结果

| 验证项 | 结果 |
| --- | --- |
| Go build/vet | 通过 |
| Go Race Detector | 通过 |
| Go 生命周期压力测试 | 通过 |
| Python 测试 | 39/39 通过 |
| 候选 ZIP 重建 | 通过 |
| 官方本地 `verify-release` | `ok: true`，0 错误，0 警告 |
| 超时、连接中断后 generation 失效补偿 | 通过 |
| 服务停止时轮换 Token 不发送 POST | 通过 |
| 自定义安全图标路径构建与自检 | 通过 |

官方本地静态验包已确认候选 ZIP、Manifest、PNG 和 V1 `artifacts/file/os/arch` 结构合规，但不等价于 GitHub Asset ID、真实 Release 附件身份、Registry 工作流或目标宿主验收。

## 4. 原始问题与整改结果

### 4.1 P0：调用方 Context 取消且 generation 未变化时可能残留远端登记（已修复）

首次注册仍将面板 HTTP 请求的 Context 联动到 NAS POST：

```text
浏览器或调用方请求 POST /api/nas/register
→ NAS 已应用注册
→ 浏览器断开或请求 Context 被取消
→ 注册 POST 返回 canceled / deadline exceeded
→ generation 尚未变化
→ 当前逻辑不执行补偿 DELETE
→ 本地可能标记为未注册，但 NAS 已实际登记
```

当前补偿逻辑主要覆盖 generation 已失效的情况，未覆盖“远端结果未知但 generation 保持不变”的场景。

**整改要求：**

- [x] NAS 注册请求发出后，调用方 HTTP Context 不会直接取消 registration worker。
- [x] 首次注册、重试和补偿统一由注册管理器的生命周期 Context 管理。
- [x] 发生取消、超时、连接中断等远端结果未知错误时：
  - 若 generation 已变化，执行补偿 DELETE；
  - 若 generation 未变化，使用冻结快照重试探测/注销，或持久化 orphan candidate 并停止声明成功。
- [x] 增加“NAS 已应用 POST，但浏览器调用 Context 取消”的 Mock NAS 测试。

### 4.2 P1：显式注销未等待在途 Worker（已修复）

`UnregisterTarget()` 会递增 generation、取消 worker，然后立即处理当前 `active_snapshot`。如果 POST 仍在进行且尚未形成 `active_snapshot`，API 可能先返回注销成功；补偿 DELETE 随后失败时，Worker 才写入 `orphan_snapshots`。

这会使调用方收到过期的成功结论。

**整改要求：**

- [x] 显式注销等待该 NAS 目标关联的 Worker 退出。
- [x] Worker 结束后重新读取 active/pending/orphan 快照。
- [x] 只有所有注册、补偿和遗留清理均完成后才返回成功。
- [x] 统一超时后返回“注销未完成”，保留目标和所有快照。
- [x] 增加在途 POST 期间执行显式注销的回归测试。

### 4.3 P1：停服会在补偿持久化前清除 PendingSnapshot（已修复）

`UnregisterAllBeforeStop()` 在等待 Worker 前会推进 generation 并将 `PendingSnapshot` 置空。

如果停服统一超时先于补偿 DELETE 或 orphan 持久化完成，进程内 Worker 持有的快照可能随进程退出而丢失，配置文件中也已没有可恢复快照。

**整改要求：**

- [x] 在取消 Worker 前将 `PendingSnapshot` 持久化为 orphan cleanup candidate。
- [x] 统一停服超时仅说明远端未清理完成，不会导致快照丢失。
- [x] 重启面板后能够从持久化清理候选恢复并继续注销。
- [x] 增加补偿 DELETE 超过停服超时、进程重启后仍可继续清理的测试。

### 4.4 P1：关停期间仍可能接受新注册操作（已修复）

`UnregisterAllBeforeStop()` 尚未阻止新的注册、重注册或配置协调请求。HTTP Server 只在后续阶段关闭，停服等待期间仍可能创建新 Worker，使最终快照扫描遗漏新操作。

**整改要求：**

- [x] 注册管理器增加 `stopping`/`acceptingOperations` 状态。
- [x] 关停开始后拒绝 Add/Register/Re-register/配置协调和 Token 自动协调。
- [x] 清理请求和只读查询仍可用，新注册操作返回明确冲突状态。
- [x] 面板退出先停止管理 HTTP Server，再取消 Worker、等待补偿并执行最终清理。
- [x] 增加关停等待期间并发提交注册请求的测试。

### 4.5 P2：文档应区分本地静态验包与 Release 身份验包

官方本地 CLI 已通过，但以下内容仍未执行：

- GitHub Release 附件实际 Asset ID。
- 实际附件大小和 SHA-256 身份清单。
- Registry 工作流验包。
- 目标 Lumichera 版本与平台联调。
- 同 ID `managed -> external` 正向迁移及完整回滚。

**整改要求：**

- [x] 文档明确标记“本地官方 CLI 静态验包：通过”。
- [x] “GitHub Release/Registry 身份验包：待执行”。
- [x] 不将候选 ZIP 的本地验包等同于正式发布或目录审批。

## 5. 已闭环问题

以下二次审阅问题可视为已闭环：

- V1 `artifacts/file/os/arch` 资产清单与官方本地验包。
- generation 失效时成功、超时和断连结果的补偿 DELETE。
- 服务停止期间 Token 轮换不发送新 POST。
- Manifest 自定义图标路径的构建与自检一致性。
- `/api/state` Token 脱敏和非回环面板鉴权。
- UTF-8 名称长度与 PNG 1024x1024 限制。
- `/icon.png` 无 Manifest 校验失败回退。

## 6. 下一步验收门槛（整改闭环状态更新）

以下三次审阅提出的原始外部注册强一致性与文档边界项已完成代码修复并通过 `-race` 回归验证：

- [x] 调用方 Context 取消不会中断注册 Worker 或遗漏远端登记（`TestCallerContextCanceledDoesNotAbortWorkerOrLeakRemoteState`）。
- [x] 显式注销等待对应目标 Worker 退出并完成全部 active/orphan 快照清理；超时返回“注销未完成”并保留快照（`TestStaleGenerationCompensatingDeleteFailurePersistsOrphan`、`TestExplicitUnregisterTimeoutRetainsTargetAndSnapshots`）。
- [x] 停服前写前持久化 `PendingSnapshot` 至 `orphan_snapshots` 可恢复清理状态，重启面板后通过 `RecoverPendingCleanups()` 恢复继续注销（`TestShutdownTimeoutPreservesPendingSnapshotForRestartRecovery`）。
- [x] 关停期间拒绝新的注册与配置协调操作（`ErrManagerStopping` / HTTP `409 Conflict`），面板退出先停止管理 HTTP Server 再执行最终清理（`TestShutdownRejectsConcurrentRegistrationOperations`）。
- [x] 本地官方 CLI 静态验包（通过）与 GitHub Release / Registry 身份验包（待执行）已在实施文档与本报告中明确区分记录。

## 6.1 新增审阅问题（已修复闭环）

### P0：启动 orphan 恢复与自动注册可能反向注销新登记（已修复）

[main.go](../main.go) 启动后台 `RecoverPendingCleanups()` 后没有等待完成，并可能在 `AutoStart` 服务启动后并发调用 `OnServiceStarted()`。`RecoverPendingCleanups()` 会对持久化 orphan 执行 DELETE，而 orphan binding 可能与新注册完全相同。

潜在时序：

```text
面板启动
→ 后台读取旧 orphan
→ AutoStart 服务启动并 POST 同一 binding
→ orphan cleanup 后执行 DELETE
→ 本地 active_snapshot 仍显示 registered
→ NAS 远端实际已被注销
```

**整改要求：**

- [x] 启动时先同步完成 orphan 恢复，再允许 AutoStart 注册；并在 `RegistrationManager` 内通过 `acquireTargetOp()` 对每目标远端操作建立可取消互斥。
- [x] `RecoverPendingCleanups()` 对 `desired_state=registered` 的同 binding（匹配 active/pending/当前期望 binding）orphan 不直接 DELETE。
- [x] 对注册意图仍为 `registered` 的目标，由 `reconcileOnce()` 在确认当前 active binding 后再通过 `removeOrphanBindingFromTarget()` 移除匹配 orphan。
- [x] 增加启动恢复与相同 binding 自动注册并发测试（`TestStartupOrphanRecoveryConcurrentWithAutoStartSameBinding`），断言最终远端仍为已注册且旧 binding 孤儿已清理。

### P1：显式注销超时测试存在间歇性临时目录清理失败（已修复）

新增生命周期测试在单次运行和 `-race` 下通过，但对相关测试连续运行 10 轮时，`TestExplicitUnregisterTimeoutRetainsTargetAndSnapshots` 曾因后台 Worker 仍在写配置而导致：

```text
TempDir RemoveAll cleanup: directory is not empty
```

生产逻辑在显式注销超时后保留 Worker 和持久化快照是合理的；测试本身需要显式释放阻塞并等待生命周期 Worker 退出，不能把不稳定的测试清理当作闭环证据。

**整改要求：**

- [x] 测试超时后显式释放 NAS 阻塞通道（并在 `t.Cleanup` 中做 LIFO 兜底）。
- [x] 收集 `AddAndRegister` 返回并调用 `reg.Wait()` 等待后台 Worker 完全退出。
- [x] 确认配置文件写入结束后再进入 `TempDir` 清理（同步加固 `TestShutdownTimeoutPreservesPendingSnapshotForRestartRecovery` 与 `TestShutdownWaitsForActiveWorkerCompensationAndPersistsOrphan`）。
- [x] 将多轮 `-race` 压力运行纳入验收（关键生命周期与并发测试连续 15 轮 `-race -count=15` 全部通过，0 竞态、0 临时目录清理失败）。

## 7. 整改后当前状态

```text
开发实现与全部审阅问题（含 6.1 新增 P0/P1）：全部闭环（Go 30/30 + 15 轮 -race 压力测试通过，Python 39/39）
远端注册强一致性（Mock NAS 覆盖）：全链路闭环（含启动 orphan 恢复与 AutoStart 并发互斥）
本地官方 CLI 静态验包：通过（ok: true，0 错误，0 警告）
GitHub Release / Registry 身份验包：待执行（缺 Git/Tag/Asset ID/License/审批）
目标宿主与真实模型离线验收：待外部环境执行（正式发布阻断）
```
