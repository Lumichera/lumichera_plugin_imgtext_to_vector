# 图文转向量插件官方收录操作手册

适用于 `Lumichera/lumichera_plugin_imgtext_to_vector` 首次上架及后续发版。插件 ID 为 `lumichera_plugin_imgtext_to_vector`，能力类型为 `ImageTextToVector`，运行模式为 `external`，协议版本为 `1`。发布身份以 [Manifest](../src/manifest.json) 为准。

Lumichera 安装登记 ZIP 后，由部署者独立启动 Python 推理服务和 Go 管理面板，再从面板发起反向注册。插件开发者负责 Release 和测试证据，Registry 维护者负责登记审批、签名和目录发布，目标宿主管理员负责实际安装与调用验收。

## 1. 确认首发范围与授权

- [ ] 在 [官方 Registry 登记目录][registry-files] 和目标宿主核对插件 ID。首次登记走第 5 节。若已有同 ID 的历史安装或登记，先核对类型、模式和版本，按 [迁移与回滚手册](migration-managed-to-external.md) 确认切换方案并演练。
- [ ] 核对 [GitHub Releases][plugin-releases]、远端 tag 和 Registry 版本记录，选定未占用的 SemVer。当前 Manifest 为 `1.0.0`，对应 tag `v1.0.0`。正式版的 Release 不勾选 **This is a pre-release**。预发布版使用 `1.0.0-beta.1` 这类版本，并勾选该选项。
- [ ] 核对发布用的第三方依赖和实际部署的模型权重授权，并在 [部署指南](../src/DEPLOYMENT.md) 记录模型来源、版本、获取方式及校验方式。项目自有代码、文档和图标采用 Apache-2.0，打包时使用 [src/LICENSE](../src/LICENSE)。详见 [授权范围](../LICENSE-STATUS.md)。
- [ ] 确定首发宿主的 OS、架构和 Lumichera 版本范围。只验收了一个宿主版本时，附件的最小和最大宿主版本可填写同一个版本。`any/any` 适用于已有对应兼容性验收的外部登记包。推理服务的 Python、OS 和 CPU/CUDA 支持范围另在部署文档记录。
- [ ] 更新 [变更记录](../CHANGELOG.md)，将本次发布的 Manifest、授权文件和文档提交到发布提交。配置样例使用占位值。真实 Token、Lumichera 服务地址和模型目录配置保留在部署环境。

规范来源为 `lumichera_plugins_control` 仓库的 `docs/lumichera-plugin-development-spec.md`。宿主侧以 `lumichera_service` 仓库的 `docs/github-registry-integration.md` 为准。

## 2. 在目标宿主完成验收

按 [部署指南](../src/DEPLOYMENT.md) 和 [API 契约](../src/API.md) 在测试宿主执行，记录 Lumichera 版本、宿主 OS/架构、插件版本与提交 SHA、服务运行环境和独立的模型版本。

- [ ] 准备真实本地权重，计算并配置权重文件的 `model_weight_sha256`。离线加载后核对 `/model/status` 为 `ready` 且 `sha256_verified` 为 `true`。用错误摘要演练失败，并验证修正后可经 `/model/load` 恢复。
- [ ] 核对 `/model/status` 的 `status`、`error`、`error_code`、`model_version` 始终为字符串。测试缺失、格式错误和无效 Bearer 返回 `401`，并记录初始化、就绪和失败时的响应。
- [ ] 在测试宿主安装与待发布版本一致的登记包，再启动服务并通过面板注册。验证宿主实际调度文本及图片接口，两个结果均为 512 维有限数值，L2 范数在约定误差内等于 1。
- [ ] 验证首次注册、网络恢复后的重注册、注销和停服清理。核对已安装登记包与运行服务的版本一致。有历史版本时，实测升级和显式回滚，核对配置、模型及向量数据可读，且无旧注册残留。

## 3. 从发布 tag 构建并静态验包

发布提交通过目标环境验收后，在插件仓库创建对应的 Git tag，并在检出该 tag 的干净目录中构建。下面是单附件正式版的 PowerShell 示例，假定 `lumichera_plugins_control` 位于相邻目录。执行时按实际布局调整验包器路径。脚本会把候选 ZIP 复制为正式附件，并据实生成 V1 清单。

```powershell
$ErrorActionPreference = 'Stop'
$plugin = Get-Content -LiteralPath .\src\manifest.json -Raw -Encoding UTF8 | ConvertFrom-Json
$tag = "v$($plugin.version)"
$head = git rev-parse HEAD
$tagCommit = git rev-parse --verify "$tag^{commit}"
if ($LASTEXITCODE -ne 0 -or $head -ne $tagCommit -or (git status --porcelain)) {
    throw '请从 Manifest 对应的发布 tag 和干净工作区构建。'
}

$serviceOs = Read-Host '已验收的宿主 OS，例如 windows'
$serviceArch = Read-Host '已验收的宿主架构，例如 amd64'
$minServiceVersion = (Read-Host '已验收范围的最小 Lumichera 版本，空表示无下界').Trim()
$maxServiceVersion = (Read-Host '已验收范围的最大 Lumichera 版本，空表示无上界').Trim()
if ($serviceOs -cnotmatch '^[a-z0-9_-]{1,32}$' -or $serviceArch -cnotmatch '^[a-z0-9_-]{1,32}$' -or
    ($serviceOs -eq 'any' -and $serviceArch -ne 'any')) {
    throw '宿主 OS 与架构组合无效。'
}

$verifier = (Resolve-Path ..\lumichera_plugins_control).Path
$stage = Join-Path (Get-Location).Path "dist\release-$($plugin.version)"
if (Test-Path -LiteralPath $stage) { throw '发布暂存目录已存在，请先归档。' }
$candidateDir = Join-Path $stage 'candidate'
python .\scripts\build_candidate.py --out-dir $candidateDir --expected-version $plugin.version --include-license
if ($LASTEXITCODE -ne 0) { throw '候选包构建失败。' }

$zipName = "$($plugin.id)-$($plugin.version)-$serviceOs-$serviceArch.zip"
$zipPath = Join-Path $stage $zipName
Copy-Item -LiteralPath (Join-Path $candidateDir "candidate-$($plugin.id)-$($plugin.version)-any-any.zip") -Destination $zipPath
$assetsPath = Join-Path $stage 'release-assets.json'
$assetsJson = @{
    schema_version = 1
    artifacts = @(@{
        file = $zipName
        os = $serviceOs
        arch = $serviceArch
        min_service_version = $minServiceVersion
        max_service_version = $maxServiceVersion
    })
} | ConvertTo-Json -Depth 4
[IO.File]::WriteAllText($assetsPath, $assetsJson, [Text.UTF8Encoding]::new($false))

$reportPath = Join-Path $stage 'verify-release.json'
Push-Location $verifier
try {
    python -m app.cli inspect $zipPath --os $serviceOs
    if ($LASTEXITCODE -ne 0) { throw '安装包静态检查失败。' }
    python -m app.cli verify-release --plugin-id $plugin.id --expected-type ImageTextToVector `
        --expected-mode external --tag $tag --no-prerelease --release-assets $assetsPath `
        --output $reportPath
    if ($LASTEXITCODE -ne 0) { throw 'Release 静态检查失败。' }
} finally { Pop-Location }

$report = Get-Content -LiteralPath $reportPath -Raw -Encoding UTF8 | ConvertFrom-Json
$verified = $report.artifacts | Where-Object { $_.file -eq $zipName } | Select-Object -First 1
if (-not $report.ok -or -not $verified -or
    -not ($verified.PSObject.Properties.Name -contains 'min_service_version') -or
    -not ($verified.PSObject.Properties.Name -contains 'max_service_version') -or
    $verified.min_service_version -cne $minServiceVersion -or
    $verified.max_service_version -cne $maxServiceVersion) {
    throw '验包报告缺少或未匹配 min_service_version/max_service_version，请先更新 lumichera_plugins_control 到新版。'
}
Get-FileHash -LiteralPath $zipPath -Algorithm SHA256
```

预发布构建使用 `--prerelease`。多个附件时逐个核对包内身份、图标摘要和兼容范围，每个附件在清单中有唯一且完全匹配的文件名。同平台同架构的宿主闭区间不得交叠。登记 ZIP 根目录包含 `manifest.json`，并附图标、部署说明和已确认的许可。Python/Go 源码、运行环境、模型权重及真实部署配置由部署侧独立管理。

## 4. 发布 GitHub Release 并复核线上附件

1. 用 `git push origin $tag` 推送经过验收的 tag。在 [插件 Releases][plugin-releases] 创建并发布对应 Release，上传第 3 节生成的正式 ZIP 和 `release-assets.json`。两者位于同一个 Release。候选元数据保留在本地构建记录中，GitHub 自动生成的源码归档仅用于取源码。草稿不进入收录审批。
2. 从发布后的 Release 重新下载附件到干净目录。通过 GitHub Release API 获取实际 Release ID 和附件 `assets` 数组，使用 tag 解析出的完整 Git commit SHA，记录 Release URL 和每个附件的 Asset ID、下载地址、实际大小及 SHA-256。`asset-identities.json` 保存 API 返回的 `assets` 数组。
3. 从 `lumichera_plugins_control` 目录用实际附件身份再跑官方 CLI。以下变量取自上一步的 GitHub 记录，`$downloadDir` 指向重新下载的目录。正式版使用以下参数，预发布版使用 `--prerelease`。

```powershell
python -m app.cli verify-release --plugin-id lumichera_plugin_imgtext_to_vector `
    --expected-type ImageTextToVector --expected-mode external --tag $tag --no-prerelease `
    --repo Lumichera/lumichera_plugin_imgtext_to_vector --commit-sha $commitSha `
    --release-id $releaseId --release-url $releaseUrl `
    --release-assets (Join-Path $downloadDir 'release-assets.json') `
    --asset-identities (Join-Path $downloadDir 'asset-identities.json') `
    --require-asset-identities --output (Join-Path $downloadDir 'verify-release.json')
```

完成标准为验包报告 `ok: true`，报告中的记录必须显式包含 `min_service_version`、`max_service_version` 且与 `release-assets.json` 逐项一致（若报告缺失这两个字段或非空边界在报告中变成空串，说明本地仍在使用旧版验包工具，须先更新 `lumichera_plugins_control`），同时 `os`、`arch`、GitHub 实际 Release、tag 对应提交、附件身份及线上 ZIP 摘要均与本地已验收记录一致。保留报告供候选 PR 审阅。

## 5. 提交登记并完成 Registry 审批

官方仓库为 [Lumichera/lumichera_plugin_registry][registry]。首发在 `registry/plugins/lumichera_plugin_imgtext_to_vector.yaml` 建立 ID 与插件仓库的绑定。后续版本在此登记下追加版本。以 Registry 当前登记模板为准。首次绑定的核心字段如下，可以先提交身份登记。若维护者要求将已验包的首版一并审查，在 `versions` 中追加从第 4 节报告取得的真实版本与制品记录。

```yaml
plugin_id: lumichera_plugin_imgtext_to_vector
repo: Lumichera/lumichera_plugin_imgtext_to_vector
schema_version: 1
type: ImageTextToVector
name: 图文转向量
versions: []
revocations: []
```

- 版本记录包含 `version`、`tag`、`mode`、`commit_sha`、`release_id`、`prerelease`、`approved` 及 `assets`。待审批版本使用 `approved: false`。附件记录包含 `file`、`asset_id`、`download_url`、`size`、`sha256`、`os`、`arch` 和显式的两个宿主边界。
- Release 附件清单与 Registry YAML 统一使用 `min_service_version` / `max_service_version`，边界值逐项对应。正式附件清单只写新版字段（不要同时写入旧版 `min_nas_version` / `max_nas_version`，避免两套键并存时触发旧键优先解析）。已批准的同版本制品保持固定。
- 候选 PR 附上 Release URL、版本和平台范围、线上验包结果、目标宿主实测结论及回滚证据链接。将真实令牌、目标宿主地址和受限日志留在内部验收记录。

截至 2026-12-03，Registry 已合并 V1 清单支持（[V1 支持合并记录][registry-v1]，复核脚本提交 `50b0771`）。当 V1 `release-assets.json` 仅提供 `min_service_version` / `max_service_version` 时，签名前复核会读取这两个字段并与登记 YAML 逐项比对（若旧键有值则旧键优先，因此正式附件严禁混写旧键）。本地夹具复核仅验证字段解析与比对逻辑，不能替代正式发布后的线上签名验收；本插件仍待首次登记。

`Discover releases` 自动建候选 PR 的步骤仍是占位。`Validate candidate PR` 的线上附件和包内检查目前只输出提示。首发可由维护者手工建候选 PR，从 GitHub 独立下载附件并复跑第 4 节，将验包结果纳入审批。

[登记模板][registry-example] · [发现工作流][registry-discover] · [候选校验工作流][registry-validate] · [Registry 复核脚本][registry-verify] · [Registry 运行记录][registry-actions]

## 6. 签名发布与上架复验

- [ ] Registry 维护者审阅并合并候选 PR。当前工作流会纳入 `main` 中所有待标记批准的版本，触发前检查本次签名涉及的版本均已完成审批。在 Registry Actions 选择 `main` 手动运行 **Sign and publish**，在 `reason` 关联候选 PR 和验收记录，由 `signing` 环境的审批人批准。工作流需通过附件复核、Pages 部署和线上验签。成功后按工作流生成的 PR 持久化 `approved` 状态。
- [ ] 在目标 Lumichera 刷新 Registry，确认可信目录已更新且包含正确的 `id`、类型、版本、模式和制品 SHA-256。正式版检查默认选版，预发布版按宿主规则显式选版。
- [ ] 从官方目录实际浏览、下载并安装登记包。安装后启动对应版本的外部推理服务，完成注册，等待 `ready`，从 Lumichera 执行真实图文调用并检查注销。若有升级路径，核对上架后的升级及可用回滚版本。
- [ ] 归档登记 PR、Release URL、提交 SHA、Release ID、Asset ID、附件 SHA-256、线上验包报告、签名运行链接、Registry 修订号和目标宿主验收结果。签名验签与端到端复验都完成后，记录收录完成。

已批准版本发现问题时，由 Registry 维护者按流程发布撤销，修复通过新版本重新走 Release、审批和签名。 [签名工作流][registry-sign] · [Registry Pages 元数据][registry-pages]
[plugin-releases]: https://github.com/Lumichera/lumichera_plugin_imgtext_to_vector/releases
[registry]: https://github.com/Lumichera/lumichera_plugin_registry
[registry-files]: https://github.com/Lumichera/lumichera_plugin_registry/tree/main/registry/plugins
[registry-example]: https://github.com/Lumichera/lumichera_plugin_registry/blob/main/registry/plugins/_example.yaml
[registry-discover]: https://github.com/Lumichera/lumichera_plugin_registry/blob/main/.github/workflows/discover.yml
[registry-validate]: https://github.com/Lumichera/lumichera_plugin_registry/blob/main/.github/workflows/validate.yml
[registry-verify]: https://github.com/Lumichera/lumichera_plugin_registry/blob/main/scripts/verify_release.py
[registry-v1]: https://github.com/Lumichera/lumichera_plugin_registry/pull/9
[registry-actions]: https://github.com/Lumichera/lumichera_plugin_registry/actions
[registry-sign]: https://github.com/Lumichera/lumichera_plugin_registry/blob/main/.github/workflows/sign-publish.yml
[registry-pages]: https://lumichera.github.io/lumichera_plugin_registry/metadata/timestamp.json
