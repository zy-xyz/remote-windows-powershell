package main

// MCP stdio 服务器：把 winps 的 tool 子命令暴露成 MCP 工具，给 DSH 之外的客户端用。
// DSH 会话内走插件注册的原生工具（仓库根的 index.js），两边语义一致、都只调
// `winps tool <verb> --json`：
//   - 名字一律 winps_<verb>，与 docs/TOOL-CONTRACT.md 对齐；
//   - 每次 tools/call 只起一次子进程，参数走 stdin JSON，业务逻辑只有 tool.go 那一份；
//   - 结果同时给 content 文本与 structuredContent 对象；
//   - 本机侧失败置 isError=true（远端非零退出仍是正常结果，看 exit_code）。
// 传输是换行分隔的 JSON-RPC 2.0；stdout 只允许出现协议消息。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// toolLocalGrace 是 CLI 自己的 timeout 之外，MCP 层再等多久才放弃子进程。
const toolLocalGrace = 30 * time.Second

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// toolError 让 fail() 变成一次工具调用失败，而不是退出整个 server 进程。
// main.go 的 fail() 仍然引用这个类型，改名或删掉都会让包编译不过。
type toolError struct{ msg string }

func (e toolError) Error() string { return e.msg }

func mcpSend(w *bufio.Writer, msg rpcResponse) {
	msg.JSONRPC = "2.0"
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	w.Write(raw)
	w.WriteByte('\n')
	w.Flush()
}

func schema(props map[string]any, required []string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// mcpToolDefs 是广播出去的工具表：10 个，名字与 DSH 原生工具完全一致。
func mcpToolDefs() []any {
	hostProp := map[string]any{
		"type":        "string",
		"description": "主机名，取值必须来自 winps_hosts_list；省略则用配置里的 default，不在配置内直接报错",
	}
	timeoutProp := map[string]any{
		"type":        "integer",
		"description": "本机等待上限秒数，默认 300，上限 600（超界按上限截断）；超时不算失败，返回 timeout=true 与 exit_code=-1",
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	num := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
	bl := func(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }

	return []any{
		map[string]any{
			"name":        "winps_hosts_list",
			"description": "列出本机配置的 Windows 主机：名字、ssh 目标、PowerShell 版本、超时、哪台是默认。所有其它工具的主机名都取自这里。这里不做在线探测（每条都要建一条 ssh 连接），需要状态用 winps_host_test。",
			"inputSchema": schema(map[string]any{}, nil),
		},
		map[string]any{
			"name":        "winps_host_test",
			"description": "端到端验证一台 Windows 主机：ssh 可达性、当前账号（whoami）、计算机名、PowerShell 版本、系统版本与上次启动时间。只读。命令莫名其妙失败时先用它定位；ok=false 会指出失败的那一步。",
			"inputSchema": schema(map[string]any{"host": hostProp}, nil),
		},
		map[string]any{
			"name":        "winps_host_status",
			"description": "读一台 Windows 主机的 CPU、内存、启动时间与各盘剩余空间。fresh=false 用本机缓存的上次采样（超过 60 秒标 stale，无缓存则自动现场采集）；fresh=true 立即现场采集。只读，不含进程列表与网络吞吐。",
			"inputSchema": schema(map[string]any{
				"host":  hostProp,
				"fresh": bl("true = 现场采集；false = 读上次采样。默认 false"),
			}, nil),
		},
		map[string]any{
			"name":        "winps_exec",
			"description": "在远端 Windows 主机执行 PowerShell，返回 stdout、stderr 与远端退出码。脚本按 UTF-16 base64 传输，引号、换行、美元符、百分号、中文都不需要转义。远端非零退出是正常结果，不是工具错误。超过 max_lines 的部分会截断并留 artifact_id 给 winps_output_read。必须在 timeout（上限 600 秒）内跑完，长任务改用计划任务。",
			"inputSchema": schema(map[string]any{
				"script":    str("PowerShell 源码，可多行，原文执行。必填且不能为空"),
				"host":      hostProp,
				"cwd":       str("执行前切到的远端目录（默认用户主目录）；不存在即报错，不静默回落"),
				"timeout":   timeoutProp,
				"lax":       bl("false = 注入 $ErrorActionPreference=Stop（遇第一个非终止性错误即止）；true = 跑到底。默认 false"),
				"max_lines": num("返回行数上限，默认 200，最大 5000；超出部分落 artifact"),
				"tail":      bl("false = 保留开头 max_lines 行；true = 保留末尾。默认 false"),
				"ps": map[string]any{
					"type":        "string",
					"enum":        []any{"auto", "ps7", "ps5"},
					"description": "远端 PowerShell：auto 探测（有 pwsh 用 7，否则 5.1），ps7 / ps5 强制指定。默认 auto",
				},
				"raw": bl("true = 不注入 preamble 与退出码补丁（exit_code 只反映 ssh 层）。默认 false，仅给需要裸执行的高级用法"),
			}, []string{"script"}),
		},
		map[string]any{
			"name":        "winps_file_read",
			"description": "读远端文本文件，返回带行号的片段与全文 sha256（可回填给 winps_file_write 做乐观锁）。UTF-8 解码，BOM 会剥离并标注。路径不存在、是目录、是二进制（含 NUL）、超过 4 MiB 都算工具错误，并指出替代方案（winps_file_list 或 winps_get）。只读。",
			"inputSchema": schema(map[string]any{
				"path":    str("远端路径：盘符路径、正斜杠或 UNC；相对路径按用户主目录解析（Windows 没有波浪号展开）。必填"),
				"host":    hostProp,
				"offset":  num("起始行号，1 起，默认 1；小于 1 按 1 处理"),
				"limit":   num("返回行数，默认 500，最大 5000"),
				"timeout": num("本机等待上限秒数，默认 60"),
			}, []string{"path"}),
		},
		map[string]any{
			"name":        "winps_file_write",
			"description": "整文件写远端文本：给 content 或给 local（上传本机文件），写完在 Windows 侧重算 sha256 并与本机值比对。expected_sha256 开乐观锁，不一致时零写入并返回 conflict=true。父目录默认不自动创建（create_parents=true 才建）。二进制与大文件请用 winps_put。",
			"inputSchema": schema(map[string]any{
				"path":            str("远端目标路径，必填；父目录缺失且未开 create_parents 即报错"),
				"content":         str("文件全文（UTF-8 无 BOM，行尾原样），与 local 互斥"),
				"local":           str("本机文件路径，上传后覆盖目标；与 content 互斥"),
				"host":            hostProp,
				"mode":            str("0600 / 0644 这类八进制串。Windows 无 POSIX mode：0600 映射为仅当前用户，其它值忽略并回 mode_applied=false"),
				"expected_sha256": str("乐观锁：与远端当前 sha256 不一致则拒绝写入（零写入，conflict=true）"),
				"create_parents":  bl("true = 自动补父目录。默认 false"),
				"timeout":         timeoutProp,
			}, []string{"path"}),
		},
		map[string]any{
			"name":        "winps_file_list",
			"description": "列远端一个目录：名字、字节数、伪 POSIX mode、UTC mtime、是否目录、软链接目标；目录在前。只列一层，要树就在 winps_exec 里跑 Get-ChildItem -Recurse。条目超过 limit 直接报错（带实际条数），不静默截断。真实权限在 ACL，用 Get-Acl 读。",
			"inputSchema": schema(map[string]any{
				"path":    str("远端目录，默认用户主目录；不是目录即报错"),
				"host":    hostProp,
				"limit":   num("条目上限，默认 500，最大 1000；超过即报错"),
				"timeout": num("本机等待上限秒数，默认 60"),
			}, nil),
		},
		map[string]any{
			"name":        "winps_output_read",
			"description": "读 winps_exec 截断时留下的完整输出。支持按行分页与正则过滤（先过滤再分页，total_lines 是命中行数）。artifact 在本机保留 7 天，命令不会重跑，过期只能重新执行。只读 winps 的 artifact，不读任意本机文件。",
			"inputSchema": schema(map[string]any{
				"artifact_id": str("exec 返回的 artifact_id，必填；格式不符直接报错，不做模糊匹配"),
				"offset":      num("起始行号，1 起，默认 1"),
				"limit":       num("返回行数，默认 200，最大 5000"),
				"grep":        str("Go 正则，按行过滤"),
			}, []string{"artifact_id"}),
		},
		map[string]any{
			"name":        "winps_put",
			"description": "上传本机文件到 Windows 主机并校验字节数。remote 是已存在的目录时落到目录加原文件名。二进制与大文件走这里；文本内容用 winps_file_write（它还会校验 sha256）。",
			"inputSchema": schema(map[string]any{
				"local":   str("本机文件路径，必须是文件。必填"),
				"remote":  str("远端目标，例如 D:/work/a.zip；是目录则落到目录加原文件名。必填"),
				"host":    hostProp,
				"timeout": timeoutProp,
			}, []string{"local", "remote"}),
		},
		map[string]any{
			"name":        "winps_get",
			"description": "从 Windows 主机下载文件到本机并校验字节数。local 是已存在的目录时用远端原文件名。远端先经用户目录中转，被独占锁定的文件也能取。不支持目录：先压缩。哈希校验留给调用方，大文件代价太高。",
			"inputSchema": schema(map[string]any{
				"remote":  str("远端文件路径，必须是文件。必填"),
				"local":   str("本机落地路径，或已存在的目录。必填"),
				"host":    hostProp,
				"timeout": timeoutProp,
			}, []string{"remote", "local"}),
		},
	}
}

// mcpToolVerbs 是广播出去的工具名到 tool 子命令 verb 的映射。
var mcpToolVerbs = map[string]string{
	"winps_hosts_list":  "hosts_list",
	"winps_host_test":   "host_test",
	"winps_host_status": "host_status",
	"winps_exec":        "exec",
	"winps_file_read":   "file_read",
	"winps_file_write":  "file_write",
	"winps_file_list":   "file_list",
	"winps_output_read": "output_read",
	"winps_put":         "put",
	"winps_get":         "get",
}

// mcpLegacyVerbs 是老客户端用过的裸名：1.0 的工具表里就叫 run / put / get / hosts。
// 不再广播，但继续接受，免得已经配好的客户端立刻断线；command 映射到 exec 的 script。
var mcpLegacyVerbs = map[string]string{
	"run":   "exec",
	"hosts": "hosts_list",
	"put":   "put",
	"get":   "get",
}

func mcpToolNames() []string {
	names := make([]string, 0, len(mcpToolVerbs))
	for name := range mcpToolVerbs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ------------------------------------------------------------------ 子进程调用

func toolBinary() string {
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return progName
}

func toolBudget(args map[string]any) time.Duration {
	seconds := 300.0
	if value, ok := args["timeout"].(float64); ok && value > 0 {
		seconds = value
	}
	return time.Duration(seconds)*time.Second + toolLocalGrace
}

func unmarshalObject(text string) (map[string]any, bool) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil || payload == nil {
		return nil, false
	}
	return payload, true
}

// decodeToolJSON 从 stdout 里取那个 JSON 对象：整段优先，失败再试最后一行以 { 开头的。
func decodeToolJSON(raw []byte) (map[string]any, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil, false
	}
	if payload, ok := unmarshalObject(text); ok {
		return payload, true
	}
	lines := strings.Split(text, "\n")
	for index := len(lines) - 1; index >= 0; index-- {
		line := strings.TrimSpace(lines[index])
		if strings.HasPrefix(line, "{") {
			if payload, ok := unmarshalObject(line); ok {
				return payload, true
			}
			break
		}
	}
	return nil, false
}

// runToolCommand 起一次 `winps tool <verb> --json`：参数走 stdin JSON，拿回那个对象。
// 返回的 payload 在失败时也可能非空（CLI 会把 expired 之类的字段一起带回来）。
func runToolCommand(verb string, args map[string]any) (map[string]any, string) {
	if args == nil {
		args = map[string]any{}
	}
	body, err := json.Marshal(args)
	if err != nil {
		return nil, "参数无法序列化成 JSON: " + err.Error()
	}

	ctx, cancel := context.WithTimeout(context.Background(), toolBudget(args))
	defer cancel()
	cmd := exec.CommandContext(ctx, toolBinary(), "tool", verb, "--json")
	cmd.Stdin = bytes.NewReader(append(body, '\n'))
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	runErr := cmd.Run()

	if payload, ok := decodeToolJSON(out.Bytes()); ok {
		if raw, has := payload["error"]; has {
			if message, isText := raw.(string); isText && strings.TrimSpace(message) != "" {
				return payload, strings.TrimSpace(message)
			}
		}
		return payload, ""
	}

	head := "winps tool " + verb + " --json 的 stdout 不是 JSON 对象"
	if ctx.Err() == context.DeadlineExceeded {
		head = "winps tool " + verb + " --json 本机等待超时"
	} else if runErr != nil {
		head = "winps tool " + verb + " --json 失败: " + runErr.Error()
	}
	detail := strings.TrimSpace(errb.String())
	if detail == "" {
		detail = strings.TrimSpace(out.String())
	}
	if detail != "" {
		head += "：" + detail
	}
	return nil, head + "（先 winps version 确认二进制是最新的，且支持 tool <verb> --json）"
}

func normalizeMCPText(text string) string {
	return strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), " \t\n")
}

func mcpOK(verb string, payload map[string]any) map[string]any {
	return map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": normalizeMCPText(renderPayload(verb, payload))}},
		"structuredContent": payload,
		"isError":           false,
	}
}

// mcpFail 报一次工具调用失败；payload 非空时把结构化字段一起带回去（例如 expired）。
func mcpFail(message string, payload map[string]any) map[string]any {
	result := map[string]any{
		"content": []any{map[string]any{"type": "text", "text": normalizeMCPText(message)}},
		"isError": true,
	}
	if payload != nil {
		result["structuredContent"] = payload
	}
	return result
}

func mcpCallTool(name string, raw json.RawMessage) map[string]any {
	args := map[string]any{}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return mcpFail("参数必须是 JSON 对象: "+err.Error(), nil)
		}
	}

	verb, known := mcpToolVerbs[name]
	legacy := false
	if !known {
		verb, known = mcpLegacyVerbs[name]
		legacy = known
	}
	if !known {
		return mcpFail("未知工具 "+name+"；可用："+strings.Join(mcpToolNames(), ", "), nil)
	}
	if legacy {
		if _, has := args["command"]; has {
			if _, exists := args["script"]; !exists {
				args["script"] = args["command"]
			}
			delete(args, "command")
		}
	}

	payload, message := runToolCommand(verb, args)
	if message != "" {
		return mcpFail(message, payload)
	}
	return mcpOK(verb, payload)
}

// ------------------------------------------------------------------ 文本渲染
// 只做排版，不推断业务事实——字段全部来自 CLI 的 JSON，与 index.js 的 render 一致。

func textAt(payload map[string]any, key string) string {
	value, ok := payload[key]
	if !ok || value == nil {
		return ""
	}
	if text, isText := value.(string); isText {
		return text
	}
	return ""
}

func numberAt(payload map[string]any, key string) (float64, bool) {
	value, ok := payload[key]
	if !ok {
		return 0, false
	}
	number, isNumber := value.(float64)
	return number, isNumber
}

func flagAt(payload map[string]any, key string) bool {
	value, _ := payload[key].(bool)
	return value
}

func dash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func joinFields(fields ...string) string {
	kept := make([]string, 0, len(fields))
	for _, f := range fields {
		if f != "" {
			kept = append(kept, f)
		}
	}
	return strings.Join(kept, " ")
}

func field(key, value string) string {
	if value == "" {
		return ""
	}
	return key + "=" + value
}

func byteText(value any) string {
	number, ok := value.(float64)
	if !ok {
		return fmt.Sprintf("%v", value)
	}
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	size := number
	unit := 0
	for size >= 1024 && unit < len(units)-1 {
		size /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%.0f %s", size, units[unit])
	}
	return fmt.Sprintf("%.1f %s", size, units[unit])
}

func renderPayload(verb string, payload map[string]any) string {
	switch verb {
	case "exec":
		return renderExec(payload)
	case "host_test":
		return renderHostTest(payload)
	case "hosts_list":
		return renderHosts(payload)
	case "host_status":
		return renderHostStatus(payload)
	case "file_read", "output_read":
		return renderContent(payload)
	case "file_list":
		return renderEntries(payload)
	case "file_write":
		return renderFileWrite(payload)
	case "put", "get":
		return renderTransfer(payload)
	}
	return renderGeneric(payload)
}

func renderExec(payload map[string]any) string {
	parts := []string{}
	if stdout := normalizeMCPText(textAt(payload, "stdout")); stdout != "" {
		parts = append(parts, stdout)
	}
	if stderr := normalizeMCPText(textAt(payload, "stderr")); stderr != "" {
		parts = append(parts, "[stderr]\n"+stderr)
	}
	if flagAt(payload, "truncated") {
		total := ""
		if lines, ok := numberAt(payload, "total_lines"); ok && lines > 0 {
			total = fmt.Sprintf("（共 %.0f 行）", lines)
		}
		if id := textAt(payload, "artifact_id"); id != "" {
			parts = append(parts, "[truncated] 只返回了部分行"+total+"；完整输出用 winps_output_read artifact_id="+id)
		} else {
			parts = append(parts, "[truncated] 只返回了部分行"+total+"；artifact 落盘失败，完整输出不可取回")
		}
	}
	if flagAt(payload, "timeout") {
		parts = append(parts, "[exit=timeout]")
	} else if code, ok := numberAt(payload, "exit_code"); ok {
		parts = append(parts, fmt.Sprintf("[exit=%.0f]", code))
	} else {
		parts = append(parts, "[exit=-]")
	}
	if textAt(payload, "cwd") == "" {
		parts = append(parts, "[cwd] 未知（脚本提前退出或 raw=true）")
	}
	return strings.Join(parts, "\n")
}

func renderHosts(payload map[string]any) string {
	hosts, _ := payload["hosts"].([]any)
	configPath := ""
	if path := textAt(payload, "config_path"); path != "" {
		configPath = "\n[config] " + path
	}
	if len(hosts) == 0 {
		return "没有配置 Windows 主机：用 WINPS_SSH=user@host，或在配置文件的 hosts 段添加一台。" + configPath
	}
	lines := make([]string, 0, len(hosts))
	for _, entry := range hosts {
		item, _ := entry.(map[string]any)
		mark := " "
		if flagAt(item, "default") {
			mark = "*"
		}
		extra := ""
		if value, ok := numberAt(item, "timeout"); ok && value > 0 {
			extra = fmt.Sprintf(" timeout=%.0f", value)
		}
		reuse := ""
		if value, ok := item["reuse"].(bool); ok && !value {
			reuse = " reuse=off"
		}
		ps := textAt(item, "ps")
		if ps == "" {
			ps = "auto"
		}
		lines = append(lines, mark+" "+dash(textAt(item, "name"))+"  "+dash(textAt(item, "ssh"))+"  ps="+ps+extra+reuse)
	}
	count := len(hosts)
	if value, ok := numberAt(payload, "count"); ok {
		count = int(value)
	}
	return strings.Join(lines, "\n") + fmt.Sprintf("\n[%d 台]", count) + configPath
}

func renderHostTest(payload map[string]any) string {
	parts := []string{"ok=" + boolText(flagAt(payload, "ok"))}
	for _, key := range []string{"whoami", "computer", "powershell", "os", "boot_time", "ssh_target"} {
		if value := textAt(payload, key); value != "" {
			parts = append(parts, key+"="+value)
		}
	}
	if elapsed, ok := numberAt(payload, "elapsed_ms"); ok {
		parts = append(parts, fmt.Sprintf("elapsed_ms=%.0f", elapsed))
	}
	// 解析字段已经覆盖探测脚本的 stdout；只有拿不到解析字段时才退回原始输出。
	if textAt(payload, "whoami") == "" && textAt(payload, "powershell") == "" {
		if stdout := normalizeMCPText(textAt(payload, "stdout")); stdout != "" {
			parts = append(parts, stdout)
		}
	}
	if stderr := normalizeMCPText(textAt(payload, "stderr")); stderr != "" {
		parts = append(parts, "[stderr]\n"+stderr)
	}
	if flagAt(payload, "timeout") {
		parts = append(parts, "[exit=timeout]")
	} else if code, ok := numberAt(payload, "exit_code"); ok {
		parts = append(parts, fmt.Sprintf("[exit=%.0f]", code))
	}
	return strings.Join(parts, "\n")
}

func renderHostStatus(payload map[string]any) string {
	parts := []string{}
	if cpu, ok := numberAt(payload, "cpu_percent"); ok {
		parts = append(parts, fmt.Sprintf("cpu=%.1f%%", cpu))
	}
	if total, ok := numberAt(payload, "mem_total_bytes"); ok {
		used := ""
		if free, hasFree := numberAt(payload, "mem_free_bytes"); hasFree {
			used = byteText(total-free) + " used / "
		}
		parts = append(parts, "mem="+used+byteText(total)+" total")
	}
	if boot := textAt(payload, "boot_time"); boot != "" {
		parts = append(parts, "boot="+boot)
	}
	if version := textAt(payload, "ps_version"); version != "" {
		parts = append(parts, "ps="+version)
	}
	if sampled := textAt(payload, "sampled_at"); sampled != "" {
		parts = append(parts, "sampled_at="+sampled)
	}
	if flagAt(payload, "stale") {
		parts = append(parts, "stale=true")
	}
	disks, _ := payload["disks"].([]any)
	diskLines := make([]string, 0, len(disks))
	for _, entry := range disks {
		item, _ := entry.(map[string]any)
		diskLines = append(diskLines,
			"  "+dash(textAt(item, "mount"))+"  free="+byteText(item["free_bytes"])+"  total="+byteText(item["total_bytes"]))
	}
	head := strings.Join(parts, " ")
	tail := ""
	if len(diskLines) > 0 {
		tail = "disks:\n" + strings.Join(diskLines, "\n")
	}
	switch {
	case head != "" && tail != "":
		return head + "\n" + tail
	case head != "":
		return head
	default:
		return tail
	}
}

func renderContent(payload map[string]any) string {
	content := normalizeMCPText(textAt(payload, "content"))
	hasMore := ""
	if flagAt(payload, "has_more") {
		hasMore = "true"
	}
	meta := joinFields(
		field("sha256", textAt(payload, "sha256")),
		field("bytes", numberText(payload, "bytes")),
		field("total_lines", numberText(payload, "total_lines")),
		field("offset", numberText(payload, "offset")),
		field("limit", numberText(payload, "limit")),
		field("has_more", hasMore),
		field("encoding", textAt(payload, "encoding")),
	)
	if meta == "" {
		return content
	}
	if content == "" {
		return "[" + meta + "]"
	}
	return content + "\n[" + meta + "]"
}

func renderEntries(payload map[string]any) string {
	entries, _ := payload["entries"].([]any)
	head := ""
	if path := textAt(payload, "path"); path != "" {
		head = "[" + path + "]"
	}
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		item, _ := entry.(map[string]any)
		mode := textAt(item, "mode")
		if mode == "" {
			mode = "-rw-"
			if flagAt(item, "is_dir") {
				mode = "drwx"
			}
		}
		size := numberText(item, "bytes")
		if flagAt(item, "is_dir") {
			size = "-"
		} else if size == "" {
			size = "0"
		}
		when := ""
		if stamp := textAt(item, "mtime"); stamp != "" {
			when = "  " + stamp
		}
		link := ""
		if target := textAt(item, "link"); target != "" {
			link = " -> " + target
		}
		lines = append(lines, mode+"  "+size+when+"  "+dash(textAt(item, "name"))+link)
	}
	count := len(entries)
	if value, ok := numberAt(payload, "count"); ok {
		count = int(value)
	}
	suffix := ""
	if flagAt(payload, "truncated") {
		suffix = "，已截断"
	}
	tail := fmt.Sprintf("[%d 项%s]", count, suffix)
	blocks := make([]string, 0, 3)
	if head != "" {
		blocks = append(blocks, head)
	}
	if len(lines) > 0 {
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	blocks = append(blocks, tail)
	return strings.Join(blocks, "\n")
}

func renderFileWrite(payload map[string]any) string {
	where := textAt(payload, "path")
	if flagAt(payload, "conflict") {
		return "[conflict] " + where + " 未写入：expected_sha256 与远端当前内容不一致（零写入）"
	}
	verified := "false"
	if flagAt(payload, "verified") {
		verified = "true"
	}
	modeApplied := ""
	if flagAt(payload, "mode_applied") {
		modeApplied = "true"
	}
	nonAtomic := ""
	if flagAt(payload, "non_atomic") {
		nonAtomic = "true"
	}
	meta := joinFields(
		field("bytes", numberText(payload, "bytes")),
		field("sha256", textAt(payload, "sha256")),
		field("verified", verified),
		field("mode_applied", modeApplied),
		field("non_atomic", nonAtomic),
	)
	head := "已写入"
	if where != "" {
		head = where + " 已写入"
	}
	if meta == "" {
		return head
	}
	return head + "\n[" + meta + "]"
}

func renderTransfer(payload map[string]any) string {
	verified := "false"
	if flagAt(payload, "verified") {
		verified = "true"
	}
	meta := joinFields(
		field("bytes", numberText(payload, "bytes")),
		field("verified", verified),
	)
	head := textAt(payload, "path")
	if head == "" {
		head = "传输完成"
	}
	if meta == "" {
		return head
	}
	return head + "\n[" + meta + "]"
}

func renderGeneric(payload map[string]any) string {
	keys := make([]string, 0, len(payload))
	for key := range payload {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		raw, err := json.Marshal(payload[key])
		if err != nil {
			continue
		}
		lines = append(lines, key+": "+string(raw))
	}
	return strings.Join(lines, "\n")
}

func numberText(payload map[string]any, key string) string {
	value, ok := numberAt(payload, key)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%.0f", value)
}

func boolText(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

// ------------------------------------------------------------------ 协议

func serveMCP(cfg *config, cfgPath string) int {
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	out := bufio.NewWriter(os.Stdout)
	for {
		line, err := in.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			var req rpcRequest
			if jerr := json.Unmarshal([]byte(trimmed), &req); jerr != nil {
				mcpSend(out, rpcResponse{Error: &rpcError{Code: -32700, Message: "JSON 解析失败"}})
			} else {
				handleRPC(cfg, cfgPath, out, req)
			}
		}
		if err != nil {
			return 0
		}
	}
}

func handleRPC(cfg *config, cfgPath string, out *bufio.Writer, req rpcRequest) {
	isNotify := len(req.ID) == 0
	_ = cfg
	_ = cfgPath
	switch req.Method {
	case "initialize":
		ver := "2024-11-05"
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &p) == nil && p.ProtocolVersion != "" {
			ver = p.ProtocolVersion
		}
		mcpSend(out, rpcResponse{ID: req.ID, Result: map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "remote-windows-powershell", "version": version},
		}})
	case "notifications/initialized", "initialized":
		// 通知无需响应
	case "ping":
		mcpSend(out, rpcResponse{ID: req.ID, Result: map[string]any{}})
	case "tools/list":
		mcpSend(out, rpcResponse{ID: req.ID, Result: map[string]any{"tools": mcpToolDefs()}})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			mcpSend(out, rpcResponse{ID: req.ID, Error: &rpcError{Code: -32602, Message: "params 无效"}})
			return
		}
		mcpSend(out, rpcResponse{ID: req.ID, Result: mcpCallTool(p.Name, p.Arguments)})
	default:
		if !isNotify {
			mcpSend(out, rpcResponse{ID: req.ID, Error: &rpcError{Code: -32601, Message: "未知方法: " + req.Method}})
		}
	}
}
