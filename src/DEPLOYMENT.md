# 图文转向量 External 服务独立部署指南

[English](https://github.com/Lumichera/lumichera_plugin_imgtext_to_vector/blob/main/src/DEPLOYMENT.en.md)

本指南说明如何独立部署、校验并注册 `lumichera_plugin_imgtext_to_vector`（`type=ImageTextToVector`、`mode=external`、`protocol_version=1`）外部推理服务。

---

## 1. 部署边界

- Lumichera 宿主仅安装最小 `external` 登记 ZIP（含 `manifest.json`、`icon.png`、`README.md`、`DEPLOYMENT.md` 和 `LICENSE`；正式包必须带 `LICENSE`，构建时使用 `--include-license`）。
- Python 推理服务、虚拟环境（venv）、本地模型权重与 Go 管理面板由部署方独立维护，严禁打入登记 ZIP。
- 严禁将真实 Token、lumichera_service 地址、`panel-config.json` 或模型路径写入任何日志或制品。

---

## 2. 受控本地模型目录与 `models.json`

推理服务仅接受预配置的模型别名，不接受任意文件系统路径，也不在加载时通过远程模型名下载回退。

在部署目录准备受控模型根目录（例如 `./models/`）与映射文件 `models.json`：

```json
{
  "models_root": "./models",
  "models": [
    {
      "name": "chinese-clip-vit-base-patch16",
      "local_dir": "chinese-clip-vit-base-patch16",
      "weight_file": "pytorch_model.bin",
      "model_weight_sha256": "<64 位小写十六进制 SHA-256>",
      "model_version": "1.0.0"
    }
  ]
}
```

> `weight_file` 需与 `local_dir` 中实际保留的唯一权重文件名完全一致（例如 `pytorch_model.bin` 或 `model.safetensors`）。

### 在管理面板选择和切换模型

在管理面板填写并保存「模型映射配置」。模型下拉框会列出该文件中的别名。选择后点击「保存部署配置」，可将该模型设为下次启动时的自动加载目标。

推理服务运行后，选择模型并点击「加载所选模型」。已有模型时，按钮会显示「重启并加载所选模型」。切换期间推理会短暂中断，可在状态卡片查看新模型的加载结果。此操作只应用于本次运行。每个模型可使用映射文件中声明的摘要和版本，也可以在面板中填写该模型的覆盖值。

### 模型目录布局要求

1. `local_dir` 与 `weight_file` 必须为相对路径，禁止路径穿越（`..`）、绝对路径与符号链接逃逸。
2. 每个 `local_dir` 内必须仅包含**唯一且可辨识**的实际权重文件（如单一 `model.safetensors` 或单一 `pytorch_model.bin`）；拒绝双权重文件、格式冲突和分片索引（`*.index.json`）。
3. 当请求或 `models.json` 任一侧提供 `model_weight_sha256` 时，服务在加载前强制校验实际权重摘要，仅以 `local_files_only=True` 从同一受控目录与权重格式加载，并在加载完成后再次复核摘要以控制 TOCTOU。
4. 若请求传入 `sha256` 但无法证明其与唯一本地权重绑定，服务 fail-closed 返回 `model_sha256_unverifiable`。
5. 若请求与 `models.json` 均未提供 `model_weight_sha256`，服务允许以显式未校验模式加载：输出警告日志、将 `/model/status` 中的 `sha256_verified` 置为 `false`、`model_weight_sha256` 置为空字符串，绝不伪造摘要（仍执行唯一布局与加载期 TOCTOU 防篡改复核）。

---

## 3. 三类 SHA-256 严格区分

| 摘要字段 | 校验对象 | 用途 |
| --- | --- | --- |
| `dependency_lock_sha256` | `requirements.lock.txt` | Python venv 环境指纹 |
| `model_weight_sha256` | 受控本地目录中的实际模型权重文件 | 模型完整性校验与加载绑定 |
| `artifact_sha256` | 登记包 ZIP / Release 附件 | Registry 与发布制品身份校验 |

禁止将任意一类摘要替代另外两类使用。

---

## 4. 独立安装与启动 Python 服务

### 4.1 准备 Python 运行环境（Python 3.10–3.13）

> 以下命令默认在 `src/` 目录下执行（若在仓库根目录执行，请改用 `src/setup_env.py` 与 `src/bootstrap.py`）。

```bash
python setup_env.py --device auto
python setup_env.py --check
```

### 4.2 启动外部推理服务

`--token` 为必填项（空 Token 启动立即失败；仅 `--check-env` 例外）：

**Linux / macOS（bash / zsh）：**

```bash
python bootstrap.py \
  --host 127.0.0.1 \
  --port 18080 \
  --token "<64位随机十六进制Token>" \
  --models-config /path/to/models.json \
  --auto-load \
  --model-name chinese-clip-vit-base-patch16
```

**Windows（PowerShell）：**

```powershell
python bootstrap.py `
  --host 127.0.0.1 `
  --port 18080 `
  --token "<64位随机十六进制Token>" `
  --models-config C:\path\to\models.json `
  --auto-load `
  --model-name chinese-clip-vit-base-patch16
```

- 仅当需要让其他主机上的 Lumichera 访问本服务时，才将 `--host` 改为 `0.0.0.0`，并确保 Token 保密且配置好防火墙规则。
- 监听端口已被占用时，启动会退出，并在服务日志中显示冲突的地址和端口。Windows 上每个监听地址和端口只允许一个实例占用。
- 模型加载失败时 HTTP 进程**保持监听**，`/model/status` 返回 `status="failed"`、稳定 `error_code` 和脱敏 `error`。
- 修复模型目录或 `models.json` 后，可直接调用 `POST /model/load` 恢复为 `ready`，无需重启进程。

---

## 5. 使用 Go 管理面板管理注册生命周期

```bash
go run . --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src
```

- 推理服务运行时，「启动服务」显示为「服务运行中」并禁用，可使用「重启」或「先注销并停止」。模型是否就绪可在状态卡片查看。
- 面板严格以 `src/manifest.json` 作为插件身份唯一数据源；若 Manifest 无效，面板显示错误并阻断注册。
- 面板启动时对 `panel-config.json` 执行严格 JSON 解码，遇到未知或已移除的旧配置字段（如 `nas_targets`、`nas_url`、`plugin_id`、`plugin_name`、`description`、`author`、`homepage`、`registered`、`legacy_registered`、`legacy_confirmation_required`）会直接拒绝加载并指出字段名。
- 若从含非空旧目标列表的历史配置升级，请先清理旧远端注册，或确认保留原始绑定信息并将可用快照手动转换为现行结构（`lumichera_service_targets`、`lumichera_service_url`、`desired_state`、`current_state`、`auto_restore`）；仅有旧布尔标记且无冻结快照的记录无法根据当前 URL、Token 或 Manifest 自动重建历史远端绑定。
- Token、对外上报地址或 Manifest 变更时，严格执行“先用冻结旧快照通过 `POST /appstore/expand/register/delete` 注销 -> 成功后用新快照通过 `POST /appstore/expand/register` 注册”。
- 停止服务或退出面板前，统一取消重试并在共享总超时内按旧快照注销所有已注册 `lumichera_service` 目标。
- 本地推理服务优雅关闭超时后，面板会尝试强制结束进程。Windows 面板通过 Job Object 一并清理启动器及其子进程。若超时仍无法确认退出，面板会释放停服限制并报告错误，重启请求也会停止在这一阶段。

---

## 6. 升级、迁移与回滚

从旧 `managed` 模式向同 ID `external` 模式迁移属于破坏性变更，必须严格满足前置门槛（宿主与 Registry 批准、未使用的新 SemVer、备份与回滚演练）。
