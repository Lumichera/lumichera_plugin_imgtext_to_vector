# Lumichera 图文转向量插件

[English](README.en.md)

本项目提供独立部署的图文向量服务，以及用于启动服务并向 Lumichera 注册的本地管理面板。插件以 `external` 模式接入 Lumichera，能力类型为 `ImageTextToVector`。

## 文档索引

- [详细部署与模型规范](src/DEPLOYMENT.md)
- [服务 API](src/API.md)
- [登记包说明](src/README.md)
- [Apache-2.0 许可证](LICENSE)及[授权范围](LICENSE-STATUS.md)
- [版本变更](CHANGELOG.zh-CN.md)

---

## 环境与硬件要求

- **Python 3.10–3.13**：运行外部推理服务（`src/bootstrap.py` / `src/ai.py`）。Windows 用户请使用官方 Python 安装包，避免使用 Microsoft Store 版的 `python` 别名。
- **Go 1.24+**：构建或运行本地管理面板（`main.go`，仅使用面板时需要）。
- **网络或离线 wheel 包**：首次安装 Python 依赖需访问 PyTorch 官方源与 PyPI（CUDA 版 PyTorch 体积达数 GB）；离线环境需提前准备包含对应设备 `torch` wheel 及 `src/requirements.lock.txt` 全部依赖的本地目录。
- **硬件与驱动**：
  - 磁盘与内存/显存需预留数 GB（用于 PyTorch、依赖与本地模型权重）。
  - 使用 GPU 加速（`cu124`–`cu129`）时，NVIDIA 驱动需支持对应 CUDA 版本（`cu124` 要求驱动支持 CUDA ≥ 12.4）；`auto` 模式下驱动不满足时自动使用 CPU，显式指定 CUDA 版本（`cu124`–`cu129`）时不会自动回退。
- **本地 Chinese-CLIP 模型**：服务仅从 `models.json` 声明的受控本地目录加载模型（不接受任意路径，也不会在加载时自动联网下载）。

---

## 快速部署教程

### 1. 准备本地模型与 `models.json`

从模型源（例如 Hugging Face `OFA-Sys/chinese-clip-vit-base-patch16`）获取模型文件，放入模型根目录（例如 `./models/chinese-clip-vit-base-patch16/`）。

目录内除模型权重外，**还必须包含**推理所需的配置与分词文件（如 `config.json`、`preprocessor_config.json`、`vocab.txt`、`tokenizer_config.json` 等）。同时，每个模型目录下**只能保留唯一一个**权重文件（如 `pytorch_model.bin` 或 `model.safetensors`）；若整库下载带入了其他格式的权重（`.msgpack`、`.h5`、`.onnx` 等）或分片索引（`*.index.json`），必须删除多余文件，否则服务会拒绝加载并报 `model_dir_invalid`（若配置了 `model_weight_sha256` 则报 `model_sha256_unverifiable`）。

参考 [models.example.json](models.example.json) 在项目根目录创建 `models.json`：

```json
{
  "models_root": "./models",
  "models": [
    {
      "name": "chinese-clip-vit-base-patch16",
      "local_dir": "chinese-clip-vit-base-patch16",
      "weight_file": "pytorch_model.bin",
      "model_weight_sha256": "",
      "model_version": "1.0.0"
    }
  ]
}
```

字段说明：
- `name`（**必填**）：对外暴露的模型别名。
- `local_dir`（**必填**）：相对于 `models_root` 的模型子目录名。
- `weight_file`（**必填**）：目录内唯一权重文件的实际文件名（须与磁盘文件完全一致，例如 `pytorch_model.bin` 或 `model.safetensors`）。
- `model_weight_sha256`（可选）：权重文件的 64 位十六进制 SHA-256 摘要（不区分大小写）。留空时将以未校验模式加载，`/model/status` 中 `sha256_verified` 为 `false`。
- `model_version`（可选）：模型版本号字符串。

> **路径基准提示**：`models.json` 中的相对 `models_root` 是**相对于 `models.json` 所在目录**解析的；而面板配置 `models_config` 及 CLI 参数 `--config`、`--pkg-dir` 均是**相对于启动进程时的工作目录**解析的。建议统一在仓库根目录执行启动命令，或直接使用绝对路径。

### 2. （推荐）预装并校验 Python 运行环境

> 本步骤为推荐操作，可避免首次启动服务时临时下载安装依赖导致长时间等待。若跳过此步，`bootstrap.py` 启动时也会自动创建并初始化持久化虚拟环境（除非设置了 `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_AUTO_BOOTSTRAP=0`）。

在仓库根目录执行：

```powershell
python src/setup_env.py --device auto
python src/setup_env.py --check
```

- `--device` 支持 `auto`、`cpu`、`cu124`、`cu126`、`cu128`、`cu129`（默认 `auto` 自动检测 CUDA 驱动并在失败时回退 CPU）。
- **设备一致性**：此处选择的 `--device` 需与第 3 步面板的 `torch_device`（或直接启动时的环境变量 `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_TORCH_DEVICE`）保持一致；若不一致（例如手动装了 `cu126` 而运行时为 `auto` 检测到 `cu129`），`bootstrap.py` 会判定指纹不匹配并重新下载重建环境。不确定时请统一保持 `auto`。
- 离线环境安装：附加 `--find-links <wheels目录>`（目录中须同时包含目标设备对应的 `torch` wheel 及 `src/requirements.lock.txt` 中的全部依赖 wheel）。
- **虚拟环境默认位置**：环境默认安装在仓库外部的持久化目录（避免更新插件目录时丢失环境）：
  - Windows：`%USERPROFILE%\.lumichera\venvs\lumichera_plugin_imgtext_to_vector`
  - Linux / macOS：`$XDG_DATA_HOME/lumichera/venvs/lumichera_plugin_imgtext_to_vector`（未设置时为 `~/.local/share/lumichera/venvs/lumichera_plugin_imgtext_to_vector`）
  - 可通过 `--venv-dir <路径>`（或环境变量 `LUMICHERA_PLUGIN_IMGTEXT_TO_VECTOR_VENV_DIR`）、`--local`（装入 `src/.venv`）或 `--force`（强制重建）覆盖默认行为。
- `--check` 会按 `src/.venv` → 目标持久化 venv → 当前 Python 解释器的顺序调用 `ai.py --check-env`；环境就绪时会输出包含 `"status": "ok"` 的 JSON。

### 3. 启动服务（二选一）

#### 方式 A：通过 Go 管理面板启动并注册到 Lumichera（推荐）

1. 可选：复制 [panel-config.example.json](panel-config.example.json) 为 `panel-config.json` 并按需修改（也可启动面板后直接在网页端配置）。
   - `token` 留空时面板会自动生成 64 位随机十六进制 Token；若保留或填写占位字符串 `REPLACE_WITH_64_HEX_RANDOM_TOKEN`，面板启动时会直接报错退出并提示 `token must not be the example placeholder`，请将 `token` 置空或替换为随机值后再启动。
2. 在仓库根目录启动管理面板：

**Windows（PowerShell）：**

```powershell
# 直接运行
go run . --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src

# 或先编译再运行
go build -o lumichera-panel.exe .
.\lumichera-panel.exe --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src
```

**Linux / macOS（bash / zsh）：**

```bash
# 直接运行
go run . --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src

# 或先编译再运行
go build -o lumichera-panel .
./lumichera-panel --listen 127.0.0.1:18090 --config panel-config.json --pkg-dir src
```

- 无图形界面的服务器可附加 `--no-browser`。
- 如需监听非回环地址（如 `0.0.0.0:18090`），必须提供 `--panel-auth-token <面板令牌>`（或设置环境变量 `LUMICHERA_PANEL_AUTH_TOKEN`）。
- 打开 `http://127.0.0.1:18090`：
  1. 在面板中保存模型映射（`models.json`）与部署配置。若 Lumichera 宿主与本服务不在同一台机器，需将 `service_host` 设为可访问地址（如 `0.0.0.0`），并填写正确的 `advertise_url`（Lumichera 实际访问本服务的基础 URL）。
  2. 点击启动服务，等待状态卡片变为 `ready`（首次加载可能耗时数分钟，超时上限为 600 秒；若变为 `failed`，可在状态卡片与日志区查看 `error_code` 和脱敏错误信息）。
  3. 添加目标 `lumichera_service` 地址（即 Lumichera 主程序服务地址，例如 `http://<lumichera-host>:<port>`）并触发注册；完整 Token 保存在 `panel-config.json` 的 `token` 字段中，面板界面只显示脱敏摘要，点击「轮换 Token」后会一次性显示新 Token 供复制（轮换后点击「重启」，面板会自动注销旧注册并用新 Token 重新注册）。

#### 方式 B：直接启动独立 Python 推理服务（无面板）

先生成一个 64 位随机十六进制 Token 作为服务鉴权凭据（`--token` 为必填项，空 Token 会立即退出）：

```powershell
python -c "import secrets; print(secrets.token_hex(32))"
```

在仓库根目录启动服务（默认监听 `127.0.0.1`）：

**Windows（PowerShell）：**

```powershell
python src/bootstrap.py `
  --host 127.0.0.1 `
  --port 18080 `
  --token "<64位随机十六进制Token>" `
  --models-config models.json `
  --auto-load `
  --model-name chinese-clip-vit-base-patch16
```

**Linux / macOS（bash / zsh）：**

```bash
python src/bootstrap.py \
  --host 127.0.0.1 \
  --port 18080 \
  --token "<64位随机十六进制Token>" \
  --models-config models.json \
  --auto-load \
  --model-name chinese-clip-vit-base-patch16
```

> 仅当需要让其他主机上的 Lumichera 访问本服务时，才将 `--host` 改为 `0.0.0.0`，并确保 Token 保密与防火墙规则配置妥当。

### 4. 验证服务状态

所有接口均要求 `Authorization: Bearer <token>` 请求头。启动后检查模型状态：

**Windows（PowerShell）：**

```powershell
curl.exe -H "Authorization: Bearer <64位随机十六进制Token>" http://127.0.0.1:18080/model/status
# 或使用 PowerShell 原生命令：
Invoke-RestMethod -Headers @{ Authorization = "Bearer <64位随机十六进制Token>" } http://127.0.0.1:18080/model/status
```

**Linux / macOS（bash / zsh）：**

```bash
curl -H "Authorization: Bearer <64位随机十六进制Token>" http://127.0.0.1:18080/model/status
```

状态说明（`status` 字段）：
- `loading`：模型正在加载中，请稍候重试。
- `ready`：推理服务已就绪，可以接收向量化请求。
- `idle`：服务已启动但尚未加载模型，可通过 `POST /model/load` 触发加载。
- `failed`：模型加载失败，请结合返回的 `error_code` 与 `error` 排查；修复后无需重启进程，直接调用 `POST /model/load` 即可恢复。

完整接口契约与错误码见 [src/API.md](src/API.md)。

---

## 常见问题

- **请求返回 `401 Unauthorized`**：检查请求头是否携带 `Authorization: Bearer <token>`，以及 Token 是否与面板配置或启动参数一致。
- **报错 `model_dir_invalid` / `model_sha256_unverifiable`**：检查模型目录是否存在多个权重文件（如同时包含 `.bin`、`.safetensors`、`.msgpack`、`.h5`）或分片索引（`*.index.json`），以及 `local_dir`/`weight_file` 是否使用了非法路径或符号链接逃逸（未启用 SHA-256 校验时返回 `model_dir_invalid`，启用 `model_weight_sha256` / `sha256` 校验时返回 `model_sha256_unverifiable`）。
- **报错 `model_weight_missing`**：确认 `models.json` 中的 `weight_file` 与模型目录中实际权重文件名完全一致，且 `models_root` 路径解析正确（相对于 `models.json` 所在目录）。
- **首次启动长时间无响应**：`bootstrap.py` 可能正在后台下载并创建 PyTorch 虚拟环境，建议先执行第 2 步查看安装进度与设备匹配情况。
- **端口被占用或使用自动端口**：日志会提示冲突的地址与端口，请更换 `--port` / `service_port`（设为 `0` 可自动分配端口）或停止占用进程。使用自动分配端口时，请从启动日志中确认实际监听端口，并相应调整 `advertise_url` 和第 4 步的验证命令。

---

## 维护者说明：构建登记包

登记包是向 Lumichera Registry 提交的最小 `external` 扩展包（仅含元数据、图标与文档，严禁包含源码、模型与配置）。

```powershell
# 候选包
python scripts/build_candidate.py

# 正式发布包（附带 LICENSE，见 LICENSE-STATUS.md）
python scripts/build_candidate.py --include-license
```

构建产物输出到 `dist/`（正式包与候选包共用 `candidate-<id>-<version>-any-any.zip` 命名，按是否附带 `LICENSE` 区分；Release 仅上传 ZIP 与 `release-assets.json`，`candidate-metadata.json` 仅本地留档）。

---

## 发布与兼容说明

本项目已发布并经 Registry 收录（具体版本以 `src/manifest.json` 和 [GitHub Releases](https://github.com/Lumichera/lumichera_plugin_imgtext_to_vector/releases) 页面为准）。在补充可复现的验收记录前，本文档不额外声明平台或宿主兼容矩阵，具体以对应版本的 Release 说明为准。

若此前曾使用已废弃类型 `LumicheraPluginImgTextToVector` 安装或注册过候选包，须先通过面板或调用 `POST /appstore/expand/register/delete` 完成注销并确认宿主侧无残留（详见 [src/DEPLOYMENT.md](src/DEPLOYMENT.md) 与 [CHANGELOG.zh-CN.md](CHANGELOG.zh-CN.md)），再按 `src/manifest.json` 声明的身份重新安装并注册；面板加载含该废弃类型的 `manifest.json` 时会直接拒绝。
