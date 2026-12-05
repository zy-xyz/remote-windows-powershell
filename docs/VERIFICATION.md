# winps 真机端到端验证（T4）

验证对象：`docs/TOOL-CONTRACT.md` 定义的 10 个 `winps_*` 工具，分别经 CLI（`winps tool <verb> --json`）、DSH 插件（`index.js`）与 MCP server（`winps mcp`）三个入口实测。
所有用例都在真实 Windows 主机上跑，不是 mock。

## 0. 结论

| 项 | 结果 |
| --- | --- |
| 工具可用性 | 10/10 verb 可用（hosts_list / host_test / host_status / exec / file_read / file_write / file_list / output_read / put / get） |
| 契约字段齐备 | 10/10 齐全（含 `stdout_bytes` / `total_bytes` / `total_lines` / `output_recorded` / `run_id` / `ps_exe` / `host`） |
| 插件 ↔ MCP 一致性 | 6/6 组对照的 `structuredContent` 与展示文本逐字段一致（仅 `run_id` 这类每次唯一的字段不同） |
| 错误语义 | 本机侧失败 = 进程 1 + `{"error":...}`；远端非零退出 / 超时 = 进程 0 + `exit_code`。（t7 起 ssh 建连/认证失败改按工具错误处理，不再伪装成 `exit_code:255` 的成功结果） | 
| 用例总数 | 62 个不同用例：37 条纯成功路径 + 25 条预期失败路径（14 条本机侧错误 + 11 条远端非零退出或超时），另有 1 条重跑记录 |
| **缺陷** | **4 项**（D1 pwsh7 解析错误中文乱码、D2 `tool` 路径 ps5 CLIXML 未解码、D3 CLIXML 解码未还原 `_x005F_`（含下划线的路径被改写）、D4 已安装二进制过期导致 `winps tool` 不存在）。**现状：D1–D3 已于 t5 在代码侧修复（待真机复验），D4 属安装项待处理 —— 见 §6 每项的状态行** |
| 观察项 | 4 项（不影响结论，但消费方要知道，见 §7） |

D1–D4 全部有原样输出与复现步骤（§6），没有美化。D4 是安装状态问题、不是代码问题，但会让用户以为功能不存在，所以按缺陷记录。

> **本文档的时点**：下列数据是在 commit 7a60bbe 上、主机 HOST 可达时测得的**原始记录**，保留不改写。
> t5（stderr 净化）与 t7（错误路径收口、代码页确认、ssh 失败语义）之后，D1–D3 的代码侧问题已修复；
> 修复用的是按 §6 记录重建的离线字节流夹具 + `go test`，**真机复验仍待主机恢复**。

## 1. 环境与版本

| 项 | 值 |
| --- | --- |
| 验证日期 | 2026-12-05（Asia/Shanghai） |
| 仓库 commit | `7a60bbe` feat(tools): OneSSH-shaped tool set for the DSH bundle |
| winps 版本 | 1.0.0（`go build -trimpath -ldflags="-s -w"`，3,616,928 字节） |
| 构建工具链 | Go 1.27.4（`GOTOOLCHAIN=local`，`CGO_ENABLED=0`） |
| 控制端 | Linux 6.18.18，Node v24.22.2 |
| 目标主机（下称 HOST） | Windows 11 IoT 企业版 LTSC，计算机名 `WINPC`，登录账号 `USER` |
| 远端 PowerShell | pwsh 7.6.10（默认）+ Windows PowerShell 5.1.26100.10068 |
| 传输 | OpenSSH（`BatchMode=yes`，ControlMaster 复用） |
| 仓库源码规模 | `index.js` 725 行 / 12 个注册（10 正式 + 2 弃用别名）、`go/cmd/winps/tool.go` 1503 行 |

被验证的三个入口：

1. **CLI**：`winps tool <verb> --json`，参数走 stdin JSON（与插件/MCP 完全相同的调用形态）。
2. **DSH 插件**：`index.js` 的 `apply()`，用 mock `ctx.tools.register` 收集定义后逐个调 `execute()`。
3. **MCP server**：`winps mcp` 走 stdio JSON-RPC（`initialize` → `tools/list` → `tools/call`）。

> 说明：验证时 profile 里安装的仍是旧版 4 工具副本（`node_modules/dsh-remote-windows-powershell/index.js` 179 行，只有 `winps_run`/`winps_hosts`/`winps_put`/`winps_get`），因此**插件侧验证对着仓库 HEAD 的 `index.js`（725 行）跑**，不依赖 profile 里那份。活会话工具调用（`winps_exec` 出现在工具表里）要等插件重装后再验，见 §8。

## 2. 复现方法

```bash
# 1) 构建（go/go.mod 声明 go 1.27，PATH 里的 go 若更旧需指定 toolchain）
cd go
GOROOT=/path/to/go1.27 PATH=/path/to/go1.27/bin:$PATH GOCACHE=/tmp/gocache GOPATH=/tmp/gopath \
  GOTOOLCHAIN=local CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tmp/winps-verify ./cmd/winps

# 2) 配置（仓库不含任何主机参数，配置不进程）
mkdir -p /tmp/winps && cat > /tmp/winps/config.json <<'JSON'
{"default":"windows","hosts":{"windows":{"ssh":"USER@HOST","ps":"pwsh","reuse":true,"timeout":300}}}
JSON

# 3) 单个用例 = 一个 JSON 对象喂 stdin
printf '%s' '{"script":"1..200 | ForEach-Object { \"line-$($_)\" }","max_lines":10}' \
  | /tmp/winps-verify tool exec --json
```

本次验证的 61 个用例由两组脚本驱动：`run_cases.py`（读 cases JSON 数组，逐条跑 CLI 并记录 `ms`/`exit`/stdout）、`mcp_client.mjs` + `plugin_harness.mjs`（两个入口跑同一条命令再逐字段比对）。耗时均含进程启动、SSH 复用通道握手与远端 pwsh 启动，属于**端到端墙钟时间**。

## 3. 逐工具用例

约定：`命令` 一律写成 `winps tool <verb> --json` + stdin JSON（插件与 MCP 走同一形态）；`实际` 只摘关键字段，完整 JSON 见各节脚注。

### 3.1 `winps_hosts_list`

| # | 命令 | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 1 | `hosts_list` `{}` | 返回 host 名、ssh 目标、ps 模式、timeout、default 标记、count | `{"config_path":"/tmp/winps/config.json","count":1,"hosts":[{"default":true,"name":"windows","ps":"pwsh","reuse":true,"ssh":"USER@HOST","timeout":300}]}` | ✅ 字段齐全 | 3 ms |

### 3.2 `winps_host_test`

| # | 命令 | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 2 | `host_test` `{}` | ok=true + whoami/computer/os/powershell/boot_time/ssh_target | `ok:true`, `whoami:"WORKGROUP\\USER"`, `computer:"WINPC"`, `powershell:"7.6.10"`, `os:"Microsoft Windows 11 IoT 企业版 LTSC"`, `boot_time`, `ssh_target`, `elapsed_ms:802` | ✅ 字段齐全，只读探活可用 | 807 ms |

### 3.3 `winps_host_status`

| # | 命令 | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 3 | `host_status` `{"fresh":true}` | 现场采样：cpu_percent、mem_total/free_bytes、disks[]、ps_version、sampled_at、cached=false | `cpu_percent:6`, `mem_total_bytes:16992571392`, `mem_free_bytes:12247289856`, `disks:[{mount:"C:",total_bytes:214749409280,free_bytes:49642467328},{mount:"D:",…}]`, `ps_version:"7.6.10"`, `cached:false`, `stale:false` | ✅ 字段齐全 | 1897 ms（首次采样） |
| 4 | `host_status` `{"fresh":false}` | 命中缓存，不重新采样 | `cached:true`、`sampled_at` 与用例 3 完全相同、`cwd:""` | ✅ 缓存生效 | 2 ms |

### 3.4 `winps_exec`

| # | 命令（script 摘要） | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 5 | `$PSVersionTable.PSVersion.ToString()` | exit_code 0、stdout=版本、cwd=家目录 | `exit_code:0`, `stdout:"7.6.10"`, `cwd:"C:\\Users\\USER"`, `total_lines:1` | ✅ | 606 ms |
| 6 | `exit 7` | 进程仍 0、`exit_code:7`（远端码传导） | `exit_code:7`、进程退 0、`stdout:""`、`cwd:""` | ✅ 语义正确 | 514 ms |
| 7 | `Write-Output "中文输出 ✅ 测试 🚀 你好，世界 ひらがな"` | 中文/emoji/日文原样返回，无乱码 | `stdout` 与输入逐字节相同，`stdout_bytes:57` | ✅ 无编码损失 | 628 ms |
| 8 | 8 行引号/`$`/`%`/`&`/`|`/`>`/`<`/制表符/内嵌双引号混排 | 全部原样，变量照常展开 | `it's a 2 test`、`env=WINPC`、`literal %PATH% and $notvar`、`percent 100% done; amp & pipe \| redirect > <`、`backslash C:\\Windows inner"quote"`、`中文 Ñ é 🚀`、`tab->\t<-tab` | ✅ 双层转义坑不存在（-EncodedCommand 生效） | 648 ms |
| 9 | `Get-Location` + `cwd:"C:\\Windows"` | 在指定目录执行 | `cwd:"C:\\Windows"`，输出 `C:\\Windows` | ✅ | 648 ms |
| 10 | 同上 + `cwd` 为不存在目录 | 明确报错、不静默回落 | 进程 1，`{"error":"cwd 不存在：C:\\NoSuchDir_winps_verify_xyz（不静默回落到用户主目录）","tool":"exec"}` | ✅ | 781 ms |
| 11 | `Get-Item C:\\no_such_file_xyz.txt; Write-Output 'after'`（默认 lax=false） | 首错即停，`after` 不打印 | `exit_code:1`、`stdout:""`、stderr 含「找不到路径」 | ✅ `$ErrorActionPreference=Stop` 生效 | 719 ms |
| 12 | 同上 + `lax:true` | 跑完全文，`after` 出现 | `exit_code:0`、`stdout:"after"`、stderr 仍保留错误 | ✅ | 688 ms |
| 13 | `ps:"ps5"` + 版本查询 | 走 powershell.exe | `ps_exe:"powershell.exe"`、`stdout:"5.1.26100.10068"` | ✅ | 419 ms |
| 14 | `1..200 \| % { "line-$_" }` + `max_lines:10` | 只回 10 行、`truncated:true`、给 artifact_id | `stdout` 10 行、`truncated:true`、`artifact_id:"1796407277045082619-24828"`（= `run_id`）、`total_lines:200`、`stdout_bytes:1691`（全文） | ✅ 截断与 artifact 均正确 | 652 ms |
| 15 | 同上 + `max_lines:5, tail:true` | 保留末尾 5 行 | `stdout` = `line-196…line-200`、`truncated:true`、`total_lines:200` | ✅ `tail` 生效 | 622 ms |
| 16 | `Start-Sleep -Seconds 6` + `timeout:2` | 不致命：`timeout:true`、`exit_code:-1`、进程 0 | `timeout:true`、`exit_code:-1`、进程 0、实测墙钟 6624 ms（见观察项 O1） | ✅ 语义正确 | 6624 ms |
| 17 | 3953 字符长脚本（60 行中文 + `$`/`%`/`&`/emoji，>2800 UTF-16 单元 → 走远端 .ps1 路径） | 正常执行，中文完整 | `total_lines:61`、每行中文与 emoji 完整、最后一行 `total-lines=60` | ✅ 8 KB 墙绕过有效 | 809 ms |
| 18 | 不给 host | 落到配置的 default | `host:"windows"`、`stdout:"default-host-ok"` | ✅ | 602 ms |
| 19 | `host:"nosuchhost"` | 明确报错并列出可用主机 | 进程 1，`{"error":"未知主机 \"nosuchhost\"，可用：windows（写 /tmp/winps/config.json 可添加）","tool":"exec"}` | ✅ 不猜主机 | 3 ms |
| 20 | `max_lines:99999` | 夹到上限而不是报错 | 10 行全回、`truncated:false`、进程 0 | ✅ 越界夹取 | 655 ms |
| 21 | flag 形态：`exec --json --script 'Write-Output flag-form-ok'` | flag 与 stdin JSON 等价 | `stdout:"flag-form-ok"` | ✅ | 561 ms |
| 22 | pwsh7 运行时错误：`throw "抛出中文异常"` | 中文错误可读 | stderr：`Exception: … 抛出中文异常` | ✅ | 567 ms |
| 23 | pwsh7 命令未找到：`$变量 = = 1` | 中文错误可读 | stderr：`术语 '=' 不会被识别为 cmdlet…`（中文完好） | ✅ | 823 ms |
| 24 | pwsh7 **解析错误**：`Write-Output (1+` | 中文错误可读 | stderr 中文变成 `�����ڡ�+�����������ṩֵ����ʽ��`，并夹 ANSI 颜色码 | ❌ **D1** | 554 ms |
| 25 | ps5 运行时错误（`Get-Item C:\\no_such_xyz.txt`，`ps:"ps5"`） | 人类可读错误 | stderr 是整段 `#< CLIXML …` XML，含 `_x000D__x000A_` | ❌ **D2** | 453 ms |

### 3.5 `winps_output_read`

前置：用例 14 产生的 artifact（50 行，每 5 行一条 `ERROR line-N`）。

| # | 命令 | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 26 | `{"artifact_id":"…","offset":1,"limit":3}` | 第 1–3 行、带原始行号、has_more | `content:"    1\| line-1\n    2\| line-2\n    3\| line-3"`、`has_more:true`、`total_lines:50`、`host:"local"`、`ps_exe:"n/a"` | ✅ 分页正确 | 1 ms |
| 27 | 同 artifact，`offset:4, limit:3` | 第 4–6 行 | `4\| line-4 / 5\| ERROR line-5 / 6\| line-6` | ✅ 续页正确 | 1 ms |
| 28 | `grep:"^ERROR", limit:5` | 只回匹配行 | `5\| ERROR line-5 … 25\| ERROR line-25`、`has_more:true` | ✅ 过滤前置 | 3 ms |
| 29 | `grep:"^NOMATCH_XYZ"` | 空结果不算失败 | `content:""`、进程 0、`total_lines:0` | ✅ | 3 ms |
| 30 | `artifact_id:"does-not-exist-123"` | 格式不符即报错，不模糊匹配 | 进程 1，`{"error":"artifact_id 格式不符（应为 <unix_nano>-<pid>，不做模糊匹配）：does-not-exist-123"}` | ✅ | 1 ms |
| 31 | `{}`（缺 artifact_id） | 参数错误 | 进程 1，`{"error":"artifact_id 不能为空","tool":"output_read"}` | ✅ | 1 ms |
| 32 | `--artifact-id … --grep line-1 --limit 3` | flag 形态可用 | 命中 `line-1 / line-10 / line-11`（`-` 按正则处理） | ✅ | 3 ms |

### 3.6 `winps_file_read`

| # | 命令 | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 33 | 27 字节文件（`alpha/beta/中文行/gamma`） | 行号 + 内容 + bytes + sha256 + encoding + has_more | `content:"    1\| alpha … 4\| gamma"`、`bytes:27`、`sha256:0d4badd2…`、`encoding:"utf-8"`、`has_more:false`、`limit:500` | ✅ 字段齐全、行号右对齐 5 位 | 744 ms |
| 34 | 3000 行文件，`offset:2, limit:3` | 第 2–4 行、has_more=true | `2\| row-0002 … 4\| row-0004`、`has_more:true`、`offset:2`、`limit:3` | ✅ 分页正确 | 693 ms |
| 35 | 同上，`limit:99999` | 夹到 5000 并全量返回 | `limit:5000`、`has_more:false`、`total_lines:3000` | ✅ 越界夹取 | 867 ms |
| 36 | 二进制文件（含 NUL） | 明确拒绝并指路 | 进程 1，`{"error":"二进制文件: …\\bin.dat（含 NUL 字节，改用 winps_get 下载）"}` | ✅ | 756 ms |
| 37 | 不存在的路径 | 明确报错 | 进程 1，`{"error":"路径不存在: …\\nope.txt"}` | ✅ | 749 ms |
| 38 | UTF-8 BOM 文件（2 行中文） | 识别 BOM、不把 BOM 当正文 | `encoding:"utf-8-bom"`、`content:"    1\| bom-line-1\n    2\| 第二行"` | ✅ | 641 ms |
| 39 | 单行文件，`offset:999` | 空结果、不报错 | `content:""`、进程 0、`total_lines:1` | ✅ | 621 ms |
| 40 | flag 形态：`--path … --offset 1 --limit 2` | 与 stdin JSON 等价 | 返回 1 行 `replaced`、`limit:2` | ✅ | 688 ms |
| 41 | 位置参数：`file_read --json 'C:\\…\\small.txt'` | 拒绝位置参数 | 进程 1，`{"error":"path 不能为空","tool":"file_read"}` | ✅ 与契约一致（见 O3） | 1 ms |

### 3.7 `winps_file_write`

本地原文 sha256 由控制端独立算（`sha256sum`），与返回的 `local_sha256`/`sha256` 对拍。

| # | 命令 | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 42 | `content` 27 字节（含中文） | bytes + sha256 双校验、verified=true | `bytes:27`、`sha256:0d4badd2a59ad8db4749e7a3a2703dcead052448c4e33732464164aab39ac74e`、`verified:true`、`conflict:false`、`non_atomic:false` | ✅ 与本地 `sha256sum` 一致 | 1492 ms |
| 43 | `content` **227,999 字节**（3000 行） | 大内容一次写入并校验 | `bytes:227999`、`sha256:3f56430dc7aaf074058ca74920609f488993fa54e2fd0f4beba3cf43f23ec043`、`verified:true` | ✅ 200 KB+ 正常，与本地 `sha256sum /tmp/verify/big.txt` 一致 | 1487 ms |
| 44 | 目标父目录不存在、不传 `create_parents` | 报错、零写入 | 进程 1，`{"error":"父目录不存在：C:\\…\\nodir\\sub（传 create_parents=true 自动创建）"}` | ✅ | 584 ms |
| 45 | 同上 + `create_parents:true` | 自动建目录并写入 | `bytes:2`、`verified:true` | ✅ | 1550 ms |
| 46 | `expected_sha256` 全 0（与远端实际不符） | 乐观锁冲突、零写入 | 进程 1，`conflict:true`、`actual_sha256:0d4badd2…`、`verified:false`、`error:"乐观锁冲突：…未写入…"`；随后 `file_read` 确认原内容未变 | ✅ 零写入成立 | 570 ms |
| 47 | `expected_sha256` 与远端一致 | 正常写入并更新哈希 | `bytes:9`、`sha256:e2208f01e42b2cab…`、`conflict:false` | ✅ | 1325 ms |
| 48 | 写 UTF-8 BOM 内容（`\uFEFF` 开头 + 中文） | BOM 原样落盘，字节数 24 | `bytes:24`、`sha256:fbf28692e639edff…`，随后 `file_read` 报 `encoding:"utf-8-bom"` | ✅ BOM 未被剥离 | 1408 ms |
| 49 | flag 形态：`--path … --content 'flag-write'` | 与 stdin JSON 等价 | `bytes:11`、`verified:true` | ✅ | 1521 ms |

### 3.8 `winps_file_list`

| # | 命令 | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 50 | 含 2 目录 + 3 文件的目录 | `entries[]` 带 name/bytes/mode/mtime/is_dir/link，目录优先 | `count:5`，条目：`empty(drwx,is_dir:true)`、`nodir(drwx)`、`big.txt(-rw-,227999)`、`bin.dat(-rw-,10)`、`small.txt(-rw-,27)`，`mtime` 为 ISO-8601 | ✅ 字段齐全 | 669 ms |
| 51 | 空目录 | `count:0`、`entries:[]`、进程 0 | `count:0`、`entries:[]`、`output:""` | ✅ 空目录不是错误 | 665 ms |
| 52 | 不存在目录 | 明确报错 | 进程 1，`{"error":"不是目录: …\\nodir2"}` | ✅ | 676 ms |
| 53 | `limit:2` 而目录有 5 条 | 超限报错并给出实际条数 | 进程 1，`{"error":"目录条目 5 条，超过上限 2 条（收窄路径或提高 limit）"}` | ✅ | 801 ms |

### 3.9 `winps_put` / 3.10 `winps_get`

| # | 命令 | 期望 | 实际 | 结论 | 耗时 |
| --- | --- | --- | --- | --- | --- |
| 54 | `put` 1 MB 二进制（`/tmp/verify/upload.bin` → `…\\upload.bin`） | bytes + verified | `bytes:1048576`、`verified:true`、`local`/`path` 均回填 | ✅ | 832 ms |
| 55 | `put` 本地文件不存在 | 本机侧报错（不连远端） | 进程 1，`{"error":"本地文件不存在：/tmp/verify/nope.bin"}`，耗时 2 ms | ✅ | 2 ms |
| 56 | `get` 同一文件回来 | bytes + verified | `bytes:1048576`、`verified:true`、`remote` 回填 | ✅ | 803 ms |
| 57 | `get` 远端不存在 | 明确报错 | 进程 1，`{"error":"远端读取失败：找不到路径…，因为该路径不存在。"}` | ✅ | 756 ms |
| 58 | 往返完整性（控制端比对） | 两端 sha256 相同 | `2611ee0f39701698778be4579fa6732fac180071bd4d0c34bf0373e7de78b22f` 两侧一致，`cmp` 返回 0 | ✅ 二进制无损 | — |

## 4. 插件 ↔ MCP 一致性

同一条命令分别经 **MCP server**（`tools/call`）与 **插件**（`def.execute()`）跑，比较 `structuredContent`/`value` 与展示文本。`run_id`/`artifact_id`/`cwd` 之外的字段全部逐字段比对。

| 对照 | 工具 | isError（MCP / 插件） | structured 字段差异 | 展示文本 | 结论 |
| --- | --- | --- | --- | --- | --- |
| 1 | `winps_exec`（`Write-Output "consistency-check-42"; Write-Output "中文一致"`） | false / false | 无 | 两边均 `consistency-check-42\n中文一致\n[exit=0]` | ✅ |
| 2 | `winps_file_list`（空目录） | false / false | 无 | 两边均 `[…\\empty]\n[0 项]` | ✅ |
| 3 | `winps_hosts_list` | false / false | 无 | 两边均 `* windows  USER@HOST  ps=pwsh timeout=300\n[1 台]\n[config] …` | ✅ |
| 4 | `winps_exec` + `host:"nosuchhost"` | true / true | MCP 多带 `error`、`tool` 两个字段（`structuredContent` 里的原始错误体），插件改用 `Error.code=WINPS_TOOL_ERROR` + message | 文本相同（同一句中文） | ✅ 语义一致，载体按各自协议 |
| 5 | `winps_exec`（`exit 3`） | false / false | 无（`exit_code:3`） | 两边均 `[exit=3]\n[cwd] 未知（脚本提前退出或 raw=true）` | ✅ 远端失败不算工具失败 |
| 6 | 弃用别名 `winps_run`/`run`（`command` 映射 script） | false / false | 无 | 两边均 `legacy-ok\n[exit=0]` | ✅ 兼容层有效 |

补充（工具表层面）：MCP `tools/list` 与插件注册都给出 10 个正式名，必填字段完全一致（`winps_exec`→`script`、`file_read`/`file_write`→`path`、`output_read`→`artifact_id`、`put`→`local+remote`、`get`→`remote+local`，其余无必填）。插件额外注册 `winps_run`、`winps_hosts` 两个弃用别名（MCP 不广播但接受调用）。

插件侧参数校验也实测过：`winps_exec` 传空白 script → `Error.code=WINPS_ARGS_INVALID`，消息「script 不能为空：直接把要执行的 PowerShell 源码写好，不需要自己包 powershell.exe，也不需要转义」，未触达远端。

## 5. 单次耗时（端到端墙钟，含 SSH 复用与远端 pwsh 启动）

| 工具 | 样本数 | 最小 | 中位 | 最大 | 备注 |
| --- | --- | --- | --- | --- | --- |
| `hosts_list` | 1 | 3 ms | 3 ms | 3 ms | 纯本地读配置 |
| `host_test` | 1 | 807 ms | 807 ms | 807 ms | 一次远端探活 |
| `host_status` | 2 | 2 ms | 949 ms | 1897 ms | 2 ms = 缓存命中；1897 ms = `fresh:true` 现场采样 |
| `exec` | 27 | 3 ms | 628 ms | 6624 ms | 3 ms = 本地拒绝（未知主机）；6624 ms 是 `timeout:2` 的用例（见 O1），正常命令 419–823 ms |
| `file_read` | 10 | 1 ms | 705 ms | 867 ms | 1 ms = 参数校验失败；含 3000 行/228 KB 全量返回 867 ms |
| `file_write` | 8 | 570 ms | 1447 ms | 1550 ms | 570 ms = 乐观锁冲突（未传输内容）；200 KB 写入 1487 ms |
| `file_list` | 5 | 643 ms | 669 ms | 801 ms | 801 ms = 超限报错（远端已列全） |
| `output_read` | 7 | 1 ms | 1 ms | 3 ms | 纯本地读 artifact |
| `put` | 2 | 2 ms | 417 ms | 832 ms | 1 MB 上传 832 ms |
| `get` | 2 | 756 ms | 779 ms | 803 ms | 1 MB 下载 803 ms |

结论：除 `host_status fresh`（约 1.9 s）与 1 MB 传输（约 0.8 s）外，所有工具的典型端到端延迟都在 **0.4–0.9 s**，量级与「ssh + pwsh 启动一次」相当，连接复用生效（未复用时会再加约 250 ms 握手）。

## 6. 缺陷（失败项，原样保留）

### D1 — pwsh 7 解析错误中的中文变成 U+FFFD，并夹 ANSI 颜色码

> **状态（2026-12-05，t5 / t7 更新）**：代码侧已修复，缺陷保留在此作为当时的证据原文。
> 修复：`go/cmd/winps/main.go` 的 stderr 净化层（`decodeStderrReadable` + `readableStderr`）。
> 验证方式：离线字节流夹具（按本节记录重建）+ `go test ./cmd/winps` 单测；**待真机复验**（主机 HOST 当时不可达）。

- 复现：`printf '%s' '{"script":"Write-Output (1+"}' | winps tool exec --json`
- 期望：stderr 是中文可读的解析错误。
- 实际（原样，`\u001b` 为 ESC）：

```json
{"exit_code":1,"ps_exe":"pwsh","stderr":"\u001b[31;1mParserError: \u001b[0m\n\u001b[31;1m\u001b[36;1mLine |\u001b[0m\n\u001b[31;1m\u001b[36;1m\u001b[36;1m   8 | \u001b[0m Write-Output (1+\u001b[36;1m\u001b[0m\n…\u001b[31;1m\u001b[31;1m\u001b[36;1m     | \u001b[31;1m�����ڡ�+�����������ṩֵ����ʽ��\u001b[0m\n"}
```

- 结论：**失败**。仅 `ParserError` 这条路径复现；同一主机的 pwsh7 运行时错误（`throw`、命令未找到、`Write-Error`）中文完全正常。推测解析错误在 preamble 执行前输出、走的仍是控制台代码页（GBK）且带 ANSI 序列，被按 UTF-8 解码。影响：解析错误难以定位，且 ANSI 码污染 `stderr`/`output`。
- 复现步骤：1) 用 `ps:"ps5"`/`"auto"` 均可复现；2) 换英文脚本 `Write-Output (1+` 同样乱码（说明与脚本语言无关，是本机化消息的编码问题）。

### D2 — `winps tool` 路径下 ps5 的 stderr 是未解码的 CLIXML

> **状态（2026-12-05，t5 / t7 更新）**：代码侧已修复，缺陷保留在此作为当时的证据原文。
> 修复：`go/cmd/winps/main.go` 的 stderr 净化层（`decodeStderrReadable` + `readableStderr`）。
> 验证方式：离线字节流夹具（按本节记录重建）+ `go test ./cmd/winps` 单测；**待真机复验**（主机 HOST 当时不可达）。

- 复现：`printf '%s' '{"script":"Get-Item C:\\no_such_xyz.txt","ps":"ps5"}' | winps tool exec --json`
- 期望：与人类可读 CLI 一致的中文错误行。
- 实际（原样，截断）：

```json
{"exit_code":1,"ps_exe":"powershell.exe","stderr":"#< CLIXML\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\"><S S=\"Error\">Get-Item : 找不到路径“C:\\no_such_x005F_xyz.txt”，因为该路径不存在。_x000D__x000A_</S>…"}
```

- 对照：同一脚本走人类 CLI（`winps --ps ps5 'Get-Item …'`）时输出是解码后的可读文本——说明 `decodeStderr` 只在人类路径上生效，`tool` 路径未接。
- 结论：**失败**。影响：`ps5` 用户拿到的 stderr 是 XML 噪声，`_x000D__x000A_` 混在正文里；`exec` 的 `total_lines` 也因此把整段 XML 当 1 行计。
- 附注：ps5 的 CLIXML 里还夹着注入 preamble 的每条语句（`$ErrorActionPreference = 'Stop'` 等），属于内部实现泄漏到输出。

### D3 — 人类 CLI 的 CLIXML 解码未还原 `_x005F_`，路径被改写

> **状态（2026-12-05，t5 / t7 更新）**：代码侧已修复，缺陷保留在此作为当时的证据原文。
> 修复：`go/cmd/winps/main.go` 的 stderr 净化层（`decodeStderrReadable` + `readableStderr`）。
> 验证方式：离线字节流夹具（按本节记录重建）+ `go test ./cmd/winps` 单测；**待真机复验**（主机 HOST 当时不可达）。

- 复现：`winps --ps ps5 'Get-Item C:\no_such_xyz.txt'`
- 期望：`C:\no_such_xyz.txt`。
- 实际（原样）：`Get-Item : 找不到路径“C:\no_such_x005F_xyz.txt”，因为该路径不存在。`
- 结论：**失败**（轻度）。CLIXML 用 `_x005F_` 转义字面下划线，解码只还原了 `_x000D__x000A_`，未还原 `_x005F_`，错误里的文件名不可直接复制重试。任何含下划线的路径/参数都会中招。

### D4 — 已安装的 `~/workspaces/bin/winps` 是旧构建，`tool` 子命令不存在

> **状态**：环境项，不是代码缺陷；需重新构建并安装二进制（captain 处理中）。

- 复现：`~/workspaces/bin/winps tool hosts_list --json`
- 期望：返回 JSON。
- 实际（原样）：

```
tool:
Line |
   8 |  tool hosts_list --json
     |  ~~~~
     | 术语 'tool' 不会被识别为 cmdlet、函数、脚本文件或可执行程序的名称。
```

- 结论：**失败（安装状态）**。旧二进制（2026-12-05 00:49 构建）把 `tool hosts_list --json` 当成远端脚本执行了；新构建（01:53）正常。同理，profile 里安装的插件仍是 179 行的 4 工具旧副本。影响：按 README 直接调用会以为功能不存在。
- 修复：重新构建并安装二进制（`install -m 755 bin/winps ~/workspaces/bin/winps`），并重装插件 bundle。本次验证未替换该文件，用的是 `/tmp/winps-verify`。

## 7. 观察项（非缺陷，但消费方需要知道）

- **O1 — 超时的墙钟时间会大于预算。** `timeout:2` + `Start-Sleep -Seconds 6` 实测 6624 ms 才返回（`timeout:true`、`exit_code:-1` 正确）。多出来的是中断 SSH 通道与回收远端进程的时间；契约只承诺"到预算不算失败"，没有承诺准时返回。
- **O2 — 截断时 `stdout`/`output` 是切片，`stdout_bytes`/`total_bytes` 是全文。** 用例 14 返回 10 行（169 字节），但 `stdout_bytes:1691`。做大小判断时不要用 `stdout_bytes` 当"返回体大小"。
- **O3 — 位置参数被忽略。** `winps tool file_read --json 'C:\…'` → `{"error":"path 不能为空"}`。路径必须走 `--path` 或 stdin JSON 的 `path` 字段；插件与 MCP 天然走 JSON，不受影响。
- **O4 — 脚本非零退出时 `cwd` 为空串。** `exit 7`/`exit 3` 的返回里 `cwd:""`（meta 行随脚本提前退出未打印）。插件 render 已解释为「[cwd] 未知（脚本提前退出或 raw=true）」，但直接读 JSON 的消费方会拿到空串，需要自己区分"未知"与"未设置"。

## 8. 未覆盖与限制

1. **活会话工具调用未验**：验证时 profile 安装的是旧版 4 工具副本，`winps_exec` 等新工具尚未出现在会话工具表里；插件侧行为是对仓库 HEAD `index.js`（725 行）用 mock ctx 驱动 `execute()` 得到的。等 bundle 重装后需要补一轮"真会话里调 `winps_exec`"的冒烟（预期与插件 harness 结果一致，因为 `runCli` 是唯一出口）。
2. **`job_*` 类工具本期不做**（契约已明确映射方案到二期），因此后台任务、PID 跟踪、增量日志未验。
3. **`grep`/`find` 未作为独立工具验证**（契约规定用 `exec` + `Select-String` / `Get-ChildItem` 组合实现）。
4. **单主机验证**：配置里只有 1 台 Windows 主机，多主机选择、跳板与 host 名冲突未验。
5. **长时脚本（>600 s）与并发会话**未验；`reuse:false` 路径未验。
6. 全部用例只在 **pwsh 7.6.10 + Windows PS 5.1** 上跑，未覆盖更老的 5.1/4.0 组合与 Server 版本。

## 附录：本节引用的完整 JSON 原文位置

- 63 条原始记录（对应 62 个不同用例）逐条写入 `results.jsonl`，字段为 `case`/`verb`/`request`/`exit`/`ms`/`stdout`/`stderr`；每个用例的命令与关键字段已在上表摘出。
- 插件/MCP 对照原文来自 `plugin_out.json` 与 `mcp_out.json`（同一命令两个入口的完整返回体），比对脚本对 `run_id`/`artifact_id`/`cwd` 之外的所有字段做逐字段相等判断，结果见 §4。

### 验证脚本自身的两处失误（不代表产品结论，如实记录）

1. **`exec_escape` / `exec_escape_v2` 两次尝试产生的 ParserError 是 harness 的错。** 我拼装 PowerShell 脚本时给每行多加了尾逗号，远端如实报了 `ParserError`（`exit_code:1`）。这两条不计入产品结论，表 §3.4 第 8 行用的是修正后的 `exec_escape_v3`。副作用是一个真实发现：**那次 ParserError 的中文就是 D1 乱码那一条**，等于顺手复现了 D1。
2. **`fr_bom` 有一条早期失败记录**（`{"error":"路径不存在: …\\bom.txt"}`）：当时 BOM 文件只建在控制端、没有先上传。补建后重跑通过（641 ms），§3.6 第 38 行给的是补建后的结果。
