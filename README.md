# DocReview · API 变更与迁移 Agent

DocReview 是一个 Go 编写的跨仓库 API 迁移 Agent。它从接口 PR 找到受影响的 Markdown 示例和 Go 调用方，为各仓库生成带证据的补丁，跟踪审核、草稿 PR 发布和旧字段退役的阻塞项。

## 浏览器工作台

在 Windows 项目目录运行下面的命令。脚本会准备一个上游和两个 Go 下游仓库，启动本地服务，并打印工作台地址和本次演示专用的审核令牌。终端按回车后关闭演示服务。

~~~powershell
.\examples\migration\demo.ps1 -Interactive
~~~

在浏览器打开地址并输入审核令牌。工作台可按上游仓库和 PR 编号查找迁移快照，查看契约变更和命中的代码位置，预览差异并批准对应补丁。动态请求会显示为待人工核对。已配置 GitHub 凭据的部署还可手动导入 PR、查看下游 CI 或启停退役复查。用 `serve` 部署时，打开监听地址的首页即可使用工作台，页面随 Go 二进制一起发布。

每条迁移可下载 ZIP 证据包，其中的 `manifest.json` 记录上游提交、各任务的下游提交和审批历史，并标注报告及补丁的 SHA-256。已跟踪的迁移还包含最近的退役证据，方便离线核对。

## 迁移服务

在 Windows 项目根目录运行下面的命令。需要 Go 1.27.5 或更新的已修补版本以及 Git。

~~~powershell
.\examples\migration\demo.ps1
~~~

演示创建一套服务端和两个独立客户端，向实际运行的本地 HTTP 服务发送同一个签名 PR 事件，期间重启服务。预期只有一条迁移记录。`event-cli` 通过补丁校验并等待审批，`weekly-report` 的动态请求进入人工审核。脚本批准并应用 `event-cli` 的补丁，再用新版服务端验证事件过滤和独立导出行为。每次演示在 `out/migration-demo/` 下保存 `migration-result.json`、每个仓库的证据报告、补丁和两次启动的日志。

~~~text
GitHub PR → 验签和去重 → 按仓库创建任务
  → 固定 Git 提交 → 扫描与补丁校验
  → 人工审批 → 草稿 PR → 下游 CI
~~~

### 接入 GitHub

1. 将服务端和下游完整克隆到服务机器，参考 [仓库配置](examples/migration/registry.example.json) 填写仓库、分支、契约路径和扫描范围。开启 `fetch` 后，服务从登记的 GitHub 仓库获取提交。私有仓库需要配置 Git 的非交互式读取凭据。
2. 为每个接入 Webhook 的仓库生成独立的随机密钥（至少 32 个字符），并在服务进程中通过独立环境变量提供。在 GitHub 为每个仓库配置对应密钥和同一个 HTTPS 路径 `POST /webhooks/github`。上游选择 Pull requests，下游可选择 Pushes 和 Check runs。发布草稿需设置 `DOCREVIEW_GITHUB_TOKEN`，令牌需能读取上游 PR，并在登记的下游写入 Contents 和 Pull requests。[GitHub Webhook 验签](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries) · [创建草稿 PR 的接口与权限](https://docs.github.com/en/rest/pulls/pulls#create-a-pull-request)
3. 生成下面的权限文件和 Webhook 映射文件，填写已注册的仓库。运行 `go run ./cmd/docreview serve -config path/to/registry.json -access out/access.json -webhooks out/webhooks.json -state out/migrations`。默认监听 `127.0.0.1:8080`；远程访问工作台时使用 HTTPS。

`out/webhooks.json` 只填环境变量名。每个上游都需要配置；下游没配置 Webhook 时，由定时退役复查提供兜底。多个服务共享同一个下游时，只登记一次该下游的独立密钥。

~~~json
{
  "repositories": {
    "owner/repo": "DOCREVIEW_WEBHOOK_API",
    "owner/client": "DOCREVIEW_WEBHOOK_CLIENT"
  }
}
~~~

权限文件只保存随机令牌的 SHA-256。每个用户使用独立令牌，`providers` 授权一个或多个上游及这些迁移所关联的下游证据。`viewer` 可以查看证据，`reviewer` 还可以导入、审批、重试和控制退役跟踪。多实例使用同一份权限文件。修改授权后重启服务。直接监听非环回地址时，须提供 `-tls-cert` 和 `-tls-key`。

~~~powershell
New-Item -ItemType Directory -Path out -Force | Out-Null
$tokenBytes = New-Object byte[] 32
$random = [Security.Cryptography.RandomNumberGenerator]::Create()
try { $random.GetBytes($tokenBytes) } finally { $random.Dispose() }
$reviewToken = [BitConverter]::ToString($tokenBytes).Replace('-', '').ToLowerInvariant()
$digest = [Security.Cryptography.SHA256]::Create()
try { $hash = $digest.ComputeHash([Text.Encoding]::UTF8.GetBytes($reviewToken)) } finally { $digest.Dispose() }
$entry = @{
    name = 'alice'
    role = 'reviewer'
    providers = @('owner/repo')
    token_sha256 = [BitConverter]::ToString($hash).Replace('-', '').ToLowerInvariant()
}
$json = @{ users = @($entry) } | ConvertTo-Json -Depth 5
[IO.File]::WriteAllText((Join-Path (Get-Location) 'out/access.json'), $json, [Text.UTF8Encoding]::new($false))
~~~

将 `$reviewToken` 安全交给对应用户。离线演示脚本使用 `-local-review`，默认只在环回地址运行，并使用单独生成的临时令牌与 `DOCREVIEW_WEBHOOK_SECRET`。该模式无法配置 GitHub 发布令牌。

| HTTP 接口 | 用途 |
| --- | --- |
| `GET /migrations` | 按创建时间倒序返回迁移 ID 数组。支持 `provider`、`pr` 和 `limit`，默认 20 条，最多 100 条。通过 `Link` 响应头的 `rel="next"` 读取下一页 |
| `POST /migrations` | 提交 `{"repository":"owner/repo","number":42}` 导入已登记的上游 PR。服务从 GitHub 读取当前提交，并与 Webhook 共用快照去重逻辑 |
| `GET /workspace/migrations` | 按 `provider`、`pr` 查询摘要，按创建时间倒序。下一页传入响应中的 `next_cursor`，`limit` 默认 20，最多 100 |
| `GET /migrations/{id}` | 查询各任务状态、固定提交、审计和产物链接 |
| `GET /migrations/{id}/evidence` | 下载同一份迁移快照的报告、补丁、审核记录和退役证据 |
| `GET /migrations/{id}/retirement` | 查看退役跟踪状态、最近证据和变化记录 |
| `POST /migrations/{id}/retirement` | 开始跟踪、立即复查或恢复已暂停的跟踪 |
| `DELETE /migrations/{id}/retirement` | 暂停跟踪，保留证据和变化记录 |
| `GET /migrations/{id}/jobs/{job}/report` | 查看字段变更、文件位置、证据与模型追踪 |
| `GET /migrations/{id}/jobs/{job}/patch` | 下载可审阅补丁 |
| `GET /migrations/{id}/jobs/{job}/checks` | 核验草稿与获批补丁的提交和代码树，再读取该提交的必需 CI |
| `POST /migrations/{id}/jobs/{job}/approve` | 提交包含 `revision` 和 `patch_sha256` 的 JSON，批准看到的补丁 |
| `POST /migrations/{id}/jobs/{job}/retry` | 重试单个失败任务。下游分支更新后重新分析并审批 |

以上接口均使用 `Authorization: Bearer <工作台令牌>`。审批会记录身份、下游基准和补丁 SHA-256。发布或恢复草稿时核对获批代码树及其父提交，并记录经验证的草稿提交。草稿后来被改动，或目标分支推进后，检查返回冲突，需重新审核对应迁移。人工审核任务可能带有部分补丁，供维护者下载参考。

修改注册表后，先停掉所有使用旧注册表的实例，再用新配置启动。执行、审批、重试、下载产物、查看草稿 CI 和退役复查都会核对当前注册策略。策略变更后，旧迁移保留状态和审核记录；重新导入同一个 PR 会按新策略创建独立快照并重新审批。撤掉 GitHub 凭据的仓库权限可同时阻断仍在运行的旧实例向该仓库写入。

控制台发起的 GitHub 查询按每个服务实例限制为每个身份每分钟 30 次远端请求、全实例每分钟 120 次，最多同时执行 4 次远端请求。超额返回 HTTP 429。相同的并发查询共享一次 GitHub 请求，查询结束后立即释放结果。下一次查询会重新读取 GitHub 上的检查，并核验草稿和目标分支。

工作台读取（包括详情、报告和补丁）每个实例最多并发 6 次，每个身份最多并发 2 次，每分钟分别最多 300 次和 90 次。读请求先检查仓库授权。PostgreSQL 只返回该接口所需的记录字段，文档补丁额外读取模型审阅证据。本地 JSON 后端对文件大小先行检查，并只解码请求需要的产物。单次快照读取上限 32 MiB，超限返回 HTTP 413。

每个实例最多同时读取并验签 8 次 Webhook 投递。验签前按 TCP 对端 IP 分配额度（IPv6 按 `/64` 聚合），每个来源最多同时验签 2 次、每分钟 120 次，单个请求体上限 2 MiB。验签通过后另有每实例每分钟 120 次、每仓库每分钟 60 次的处理额度。服务按直接连接的对端计数。经反向代理接入时，代理层可根据 GitHub 官方网段放行 Webhook。证据包每个实例最多同时导出 2 次，每分钟共 20 次，每个身份每分钟 6 次。触发请求预算时返回 HTTP 429 和 `Retry-After`，ZIP 内容解压后超过 32 MiB 时返回 HTTP 413。[GitHub Webhook 接入建议](https://docs.github.com/en/webhooks/using-webhooks/best-practices-for-using-webhooks)

直接监听非回环地址时，必须用 `-webhook-sources` 配置允许的 TCP 来源 CIDR，多个网段用逗号分隔。从 GitHub 直接接收时，使用 GitHub `/meta` 返回的 `hooks` 网段，并定期更新。经代理接收时，将应用限制到实际代理对端，由代理在转发前限制 GitHub 来源。应用以 TCP 对端为准。

收到 429 或遇到服务中断时，可在仓库的 **Settings → Webhooks → Recent deliveries** 查看失败记录并选择 **Redeliver**。如果只需恢复上游 PR 当前状态，也可以从工作台重新导入 PR。重复投递同一快照沿用已有迁移记录。下游事件丢失时，已开启的退役跟踪仍会定时复查。[GitHub 重发投递说明](https://docs.github.com/en/webhooks/testing-and-troubleshooting-webhooks/redelivering-webhooks)

迁移记录按上游仓库、PR 编号和两端提交去重。默认单实例通过原子替换写入本地 JSON，重启时恢复中断任务。多个实例可使用 PostgreSQL 共享状态和待执行任务。补丁在临时 Git 索引上校验，业务测试由下游 CI 执行。

每个上游每小时最多接收 60 个新快照，最多有 64 个已排队或执行中的分析及发布任务，以及 16 个持续跟踪的退役任务。已存在的快照仍可读取，超额新任务返回 HTTP 429。每次分析最多读取 512 个文件与 64 MiB 源码，单文件上限为 8 MiB。Git 文件清单也有 8 MiB 上限。每份 OpenAPI 最多 4096 个路径和 4096 个操作，单个请求结构最多 2048 个属性或必填声明。展开后的整份契约最多 65536 个字段声明（属性和必填项合计）、16 MiB 的累计路径与引用文本，以及 1048576 步本地引用解析。超预算的分析会失败并说明原因。

自动 Git 拉取按镜像串行执行。应用拒绝已达 2 GiB 的镜像，并在拉取过程中抽样检查单次增长是否达到 256 MiB。抽样检查允许短时超量；部署时应将镜像放在设有文件系统配额的独立卷上。已超额的镜像由维护者处理。

如需清理历史证据，显式设置 `-evidence-retention 2160h`（90 天）。服务每小时清理超期、已结束且没有活动跟踪的迁移报告和补丁，保留迁移 ID、提交、校验值和审核记录。未审批、失败待重试及跟踪中的迁移保留证据。默认关闭自动清理；启用后，原报告和补丁应从独立备份恢复。

本地状态目录和快照只允许服务账号及操作系统管理员访问。Windows 由服务创建带独立 DACL 的状态目录。升级前已存在的非空共享目录会被拒绝，需先核验现有快照的完整性，再将经确认的状态导入受保护的位置。单个任务的报告和补丁各限 4 MiB，单条写入快照限 16 MiB，每个本地状态目录或 PostgreSQL 状态 schema 的逻辑证据总量限 4 GiB。达到总量上限后，仍可查询或减少已有证据；新的证据会被拒绝。超限或不被 PostgreSQL 接受的任务结果会记录为该任务失败，队列继续处理其他任务。部署时仍由文件系统配额控制 WAL、索引和历史元数据占用。

### 使用 PostgreSQL 运行多个实例

先设置环境变量 `DOCREVIEW_POSTGRES_DSN`，指向各实例共同使用的数据库。默认按 `sslmode=verify-full` 校验服务端证书和主机名。使用私有 CA 时，在 DSN 中指定 `sslrootcert`，并用证书覆盖的主机名连接。首次启动会创建所需表和索引。同一实例仍按原来的方式设置 GitHub、Webhook 和审核凭据。各实例应使用同一份注册表，并能在相同的绝对路径读写登记的 Git 镜像。

本地开发使用无 TLS 的 PostgreSQL 时，可在 DSN 中指定 `sslmode=disable`，并为 `serve` 或 `import-state` 加上 `-allow-local-postgres`。该选项只允许回环地址、`localhost` 或本地 Unix 套接字，也会检查连接实际使用的 `hostaddr`。

在两个终端里分别运行下面的命令。第一条监听 8080，第二条监听 8081。

~~~powershell
go run ./cmd/docreview serve -config registry.json -access out/access.json -webhooks out/webhooks.json -store postgres -listen 127.0.0.1:8080
go run ./cmd/docreview serve -config registry.json -access out/access.json -webhooks out/webhooks.json -store postgres -listen 127.0.0.1:8081
~~~

每条任务领取后持有四分钟租约，执行超时为三分钟。正常退出会释放租约，异常退出后其他实例会接管已过期的任务。结果写入需验证当前租约，退役复查还会验证当前跟踪版本。审批、补丁和审计记录与任务状态一起提交。发布重试沿用现有的确定性分支命名，优先找回已创建的草稿。

迁移既有状态时，先停止使用该目录的本地实例，再运行 `go run ./cmd/docreview import-state -state out/migrations`。命令返回导入和已存在的记录数。再次导入会保留数据库里的现有记录。

PostgreSQL 集成测试使用独立测试库。将 `DOCREVIEW_TEST_POSTGRES_DSN` 设置为 PostgreSQL URL，然后运行 `go test -v -run '^TestPostgres' ./internal/migration`。测试会为每个场景创建临时 schema，并在结束后清理。

### 旧字段退役门禁

分阶段迁移时，先发布同时接受旧键和新键的 API，再为旧键加上显式替代字段标注。示例中的 `event_types` 标注了 `x-docreview-replaced-by: eventTypes`。删除旧键的 PR 可以触发迁移补丁，同时等待所有已登记的下游迁完。自动改名要求两键在兼容版本里共存，且声明的字段结构在退役前后相同。[兼容契约示例](examples/migration/openapi-compatible.yaml)

在每个下游配置 `github`、`branch` 和 `required_checks`。GitHub Actions 检查必须登记真实的数字工作流 ID 和任务名，例如 `{"name":"consumer-contract","app":"github-actions","workflow_id":123456789}`。服务核对同仓库、同提交上指定工作流的最新运行和该次运行的作业。为 GitHub 令牌授予对应下游的 Actions 读取权限。其他 GitHub App 仍按任务名和 App slug 检查，需要 Checks 读取权限。下游测试应验证迁移前后的业务行为，并在草稿 PR 和目标分支上都运行。草稿的 `/checks` 只认获批的提交，退役门禁使用下游目标分支的当前提交。[GitHub 工作流运行 API](https://docs.github.com/en/rest/actions/workflow-runs#list-workflow-runs-for-a-workflow)

~~~powershell
go build -o dist/docreview.exe ./cmd/docreview
.\dist\docreview.exe gate -config path/to/registry.json -base $baseSha -head $headSha -out out/retirement.json
~~~

`gate` 检查 OpenAPI 现有 JSON 请求对象的顶层字段退役。每个登记下游需要在可信配置中声明完整的 `build_targets`，包含 `goos`、`goarch`，以及部署使用的可选 `tags` 与 `cgo`。门禁按构建目标检查每个退役操作的调用覆盖，并将缺少覆盖的操作列入 `builds`。未配置目标、扫描不完整、旧键仍存在或有待核实调用时，门禁阻塞。识别到无法绑定目标操作的标准库 HTTP 调用时，会要求人工核验。全部下游完成扫描后，门禁再次核对 CI 结果和分支提交。原本可分析的请求对象被移除或变成无法分析的结构，或者包含既有不支持结构的契约发生变化时，`unverified_operations` 会列出待人工复核的操作。退出码 `0` 表示通过或当前契约没有退役项，`1` 表示门禁阻塞，`2` 表示输入或运行错误。

在上游仓库部署 [工作流样例](examples/migration/retirement-workflow.yml) 时，填入已发布的 DocReview 提交，将可信配置放到 `.docreview/retirement.json`。样例将公开下游克隆到相对配置文件的 `../../consumers/<name>`。启用上游目标分支的 **Require merge queue**，将 `DocReview retirement` 设为必需检查，并保护工作流和配置。PR 检查供入队使用，合并队列会用 `merge_group` 的新提交重新扫描并读取下游 CI，因此旧 PR 结果不能替代队列检查。跨仓库验证仍是一次快照检查，GitHub 不提供跨仓库合并事务。未启用合并队列时，将该工作流结果作为人工复核证据。私有仓库可用已有 Git 镜像与能读取目标仓库 Checks 的 `DOCREVIEW_GITHUB_TOKEN` 在可信环境里调用 CLI。[GitHub 合并队列](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue)

个人仓库可由已授权发布人员在可信环境内运行 `go run ./cmd/docreview gate -config registry.json -merge -pull 42 -target-branch main`。命令读取当前 PR 的提交，从头核验下游，并在请求合并前再次检查上游分支，以预期的 PR head SHA 调用 GitHub 合并接口。`DOCREVIEW_MERGE_TOKEN` 是独立、仅限该上游仓库的合并凭据。保护分支仍应维持所需检查、严格更新和审核要求。此命令不会改变仓库权限，也不会限制其他有权合并的人员；如需强制该路径，应由仓库管理员把合并权交给可信发布流程。 [GitHub 合并 PR API](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request)

可离线运行 `go test -v -run 'TestRetirementGate|TestDraftChecks' ./internal/migration`，检查兼容阶段放行、旧请求阻塞、旧提交的绿灯失效、两仓库完成后放行，以及检查期间下游分支发生变化的情况。

### 持续跟踪退役

对于已登记的上游 PR，审核员可以开启持续跟踪。服务会定期读取每个下游的当前提交和 CI，并更新退役状态。服务重启后会恢复未暂停的跟踪。默认每分钟复查一次，可通过 `serve -retirement-interval 30s` 调整。开启时需要 `DOCREVIEW_GITHUB_TOKEN`，并且每个登记下游都需要 GitHub 分支与必需检查配置。

~~~powershell
$headers = @{ Authorization = "Bearer $reviewToken" }
$watch = "http://127.0.0.1:8080/migrations/$migrationId/retirement"
Invoke-RestMethod $watch -Method Post -Headers $headers
Invoke-RestMethod $watch -Headers $headers
~~~

响应包含当前状态、上次检查时间、下次计划时间和最近的报告。变化记录会保存阻塞原因以及下游提交，最多保留 32 条。上游 PR 关闭或其提交改变时，旧快照的跟踪停止。遇到 GitHub 暂时不可用，当前状态会标为 `unavailable`，报告的生成时间可在 `report_checked_at` 查看。GitHub 上的必需检查由上面的门禁工作流提供。

### 管理多个上游服务

`serve` 支持在一份注册表里用 `services` 配置多个上游。每个上游独立登记契约、下游仓库、Go 扫描范围和必需检查。共享下游可以在不同服务中配置不同的扫描范围。单上游仍可用原有 `provider` 和 `consumers` 格式。[多上游配置示例](examples/migration/registry.multi.example.json)

~~~powershell
go run ./cmd/docreview serve -config registry.json -access out/access.json -webhooks out/webhooks.json -retirement-workers 2
~~~

上游的 Pull requests 与下游的 Pushes、Check runs 事件都发到 `POST /webhooks/github`，按各仓库的独立密钥验签。推送按登记的仓库和分支路由，CI 完成事件还会匹配任务名与 App。服务只加速已开启的退役跟踪，并合并待执行的复查。每条迁移持久化最近 64 个事件标识，重启后也能识别这些重复事件。复查时仍重新读取目标分支和对应提交的 CI。事件缺失时，定期复查继续运行。[GitHub Webhook 事件](https://docs.github.com/en/webhooks/webhook-events-and-payloads)

退役复查与生成补丁的队列独立运行，默认最多同时执行两条，可通过 `-retirement-workers` 调整。测试包含两个上游和三个下游，其中一个下游被共享。共享 CI 事件会触发两条相关复查，独享分支的推送只触发一条；一个上游响应慢时，另一个仍可以完成。可运行 `go test -v -run TestSharedDownstreamRoutesAcrossServices ./internal/migration` 离线验收。

## 跨仓库迁移演示

在 Windows 上从项目根目录运行这条命令。需要 Go 1.27.5 或更新的已修补版本以及 Git。

~~~powershell
.\examples\impact\demo.ps1
~~~

脚本在 `out/impact-demo` 下创建一个带独立 Git 历史的服务端和两个 Go 下游仓库。演示使用受 Svix 字段改名启发的本地 API。它会先验证原客户端与旧 API 正常工作，再复现新版 API 上过滤条件失效，最后应用补丁、重跑两套业务测试并复查调用点。每次运行有独立目录，里面保存 `verification.md`、审查报告、每个仓库的补丁和逐阶段测试日志。

只做静态扫描时，用现成配置运行：

~~~powershell
go run ./cmd/docreview impact -config examples/impact/impact.json -out out/impact-preview
~~~

`impact` 从接口契约定位变更，再从已登记的 Go 仓库里找目标请求。它使用 Go 语法树与类型信息核对 HTTP 调用，从 `http.NewRequest` 或 `http.NewRequestWithContext` 追踪 `bytes.NewReader` 和 `encoding/json.Marshal`。支持字符串键 map、匿名结构体，以及可定位到声明的包内具名结构体。具名类型的补丁可落在声明所在的另一份 Go 文件，要求扫描覆盖整个包且该类型只有一处引用。工具也会检查测试文件和当前未参与构建的文件里是否出现这个类型名。共享类型、导出类型、带方法的类型、动态请求体和新旧键并存的情况交给人工确认。补丁保留 `omitempty` 和其他标签。

真实项目可复制 [配置示例](examples/impact/impact.json)。服务端配置 `repo`、`base`、`head` 和 `spec`，各客户端配置 `repo`、`ref`、`roots` 与服务身份。路径相对配置文件。建议用 Git 提交固定下游版本。服务身份支持登记的绝对 URL 主机或作为服务根地址传入的函数参数，后者接一个静态路径。同名下游 URL 和自定义客户端封装仍需适配。CLI 只读取提交和写出审查产物，业务测试由对应仓库执行。

[GitHub Action](action.yml) 可接收来自可信检出的 `impact-config`。工作流需要先检出配置中登记的下游仓库。Action 使用当前 PR 的服务端提交生成影响摘要和补丁，以下游配置中的引用确定分析版本。托管运行需要真实目标仓库。

## 三分钟演示

需要 Go 1.27.5 或更新的已修补版本。分析目录快照可离线运行。Git PR 分析另需 Git。Windows 上使用 Git for Windows 2.56.1.windows.2 或更新的已修补版本。[Git for Windows 发布说明](https://github.com/git-for-windows/git/releases/tag/v2.56.1.windows.2)

~~~powershell
go run ./cmd/docreview analyze -base-dir examples/demo/base -head-dir examples/demo/head -out out/demo
go run ./cmd/docreview replay -out out/replay
go test ./...
~~~

演示中，报名接口新增必填字段 `contactEmail`。工具找到快速开始中的 `curl` 请求和嵌套在 `registerAttendee` 章节下的 JSON 请求，给出两处通过新版契约校验的补丁。同样是 JSON 的响应示例不会进入请求分析。

产物包括 `out/demo/review.md`、`out/demo/review.json` 和 `out/demo/suggestions.patch`。JSON 中有每个示例的关联与验证结果，适合用来解释告警和排查漏报。

## 审查自己的 PR

先同时获取 PR 的目标分支与提交。运行以下命令，将仓库路径和提交替换成实际值：

~~~powershell
go build -o dist/docreview.exe ./cmd/docreview
.\dist\docreview.exe analyze -repo ../my-api -base origin/main -head HEAD -spec openapi.yaml -docs README.md,docs -out out/pr
~~~

工具比较 PR 头提交和目标分支的 Git merge base，从提交树读取文档。需要应用补丁时，在目标仓库的相应 PR 提交上先运行 `git apply --check <补丁绝对路径>`。审阅通过后再运行 `git apply <补丁绝对路径>`。可用 `-fail-on-findings` 在已编译的 CLI 中启用退出码 1。

[GitHub Actions 模板](.github/workflows/review-pr.yml) 在 PR 中运行分析，将发现写到检查摘要，并提供补丁与 JSON 下载。项目和工作流需要先进入目标分支。在本仓库演示时，提交一个只修改 `examples/demo/head/openapi.yaml` 的 PR，例如在报名对象里加入带示例的必填字段 `locale`。工作流从基准提交加载审查工具，以 PR 的 Git 快照作为输入。 [GitHub PR 触发与摘要文档](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request)

其他仓库可以通过 [复合 Action](action.yml) 接入。发布本项目后，在目标仓库的工作流中用 `uses: owner/docreview@固定提交SHA`，先以 `fetch-depth: 0` 检出待审仓库，再传入 PR 的 `base.sha`、`head.sha`、`spec` 和 `docs`。Action 的 `report-dir` 输出可交给 `actions/upload-artifact`。设置 `fail-on-findings: 'true'` 会将命中变为检查失败。

## 处理流程

~~~text
Git merge base 与 PR head → OpenAPI 变更
                           ↓
Markdown 请求提取 → 接口关联 → 双版本契约检查
                           ↓
                  定点修复 → 重新解析并校验 → PR 摘要、补丁、追踪
~~~

- **接口关联。** `rules` 模式使用显式方法与路径。`context` 模式加入 Markdown 标题层级、操作 ID 和相关词检索。候选同时包含改动与未改动的接口。
- **跨文档检索。** 默认 `links` 模式在当前段落无法定位接口时，沿仓库内的 API 参考链接和锚点查找，最多跟踪两跳。报告保存链接出处、锚点和接口证据行。引用相互冲突时保留歧义。
- **模型工具调用。** `model` 模式在离线证据仍不足时调用模型。模型通过只读的 `read_operation` 查看候选，并引用原文。调用次数、工具名称和选择结果写入追踪。
- **补丁与验证。** 代码用旧契约校验原示例，用新契约校验补丁。唯一可对齐的命名格式变更会保留原值。改名有歧义、存在冲突值或缺少合法示例值时，需要人工确认。
- **支持范围。** OpenAPI 3.1 的仓库内单文件 YAML 或 JSON，支持同文件引用。检查既有接口 JSON 请求对象的顶层字段改名、必填、删除、类型和枚举变化。文档支持带请求上下文的 Markdown JSON 块和静态 `curl`。顶层组合 schema、外部引用、响应、SDK 和纯代码变更在当前范围之外。 [OpenAPI 3.1 规范](https://spec.openapis.org/oas/v3.1.1.html)

### 使用模型模式

使用支持 Chat Completions 工具调用的端点。环境变量 `DOCREVIEW_API_KEY` 用于认证，`DOCREVIEW_LLM_URL` 填完整的 Chat Completions 地址，`DOCREVIEW_MODEL` 填该端点的模型名。该模式向端点传输挑选后的标题和附近段落、接口元数据与请求字段名。

~~~powershell
go run ./cmd/docreview replay -mode links,model -llm-budget 4 -out out/model
~~~

默认演示与 PR 工作流使用 `links`。模型模式会将文档片段交给同一主机上受信任的模型服务，连接限于环回地址，并禁用 HTTP 代理和重定向。仅由模型确定的接口关联会记录候选及证据，生成的发现进入人工核对，只有具备独立关联证据的示例才会生成补丁。用本地 Ollama 时，可传 `-llm-url http://127.0.0.1:11434/v1/chat/completions -llm-model qwen2.5:7b`。[Ollama Chat Completions 兼容接口](https://docs.ollama.com/api/openai-compatibility)

## 评测与复盘

33 个人工构造场景包含 19 个标注发现。每条标签按「文件、行号、接口」匹配。标注含 `expected_body` 时，补丁通过新版契约后还要与预期 JSON 对象比对。报告会记录字段或值不一致的修复。

| 模式 | 命中 | 误报 | 漏报 | 查全率 | 可修复示例命中 |
|---|---:|---:|---:|---:|---:|
| 显式方法与路径 | 10 | 0 | 9 | 52.6% | 7/16 |
| 章节与接口上下文 | 13 | 0 | 6 | 68.4% | 10/16 |
| 跨文档链接 | 18 | 0 | 1 | 94.7% | 15/16 |
| 跨文档链接与本地 Qwen2.5 7B | 19 | 0 | 0 | 100% | 16/16 |

跨文档检索补回五处示例。剩下的 “Public transit card” 在本地检索中同时匹配通勤卡和停车卡。一次 Qwen2.5 7B 测试中，模型查看候选并选中通勤卡接口，补丁通过契约校验。模型模式的结果来自这批材料上的一次实测。

### 公开 PR 回放

- **原仓库。** 三条 Svix PR 的原始 Git 快照，使用真实 OpenAPI 文件和所选 README。三条在该范围内均为零发现，这组主要验证 Git 集成和真实契约兼容性。 [#2749 提交](https://github.com/svix/svix-webhooks/commit/98b0637bbd8d795bd69a232a749ecbc48be718c3) · [#2782 提交](https://github.com/svix/svix-webhooks/commit/fea60933bdf4dc10a47ce14ae132acaf18fc305c) · [#2785 提交](https://github.com/svix/svix-webhooks/commit/9ce7e29fb433659197fe9ffab5b82a52b429a20b)
- **派生回归。** 从公开契约提取所需字段定义，并手写六个消费者示例。显式规则和章节上下文均命中 1/2，跨文档链接命中 2/2。补丁把 `event_types` 和 `with_content` 改成新版拼写，保留原来的列表与布尔值。 [Svix 改名原始提交](https://github.com/svix/svix-webhooks/commit/98b0637bbd8d795bd69a232a749ecbc48be718c3)
- **维护者标注。** Dropbox Sign 的四个官方请求示例在 #530 移除了 `signer_experience`，而 #534 从生成的公开文档规范里隐藏了该字段。回放提取原文件中的 `signer_experience` 和 `test_mode`，放入 Markdown 请求块。目标结果取自维护者更新后的文件。四个旧示例均正确修复，四个已更新示例均未告警。该组覆盖这一次文档变更的字段投影。完整 OpenAPI 3.0 规范和完整请求的兼容性仍需另行验证。 [旧示例与公开规范基准](https://github.com/hellosign/hellosign-openapi/tree/596d461a19329c591af0bd629e5d7808c0d0ad86) · [维护者修改 #530](https://github.com/hellosign/hellosign-openapi/commit/8f1d2ed61fa6c32ece466e6db0dabc06d5f54472) · [公开规范修改 #534](https://github.com/hellosign/hellosign-openapi/commit/31d1f322a8733cc24325c3c61b5e60873750c21f)

~~~powershell
go run ./cmd/docreview replay -cases examples/replay/svix-contract-cases.json -out out/replay-svix
go run ./cmd/docreview replay -cases examples/replay/dropbox-sign-cases.json -out out/replay-dropbox-sign
git init out/upstream-svix
git -C out/upstream-svix fetch --no-tags --depth=2 https://github.com/svix/svix-webhooks.git 98b0637bbd8d795bd69a232a749ecbc48be718c3 fea60933bdf4dc10a47ce14ae132acaf18fc305c 9ce7e29fb433659197fe9ffab5b82a52b429a20b
go run ./cmd/docreview replay -cases examples/replay/svix-git-cases.json -out out/replay-svix-git
~~~

已有包含这些提交的完整 Git 仓库时，可直接使用对应路径。每个 Git 回放案例的输入包含 `repo`、`base`、`head`、`spec` 和 `docs`，文档标注引用 head 的行号。
