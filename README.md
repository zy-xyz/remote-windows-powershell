# remote-windows-powershell

在 Linux 上像 `ssh` 一样驱动 Windows 的 PowerShell。

命令行二进制叫 **winps**；仓库本身是一个 **DSH Host 插件 bundle**，装进 DSH 后工具表里直接出现 `winps_hosts_list` / `winps_host_test` / `winps_host_status` / `winps_exec` / `winps_file_read` / `winps_file_write` / `winps_file_list` / `winps_output_read` / `winps_put` / `winps_get`（旧名 `winps_run` / `winps_hosts` 保留为弃用别名）。同一个二进制还有 `winps mcp` 子命令，供其他 MCP 客户端使用。

## 为什么

`ssh win-host 'powershell -Command "..."` 这条路在真实使用中会不断炸：引号、换行、`$`、`%`、中文编码、cmd 与 bash 双层转义。这个工具把脚本编成 UTF-16LE base64 交给 `-EncodedCommand`，远端 shell 从不解析内容，于是这些坑一次性消失。

它也用来替代 OneSSH 的 exec 路径：OneSSH 是 POSIX-only 网关，Windows 侧要装 Git Bash 才能跑，每条命令还得自己包一层 `powershell.exe`。

## 从 GitHub 安装 DSH 插件

    plugin_manager action=install_bundle target=github:<owner>/remote-windows-powershell

装好后 `winps_*` 工具在任何会话里可用，不经过 MCP，也不用绕 bash 调 CLI。插件只依赖 node 内置模块，二进制位置按 `config.binary` → `WINPS_BIN` → `~/workspaces/bin/winps` → `/usr/local/bin/winps` → `PATH` 依次解析。

## 安装 CLI

无**必需**运行时依赖，单个静态二进制（`iconv` 是可选的兜底工具，只用于非 UTF-8 stderr 的转码，缺了也能跑）：

    go build -o bin/winps ./go/cmd/winps     # 需要 Go 1.27+（go/go.mod 的 go 指令是 1.27）
    install -m 755 bin/winps ~/workspaces/bin/winps
    export PATH=$PATH:~/workspaces/bin

交叉编译到别的平台照常用 `GOOS/GOARCH`；`CGO_ENABLED=0` 可去掉 CGO 依赖。

## 用法

    winps 'Get-Process | Sort CPU -Desc | Select -First 5'   # 直接跑
    winps -f deploy.ps1                                      # 本地脚本远程执行
    echo 'Get-Date' | winps -                                # stdin 当脚本
    winps shell                                              # 交互式远端 PowerShell
    winps put ./a.zip 'D:\work\a.zip'                        # 上传（经用户目录中转 + 大小校验）
    winps get 'C:\logs\x.log' ./x.log                        # 下载（同上）
    winps hosts                                              # 列出主机
    winps mcp                                                # MCP stdio server

选项：

    -m/--host HOST        选主机（默认用配置里的 default）
    -f/--file PATH        本地脚本文件，'-' 表示 stdin
    --ps auto|ps7|ps5     PowerShell 版本（默认 auto：有 pwsh 7 就用）
    -t/--timeout SEC      超时，默认 300
    --lax                 不设 ErrorActionPreference=Stop（默认 Stop，出错即停）
    --raw                 不注入 preamble 和退出码补丁

退出码跟远端一致：脚本抛错 → 1，`exit 7` → 7，外部程序非零退出也会传导。

### 结构化工具接口（`winps tool`）

DSH 插件与 MCP server 的共同底座：同一份业务逻辑，输出一次性 JSON（见 `docs/TOOL-CONTRACT.md`）。
插件与 MCP 都只调这一层，不重实现哈希校验、行号切片、截断与 artifact 落盘。

    winps tool hosts_list --json
    winps tool exec --json --script 'Get-Date'
    winps tool file_read --json --path 'C:\logs\a.log' --offset 1 --limit 100
    winps tool file_write --json --path 'C:\tmp\a.txt' --content 'hi'
    winps tool output_read --json --artifact-id <run_id> --grep ERROR

    # 参数走管道更好用（script / content 里常有换行、引号、中文，别塞 argv）：
    echo '{"script":"Get-Process | Select -First 3","max_lines":200}' | winps tool exec --json

- verb：`hosts_list` / `host_test` / `host_status` / `exec` / `file_read` / `file_write` /
  `file_list` / `output_read` / `put` / `get`（`run`、`hosts` 是弃用别名）。
- 参数：命令行 flag，或从 stdin 读一个 JSON 对象（管道自动读，JSON 里出现的键覆盖 flag）。
- 成功：stdout 一个 JSON 对象；**远端非零退出仍算成功**（进程退 0，真实码在 `exit_code` 里）；
  本机等待超时同样算成功，`timeout=true`、`exit_code=-1`。
- 本机侧失败（未知 verb、主机未配置、**ssh 建连/认证失败**、哈希不一致、参数非法）：进程退出码 1；
  `--json` 时 stdout 是 `{"error":"<最短可行动信息>"}`，人类模式打一行 `[exit=error] <tool>: <message>` 到 stderr。
- `exec` 超过 `max_lines`（默认 200）会把完整输出落到 `$TMPDIR/winps-artifacts/<run_id>.txt`
  （保留 7 天），返回 `truncated=true` 与 `artifact_id`，用 `output_read` 翻页或 `--grep` 过滤。
- 不带 `--json` 时输出人类可读文本，方便手工排查。
- **解析错误（ParserError）的编码**：PowerShell 先整段解析、再执行，语法错误发生在 preamble
  设置 UTF-8 之前，所以 pwsh 7 会用控制台代码页（中文 Windows 上是 GBK）写 stderr，并带 ANSI 颜色码。
  处理顺序：先剥 ANSI；若仍是非法 UTF-8 且判定为解析错误，用一次**只解析不执行**的远端调用
  （`Parser::ParseFile`）在 UTF-8 会话里重讲同一条消息（零副作用）；再不行就问一次远端的**控制台代码页**
  （`chcp`，可用 `WINPS_CONSOLE_CODEPAGE` 强制指定），**只有确认到已知代码页才用 `iconv` 按它转码**；
  代码页不明时一律把坏字节无损转义成 `\xNN`，不做猜测 —— 拿 GB18030 去猜 cp1252 会把 `Grüße` 变成错字。
  **传输类工具（`put` / `get` / `file_write` 与脚本上传）的错误文案**在转码或转义后会附一行说明
  （「已按控制台代码页 936 转码」/「已按 \xNN 无损转义」）；`exec` 的 `stderr` 保持「命令自己的输出」
  语义，不注入这行说明，出现 `\xNN` 即表示那段字节不是 UTF-8。**保证：`exec` 的 `stderr` 与所有工具
  错误文案都是合法 UTF-8、不含 U+FFFD**（`stdout` 原样透传，不做编码校验）。

## 配置

仓库不带任何主机参数。首次使用写 `~/.config/winps/config.json`（不可写时回落 `/tmp/winps/config.json`）：

    {
      "default": "office",
      "hosts": {
        "office": { "ssh": "user@windows-host", "ps": "pwsh", "timeout": 300 }
      }
    }

没有配置文件时也能临时用：`WINPS_SSH=user@windows-host winps '1+1'`。

`default` 只在你写了它、或配置里确实存在名为 `windows` 的主机时才生效（后者是老配置的向后兼容兜底）。
配置里既没有 `default` 也没有 `windows` 主机时，用 `WINPS_HOST=<name>` 或 `WINPS_SSH=user@host` 临时指定，
两者都没有才报「没有配置 Windows 主机」——不会再去猜一个不存在的 `windows`。

^^^ps: auto` 会在首次调用时探测远端有没有 pwsh 7，结果写回配置。环境变量覆盖：`WINPS_HOST`、`WINPS_SSH`、`WINPS_PWSH`、`WINPS_CONFIG`。远端需要已开 OpenSSH Server 并配好密钥登录（`BatchMode=yes` 不容忍交互密码）。

## 实现要点（都是踩出来的）

**命令永远走 -EncodedCommand，不走命令行字符串。** 脚本在本地编成 UTF-16LE + base64 交给 `-EncodedCommand`，远端 cmd/bash 根本不解析内容，引号、换行、`$`、`%` 全都免疫。

**-EncodedCommand 有 8 KB 墙。** Windows OpenSSH 把整条命令当**单个 argv** 交给 bash-Cygwin，base64 超过约 8192 字符就被截断，pwsh 报「EncodedCommand 指定的值未正确编码」。实测 6141 字符正常、8274 失败。所以脚本超过 2800 个 UTF-16 单元（≈7.4 KB base64）就改走远端 `.ps1` 文件（先 scp 到 `~/winps-tmp/` 再 `-File` 执行，带 UTF-8 BOM 让 5.1 也读对）。两条路径都实测到 26 KB 脚本。

**中文乱码是输出编码，不是输入。** 非 tty 下 `[Console]::OutputEncoding` 是 gb2312，所以 preamble 固定注入 `[System.Text.UTF8Encoding]::new()`；pwsh 7 再加 `$PSStyle.OutputRendering='PlainText'` 去掉 ANSI。顺便别用 stdin 喂脚本——`-Command -` 会按 GBK 解码 stdin，中文必炸。

**PowerShell 5.1 的错误是 CLIXML。** 5.1 在非 tty 下把错误写成 `#< CLIXML` 的 XML 到 stderr，里面夹 ANSI 转义和 `_x000D__x000A_`。`decodeStderr` 会抽 `<S S="Error">` 的内容还原成人话。

**跨盘 scp 会静默写 0 字节。** `put/get` 一律先落 `~/winps-tmp/` 再用 PowerShell `Move-Item/Copy-Item` 挪到目标盘，挪完比字节数，不一致直接报错。

**连接复用。** ssh `ControlMaster=auto + ControlPersist=600`，首次约 250 ms 握手，之后每次只付 pwsh 启动（约 400 ms）。关掉用 `{"reuse": false}`。

## MCP 服务器（DSH 之外的客户端）

DSH 内部走原生工具，不经过 MCP；`winps mcp` 只为别的 MCP 客户端保留，广播同一套 10 个 `winps_*` 工具（老的裸名 `run` / `put` / `get` / `hosts` 仍被接受，只是不再出现在工具表里）：

    - insert:
        - id: mcp-remote-windows-powershell
          name: "@deepseek-ai/dsh-mcp-client"
          config:
            transport: stdio
            serverName: remote-windows-powershell
            command: winps
            args: ["mcp"]
            toolCallTimeoutMs: 360000

每次 `tools/call` 都是一次 `winps tool <verb> --json` 子进程，参数走 stdin JSON；结果同时给 `content` 文本与 `structuredContent`，本机侧失败是 `isError: true`（远端非零退出仍是正常结果，看 `exit_code`）。PowerShell 的 CRLF 会被规整成 LF，ssh 的 post-quantum 警告也会被过滤。

## 目录结构

    cmd 之外的部分就是 DSH 插件包（package.json / cordis.patch.yml / index.js / locale / icon.svg）
    go/cmd/winps/main.go          人用 CLI + stderr 净化层（CLIXML / ANSI / 代码页兜底）
    go/cmd/winps/tool.go          winps tool <verb>：10 个契约工具、artifact、output_read
    go/cmd/winps/mcp.go           MCP stdio server（内部只 spawn winps tool）
    go/cmd/winps/stderr_test.go   stderr 解码的离线回归用例（不需要 Windows 主机）
    go/go.mod

## 限制

- 长任务（跑几小时）不要挂在 ssh 上，用 Windows 计划任务起一个脱离会话的作业；`-t` 只是本地超时保护。
- `shell` 需要真 tty；管道里调用会退化成「读 stdin 当脚本」。
- Windows 侧必须有可用的 OpenSSH Server 和密钥登录。
