# 扩展 Manifest 对接实施文档（新版纯 Managed 架构）

> **历史归档提示**：本文档记录早期 `mode: "managed"` 阶段的设计与整改闭环。当前仓库已切换为规范 **`external` 架构**，最新实施流程、契约变更与验证结果请以 [docs/external-architecture-implementation.md](./external-architecture-implementation.md) 与 [docs/migration-managed-to-external.md](./migration-managed-to-external.md) 为准。

本文档记录 `lumichera_plugin_imgtext_to_vector` 全面切换至主程序新版扩展规范（`schema_version: 1`，`mode: "managed"`）的架构决策、接口契约、实施结果、多轮审阅整改闭环与验证边界说明。

- **参考契约**：
  - `C:\Users\Mazel\OneDrive\lumichera\docs\expand-manifest-spec.md`
  - `C:\Users\Mazel\OneDrive\lumichera\docs\expand-external-integration-guide.md`
- **适用仓库**：`lumichera_plugin_imgtext_to_vector`
- **扩展标识**：`id = "lumichera_plugin_imgtext_to_vector"`，`type = "LumicheraPluginImgTextToVector"`，`mode = "managed"`

---

## 1. 新版对接切换总览（不兼容旧版接口）

本仓库已彻底移除旧版反向注册兼容层与旧版面板专用接口，仅基于主程序新版规范提供两类零兼容包袱的使用形态：
1. **商店/主程序托管扩展包（`lumichera_plugin_imgtext_to_vector/`，`mode: "managed"`）**：直接供主程序 `Installer` / `Supervisor` / `HealthMonitor` 托管拉起与升级；
2. **轻量本地可视化管理面板（根目录 `main.go` + `panel/`，零第三方依赖，对接新版 `mode: "external"`）**：用于本地可视化启停、查看模型/显存/日志、测试向量推理，以及跨机器部署时自动拉取 `GET /config/rsa/publickey` 并通过新版混合加密协议注册到 NAS。

| 维度 | 旧版遗留形态（已移除） | 新版架构（当前状态） |
| :--- | :--- | :--- |
| 外部反向注册 | 手工复制粘贴 PEM 公钥 + 旧版加密配置与 Origin 门控（`LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_PAIRS`） | 本地管理面板仅需填 NAS 地址，自动拉取 `GET /config/rsa/publickey` + RSA-OAEP-SHA256 / AES-128-CBC(`IV=key`) 混合加密对接新版 `POST/DELETE /appstore/expand/register` |
| 鉴权传递与轮换 | 面板环境变量 `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_TOKEN` + `POST /token` 动态轮换 | 仅通过 CLI `--token` 注入（托管由 `Supervisor` 下发 `${TOKEN}`，本地面板由启动参数注入）；轮换后重启生效 |
| HTTP 接口面 | 包含面板专用 `POST /token`、`GET /model/list`、`GET /model/status/stream`（SSE） | 严格收敛为新版协议 5 个接口：`GET /model/status`、`POST /model/load`、`POST /text_to_vector`、`POST /image_to_vector`、`POST /shutdown` |
| 参数解析与预检 | `parse_known_args()` 静默吞错、无依赖预检 | 重型依赖导入前执行严格 `parse_args()` + 重复参数拒绝 + Python 3.10–3.13 / 依赖预检 |
| 托管自动加载与恢复 | 启动后停留在 `idle`，无重试与退出交接 | `--auto-load` 后台 daemon 线程自动进入 `ready`；瞬态失败有界指数退避（默认 3 次、`5s..30s`）；耗尽后退出码 `1` 交由 `Supervisor` 熔断 |
| 退出与资源释放 | 非 daemon 线程与 `model.to("cpu")` 可能卡死关闭 | `daemon=True` 线程 + 独立 `abort_event` + `timeout_graceful_shutdown=2` + `5.0s` `os._exit` 看门狗兜底 |
| 商店安装与升级环境管理 | 依赖手动安装，升级会覆盖包目录 | 纯标准库启动器 `bootstrap.py` + 外置持久化 venv + 无竞态陈旧锁回收 + 两阶段切换 `.prev` 崩溃恢复 + `auto` CUDA 驱动兼容矩阵 |

---

## 2. 架构与核心设计

1. **纯 Managed 扩展包结构**：
   - `lumichera_plugin_imgtext_to_vector/` 为唯一扩展包根目录（`runtime.workdir = "."`），发布物包含 `manifest.json`、`icon.png`、`bootstrap.py`、`ai.py`、`requirements.txt`、`requirements.lock.txt`、`setup_env.py`、`API.md`。
   - 根目录旧版 Go 管理面板（`main.go`、`go.mod`、`go.sum`、`internal/`、`data/` 及面板二进制）已全部移除；Manifest 静态契约与 ZIP 往返测试已迁移至 `lumichera_plugin_imgtext_to_vector/test_manifest.py`。
2. **严格对齐的新版 HTTP 契约**：
   - `GET /model/status`：供 `HealthMonitor` 探活，返回 `status`（`idle | loading | ready | failed`）及设备/内存诊断字段。
   - `POST /model/load`：对齐 `LumicheraPluginImgTextToVector` 协议按需加载指定 Chinese-CLIP 模型。
   - `POST /text_to_vector`：接收 `{"text": "..."}`，返回 512 维 L2 归一化 `{"vector": [...]}`。
   - `POST /image_to_vector`：接收图片原始二进制字节流，等比填充 `224×224` 后返回 512 维 L2 归一化 `{"vector": [...]}`。
   - `POST /shutdown`：供 `Supervisor.StopOne` 优雅关闭并快速释放显存与端口。
   - 旧版面板接口（`POST /token`、`GET /model/list`、`GET /model/status/stream`）及旧环境变量（`LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_TOKEN`、`LUMICHERA_UI_LANGUAGE`）均已彻底删除。
3. **自包含启动器 `bootstrap.py` 与持久化外置 venv**：
   - **持久化路径**：默认位于扩展目录之外（Windows `%USERPROFILE%\.lumichera\venvs\lumichera_plugin_imgtext_to_vector`，避开 Microsoft Store Python 对 `%LOCALAPPDATA%` 的 MSIX 虚拟化重定向；Linux/macOS `$XDG_DATA_HOME/lumichera/venvs/lumichera_plugin_imgtext_to_vector` 或 `~/.local/share/lumichera/venvs/lumichera_plugin_imgtext_to_vector`，可用 `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_VENV_DIR` 覆盖），主程序 `Installer` 升级替换扩展目录时不会删除运行环境。
   - **陈旧锁无竞态回收与活跃锁保护**：
     - 锁文件以 JSON 记录持有者 `pid`、唯一 `token` 与 `created_at`；释放锁时校验 `pid` 与 `token` 一致才删除；
     - 回收死 PID 陈旧锁通过独立 `.reclaim` 保护锁 + 二次重读 `pid`/`token` 比对 + `os.replace()` 原子移出再删除实现，彻底杜绝并发误删新持有者锁；
     - 只要持有者 PID 经 `is_pid_alive()` 判定仍存活，**绝不因持锁时长超过 1800 秒而删除锁**；仅短等待 **`15.0s`**（可通过 `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_ENV_LOCK_TIMEOUT` 调整），超时抛出 `EnvironmentLockBusyError` 并以退出码 `1` 退出交由 `Supervisor` 接管退避。
   - **两阶段目录切换崩溃恢复**：
     - 在 `bootstrap.py` 读取持久化 venv 前以及 `provision_venv_atomic()` 持锁后，均先执行 `recover_interrupted_swap()`，**严禁在完成恢复判断前直接删除 `.prev`**；
     - 覆盖 `target` 缺失恢复 `.prev`、`.prev` 损坏时提升有效 `.staging`、`target` 损坏回滚 `.prev`、`target` 有效清理 `.prev` 四类场景。
   - **全路径精确锁定环境校验**：
     - `ai.py --check-env` 输出的 JSON 包含 `torch` 及 `requirements.lock.txt` 全部依赖的精确安装版本（`packages` 字段）；
     - `bootstrap.py` 对**包内 `.venv`**、**外置持久化 venv**与**系统 Python**统一执行精确锁定版本与 `torch==2.8.0` 设备标签校验（venv 路径同时强制校验 `.env-fingerprint.json`），任一项不符立即拒绝复用；支持 `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_FORCE_VENV=1` 始终强制独立 venv。
   - **默认 `auto` 设备选择与驱动兼容矩阵**：
     - 默认设备策略为 `auto`（可通过 `--device` 或 `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_TORCH_DEVICE` 覆盖为 `auto|cpu|cu124|cu126|cu128|cu129`）；
     - `auto` 模式解析 `nvidia-smi` 输出（同时兼容 `CUDA Version:` 与 `CUDA UMD Version:`）按兼容矩阵选择：
       - `CUDA >= 12.9` → `cu129`
       - `CUDA >= 12.8` → `cu128`
       - `CUDA >= 12.6` → `cu126`
       - `CUDA >= 12.4` → `cu124`
       - 无 NVIDIA GPU 或驱动 `< 12.4` → `cpu`
     - `auto` 模式下若 CUDA wheel 安装失败自动回退安装 `cpu`；显式指定 `--device cu12x` 失败直接报错不静默降级。
4. **托管自动加载与确定性关闭**：
   - 正常加载路径可自动进入 `ready`；瞬态失败通过有界指数退避恢复（默认最大 3 次、`5s..30s`）；耗尽后以非零状态码 `1` 退出交由 `Supervisor` 接管。
   - 模型加载运行于 `daemon=True` 线程 + 每 `lifespan` 独立 `abort_event`；`uvicorn.Config` 显式配置 `timeout_graceful_shutdown=2`、`timeout_keep_alive=2`，并启动 `5.0s` 硬退出看门狗（`_start_shutdown_watchdog`）作为最终 `os._exit()` 兜底。
   - 所有真实子进程测试通过后台线程持续抽干 `stdout`/`stderr` 管道，消除 Windows 4KB 管道缓冲死锁，并在超时或失败时完整打印子进程输出。

---

## 3. Manifest 配置与启动流程

### `lumichera_plugin_imgtext_to_vector/manifest.json`

```json
{
  "schema_version": 1,
  "id": "lumichera_plugin_imgtext_to_vector",
  "kind": "expand",
  "type": "LumicheraPluginImgTextToVector",
  "name": "图文转向量",
  "version": "1.0.0",
  "author": "Lumichera",
  "homepage": "",
  "description": "把中文文本或图片转成向量，供主程序做语义检索与图文匹配。",
  "icon": "icon.png",
  "protocol_version": "1",
  "mode": "managed",
  "health": {
    "path": "/model/status",
    "interval_sec": 15,
    "timeout_sec": 5,
    "ready_timeout_sec": 600
  },
  "runtime": {
    "command": "python",
    "args": [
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
    ],
    "workdir": ".",
    "env": {
      "PYTHONUNBUFFERED": "1",
      "PYTHONUTF8": "1",
      "PYTHONIOENCODING": "utf-8"
    },
    "auto_start": true
  }
}
```

### 托管启动、恢复与运行协同流程

```mermaid
flowchart LR
    A["Supervisor: python bootstrap.py ..."] --> B["resolve_device_plan(auto/explicit)"]
    B --> C["recover_interrupted_swap(ext_venv)"]
    C --> D{"包内 .venv / 持久化 venv / 精确匹配锁定的当前 Python 可用?"}
    D -- 是 --> H["转发参数拉起 ai.py"]
    D -- 否 --> E{"AUTO_BOOTSTRAP=0?"}
    E -- 是 --> F["stderr 输出明确诊断，退出码 1"]
    E -- 否 --> G["持 PID 锁（死锁立即清、活锁最多等 15s）在 .staging 安装 + --check-env 验收 + 原子切换（auto CUDA 失败自动回退 cpu）"]
    G -- 失败 --> F
    G -- 成功 --> H
    H --> I["严格 parse_args() -> 启动 uvicorn 监听 127.0.0.1:PORT"]
    I --> J["daemon 线程自动加载（最多 3 次，指数退避 5s..30s）"]
    J -- 成功 --> K["GET /model/status -> ready"]
    J -- 耗尽 --> L["置 failed + 退出码 1（交由 Supervisor 熔断）"]
    J -- POST /shutdown --> M["abort_event 置位 + 有界关闭与看门狗兜底退出释放端口"]
```

---

## 4. 仓库文件总览

| 文件路径 | 职责 |
| :--- | :--- |
| `main.go` | 轻量本地可视化管理面板入口（默认监听 `127.0.0.1:18090`，零第三方依赖） |
| `panel/crypto.go` | 对齐主程序新版混合加密（RSA-OAEP-SHA256 + AES-128-CBC `IV=key`）与 32B 随机 Token 生成 |
| `panel/nas.go` | 新版 `external` 反向注册客户端：自动拉取 `/config/rsa/publickey`，发送 `POST/DELETE /appstore/expand/register` 并精确映射 400/401/500/503 |
| `panel/config.go` | 本地 JSON 配置持久化（`panel-config.json`）与 `IsValidAppID` / `advertise_url` 校验 |
| `panel/manager.go` | 严格通过新版 CLI（`--host`/`--port`/`--token`/`--auto-load`/`--model-name`）与新版 5 个 HTTP 接口管理推理子进程 |
| `panel/server.go` / `panel/static/index.html` | 本地可视化管理 Web UI 与 API（服务启停、模型加载、转向量自测、Token 重置、新版 NAS external 注册/注销、实时日志） |
| `panel/panel_test.go` | 混合加密往返、多格式公钥解析、新版 external 注册/注销与状态码映射、禁传旧环境变量、Mock NAS 端到端测试 |
| `lumichera_plugin_imgtext_to_vector/manifest.json` | 新版托管 Manifest（`schema_version: 1`，入口 `bootstrap.py`，`ready_timeout_sec: 600`） |
| `lumichera_plugin_imgtext_to_vector/icon.png` | 扩展包 PNG 图标 |
| `lumichera_plugin_imgtext_to_vector/bootstrap.py` | 纯标准库托管启动器：`.prev` 崩溃恢复、精确锁文件与 Torch 类型校验、`auto` 设备选择与转发 |
| `lumichera_plugin_imgtext_to_vector/setup_env.py` | PID 存活检测陈旧锁无竞态清理、15s 活锁短等待、两阶段切换崩溃恢复、`auto` CUDA 驱动兼容矩阵与回退 `cpu` |
| `lumichera_plugin_imgtext_to_vector/requirements.txt` | Python 依赖版本范围说明 |
| `lumichera_plugin_imgtext_to_vector/requirements.lock.txt` | 非 Torch 核心依赖精确锁定清单（配合 `torch==2.8.0`） |
| `lumichera_plugin_imgtext_to_vector/ai.py` | 纯新版推理服务（5 个标准 HTTP 接口、仅 `--token` 鉴权、严格 CLI、自动加载退避、确定性退出） |
| `lumichera_plugin_imgtext_to_vector/API.md` | 新版扩展接口与运行说明文档 |
| `lumichera_plugin_imgtext_to_vector/test_manifest.py` | Manifest 静态契约、参数配对、图标合法性、依赖清单与 ZIP 发布包往返契约测试 |
| `lumichera_plugin_imgtext_to_vector/test_ai.py` | CLI、仅 `--token` 鉴权、旧接口移除确认（404）、Mock 生命周期、真实子进程与可选真权重测试 |
| `lumichera_plugin_imgtext_to_vector/test_bootstrap.py` | 陈旧锁并发回收、活跃锁保护、两阶段崩溃恢复、精确版本/设备校验、CUDA 矩阵与真实 `bootstrap.py` 子进程测试 |
| `docs/expand-manifest-implementation.md` | 本实施与整改闭环文档 |

---

## 5. 验证命令与实测边界说明

> **环境与验证边界**：
> - 当前开发环境为 Windows、`Python 3.13.14`、`torch 2.8.0+cu129`（CUDA 可用，本地已缓存 `OFA-Sys/chinese-clip-vit-base-patch16`）。
> - 当前开发环境中的真实 Python 子进程可启动，真实 CUDA Chinese-CLIP 权重加载与推理通过，CPU 执行路径（通过 Mock `torch.cuda.is_available() == False` 验证）通过；但底层仍为 `torch 2.8.0+cu129`，**不等同于纯 CPU Torch wheel 在干净无 CUDA 机器上的兼容性**。
> - “真实子进程测试”限定为鉴权、空闲启动、加载中退出、自动加载失败退出与 `bootstrap.py` 参数/鉴权转发测试，**不能理解为已覆盖主程序 `Installer`/`Supervisor` 跨仓库 E2E 或干净机首次自动引导**。

验证命令：

```powershell
go test -v ./...
python -m unittest discover -s .\lumichera_plugin_imgtext_to_vector -p "test_*.py" -v
$env:LUMICHERA_RUN_REAL_MODEL_TEST="1"
python -m unittest lumichera_plugin_imgtext_to_vector.test_ai.TestRealCLIPModel -v
python .\lumichera_plugin_imgtext_to_vector\setup_env.py --check
```

---

## 6. 复审整改闭环与发布准入条件

### 发布准入检查表（当前真实状态）

- [x] 已彻底移除旧版 Go 管理面板、反向注册代码及 `ai.py` 旧版兼容接口（`/token`、`/model/list`、`/model/status/stream`、`LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AI_TOKEN`）。
- [x] 静态 Manifest 契约与 ZIP 打包解压契约通过（`test_manifest.py`）。
- [x] 参数配对、重复参数和未知参数测试通过。
- [x] 仅 `--token` 的 Bearer Token 中间件测试与旧接口 `404` 确认测试通过。
- [x] 当前开发环境真实子进程空闲启动、鉴权与优雅退出通过（含 `ai.py` 与 `bootstrap.py`，空闲关闭连续多轮稳定通过）。
- [x] Mock 模型自动加载及文本/图片推理通过。
- [x] 正常加载路径可自动进入 `ready`；瞬态失败通过有界指数退避恢复；耗尽后以退出码 `1` 退出并交由 Supervisor 接管。
- [x] `loading -> /shutdown` 在阻塞加载场景下可在宽限期内完成并释放端口。
- [x] 当前开发环境真实 Chinese-CLIP CUDA 加载、CPU 执行路径推理与资源释放通过。
- [x] `bootstrap.py` 支持启动前自动准备/升级外置持久化 venv，升级保留环境且主动安装失败可回滚。
- [x] 陈旧锁回收基于 `.reclaim` 保护锁 + `token` 二次核验，并发回收不误删新持有者锁，且绝不因锁龄删除存活持有者锁。
- [x] 两阶段目录替换中断后可自动恢复 `.prev` 而不误删可用备份。
- [x] 包内 `.venv`、外置持久化 venv 与系统 Python 均执行精确指纹 / 锁定版本 / Torch 设备类型校验。
- [x] 默认 `auto` CUDA 驱动兼容矩阵与 `auto -> cpu` 回退策略已实现并单测覆盖。
- [ ] 干净机 CPU/CUDA 自动引导与真实启动验证通过（含在线权重下载）。
- [ ] 纯 CPU Torch wheel 在无 CUDA 环境中从零安装、加载与推理验证通过。
- [ ] 主程序 `Installer`/`Supervisor` 跨仓库 E2E（下载校验、解压替换、启动、崩溃退避与熔断、升级与卸载清理）通过。
- [ ] 其他目标 CUDA wheel 组合在真实驱动环境验证通过。
