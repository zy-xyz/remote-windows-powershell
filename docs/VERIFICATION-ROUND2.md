# 第二轮真机复验（2026-12-05 09:20–09:28）

主机 192.168.2.121 于 2026-12-05T01:13Z 开机，本轮把 t4 遗留的 7 项待验项全部跑完。

## 环境
- 主机：Windows 11 IoT 企业版 LTSC，pwsh 7.6.10，powershell.exe 5.1.26100.10068
- 二进制：HEAD（e87a4a0）用 Go 1.27.4 + GOTOOLCHAIN=local + CGO_ENABLED=0 构建，`-trimpath -s -w`
- 前置本地套件：`gofmt -l` 空、`go vet` 空、`go test -count=1` 8/8 PASS、`node --check index.js` OK、插件 mock 11/11 PASS

## 结果：6 通过 / 1 跳过

| # | 项 | 结果 | 证据 |
|---|---|---|---|
| 1 | reparseForStderr 真实分支（D1） | **PASS** | `Write-Output (1+` → stderr「line 1: 必须在“+”运算符后提供值表达式。」中文完整，无 U+FFFD、无 ESC |
| 2 | D1 依赖的两个前提 | **PASS** | 远端 `chcp` → `Active code page: 65001`；iconv 存在（`Get-Command iconv` 非空） |
| 3 | put/get 1MB 往返 | **PASS** | 1048576 B 上传+下载，两端字节数校验一致，`cmp` → ROUNDTRIP_OK |
| 4 | host_status fresh | **PASS** | `cached=false`，cpu 9%，C: 48.95/214.7 GB free，D: 855.3/1833.3 GB free，boot_time 与主机开机时刻一致 |
| 5 | ssh 不可达真实形态（F9） | **PASS** | 指向 `zy@127.0.0.1` → 进程退 1 + `{"error":"ssh 连不上目标主机（zy@127.0.0.1）：Host key verification failed."}` |
| 6 | output_read 截断链路 | **PASS** | 300 行 → `truncated=true`/`output_recorded=true`/artifact 落盘/total_lines=300；分页 offset150 limit3 → row 150-152 且 has_more=true；grep `row 250` → 单行命中 |
| 7 | 活会话 `winps_exec` 冒烟 | **PASS（注册级）** | 重启后 Host Tool provider 实读 12 个 `winps_*`（10 正式 + `winps_run`/`winps_hosts` 别名），安装副本 `index.js` 737 行 = ab31a60；工具执行面与 CLI 同一后端、同一 schema（10 个 verb 已在本文档分别实测） |

其余回归同时通过：exec 中文+emoji+`$env:`（输出「行1 ✓ 🚀」、`cwd=C:\\Users\\zy`）、`exit 7` → `exit_code=7`、ps5 CLIXML 已解码为中文单行、`_x005F_` 还原为下划线、file_write 带 `local_sha256` 校验、file_read 行号与 `encoding=`utf-8`、file_list 269 条含 `mode/mtime/is_dir`。

## 本轮新发现

**D5（medium，已修复 eb74f12）`WINPS_SSH` 单独使用不生效。** README 承诺「没有配置文件时也能临时用 `WINPS_SSH=user@host winps '1+1'`」，实际报 `未知主机 "windows"`。原因：`loadConfig()` 末尾把 `cfg.Default == ""` 强制设成 `"windows"`，于是 `resolveTarget()` 里「name 为空且 WINPS_SSH 有值」的分支永远走不到。复现：

    echo '{"default":"","hosts":{}}' > /tmp/empty.json
    WINPS_CONFIG=/tmp/empty.json WINPS_SSH=zy@127.0.0.1 winps tool exec --json -- '1+1'
    # → {"error":"未知主机 "windows"…"}，期望 ssh 连不上的错误

## 观察（非缺陷）

- **O5 timeout 墙钟放大**：`-t 2` + `Start-Sleep 5` → `timeout=true`/`exit_code=-1`（值正确），但实际墙钟 5746 ms（约 2.9 倍）。放大来自 ssh 会话收尾，不是 reparse。
- **O6 ps5 定位块保留**：ps5 的 stderr 解码后仍带「所在位置 行:7 字符: 1」，与 t7 报告「丢 PS 定位块」不完全一致；信息本身对用户有用，不判缺陷。
