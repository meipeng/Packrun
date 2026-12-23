# Packrun

自建 Go 上传部署服务 + SSH 反向隧道外网访问。中控机纳管多台业务服务器，在浏览器内完成
「选服务器 → 选目录 → 上传 zip/jar → 绑定脚本 → 执行 → 看回执」，同时提供浏览器终端 / SFTP 文件管理
和多方言数据库查询编辑控制台。

<p align="center">
  <img src="docs/images/architecture.svg" alt="Packrun 架构链路：浏览器经 Nginx 与 SSH 隧道到 Go 中控服务，再通过 SSH 部署到业务服务器" width="100%">
</p>

<!-- 插图位置：README 开篇架构总览处（紧接项目定位说明之后） -->
<p align="center"><em>图 1｜Packrun 部署链路：单二进制内嵌前端；Nginx 与 SSH 反向隧道按需启用，直连内网时可直接访问 `:9000/packrun/`。</em></p>

## 目录

```
server/            Go 中控服务
  cmd/packrund/    入口与备份 / GC 子命令
  configs/         配置样例
  internal/
    config/        配置加载（YAML + 环境变量覆盖）
    model/         实体定义
    store/         持久化与初始化
    auth/          口令、JWT、TOTP
    dbconsole/     多方言数据库连接、SQL 执行与表格变更生成
    deploy/        执行器（local 沙箱 / SSH）
    api/           路由与处理器
    webui/         内嵌前端构建产物（make build 自动同步）
web/               Vue 3 + Vite + Element Plus 控制台
deploy/            Nginx 与 SSH 隧道配置样例
docs/              设计文档、操作手册与图示
Makefile           单包构建与检查入口
start.sh           启动脚本（后台运行 / 停止 / 重启、子路径与 Nginx 配置）
```

## 文档

> **快速入口**：需要完整操作步骤、运维配置与故障排查时，直接阅读
> **[《详细操作手册》](docs/详细操作手册.md)**。

| 文档 | 内容摘要 |
|---|---|
| [详细操作手册（独立文档）](docs/详细操作手册.md) | **日常操作主文档**：分步操作、数据库控制台、终端与文件、项目发布、部署运维、限制与排障 |
| [docs/wiki/README.md](docs/wiki/README.md) | Code Wiki：项目概览、系统架构、后端模块、数据模型、API、执行引擎、认证安全、前端、运维与测试 |
| [docs/02-技术选型与客户端设计.md](docs/02-技术选型与客户端设计.md) | 架构定稿、框架选型、页面与接口约定 |
| [docs/03-部署与使用手册.md](docs/03-部署与使用手册.md) | 生产部署（构建 / systemd / Nginx / SSH 隧道 / 备份升级）、使用手册、已知限制与排查 |
| [docs/ROADMAP.md](docs/ROADMAP.md) | 路线图：里程碑（M1 可靠性收口 / M2 执行引擎 / M3 平台化）、验收标准与维护约定 |

## 功能与角色概览

**一句话结论**：部署发布走 SSH 拉模式（无需目标机 Agent），高风险操作受角色、数据范围和动态口令三重约束。

| 模块 | 核心能力 | 可用角色 |
|---|---|---|
| 部署向导 | 单服务器 / 单目录三步发布；可选前置校验与后置脚本 | admin / deployer |
| 项目工作台 | 一个包批量发布到多个绑定目录；上传会话跨页保留；按批次回滚 | admin / deployer（限授权项目） |
| 服务器 / 目录 / 脚本 | 服务器纳管、凭据自检、TOFU 指纹、目录策略、脚本版本与快照 | 管理员配置；发布者使用 |
| 浏览器终端与文件 | xterm 终端、左侧目录树、拖拽上传、在线编辑文本（≤256KB）、SFTP 下载与管理 | admin / deployer（仅 `ssh` 模式） |
| 数据库控制台 | MySQL / PostgreSQL / Oracle / 达梦 / SQL Server 查询、SQL 补全、结果编辑保存 | **仅 admin** |
| 任务与审计 | 步骤时间线、脚本快照、发布差异清单、中断续跑、审计追踪 | 任务全员按范围可见；审计限 admin / auditor |

| 角色 | 关键边界 |
|---|---|
| `admin` | 全部配置、发布、用户管理、数据库控制台、全部项目与审计 |
| `deployer` | 在 `serverScope` 数据范围内上传、部署、回滚；只能看到自己上传的安装包 |
| `auditor` | 只读与审计；不能上传、部署、发布、取消任务或进入数据库控制台（仅 `debug` 初始化创建） |

<!-- 插图位置：功能与角色概览末尾，展示数据库控制台的核心操作流程 -->
<p align="center">
  <img src="docs/images/database-console-flow.svg" alt="数据库控制台从连接管理、元数据补全、SQL 执行到结果网格与事务保存的流程" width="100%">
</p>

<p align="center"><em>图 2｜数据库控制台工作流：五种方言连接 → SQL 补全与执行 → 结果网格 → 预览 SQL 后事务保存。</em></p>

## 快速上手：第一次发布

**核心结论**：先完成管理员加固与服务器「检测」，再发布；目标服务器 `env=prod` 时必须输入当次 6 位动态口令（与 `server.mode` 无关）。

前置条件：

- 服务已启动，浏览器可打开 `http://127.0.0.1:9000/packrun/`（`configs/config.yaml` 默认监听 `0.0.0.0:9000`；根路径部署时去掉 `/packrun`）。
- 无风险试跑：启动前设 `PACKRUN_DEPLOY_MODE=local`，文件落入 `data/sandbox/`，不连接真实服务器（脚本只回显）。
- 完整图文步骤见 [详细操作手册 §8–§11](docs/详细操作手册.md#sec-8)（也可在手册顶部目录跳转第 7 节登录与个人设置）。

### 1. 登录与安全初始化

- `debug` 默认账号：`admin / Admin@12345`（另创建只读演示账号 `auditor / Audit@12345`）；`release` 的初始管理员口令来自 `PACKRUN_ADMIN_PASSWORD`。
- 立即修改管理员口令、在「个人设置」绑定 TOTP 并保存 **10 枚一次性恢复码**（仅展示一次，只用于登录）。
- `auditor` 演示账号只出现在 `debug` 初始化中，正式环境请删除或改密并绑定 TOTP。

### 2. 纳管服务器、目录与脚本

- **服务器 → 新增服务器**（仅 admin）：名称支持中文、字母、数字、`.`、`_`、`-`（1–64 字符）；环境选 `dev/test/prod`。
- 凭据三选一：直接录入（AES-256-GCM 加密入库，需非默认 `security.credential_key`）、`file:~/.ssh/id_ed25519`、`env:PROD_SSH_PASSWORD`。私钥不能带 passphrase。
- 点「检测」：采集负载/内存/磁盘、自检凭据并自动登记 SSH 主机指纹（TOFU）；指纹不匹配先确认主机是否重建，再到「指纹」中清除重信。
- **目录 → 新增目录**：填绝对路径（拒绝 `/` 与 `..`），设置允许覆盖/仅新增、部署前备份、干净替换（zip）、包处理（自动解压/仅上传）、保留版本数和 `maxSizeMB`。「属主」仅记录，不会自动 `chown`。
- **脚本**（可选）：`precheck` 前置校验失败即终止、不覆盖现有版本；`postdeploy` 在目录更新后执行。任务受理时会固化脚本快照，后续改删脚本不影响已受理任务。

### 3. 发起发布

<!-- 插图位置：快速上手「发起发布」步骤之前 -->
<p align="center">
  <img src="docs/images/wizard-steps.svg" alt="部署向导三步：选择目标、上传安装包、脚本与确认" width="100%">
</p>

<p align="center"><em>图 3｜部署向导三步流程：单包上限 512MB，服务端二次校验 SHA256。</em></p>

| 入口 | 适用场景 | 关键操作 |
|---|---|---|
| **部署向导** | 单服务器 / 单目录 | 选服务器与目录 → 上传或选择 zip/jar（≤512MB）→ 可选前后置脚本 → `prod` 输入 OTP 确认 |
| **项目工作台** | 一包多发到多个绑定目录 | 顶层项目仅作分组；在**子项目**绑定更新目录与成员 → 拖入安装包（可临时选前置/改后置脚本）→「发布项目」→ 复核确认 |

- **上传可靠性**：客户端先算 SHA256，命中秒传；未命中按 8MB 分片上传并携带幂等令牌，自动重试 / 手动重试可续传且不会重复登记；安装包流式落盘，不留半截文件。
- **过程可视**：工作台展示 `上传安装包 → 提交发布 → 准备部署 → 前置校验 → 更新目录 → 执行脚本` 及每个目录任务的分阶段进度；跨页面切换不中断上传。
- **版本与回滚**：批次全部成功才推进项目 patch 版本；「回滚」用该历史批次上传的包对当前绑定目录重新部署（生成新任务，沿用原批次脚本），**不是**恢复文件系统备份。

### 4. 查看回执与异常恢复

<!-- 插图位置：快速上手「查看回执」小节开头，说明任务状态与重启恢复之前 -->
<p align="center">
  <img src="docs/images/task-lifecycle.svg" alt="任务状态流转：排队、上传、校验、执行、成功/失败/取消，以及重启后的待恢复状态" width="100%">
</p>

<p align="center"><em>图 4｜任务状态机：排队任务重启后自动重新入队；已开始执行的任务进入「待恢复」。</em></p>

- 「任务」页按任务号/包名/操作人/状态筛选；详情页查看步骤日志、脚本快照、SHA256、失败原因与 zip 差异清单。
- **服务重启**：`pending` 自动重新入队；`uploading/verifying/executing` 变为「待恢复」，可「继续执行」（跳过已完成步骤、重跑校验类步骤）或「标记失败」。
- **失败/取消恢复**：自动用部署前备份恢复目标目录；恢复失败时保留 `.failed-<时间戳>` 现场并在错误信息中给出路径。脚本产生的系统副作用不在自动回滚范围内。
- **常见卡点**：目录不是绝对路径、包超 512MB、`prod` 未带 OTP 或复用了同一 30 秒窗口的 OTP、目标机不可达、指纹不匹配、缺 `zipinfo` 导致 zip 部署被拒。

## 本地启动

**结论**：后端单进程即可联调；前端开发服务器跑在 5173 并把 API 代理到 `127.0.0.1:9000`。

```bash
# 后端（Go 版本以 server/go.mod 为准，当前 go 1.27.5）
cd server
go run ./cmd/packrund -config configs/config.yaml
# 默认 deploy.mode=ssh；本地试跑可用 PACKRUN_DEPLOY_MODE=local 覆盖
```

```bash
# 前端（Node 22 + pnpm，与 CI 一致）
cd web
pnpm install
pnpm dev        # http://localhost:5173
pnpm type-check # 提交前类型检查；仓库根目录 make check 可跑全套检查
```

## 单包构建与部署

**结论**：生产只需托管 `packrund` 一个进程，前端已内嵌；Nginx 与 SSH 反向隧道按需使用，不引入第三方穿透组件。

```bash
make check    # go vet + go test ./... + pnpm type-check
make build    # 前端构建并内嵌，产物 server/bin/packrund
make package                    # dist/packrun-linux-amd64.tar.gz
PKG_GOARCH=arm64 make package   # ARM 服务器
```

部署包包含 `server/bin/packrund`、`server/configs/config.yaml`、`start.sh` 和 `deploy/` 样例。`start.sh` 常用命令：

| 命令 | 作用 |
|---|---|
| `./start.sh` | 后台启动（日志/PID 在 `server/data/`） |
| `./start.sh --status` / `--log` / `--stop` | 查看状态 / 跟日志 / 停止 |
| `./start.sh --restart` | 先停后起；在脱离当前终端的后台会话执行，**网页终端里重启也不会把自己断死** |
| `./start.sh --foreground` | 前台运行，供 systemd / supervisor 托管（systemd 托管时必须用它而非默认后台模式） |
| `./start.sh --print-nginx` | 按当前子路径打印 Nginx `location` 配置 |

- 子路径默认 `/packrun`，由 `PACKRUN_BASE_PATH` 同时控制 `<base>`、前端资源、Vue 路由与 `/api/v1`；改 `/` 后访问根路径。
- Nginx 反代时 `proxy_pass` 不带尾斜杠以保留 `/packrun/` 前缀，设置 `client_max_body_size 522m`（服务端单包 512MB + multipart 余量）、`proxy_read_timeout 1900s`（覆盖终端空闲 1800s）和 WebSocket Upgrade 头透传。
- `PACKRUN_BASE_PATH=/ ./start.sh` 及更多 systemd / Nginx / SSH 反向隧道配置见 [详细操作手册第一部分](docs/详细操作手册.md#part-1)。

### 三种部署拓扑

| 拓扑 | 适用 | 组件 |
|---|---|---|
| A. 单包直连 | 内网或已有前置负载均衡 | 仅 `packrund` |
| B. 单包 + Nginx | 需要域名与 HTTPS | `packrund` + Nginx（TLS 终止） |
| C. 公网穿透 | 中控机无公网入口 | 跳板机 Nginx + sshd；中控机 `autossh` 反向隧道（`-R 127.0.0.1:18080:127.0.0.1:9000`） |

## 两种执行模式

**一句话结论**：`local` 只在本机沙箱模拟（不连真机、脚本不真跑）；`ssh` 才是生产部署通道。

| 模式 | 行为 | 适用 |
|---|---|---|
| `local` | 落盘到 `data/sandbox/<服务器名>/<目录>`，zip 真实解压，脚本只回显；「检测」恒成功 | 本地开发、演示 |
| `ssh` | SSH 上传到目标机临时目录、`sha256sum` 校验、`unzip`/`mv`、远程脚本；失败自动恢复备份 | 生产（默认） |

- **凭据**：直接录入凭据与数据库控制台密码统一使用 `security.credential_key`（或 `PACKRUN_CREDENTIAL_KEY`，≥32 字符且非默认值）做 AES-256-GCM 加密；`file:` / `env:` 引用不落明文。
- **主机指纹**：默认 TOFU（`deploy.auto_trust_hostkey: true`）首连登记、后续强校验；设为 `false` 回退 `~/.ssh/known_hosts`。仅 `debug` 可临时设 `PACKRUN_SSH_INSECURE=1`。
- **指标采集**：后台每 `deploy.metrics_interval_seconds`（默认 300s，0 关闭）采集负载/内存/磁盘，也可手动「检测」；概览资源以百分比与 GB 展示。

## 部署策略与任务可靠性

**一句话结论**：快照 + 备份 + 幂等 + 串行闸门保证「结果可预期」，但脚本外部副作用需脚本自身保证幂等。

| 机制 | 结论与边界 |
|---|---|
| 覆盖与干净替换 | 「仅新增」拒绝覆盖已有同名文件；「干净替换」在 zip 解包时清理包内不存在的旧文件（仅限部署目录内，文件数超 5 万拒绝执行） |
| 备份与容量 | 成功部署后按 `keepReleases` 清理 `<目录>.bak-*`；部署前与解压中校验 `maxSizeMB` |
| 并发闸门 | 全局 `deploy.max_concurrent`（默认 3）与服务器 `maxConcurrent` 叠加；同一部署目录强制串行；单用户未终态任务上限默认 10 |
| 脚本执行 | 临时文件按 shebang 选解释器（无 shebang 优先 `bash -l`、回退 `sh`），`timeout -k 5` 限制时长（1–3600s），输出经日志 `tail --pid` 实时回传，后台子进程不阻塞会话 |
| 跨用户执行 | `runAs` 与 SSH 用户不同时用 `sudo -n -u`，目标机需预先配置免密 sudo |
| 自动恢复 | 失败/取消时优先把目标目录恢复到部署前备份；脚本外部副作用不自动撤销 |
| 重启续跑 | 排队任务自动重入队；执行中任务进入 `interrupted`，支持续跑或标记失败 |
| 快照与差异 | 任务创建时固化脚本内容与目标路径快照；zip 发布生成文件级差异清单随任务展示 |

## 安全约束落点

**一句话结论**：凭据与密码不落明文、生产操作强制 TOTP step-up、权限与路径在后端独立校验。

- **启动强校验**：`server.mode` 非 `debug` 时，必须有 ≥32 字节非默认 `PACKRUN_JWT_SECRET`、非默认 `PACKRUN_ADMIN_PASSWORD`，且 `allowed_origins` 不含 `*`；`ssh` 模式下设置 `PACKRUN_SSH_INSECURE=1` 会拒启。若要用「直接录入凭据」或「数据库控制台保存密码」，还必须配置非默认 `security.credential_key`（release 下校验非默认短语）。
- **TOTP 与恢复码**：登录失败同账号 5 次 / 同 IP 30 次锁 5 分钟；恢复码格式 `XXXX-XXXX-XXXX-XXXX`，仅用于登录；部署 `prod` 走 step-up OTP（失败返回 `1428`）；同一 TOTP 时间片成功使用后不可重放。改密、管理员重置密码或重置 OTP 会使旧会话失效。
- **范围与脱敏**：非管理员只能访问 `serverScope` 内服务器及相关目录/任务；非管理员看到的服务器凭据引用显示 `***`。审计员只读（例外：可调「检测」接口，介意时勿分配该角色）。
- **包与路径防护**：单包 ≤512MB（仅 `.zip`/`.jar` 并校验文件头）；ZIP 最多 20000 条目；解压前拦截路径穿越、绝对路径和符号链接（SSH 侧强依赖 `zipinfo`），解压体积受目录 `maxSizeMB` 约束。
- **终端与 SFTP**：仅 `ssh` 模式可用，角色限 admin / deployer；WS 同源握手放行、跨源走 `allowed_origins`；`prod` 打开终端或执行 SFTP 写操作需 OTP。默认空闲 1800s 断开、单用户最多 5 个终端会话、SFTP 上传单文件 ≤512MB（`remote.upload_max_mb`，启用并发写加速大文件上传）。在线编辑保存走整文件覆盖并校验 UTF-8 文本。
- **跨源与真实 IP**：同源（Origin host == Host）请求始终放行；`trusted_proxies` 仅在回环反代链路可信时保留，否则清空以防伪造 `X-Forwarded-For`。
- **反向隧道**：公网入口只允许 Nginx 443；跳板机 SSH 反向监听用 `PermitListen 127.0.0.1:18080` 锁定回环，隧道账号禁用 shell/转发之外权限。
- **依赖漏洞复跑**：

  ```bash
  cd server && go run golang.org/x/vuln/cmd/govulncheck@latest ./...
  cd web && pnpm audit --prod
  ```

## 关键配置

`server/configs/config.yaml` 关键项摘要（完整字段见 [详细操作手册 §3](docs/详细操作手册.md#sec-3)）：

| 配置项 | 样例值 | 说明 |
|---|---|---|
| `server.addr` / `mode` / `base_path` | `0.0.0.0:9000` / `debug` / `/packrun` | 生产改 `release` 并限制来源；`debug` 仅允许 `127.0.0.1` / `0.0.0.0` |
| `server.allowed_origins` / `trusted_proxies` | localhost:5173 / 本机回环 | 跨源白名单（release 禁 `*`）/ XFF 信任来源 |
| `security.credential_key` | dev 占位值 | 加密直录服务器凭据与数据库连接密码（≥32 字符，不落库） |
| `storage.max_total_mb` | `20480` | 包仓库容量上限（MB，0 不限） |
| `storage.package_keep_releases` / `package_keep_days` | `10` / `7` | 回滚包版本窗口与保底保留天数 |
| `storage.task_log_retention_days` / `task_retention_days` / `audit_retention_days` | `90` / `180` / `180` | 步骤日志正文 / 终态任务 / 审计保留天数（0 不清理） |
| `deploy.mode` / `max_concurrent` / `max_pending_per_user` | `ssh` / `3` / `10` | 执行模式、全局并发与单用户待执行上限 |
| `remote.upload_max_mb` / `idle_timeout_seconds` / `max_sessions_per_user` | `512` / `1800` / `5` | SFTP 上传上限、终端空闲超时与会话数上限 |
| `alert.webhook_url` / `format` / `min_interval_seconds` | 空 / `wecom` / `600` | 留空仅写 `[alert]` 日志；支持 `wecom` 或 `generic` JSON；去重状态落库 |

常用环境变量覆盖（优先级高于 YAML）：`PACKRUN_ADDR`、`PACKRUN_BASE_PATH`、`PACKRUN_JWT_SECRET`、
`PACKRUN_CREDENTIAL_KEY`、`PACKRUN_DEPLOY_MODE`、`PACKRUN_ADMIN_PASSWORD`（仅空库首次初始化生效）、
`PACKRUN_MAX_CONCURRENT`、`PACKRUN_ALERT_WEBHOOK`、`PACKRUN_SSH_INSECURE`（仅 debug）。凭据引用 `env:XXX` 指向的环境变量需注入 `packrund` 进程环境。

## 探针、告警与维护命令

**结论**：公共探针只看可用性结论；容量回收和备份都先预览、再执行。

| 项目 | 行为 |
|---|---|
| `GET /healthz`（免鉴权） | 返回 `{"status":"ok"}`；硬性检查失败返回 HTTP 503 + `{"status":"degraded"}`，不暴露拓扑与路径 |
| `GET /api/v1/health`（需登录） | 返回版本、运行时长及 `database` / `packageDir` / `disk` / `tasks` 明细；`warn` 不影响 200，`fail` 触发 503 |
| 后台告警巡检 | 每 `alert.check_interval_seconds`（默认 60s）检查磁盘余量、仓库配额（≥90% 警告）、新失败任务与证书到期；去重窗口持久化，重启不重复轰炸；证书持续未处理按 7 天滚动提醒 |
| 包仓库 GC | 默认 dry-run：`./server/bin/packrund gc -config server/configs/config.yaml`；确认后加 `-apply`（被回收的包无法再用于历史回滚） |
| 在线备份 | `./server/bin/packrund backup -config server/configs/config.yaml -out ./backups -keep 7`：SQLite 在线快照 + 完整性校验 + 包仓库备份 |

## 生产上线检查清单

**核心结论**：六项全部确认后再对外暴露服务，尤其是密钥替换、子路径一致与回环隧道。

1. 设置 `server.mode: release`、非默认 `PACKRUN_JWT_SECRET`（≥32 字节）、首次初始化口令 `PACKRUN_ADMIN_PASSWORD` 与非默认 `security.credential_key`（建议 `PACKRUN_CREDENTIAL_KEY` 环境变量注入）。
2. 首次登录后修改 `admin` 口令、绑定 TOTP、离线保存恢复码；清理或加固 `debug` 遗留的 `auditor` 演示账号。
3. 核对 `server.base_path`（或 `PACKRUN_BASE_PATH`）与 Nginx `location`、`allowed_origins`（跨源才需配置）及 `trusted_proxies` 一致。
4. 经 Nginx 暴露时：`client_max_body_size 522m`、上传超时 600s、终端长会话 `proxy_read_timeout 1900s`、透传 WebSocket Upgrade、TLS 1.2/1.3、安全响应头、登录接口独立限流。
5. 公网穿透使用 SSH 反向隧道：隧道回环绑定、`PermitListen` 限制、专用低权限账号（`packrun-tunnel`）、`autossh` 托管；公网只开放 443。
6. 备份 `data/`（SQLite + `packages`）并将 `./packrund backup` 加入定时任务；目标机预先装齐 `sh/bash`、`unzip/zipinfo`、`base64`、`timeout`、`mktemp`、`tail` 等命令并核对目录写权限。
