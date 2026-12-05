# winps 工具契约（对齐 OneSSH 工具形态）

本文档定义 **remote-windows-powershell（winps）** 暴露给 agent 的工具集契约。
对照物是本机已接入的 OneSSH MCP（`mcp__onessh__*`）的工具形态：同样的动词、同样的参数风格、
同样的返回字段命名（`stdout` / `stderr` / `output` / `exit_code` / `cwd` / `timeout` / `truncated` /
`artifact_id` / `total_lines` / `total_bytes` / `stdout_bytes` / `stderr_bytes`），
把「POSIX 上靠 bash + SFTP + 会话守护」的实现换成「Windows 上靠 PowerShell + scp + 文件重定向」的实现。

契约是**唯一权威**：当前实现（`go/cmd/winps/tool.go`、`go/cmd/winps/main.go`、`index.js`、`go/cmd/winps/mcp.go`）
都按本文档对齐；冲突时以本文档为准。第 7 节保留了当年的改写点清单（**已全部落地**，作为决策历史）。

- 仓库：`remote-windows-powershell`（仓库根即 DSH Host 插件包，Go 源码在 `go/`，二进制名 `winps`）
- 文档版本：1（2026-12）
- 本文档不含任何真实主机名、IP、用户名、token；示例一律用占位符 `HOST_A` / `HOST_B` / `C:\path\...` / `%USERPROFILE%`

---

## 1. 分层与调用面

同一份能力有四个调用面，**语义必须一致**，只有序列化形态不同：

| 调用面 | 入口 | 工具名形态 | 用途 |
| --- | --- | --- | --- |
| DSH Host 插件（原生工具） | `index.js` 里的 `ctx.tools.register` | `winps_<verb>` | DSH 会话内首选，不经 MCP、不绕 bash |
| MCP server | `winps mcp`（stdio） | `winps_<verb>` | 其他 MCP 客户端 |
| CLI `tool` 子命令 | `winps tool <verb> --json` | 子命令名 | 插件与 MCP 的共同底座，也是人工排查入口 |
| 人用 CLI | `winps` / `winps put` / `winps get` / `winps shell` | 无 | 不变，不属本契约 |

底座约束：**插件与 MCP 都只调 `winps tool <verb> --json`**，输出一次性 JSON（单个对象，末尾换行）；
禁止在 Node 侧或 MCP 侧重新实现业务逻辑（哈希校验、行号切片、截断、artifact 落盘都在 Go 里做一次）。

---

## 2. 命名与共存规则

### 2.1 命名

- 所有工具名一律 **`winps_` 前缀 + OneSSH 的动词**：
  `winps_hosts_list`、`winps_host_test`、`winps_host_status`、`winps_exec`、
  `winps_file_read`、`winps_file_write`、`winps_file_list`、`winps_output_read`、
  `winps_put`、`winps_get`。
- DSH 原生工具名与 MCP 工具名**完全相同**（都是 `winps_<verb>`），避免两套心智模型。
  不采用「MCP 侧用裸动词以便直接顶替 onessh」的做法：MCP 客户端按 server 隔离，裸名在多 server 场景下
  语义歧义（到底是本机的还是远端 Windows 的），排查成本高于收益。

### 2.2 与 onessh 共存

| onessh | winps | 是否同名冲突 |
| --- | --- | --- |
| `mcp__onessh__hosts_list` | `winps_hosts_list` | 否（前缀不同，且 onessh 走 MCP 命名空间） |
| `mcp__onessh__exec` | `winps_exec` | 否 |
| `mcp__onessh__file_read` | `winps_file_read` | 否 |
| `mcp__onessh__output_read` | `winps_output_read` | 否 |

DSH 原生工具表是**扁平命名空间**，因此 `winps_` 前缀是硬要求；这个前缀在 onessh 侧不存在，不会撞车。

### 2.3 既有工具名的处置（`winps_run` / `winps_put` / `winps_get` / `winps_hosts`）

现有插件已注册这四个名字，直接改名会让已经写好的提示词失效。规则：

- `winps_run` 作为**弃用别名**指向 `winps_exec`，参数逐个映射（command 映射到 script，其余同名）；保留一个小版本，description 前缀标注 `Deprecated: use winps_exec`。
- `winps_hosts` 作为**弃用别名**指向 `winps_hosts_list`；`winps tool` 的 CLI 层另有 `list` 与 `run` 两个别名
  （`normalizeVerb` 归一，等价于 `hosts_list` / `exec`），MCP 与 DSH 侧只注册 `winps_*` 正式名。
- `winps_put` 与 `winps_get` **保留为正式工具**（不弃用）：它们是 file_write 的 content 模式覆盖不了的二进制与大文件通道，见 4.9 / 4.10。

---

## 3. 通用约定

### 3.1 公共参数（除 hosts_list / host_test / host_status 外都有）

> **例外**：`hosts_list` 纯本地无远端调用；`host_test` 与 `host_status` 的探测脚本固定 60 秒超时、
> 不暴露 `timeout` 参数（三个面都一致：CLI 的 flag 层虽然接受 `--timeout`，但这两个工具不读取它；
> 详见 §4.2 / §4.3 的参数表）。

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `host` | string | 否 | 配置里的 default | 目标主机名，取值必须来自 `winps_hosts_list`。空 = 用默认主机；不在配置内直接报错，不做猜测 |
| `timeout` | integer（秒） | 否 | 300 | 本机等待上限，含 ssh 建连。min=1，max=600（与 onessh 的 exec 上限一致，超界按上限截断而不是报错）。超时不算失败，返回 timeout=true 与 exit_code=-1 |

host 的解析顺序（与现状 resolveTarget 一致，写进契约是为了可预测）：

1. 参数 host
2. 环境变量 `WINPS_HOST`
3. 配置 default
4. 若以上都没有且设置了 `WINPS_SSH=user@host`，用该值，主机名记为 env

### 3.2 返回包络（除 hosts_list 外所有工具统一）

> **例外：`hosts_list`。** 它是纯本地工具（读配置文件，不建连、不调远端），只返回 `hosts` / `count` /
> `config_path` 三个字段，**不带**本节包络（无 `host` / `ps_exe` / `run_id` / `timeout` / `truncated`）。
> 需要链路状态请调 `host_test`。

每个工具返回 **content（文本）+ structuredContent（对象）**，二者信息等价：文本给人看，对象给程序用。

structuredContent 的公共字段（与 onessh 对齐，命名不改）：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `host` | string | 实际命中的主机名（env 表示走了 WINPS_SSH） |
| `ps_exe` | string | 实际使用的 PowerShell 可执行文件：powershell.exe 或 pwsh.exe |
| `run_id` | string | 本次调用的稳定标识，形如 `<unix_nano>-<pid>`，与 artifact 文件名同源，便于把 output_read 和日志对上 |
| `timeout` | boolean | 是否因本机等待上限中断（true 时 exit_code=-1） |
| `truncated` | boolean | 返回内容是否被截断（见 3.3） |
| `artifact_id` | string（可选） | 仅在 truncated=true 且落盘成功时出现 |

**文本形态**（content）固定为：

- 有 stdout：原样（CRLF 归一成 LF，去掉尾部空白）
- 有 stderr：追加一段方括号 stderr 之后接内容
- 末行：`[exit=<exit_code>]`；超时为 `[exit=timeout]`。
- 本机侧错误（见 3.4）：`--json` 模式 stdout 是带 `error` 键的对象；**人类模式**打一行
  `[exit=error] <tool>: <message>` 到 stderr（由 `emitToolError` 实现）。

这与 index.js / mcp.go 的 `renderExec()` 输出一致，不新增格式。

### 3.3 截断与 artifact

- 除 exec 与 output_read 之外的「返回大段文本」工具（file_read、file_list）用各自的 limit 控制，超限**报错**而不是静默截断（与 onessh 的 file_list 超 500 条报错一致）。
- exec 的截断：超过 max_lines（默认 200，max=5000）的部分丢弃，完整 stdout 落到本机 `<tmp>/winps-artifacts/<run_id>.txt`（权限 0600），返回 truncated=true 与 artifact_id；落盘失败则 truncated=true 且没有 artifact_id，同时 output_recorded=false。
- artifact 保留 **7 天**：文档承诺 + 每次运行顺手清理超过 7 天的文件，不做定时任务。
- 截断遵循 onessh 的 tail 语义：tail=false（默认）保留**开头** max_lines 行，tail=true 保留**末尾** max_lines 行。实现上读全文再切（Windows 侧的 -Tail 只适合管道，不适合 ssh 一次性执行）。

### 3.4 错误语义

- **远端非零退出不是工具错误**：照常返回，exit_code 为远端码，MCP 侧 isError=false，DSH 侧正常返回。
- **本机侧失败**（主机未配置、ssh 不可达或认证失败、scp 失败、哈希不一致、脚本超长无法编码）→ 工具调用失败：DSH 抛错，MCP 置 isError=true，content 里是最短可行动信息（哪一步、哪个文件、期望 vs 实际）。
- **ssh 自身失败不算远端退出**：ssh 用 255 表示自己的错误（建连超时、DNS、拒绝连接、认证失败、主机密钥变更）。
  实现按「`exit_code==255` 且 stderr 命中 ssh 特征串」判定为**工具错误**（`isSSHFailure`），不会伪装成
  「远端脚本退出 255 的成功结果」。远端脚本自己 `exit 255` 且 stderr 无这些特征时，仍按远端退出处理。
- **stderr 解码**：非 tty 下 PowerShell 5.1 写 CLIXML，必须先还原成纯文本再返回（现有 decodeStderr）；同时剥掉 ssh 客户端的本地噪声（如 post-quantum 提示）。**契约要求 stderr 字段永远是可直接阅读的文本**，不允许把 CLIXML 或 ANSI 转义漏给调用方。

### 3.5 编码

- 传输：脚本一律 UTF-16LE base64 走 `-EncodedCommand`，远端 shell 从不解析脚本内容，因此引号、换行、美元符、百分号、中文全部零转义。
- 输出：preamble 已注入 `[Console]::OutputEncoding = UTF8`，LANG 不影响；调用方拿到的是 UTF-8。
- 读文件：默认 UTF-8（无 BOM）解码，检测到 NUL 字节视为二进制并报错（提示改用 winps_get）。有 BOM 时剥离后再按行编号。

### 3.6 脚本长度边界

`-EncodedCommand` 在 Windows OpenSSH 下约 8 KB 被截断。现有实现按 **UTF-16 单元数不超过 2800**（约 7.4 KB base64）走 EncodedCommand，超过则落远端临时 .ps1 再执行。
**契约承诺**：任何工具的内部脚本都必须在这个边界内；超出就写临时文件（runViaFile），**不允许静默截断脚本**。

---

## 4. 工具定义

编号即最小集（第 6 节给出「本期不做」的理由）。每个工具给出 DSH 名与 MCP 名、参数、返回、Windows 适配。

### 4.1 `winps_hosts_list` — 列主机

- **DSH 名**：`winps_hosts_list`（弃用别名 `winps_hosts`）
- **MCP 名**：`winps_hosts_list`
- **参数**：无（`additionalProperties:false`）
- **返回 structuredContent**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `hosts` | array | 每项含 name、ssh、ps、reuse、timeout、default；ssh 形如 `user@host:port`（端口为默认 22 时不写），ps 取值为 auto / ps7 / ps5，default 只有一个为 true |
| `count` | integer | 主机数量 |
| `config_path` | string | 生效的配置文件绝对路径（便于排查「改了没生效」） |

- **文本形态**：一行一台，行首星号标记默认主机，例如 `* HOST_A  user@HOST_A  ps=auto`
- **Windows 适配**：无远端调用，纯本地读配置。onessh 会附带在线状态（实时探测），winps **不探测**（每条 hosts_list 都建 TCP 连接代价太高），需要状态就调 host_test。
- **边界**：配置为空是正常状态，返回空数组并提示用环境变量或配置文件 hosts 段添加主机。

### 4.2 `winps_host_test` — 连通性与身份验证

- **DSH 名**：`winps_host_test` / **MCP 名**：`winps_host_test`
- **参数**

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `host` | string | 否 | 配置里的 default | 目标主机名，取值必须来自 hosts_list；空 = 默认主机 |

- **返回 structuredContent**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `ok` | boolean | 四项探测全绿 |
| `whoami` | string | 当前账号，形如 DOMAIN\user |
| `computer` | string | 计算机名 |
| `powershell` | string | PowerShell 版本 |
| `os` | string | 操作系统 Caption |
| `boot_time` | string | 上次启动时间，ISO-8601 UTC |
| `ssh_target` | string | 实际用的 ssh 目标（只回显配置值，不拼接凭据） |
| `elapsed_ms` | integer | 建连与探测耗时 |
| 兜底 | 无 | 另带 3.2 的 stdout / stderr / output / exit_code / cwd / timeout / truncated 等字段，exit_code 为探测脚本退出码 |

- 失败（ok=false 或本机错误）时，文本给出最短可行动信息：ssh 不可达、认证失败，或目标不是 Windows（whoami 不含域分隔反斜杠，或 PowerShell 版本为空）。
- **Windows 适配**：onessh 用 `uptime`（POSIX 才有）。winps 用 whoami、$PSVersionTable 与 `Get-CimInstance Win32_OperatingSystem` 四项一次性取回，**只读**，不改远端状态。探测脚本必须走 EncodedCommand，避免远端 shell 解析。
- **边界**：不做写权限探测与提权状态探测；成功只证明能执行只读命令。

### 4.3 `winps_host_status` — 资源快照

- **DSH 名**：`winps_host_status` / **MCP 名**：`winps_host_status`
- **参数**：host，以及：

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `host` | string | 否 | 配置里的 default | 目标主机名；空 = 默认主机 |
| `fresh` | boolean | 否 | false | true = 现场采集（登录主机跑一次 CIM 查询，几十毫秒到数秒）；false = 读本机缓存的最近一次采样 |

- **返回 structuredContent**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `cpu_percent` | number | 各处理器 LoadPercentage 的平均值 |
| `mem_total_bytes` / `mem_free_bytes` | integer | 由 TotalVisibleMemorySize 与 FreePhysicalMemory 换算（乘 1024） |
| `boot_time` | string | ISO-8601 UTC |
| `ps_version` | string | PowerShell 版本 |
| `disks` | array | 每项含 mount（如 C:）、total_bytes、free_bytes，只取本地固定盘 |
| `sampled_at` | string | 这次数据**是什么时候采的**，ISO-8601 UTC，永不为 null（无缓存时会现场采样，写的就是本次时间） |
| `stale` | boolean | fresh=true 时为 false；fresh=false 且**命中缓存**时按缓存年龄判断（>60s 为 true）；fresh=false 但**没有缓存**、只能现场采样时为 true（表示「这份不是缓存」） |
| `cached` | boolean | 是否来自缓存。false 表示本次现场采集 |

- **Windows 适配**：onessh 读后台轮询采样（有常驻进程）；winps 是**无状态 CLI**，没有常驻守护，因此缓存只能是上一次调用顺手写下的那份，路径形如 `<tmp>/winps-status-<host-hash>.json`。fresh=false 且无缓存时自动降级为现场采集：`cached=false`、`stale=true`、`sampled_at` 写本次时间（语义是「不是缓存」，不是「缓存过期」），而不是报「主机未开监控」。
- **边界**：不返回进程列表，不返回网络吞吐（那属于 exec 的活）。

### 4.4 `winps_exec` — 执行 PowerShell（核心）

- **DSH 名**：`winps_exec`（弃用别名 `winps_run`）/ **MCP 名**：`winps_exec`
- **参数**

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `script` | string | **是** | 无 | PowerShell 源码，多行原样。不需要自己包 powershell.exe 命令，不需要转义。空串报错 |
| `host` | string | 否 | 默认主机 | 见 3.1 |
| `cwd` | string | 否 | 用户主目录 | 执行前切到该目录；不存在则本机侧报错，不静默回落 |
| `timeout` | integer | 否 | 300 | 见 3.1 |
| `lax` | boolean | 否 | false | false = 注入 `$ErrorActionPreference='Stop'`（遇到第一个非终止性错误即中止）；true = 保持远端默认，跑到底 |
| `max_lines` | integer | 否 | 200 | 返回行数上限，max=5000；超限截断并落 artifact |
| `tail` | boolean | 否 | false | true = 保留末尾 max_lines 行 |
| `ps` | string enum | 否 | auto | auto = 探测（有 pwsh 用 7，否则 5.1）；ps7 或 ps5 强制指定 |
| `raw` | boolean | 否 | false | true = 不注入 preamble 与退出码补丁（给需要完全裸执行的高级用法，此时 exit_code 只反映 ssh 层） |

- **返回 structuredContent**（对齐 onessh 的 exec 全套字段）

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `run_id` | string | 见 3.2 |
| `host` / `ps_exe` | string | 见 3.2 |
| `stdout` | string | 已做 CRLF 归一；截断时是截断后的片段 |
| `stderr` | string | **已解码**的可读文本（CLIXML 与 ANSI 已还原，ssh 噪声已剥） |
| `output` | string | stdout 加 stderr 段；两者都空时为空串 |
| `exit_code` | integer | 远端退出码；超时与进程异常为 -1 |
| `cwd` | string | 脚本**结束后**的远端工作目录。脚本中途 exit 或 raw=true 时可能为空，此时文本里注明 cwd 未知 |
| `timeout` | boolean | 见 3.2 |
| `truncated` | boolean | 见 3.3 |
| `artifact_id` | string（可选） | 见 3.3 |
| `total_lines` | integer | output（含 stderr 段）的总行数，截断前 |
| `total_bytes` / `stdout_bytes` / `stderr_bytes` | integer | UTF-8 字节数，截断前；后两项之和等于 total_bytes |
| `output_recorded` | boolean | artifact 是否成功落盘（无截断时为 true） |

- **Windows 适配**
  - onessh 把 command 交给远端 POSIX shell；winps 把 script 编成 UTF-16LE base64 走 EncodedCommand，因此**不存在双层转义**，这是本项目替代 onessh exec 的核心理由。
  - onessh 的 session 参数（持久 cwd 与环境）**没有对应物**：winps 是无状态 CLI，进程不常驻。替代方案是 cwd 入参加返回真实 cwd，让调用方自己串链；session_env 同理不做（见 6.2）。
  - 退出码补丁：preamble 末尾按 $LASTEXITCODE 回传真实退出码；raw=true 时跳过。
- **边界**：单次调用不超过 timeout（上限 600 秒），**不适合长任务**。需要跑久的一次性任务，本期用 exec 把工作托管给 Windows 计划任务（`Register-ScheduledTask`），详见 6.2 关于 job_* 的讨论。

### 4.5 `winps_file_read` — 读远端文本

- **DSH 名**：`winps_file_read` / **MCP 名**：`winps_file_read`
- **参数**

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `path` | string | **是** | 无 | 远端路径。支持盘符路径、正斜杠路径与 UNC 路径；不做波浪号展开（Windows 没有）；相对路径按用户主目录解析 |
| `host` | string | 否 | 默认 | 见 3.1 |
| `offset` | integer | 否 | 1 | 起始行号（**1 起**，与 onessh 一致）；小于 1 按 1 处理 |
| `limit` | integer | 否 | 500 | 返回行数，max=5000 |
| `timeout` | integer | 否 | 60 | 见 3.1；读文件不需要 300 秒 |

- **返回 structuredContent**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `content` | string | 带行号前缀（行号右对齐 5 位加竖线），行号从 offset 起 |
| `sha256` | string | 全文（不是片段）的小写 hex，供 file_write 开乐观锁 |
| `bytes` | integer | 文件字节数 |
| `total_lines` | integer | 全文行数 |
| `offset` / `limit` | integer | 回显实际生效值 |
| `has_more` | boolean | 是否还有未返回的行 |
| `encoding` | string | utf-8 或 utf-8-bom |

- **失败**：路径不存在、是目录、是二进制（含 NUL）、超过 4 MiB 时返回工具错误，文本指出具体原因与替代方案（目录用 file_list，二进制用 winps_get）。
- **Windows 适配**：onessh 走 SFTP 流式读；winps 在远端用 .NET 的 ReadAllText（UTF-8 无 BOM）读全文，按 CRLF 或 LF 切行，再用 Select-Object 取切片。全量读进内存是刻意的（4 MiB 上限保证可控），比 SFTP 分段简单，且能同时拿到 sha256 与总行数。
- **边界**：不给字节级 offset（不做二进制读）；本工具只读，不回写。

---

### 4.6 `winps_file_write` — 写远端文本

- **DSH 名**：`winps_file_write` / **MCP 名**：`winps_file_write`
- **参数**

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `path` | string | **是** | 无 | 远端目标路径。父目录不存在则报错（**不自动建目录**，避免把拼错的路径变成一堆垃圾目录） |
| `content` | string | 二选一 | 无 | 文件全文（UTF-8 无 BOM，LF 原样写入）。与 local 互斥 |
| `local` | string | 二选一 | 无 | 本机文件路径，等价于上传并整文件覆盖。与 content 互斥；大文件与二进制走这里 |
| `host` | string | 否 | 默认 | 见 3.1 |
| `mode` | string | 否 | 不设置 | 0600 或 0644 这类八进制串。Windows 没有 POSIX mode，映射为 ACL：0600 表示仅当前用户读写；其他值忽略但回显 mode_applied=false |
| `expected_sha256` | string | 否 | 无 | 乐观锁：写前读远端当前 sha256，不一致则拒绝写入（零写入），返回 conflict=true |
| `create_parents` | boolean | 否 | false | true = 补齐父目录 |
| `timeout` | integer | 否 | 300 | 见 3.1 |

- **返回 structuredContent**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `path` | string | 规范化后的远端绝对路径 |
| `bytes` | integer | 写入字节数 |
| `sha256` | string | 远端重算的 sha256（小写 hex） |
| `local_sha256` | string | 本机端计算的 sha256；content 模式下由本机对 content 求值 |
| `verified` | boolean | 两侧 sha256 是否一致 |
| `mode_applied` | boolean | 是否真正应用了 mode |
| `non_atomic` | boolean | 是否退化为先删后写（目标文件系统不支持覆盖式移动） |
| `conflict` | boolean | expected_sha256 不匹配时为 true，此时**未写入** |

- **失败**：哈希不一致、父目录缺失且未开 create_parents、目标被其他进程独占时返回工具错误，文本写明是哪一种。
- **Windows 适配**：onessh 通过 SFTP 写临时文件再改名（原子覆盖）。winps 拆三步：
  1. content 模式先写本机临时文件（local 模式直接用给定文件）；
  2. 用 scp 上传到远端临时区（用户主目录下的 winps-tmp，不用系统 TEMP，避免 ACL 抖动）；
  3. 远端用 Move-Item 覆盖式落到目标，随后重算 Get-FileHash 校验。

  这比 SFTP 多一次跳转，换来不依赖 Windows OpenSSH 的 sftp 子系统（部分加固镜像会关掉）。
- **边界**：不做局部改写（那是 file_edit 的活，本期不做，见 6.2）。写整文件是唯一形态。

### 4.7 `winps_file_list` — 列目录

- **DSH 名**：`winps_file_list` / **MCP 名**：`winps_file_list`
- **参数**

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `path` | string | 否 | 用户主目录 | 远端目录。不是目录则报错 |
| `host` | string | 否 | 默认 | 见 3.1 |
| `limit` | integer | 否 | 500 | 条目上限，max=1000；**超过即报错**（提示实际条数，让调用方收窄路径或提高上限），不做静默截断 |
| `timeout` | integer | 否 | 60 | 见 3.1 |

- **返回 structuredContent**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `path` | string | 规范化后的绝对路径 |
| `entries` | array | 每项含 name、bytes、mode、mtime、is_dir、link；目录在前，同类按名称排序；软链接的 link 为链接目标字符串，否则为空串 |
| `count` | integer | 条目数量 |
| `truncated` | boolean | 本期恒为 false（超限直接报错），保留字段以便二期改语义 |

- **Windows 适配**：`Get-ChildItem -Force` 只列一层，不递归。mode 是 drwx 或 -rw- 这类**伪 POSIX 串**，只为对齐 onessh 的字段形状：Windows 权限的真实来源是 ACL，需要真权限就在 exec 里跑 Get-Acl。mtime 用 UTC 的 ISO-8601 字符串（带 Z）。
- **边界**：不递归（递归在 exec 里跑 Get-ChildItem -Recurse）；不返回所有者与 ACL。

### 4.8 `winps_output_read` — 读截断的完整输出

- **DSH 名**：`winps_output_read` / **MCP 名**：`winps_output_read`
- **参数**

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `artifact_id` | string | **是** | 无 | exec 返回的那个 id。格式不符直接报错，不做模糊匹配 |
| `offset` | integer | 否 | 1 | 起始**行**号（1 起），对应 onessh 的序号语义 |
| `limit` | integer | 否 | 200 | 返回行数，max=5000 |
| `grep` | string | 否 | 无 | Go 正则，按行过滤，**先过滤再分页**；过滤后 total_lines 是命中的行数 |

- **返回 structuredContent**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `content` | string | 带原始行号前缀的片段 |
| `total_lines` | integer | 过滤后的总行数 |
| `offset` / `limit` | integer | 回显实际生效值 |
| `has_more` | boolean | 是否还有下一页 |
| `expired` | boolean | artifact 不存在或超过 7 天时为 true，同时是工具错误，提示重新执行命令 |

- **Windows 适配**：纯本机实现（读 `<tmp>/winps-artifacts/<id>.txt`），与 onessh 的 artifact 目录不同但字段一致。**不做远端重跑**：不可重复的命令不能靠重跑恢复。
- **边界**：只读 artifact，不读任意本机文件；artifact_id 做路径校验，防目录穿越。

### 4.9 `winps_put` — 上传本机文件

- **DSH 名**：`winps_put` / **MCP 名**：`winps_put`（既有工具，保留）
- **参数**

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `local` | string | **是** | 无 | 本机文件路径，必须是文件 |
| `remote` | string | **是** | 无 | 远端目标。**是目录则落到目录加原文件名**（已实现的便利行为，写进契约固定下来） |
| `host` | string | 否 | 默认 | 见 3.1 |
| `timeout` | integer | 否 | 300 | 见 3.1 |

- **返回 structuredContent**：path（最终路径）、bytes、verified（**大小**校验，不是哈希）、local。失败即工具错误。
- **Windows 适配**：onessh 用 file_transfer 在网关内流式复制（两端都是 ssh 凭据）；winps 走 scp 到远端临时区，再由远端 PowerShell 覆盖式移动落到目标。**不做跨主机复制**（本期不做，见 6.2）。
- **边界**：只校验大小；需要哈希用 winps_file_write（它算 sha256）。

### 4.10 `winps_get` — 下载远端文件

- **DSH 名**：`winps_get` / **MCP 名**：`winps_get`（既有工具，保留）
- **参数**

| 名字 | 类型 | 必填 | 默认 | 语义与边界 |
| --- | --- | --- | --- | --- |
| `remote` | string | **是** | 无 | 远端文件路径。必须是文件，不是目录 |
| `local` | string | **是** | 无 | 本机落地路径；可为已存在的目录，此时用远端原文件名 |
| `host` | string | 否 | 默认 | 见 3.1 |
| `timeout` | integer | 否 | 300 | 见 3.1 |

- **返回 structuredContent**：path、bytes、verified（大小校验）
- **Windows 适配**：先远端复制到临时区（避免 scp 直接读被独占锁定的文件），再 scp 拉回；远端临时副本用完即删，失败也不留残留。
- **边界**：不校验哈希（大文件哈希成本高，下载后可本机自算）；不支持目录递归下载。

---

## 5. Windows 适配差异总表

| 能力 | OneSSH（POSIX 网关） | winps（Windows 目标） | 契约要求 |
| --- | --- | --- | --- |
| 命令执行 | 远端 POSIX shell，调用方负责转义 | UTF-16LE base64 走 EncodedCommand，**零转义** | 脚本原文进、原文执行；不注入 shell 包装 |
| 退出码 | shell 的退出状态 | preamble 末尾按 $LASTEXITCODE 回传；raw=true 关闭 | exit_code 必须是远端真实码，不是 ssh 的 |
| stderr | 直接是文本 | 非 tty 下是 CLIXML | 必须解码后再给调用方 |
| 长脚本 | 无上限 | EncodedCommand 约 8 KB 上限 | 不超过 2800 个 UTF-16 单元直传，超出落远端 .ps1 |
| session 与 session_env | 网关侧持久会话（常驻） | 无对应物（无状态 CLI） | 用 cwd 入参加返回真实 cwd 替代；session_env 本期不做 |
| job_start / job_status / job_logs / job_kill / job_list | Linux 的会话分离工具加 nohup 加重定向日志 | **这些 Linux 工具在 Windows 上不存在** | 本期不做；二期设计见 6.2 对应行 |
| file_read / file_write | SFTP 子系统 | scp 加远端覆盖式移动，或 .NET 文件 API | 写必须「临时文件 → 覆盖式移动」，并回 sha256 与 verified |
| file_list | SFTP 列目录 | `Get-ChildItem -Force` | 伪 POSIX mode，真实权限走 exec 加 Get-Acl |
| file_edit | 远端精确替换加乐观锁 | **本期不做**：需要「读全文 → 替换 → 写回」三步与编码、行尾策略一致化 | 用 file_read（拿 sha256）加 file_write（带 expected_sha256）手动达成 |
| find | 远端 fd | **本期不做**：Get-ChildItem -Recurse -Filter 没有 fd 的忽略规则与 .gitignore 语义 | 用 exec 跑 Get-ChildItem -Recurse -Filter |
| grep | 远端 ripgrep | **本期不做**：Select-String 慢，且语义受编码与 -SimpleMatch 影响 | 用 exec 跑 Select-String（带 -Path、-Pattern、-Context） |
| exec_many | 多主机并发 | **本期不做**：真实场景里 Windows 主机多为 1 到 3 台 | 串行调 winps_exec |
| file_transfer | 网关两端凭据直连 | **本期不做**：需要网关侧保存两个凭据，超出本 CLI 的定位 | 先 get 到本机再 put |
| host_status 采样 | 后台轮询守护进程 | 无常驻进程 | fresh 参数加上次调用顺手写的缓存（带 stale 标注） |
| 二进制与编码 | 透明 | UTF-8 默认，NUL 视为二进制 | 回显 encoding；二进制改走 get |

---

## 6. 边界

### 6.1 最小集（必须实现，本期验收范围）

10 个工具，缺一不可：

| # | 工具 | 为什么必须在最小集 |
| --- | --- | --- |
| 1 | `winps_hosts_list` | 一切调用的入口，也是 agent 选主机的唯一依据 |
| 2 | `winps_host_test` | 出错时第一件事就是验证连通性；没有它排障只能盲试 exec |
| 3 | `winps_host_status` | 主机慢这类问题的主要线索（CPU、内存、磁盘） |
| 4 | `winps_exec` | 核心能力，覆盖其余大部分场景 |
| 5 | `winps_file_read` | 读配置、日志、脚本，且提供 sha256 给写操作开锁 |
| 6 | `winps_file_write` | 改配置与部署的前提；带哈希校验避免半截文件 |
| 7 | `winps_file_list` | 定位路径（Windows 路径大小写不敏感、盘符多，盲猜代价高） |
| 8 | `winps_output_read` | 没有它，exec 的截断就是数据丢失 |
| 9 | `winps_put` | 二进制与大文件上传；file_write 的 content 是字符串，覆盖不了 zip 与 exe |
| 10 | `winps_get` | 同上，且是先把日志取回本机再分析的唯一通道 |

> 相对任务书建议的 8 项，多出 put 与 get：它们是插件**已经在用**的能力，砍掉属于功能回退而不是收窄范围；
> 且第 9、10 项没有替代物（file_write 只能写文本内容，不能传二进制）。

### 6.2 本期不做（每项都写出替代路径，避免临时用 exec 顶着变成永久债）

| 不做 | 理由 | 本期替代 | 二期设计要点 |
| --- | --- | --- | --- |
| job_start / job_status / job_logs / job_kill / job_list | Windows 没有对应的会话分离工具；可靠的后台任务需要作业记录、日志重定向与存活判定，是独立工作量 | 长任务用 exec 把工作托管给计划任务：用 Register-ScheduledTask 建一次性任务，再用 exec 轮询 Get-ScheduledTaskInfo | 用 `Start-Process -PassThru -WindowStyle Hidden -RedirectStandardOutput <log> -RedirectStandardError <errlog>` 拿进程 id 写 `<tmp>/winps-jobs/<id>.json`；存活判定用 `Get-Process -Id`；强制收尾用 `Stop-Process -Id -Force`；日志用 `Get-Content -Tail` 增量读 |
| file_edit | 需要统一编码、行尾与乐观锁策略，成本高于收益（file_read 加 file_write 已能达成） | file_read 取 sha256，本机替换，再用 file_write 带 expected_sha256 | 远端读全文，做匹配唯一性检查，再原子回写 |
| grep 与 find | 无 ripgrep 与 fd；Select-String 的性能与语义（编码、-SimpleMatch）都需要专门调优 | 在 exec 里直接跑 Select-String 或 Get-ChildItem -Recurse -Filter | 可选路径：把 ripgrep 自举到远端临时目录的 tools 子目录 |
| exec_many | 真实 Windows 主机数通常是个位数，串行足够 | 多次调用 winps_exec | 并发 worker pool，上限 16 |
| file_transfer | 需要网关侧持有两端凭据，超出本机 CLI 的定位 | winps_get 到本机，再 winps_put 上去 | 中间落地目录与断点续传 |
| session_env | 无持久会话 | 在 script 里显式设置环境变量 | 与 job_* 一起做（作业记录里顺带存 env） |
| 递归目录下载与目录上传 | 需要压缩打包与路径穿越防护 | 在 exec 里 Compress-Archive，再 winps_get | zip 通道加白名单校验 |

### 6.3 禁止扩展的红线（本契约生效期间）

- 不新增主机管理类工具（创建、修改、删除主机配置）：主机参数属于部署方，CLI 不改远端配置，也不做密钥管理。
- 不在工具参数里内联密码、私钥、token；认证完全交给 ssh（BatchMode）。
- 不做远端安装依赖的隐式行为（不静默下载 ripgrep、fd 或 helper）。
- 除工具名本身表示写语义（exec、file_write、put、get 的远端临时副本）之外，任何工具都不改远端状态。

---

## 7. 与既有实现的差异 / 改写点（历史记录：已全部落地）

> **状态：本节是历史记录。** 下表列的 R1–R12 已在实现中全部落地（t2 完成 Go 侧、t5 修完 D1–D3、t3 完成插件与 MCP）。
> 表中的「位置」列引用的是**当时的两份草稿** `go/cmd/winps/tool1.txt` / `tool2.txt` —— 这两份草稿已经删除，
> 内容合并进 `go/cmd/winps/tool.go`；对应符号如今是：`payload()` → `runOutcome.payload()`、
> `headLines` → `headLines`/`tailLines`、`toolFileWrite` → `toolFileWrite`、`fileListScript`/`fileReadScript` 同名、
> `splitMeta` 同名（在 main.go）。改代码时以当前源码为准，不要按「草稿」去找文件。

下表保留原样作为决策依据（说明当初为什么这么改），**未列出的部分视为与契约一致。**

| 编号 | 位置 | 问题 | 改成 |
| --- | --- | --- | --- |
| R1 | tool1.txt 的 `payload()` | timeout 硬编码为 false；实际超时在 t.exec 里直接走致命退出，调用方拿不到结构化结果 | runToolScript 捕获超时错误，置 timeout=true 与 exit_code=-1，**不致命退出**；payload 用真实值 |
| R2 | tool1.txt 的 `payload()` | 总行数把 stdout 与 stderr 的行数相加，与 output 里的 stderr 分段行重复计数 | total_lines 改为 output（含 stderr 段）的行数 |
| R3 | tool1.txt 的 `payload()` | 缺 output_recorded | 落盘成功或无截断时为 true，落盘失败为 false |
| R4 | tool1.txt 的 `payload()` | 缺 run_id、host、ps_exe | 由 target 与 artifact id 补齐（artifact 文件名改用 run_id） |
| R5 | tool2.txt 的 `toolFileWrite` | 只接受本地路径上传，与 onessh 的 file_write 语义（content 入参）不一致 | 增加 content 模式（先写本机临时文件再上传），与 local 互斥；补 expected_sha256、create_parents、mode、conflict、mode_applied、non_atomic |
| R6 | tool1.txt 的 `headLines` | 只支持保留开头，没有 tail 能力 | 增加 tail=true 保留末尾；artifact 仍存全文 |
| R7 | tool2.txt 的 `fileListScript` | 没实现 limit 与超限报错（README 承诺了 500 上限） | 传入 limit，条目数超限时报错，错误信息带实际条数 |
| R8 | tool2.txt 的 `fileReadScript` | 没有 has_more、没有 encoding，BOM 未单独标注 | 补三个字段；有 BOM 时剥离并标 utf-8-bom |
| R9 | main.go 的 `main()` | **没有 tool 子命令分支**，插件与 MCP 只能调人用 CLI 或 put 与 get，拿不到 JSON | 新增 `winps tool <verb> --json`，verb 取 10 个工具名（去掉 winps_ 前缀）；缺 --json 时输出人类可读文本 |
| R10 | index.js | 只注册 4 个工具，且 winps_run 的参数名是 command | 注册 10 个工具（winps_run 与 winps_hosts 作弃用别名），winps_run 的 command 映射到 winps_exec 的 script |
| R11 | mcp.go | tools/list 只回 4 个工具；调用结果只有纯文本 content，没有 structuredContent | 回 10 个工具；tools/call 的结果同时给 content 文本与 structuredContent |
| R12 | tool1.txt 的 `splitMeta` | 脚本以 exit 结尾时 meta 不输出，cwd 为空且无标注 | 契约层处理：cwd 为空时文本注明 cwd 未知（脚本提前退出或 raw=true），不猜测 |

**保留不变**（草稿已正确，不要动）：
`__WINPS_META__` 用 LastIndex 剥离（用户输出里出现同名前缀不会误切）、
psQuote 的单引号双写、decodeStderr 的 CLIXML 还原、putFile 的先 scp 到临时区再覆盖式移动两步法、
fileReadScript 的切片方式与行号右对齐 5 位格式。

---

## 8. 验收自检

- [x] 10 个纳入工具都有：DSH 名与 MCP 名、参数表（名字、类型、必填、默认、语义与边界）、返回字段表、Windows 适配说明
- [x] 返回字段命名与 onessh 对齐（stdout、stderr、output、exit_code、cwd、timeout、truncated、artifact_id、total_lines、total_bytes、stdout_bytes、stderr_bytes）
- [x] 命名可共存：winps_ 前缀加 onessh 动词，无重名
- [x] 最小集与本期不做的边界明确，每个不做的项都给了本期替代与二期要点
- [x] 无真实主机名、IP、用户名、token（示例一律 HOST_A、HOST_B、C:\path、%USERPROFILE%）
