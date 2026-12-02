# 扩展 Manifest 对接复审报告

本文档记录对 `lumichera_plugin_imgtext_to_vector` 扩展 Manifest 实施流程修正后的重新审阅结果。

- 审阅对象：`docs/expand-manifest-implementation.md`
- 扩展标识：`lumichera_plugin_imgtext_to_vector`
- 运行模式：`managed`
- 复审日期：2026-11-25

---

## 1. 复审结论

原实施流程中提出的 P0–P4 问题已完成修正：

- 托管模式增加自动模型加载。
- Manifest 启用 `--auto-load` 并指定默认模型。
- 自动加载失败时执行有界指数退避，耗尽后以非零状态退出并交由 Supervisor 接管。
- 模型加载期间收到 `/shutdown` 时可通过 daemon 加载线程、关闭宽限与强退兜底及时释放端口。
- 增加 `requirements.txt`、`requirements.lock.txt`、`setup_env.py` 与依赖预检查。
- CLI 改为严格参数解析并拒绝重复参数。
- 退出阶段不再执行耗时的 `model.to("cpu")`。
- 增加参数配对、ZIP 往返、Token 鉴权和真实子进程测试。

代码层面的异常恢复与进程生命周期已基本闭环，当前开发环境中的真实 Chinese-CLIP CUDA 与 CPU 执行路径也已通过。

Manifest 已改为使用自包含的 `bootstrap.py` 入口，不再依赖主程序 Installer 调用 `setup_env.py`。启动器会优先定位包内或外置持久化虚拟环境，并在环境缺失时受控执行依赖准备、指纹复用与原子升级。

陈旧锁恢复、两阶段目录替换崩溃恢复、系统 Python 精确版本校验和 CUDA 自动选择均已实现并通过测试。

陈旧锁并发回收、活跃锁保护以及包内 `.venv` 精确校验均已实现并增加针对性测试。

当前版本**仍不建议立即发布**：纯 CPU wheel、从零自动创建 GPU venv、干净机安装和主程序侧 Installer/Supervisor 跨仓库 E2E 仍待实际验证；另外，空闲真实进程关闭测试曾出现一次 8 秒超时，单独复跑和下一轮全套复跑均通过，需继续观察测试稳定性。

---

## 2. 验证结果

本次复审实际执行了以下验证：

```powershell
go test ./...
python -m unittest discover -s .\lumichera_plugin_imgtext_to_vector -p "test_*.py" -v
$env:LUMICHERA_RUN_REAL_MODEL_TEST="1"
python -m unittest lumichera_plugin_imgtext_to_vector.test_ai.TestRealCLIPModel -v
python .\lumichera_plugin_imgtext_to_vector\setup_env.py --check
```

验证结果：

| 验证项 | 结果 |
| :--- | :--- |
| Go 全量测试 | 通过 |
| Python 全量测试 | 40 项常规测试通过，2 项真实模型测试默认跳过 |
| 真实 Chinese-CLIP 模型测试 | CUDA 与 CPU 执行路径均通过 |
| Python 子进程启动、鉴权与退出测试 | 通过 |
| Manifest 静态契约 | 通过 |
| ZIP 打包与解压契约 | 通过 |
| Token 缺失/错误/正确场景 | 通过 |
| 严格参数与重复参数测试 | 通过 |
| Mock 模型自动加载至 `ready` | 通过 |
| 瞬态加载失败后自动重试并恢复 | 通过 |
| 重试耗尽后真实子进程以退出码 1 退出 | 通过 |
| `loading -> /shutdown` 短宽限退出与端口释放 | 通过 |
| 持久化 venv 创建、复用、升级与失败回滚 | 通过 |
| 死 PID 陈旧锁快速回收与存活锁快速失败 | 通过 |
| 并发回收陈旧锁时不误删新持有者锁 | 通过 |
| 活跃 PID 持锁超过 1800 秒时不被年龄规则误删 | 通过 |
| 两次 `os.replace()` 之间崩溃后的 `.prev` 恢复 | 通过 |
| 系统 Python 精确依赖版本与 Torch wheel 类型校验 | 通过 |
| 包内 `.venv` 指纹、精确包版本与 Torch wheel 类型校验 | 通过 |
| CUDA Driver 版本矩阵、显式覆盖与自动 CPU 回退 | 通过 |
| 扩展目录替换后外置 venv 保留与复用 | 通过 |
| `bootstrap.py` 真实子进程鉴权、退出与参数转发 | 通过 |
| 当前开发环境真实 CUDA 权重加载、512 维图文推理与显存释放 | 通过 |
| 当前开发环境 CPU 执行路径真实权重加载与 512 维图文推理 | 通过 |
| `setup_env.py --check` | 通过 |

当前开发环境为 Windows、Python 3.13.14、`torch 2.8.0+cu129`，CUDA 可用。CPU 测试通过 Mock 将 `torch.cuda.is_available()` 设为 `false` 验证 CPU 执行路径，底层仍是 CUDA wheel；它不等同于纯 CPU Torch wheel 的干净机兼容性。以上验证也不替代干净机自动引导和主程序跨仓库联调。

本轮测试观察到一次稳定性信号：`test_real_process_auth_status_and_graceful_shutdown` 在全套运行中曾因 8 秒等待未退出而失败；该测试随后单独复跑通过，再次执行完整 42 项测试也全部通过（2 项真权重测试默认跳过）。暂不判定为稳定回归，但建议将该场景纳入重复运行或 CI 波动检测。

---

## 3. 已确认修正项

### 3.1 自动加载正常路径

`lumichera_plugin_imgtext_to_vector/ai.py` 已增加：

- `--auto-load`
- `--model-name`
- 自动加载、重试次数与重试间隔环境变量
- FastAPI `lifespan` 后台加载流程
- `loading`、`ready`、`failed` 状态转换
- 有限次数指数退避
- 重试耗尽后非零退出
- daemon 加载线程与关闭中止事件

`lumichera_plugin_imgtext_to_vector/manifest.json` 已将托管启动参数配置为：

```json
[
  "bootstrap.py",
  "--host",
  "127.0.0.1",
  "--port",
  "${PORT}",
  "--token",
  "${TOKEN}",
  "--auto-load",
  "--model-name",
  "OFA-Sys/chinese-clip-vit-base-patch16"
]
```

正常路径下服务可由 `bootstrap.py` 选择或准备 Python 环境后拉起 `ai.py`，从 `idle`/`loading` 进入 `ready`，主程序能够调度该实例。

瞬态失败会保持 `loading` 并按指数退避重试；全部尝试耗尽后记录模型名、尝试次数与最终错误，将状态置为 `failed`，并以退出码 `1` 退出，交由 Supervisor 执行进程重启退避和熔断。

### 3.2 Python 依赖声明与前置检查

已增加 `lumichera_plugin_imgtext_to_vector/requirements.txt`，并增加 `requirements.lock.txt` 锁定非 Torch 核心依赖：

- `torch`
- `transformers`
- `fastapi`
- `uvicorn`
- `pydantic`
- `Pillow`
- `pillow-avif-plugin`

同时增加 `setup_env.py`，支持：

- CPU 或 CUDA Torch 环境准备；
- `--find-links` 离线安装；
- `--check` 环境校验；
- 创建扩展包内或扩展目录外的持久化 `.venv`；
- 环境指纹复用；
- `.staging/.prev` 原子升级与安装失败回滚。

`ai.py` 会在导入重型依赖前检查 Python 版本与缺失模块；如果扩展目录包含 `.venv`，会优先切换到包内解释器。

`bootstrap.py` 已解决“主程序 Installer 不调用 setup_env.py”的问题：Manifest 直接拉起启动器，启动器在服务启动前定位当前可用环境，必要时创建或升级外置持久化 venv。主程序无需感知依赖准备过程。

### 3.3 严格参数解析

`ai.py` 已从 `parse_known_args()` 改为 `parse_args()`，并增加重复参数检测。Manifest 测试同时校验：

- `--port` 后必须紧邻 `${PORT}`；
- `--token` 后必须紧邻 `${TOKEN}`；
- 参数不得重复；
- 托管模式必须启用自动加载；
- 必须存在受支持的默认模型名称。

### 3.4 退出资源释放

`_release_resources()` 已移除退出阶段的 `model.to("cpu")`，改为释放对象引用、执行垃圾回收并在已初始化 CUDA 时清理缓存。

真实子进程已验证：

- `/shutdown` 返回成功；
- 进程在测试宽限内退出；
- 动态端口被释放。
- 自动加载线程阻塞 30 秒时，`loading -> /shutdown` 仍能在短宽限内退出。

实现采用：

- `daemon=True` 模型加载线程；
- 每个 lifespan 独立的 `abort_event`；
- 最多 0.5 秒的异步任务取消宽限；
- Uvicorn 退出后关闭 socket；
- 如果加载线程仍无法中止，短暂等待后使用 `os._exit()` 兜底。

### 3.5 测试覆盖改进

已增加或完善：

- Manifest 契约测试；
- 严格参数成对关系测试；
- ZIP 发布包往返测试；
- Token 中间件缺失、错误、正确 Token 场景；
- 自动加载生命周期测试；
- 瞬态失败重试恢复测试；
- 重试耗尽并触发退出测试；
- 阻塞加载期间关闭测试；
- Mock 文本与图片向量接口测试；
- 真实子进程鉴权、优雅退出和失败退出测试；
- 可选真实 Chinese-CLIP 权重加载与推理测试。
- 持久化 venv 创建、复用、原子升级与失败回滚测试。
- 扩展目录替换后外置 venv 复用测试。
- `bootstrap.py` 真实子进程鉴权、退出与参数转发测试。

---

## 4. 剩余风险

### 4.1 已闭环主体路径：商店安装与升级自动准备 Python 环境

主程序 Installer 仍只负责解压、替换目录、登记 Catalog 和调用 Supervisor，但托管 Manifest 已不直接启动 `ai.py`，而是启动包内纯标准库入口 `bootstrap.py`。

启动器按以下顺序处理运行环境：

1. 包内平台专用 `.venv`；
2. 扩展目录外的持久化 venv；
3. 依赖已就绪的当前解释器；
4. 通过 `setup_env.py` 自动创建或原子升级持久化 venv。

外置 venv 默认位于：

- Windows：`%USERPROFILE%\.lumichera\venvs\lumichera_plugin_imgtext_to_vector`
- Linux/macOS：`$XDG_DATA_HOME/lumichera/venvs/lumichera_plugin_imgtext_to_vector` 或 `~/.local/share/lumichera/venvs/lumichera_plugin_imgtext_to_vector`

因此扩展目录被 Installer 替换时不会删除运行环境，依赖清单变化时可先在 `.staging` 安装、通过 `ai.py --check-env` 验收后切换，并在主动安装失败时保留旧环境。

该主路径已通过启动器单元测试和真实子进程测试；尚未完成真实干净机全流程安装。

### 4.2 已闭环：模型加载期间的关闭行为

模型加载已从普通线程池任务改为显式 daemon 线程。关闭时设置独立 `abort_event`、取消自动加载协程并执行快速清理；阻塞加载线程不会阻止解释器退出。

`TestClient` 与真实子进程均已覆盖阻塞加载超过 30 秒的场景，`loading -> /shutdown` 能在短宽限期内返回、退出并释放端口。

### 4.3 已闭环：自动加载失败恢复

自动加载已实现：

- 默认最多 3 次尝试；
- 初始间隔 5 秒；
- 指数退避上限 30 秒；
- 重试期间状态保持 `loading`；
- 瞬态失败可恢复到 `ready`；
- 重试耗尽后状态置为 `failed`；
- 最终以非零状态码 `1` 退出。

真实子进程测试验证了错误次数、错误文本和退出码，Supervisor 可据此执行进程重启、退避与熔断。

### 4.4 已闭环：陈旧锁并发回收与活跃锁保护

`setup_env.py` 已改为：

- 锁文件记录 PID 与时间戳；
- 获取锁前验证 PID 是否仍存活；
- 死 PID 锁立即清理；
- 活跃锁默认只等待 15 秒后返回 `EnvironmentLockBusyError`；
- 只要持有 PID 仍存活，无论持锁时间多久都不按年龄删除；
- 使用独立 `.reclaim` 保护锁、token/内容二次核验和原子重命名回收陈旧锁。

已通过以下测试：

- 死 PID 锁立即恢复；
- 活跃 PID 锁快速失败；
- 活跃 PID 锁超过 1800 秒仍被保留；
- 进程 A 读取旧锁后由进程 B 先建立新锁，A 不误删 B 的锁；
- 两个线程同时回收同一陈旧锁时仅一个成功持锁。

### 4.5 已闭环：环境目录两阶段切换崩溃恢复

`setup_env.py` 已增加 `recover_interrupted_swap()`：

- `target` 缺失且 `.prev` 可用时恢复 `.prev`；
- `target` 损坏但 `.prev` 可用时回滚；
- `target` 已有效时清理 `.prev`；
- 进入清理和复用前执行恢复检查。

测试覆盖了第一次替换后崩溃、第二次替换后崩溃和损坏 target 回滚场景。

### 4.6 已闭环：系统 Python 与包内 `.venv` 统一严格校验

`bootstrap.py` 复用系统 Python 前现在会检查：

- `requirements.lock.txt` 中全部核心包的精确版本；
- `torch==2.8.0` 主版本；
- Torch 的 CPU/CUDA wheel 标签是否与目标设备匹配；
- 所需模块是否均可导入。

包内与外置 venv 现在统一通过 `_verify_venv_strict()` 校验：

- 必须存在并匹配 `.env-fingerprint.json`；
- `ai.py --check-env` 必须返回 `status: ok`；
- 必须匹配 `requirements.lock.txt` 的全部精确包版本；
- Torch 主版本及 CPU/CUDA wheel 标签必须匹配目标设备。

缺失指纹、过期指纹、设备类型错误、锁定包版本被篡改和 Torch wheel 类型错误的包内 venv 测试均已通过。校验失败后会忽略该包内环境并转向外置 venv 准备。

### 4.7 已闭环主体路径：CUDA 自动选择与 CPU 回退

`setup_env.py` 默认设备已改为 `auto`：

- 通过 `nvidia-smi` 读取驱动支持的 CUDA 版本；
- `CUDA >= 12.9 -> cu129`；
- `CUDA >= 12.8 -> cu128`；
- `CUDA >= 12.6 -> cu126`；
- `CUDA >= 12.4 -> cu124`；
- 其他情况选择 CPU；
- `auto` 模式下 CUDA wheel 安装失败会自动回退 CPU；
- 显式指定 `cu12x` 时失败不会静默降级。

设备矩阵、显式覆盖和 CPU 回退单元测试已通过。剩余工作是干净机上真实安装 CUDA wheel，并验证驱动、wheel 和 Torch 运行时组合。

### 4.8 中风险：CPU-only 验证边界需要明确

当前 CPU 测试通过 Mock 将 `torch.cuda.is_available()` 设为 `false`，验证真实模型在 CPU 执行路径上的加载和推理，但底层安装仍是 `torch 2.8.0+cu129`。

这不等同于使用纯 CPU Torch wheel 的干净机验证。

**整改要求：**

1. 在无 CUDA 驱动环境中从零安装 CPU wheel。
2. 验证启动器自动创建和复用 CPU venv。
3. 验证纯 CPU Torch 的真实模型加载、推理与资源释放。

### 4.9 待联调：主程序 Installer/Supervisor E2E

当前 ZIP 测试模拟了打包、解压和契约复核，但没有由主程序真实执行：

- ZIP 下载及 SHA256 校验；
- `Installer` 解压与目录替换；
- Catalog 注册；
- `Supervisor` 真实启动；
- 崩溃后退避与熔断；
- 卸载与运行态清理。

这部分仍需在主程序仓库侧完成跨仓库 E2E。

### 4.10 已完成开发环境验证：真实模型加载与推理

已在当前开发环境使用真实权重完成：

- `OFA-Sys/chinese-clip-vit-base-patch16` CUDA 加载；
- 512 维文本与图片向量推理；
- L2 归一化验证；
- lifespan 退出后的模型引用清理；
- CUDA 显存释放验证。
- CPU 执行路径模型加载、图文推理与资源清理验证。

仍需补充纯 CPU wheel、其他 CUDA wheel 组合以及干净机首次自动引导验证。

### 4.11 中风险：空闲进程关闭测试存在一次偶发超时

本轮第一次完整 Python 测试中，`test_real_process_auth_status_and_graceful_shutdown` 等待子进程退出 8 秒超时；相同测试立即单独复跑通过，随后完整 42 项测试再次全部通过。

该现象可能来自测试宿主负载或 Uvicorn 退出时序，当前没有证据证明存在稳定功能回归，但一个 8 秒超时不应完全忽略。

**整改要求：**

1. 将该真实子进程测试重复运行多轮或加入 CI 波动检测。
2. 失败时保留并输出子进程剩余 stdout/stderr，便于区分 Uvicorn、Python 退出或 Windows 进程回收问题。
3. 若继续出现，增加关闭阶段的结构化诊断和更明确的进程退出后备机制。

---

## 5. 文档准确性修订建议

实施文档中的以下表述过于肯定，应调整为更准确的状态：

> 托管启动后可自动进入 `ready`。

建议改为：

> 正常加载路径可自动进入 `ready`；瞬态失败通过有界指数退避恢复；耗尽后以非零状态退出交由 Supervisor 接管。

以下表述也应明确仅代表开发环境结果：

> 通过已安装的真实 Python 环境启动。

建议改为：

> 当前开发环境中的真实 Python 子进程、CUDA 模型和 CPU 执行路径均已通过；`bootstrap.py` 已支持陈旧锁并发保护、目录切换崩溃恢复、系统 Python 与包内/外置 venv 精确版本校验及 CUDA 自动选择。空闲关闭测试曾出现一次偶发 8 秒超时，仍需完成稳定性观察、干净机 CPU/CUDA wheel 与主程序跨仓库联调。

“真实子进程 E2E”应限定为鉴权、空闲启动、加载中退出和自动加载失败退出测试，不能被理解为已经覆盖主程序 Installer/Supervisor、干净机环境准备或升级场景。

---

## 6. 发布准入条件

以下全部完成前，不建议进入正式商店发布：

- [x] 静态 Manifest 契约通过。
- [x] 参数配对、重复参数和未知参数测试通过。
- [x] Token 中间件测试通过。
- [x] 空闲真实子进程启动与优雅退出通过。
- [x] Mock 模型自动加载及文本/图片推理通过。
- [x] 自动加载失败后可有界重试。
- [x] 重试耗尽后以退出码 1 退出并交由 Supervisor 熔断管理。
- [x] `loading -> /shutdown` 在主程序宽限期内完成。
- [x] 当前开发环境真实 Chinese-CLIP CUDA 加载与图文推理通过。
- [x] 当前开发环境真实模型 CPU 执行路径与图文推理通过。
- [x] 当前开发环境资源释放测试通过。
- [x] 已提供锁定依赖清单与环境引导脚本。
- [x] `bootstrap.py` 支持启动前自动创建持久化 Python 环境。
- [x] 升级时外置 `.venv` 保留，主动安装失败可回滚。
- [x] 死 PID 遗留锁可自动检测和恢复。
- [x] 活跃锁快速失败，避免 600 秒同步阻塞。
- [x] 两阶段目录替换中断后可恢复。
- [x] 系统 Python 使用前执行精确锁定版本与 Torch 类型校验。
- [x] 默认设备按 CUDA 驱动矩阵自动选择，并支持 CPU 回退。
- [x] 陈旧锁并发回收不误删活跃新锁。
- [x] 活跃 PID 持锁超过 1800 秒时不会被年龄规则删除。
- [x] 包内 `.venv` 执行指纹、精确版本和设备类型校验。
- [ ] 空闲真实进程关闭测试连续多轮稳定通过。
- [ ] 干净机 CPU/CUDA 自动引导与真实启动验证通过。
- [ ] 纯 CPU Torch wheel 验证通过。
- [ ] 主程序 Installer/Supervisor 跨仓库 E2E 通过。
- [ ] 其他目标 CUDA wheel 组合验证通过。

---

## 7. 建议后续顺序

1. **重复运行关闭 E2E 或接入 CI 波动检测，确认一次 8 秒超时不会重现**。
2. **完成干净机纯 CPU Torch 与目标 CUDA wheel 自动引导测试**。
3. **完成主程序 Installer/Supervisor 跨仓库 E2E**，覆盖安装、启动、崩溃退避、熔断和卸载。
4. 完成上述条件后，再生成正式 ZIP、SHA256 和商店版本。

总体而言，`bootstrap.py` 已解决商店首次安装和扩展目录升级不自动准备 Python 环境的主体问题；自动加载、失败恢复、加载期间关闭、陈旧锁并发保护、目录切换崩溃恢复、系统 Python/包内 venv/外置 venv 精确校验和 CUDA 自动选择也已闭环。剩余风险集中在一次偶发关闭超时的稳定性确认、纯 CPU/CUDA wheel 干净机验证和主程序跨仓库 E2E；完成这些验证前不建议作为一键安装扩展正式上线。
