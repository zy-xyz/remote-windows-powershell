package main

// MCP stdio 服务器：把 winps 暴露成 MCP 工具，让会话在工具表里直接看到。
// 传输是换行分隔的 JSON-RPC 2.0；stdout 只允许出现协议消息。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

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

// toolError 让 fail() 在 MCP 模式下变成一次工具调用失败，而不是退出整个 server 进程。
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
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func mcpToolDefs() []any {
	hostProp := map[string]any{"type": "string", "description": "主机名，省略则用配置里的 default"}
	str := func(desc string) map[string]any {
		return map[string]any{"type": "string", "description": desc}
	}
	return []any{
		map[string]any{
			"name":        "run",
			"description": "在远端 Windows 主机执行 PowerShell 代码（可多行）。命令走 -EncodedCommand，引号、换行、中文都不需要转义；输出是 UTF-8 文本，附带退出码。",
			"inputSchema": schema(map[string]any{
				"command": str("PowerShell 代码，可以多行"),
				"host":    hostProp,
				"timeout": map[string]any{"type": "integer", "description": "超时秒数，默认 300"},
				"lax":     map[string]any{"type": "boolean", "description": "true 时不设 ErrorActionPreference=Stop"},
			}, []string{"command"}),
		},
		map[string]any{
			"name":        "put",
			"description": "上传本地文件到 Windows 主机。经 ~/winps-tmp 中转后再落到目标路径，并校验字节数。",
			"inputSchema": schema(map[string]any{
				"local":  str("本地文件路径"),
				"remote": str("远端 Windows 路径，例如 D:\\work\\a.zip"),
				"host":   hostProp,
			}, []string{"local", "remote"}),
		},
		map[string]any{
			"name":        "get",
			"description": "从 Windows 主机下载文件到本地。经 ~/winps-tmp 中转并校验字节数。",
			"inputSchema": schema(map[string]any{
				"remote": str("远端 Windows 路径"),
				"local":  str("本地落地路径"),
				"host":   hostProp,
			}, []string{"remote", "local"}),
		},
		map[string]any{
			"name":        "hosts",
			"description": "列出 winps 配置里的 Windows 主机：名字、ssh 目标、PowerShell 版本。",
			"inputSchema": schema(map[string]any{}, nil),
		},
	}
}

func mcpToolResult(text string, isErr bool) map[string]any {
	// PowerShell 输出是 CRLF，统一成 LF，省得 agent 上下文里全是控制字符
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
		"isError": isErr,
	}
}

func hostsText(cfg *config) string {
	var b strings.Builder
	for name, h := range cfg.Hosts {
		mark := " "
		if name == cfg.Default {
			mark = "*"
		}
		sshT, psExe := "-", "auto"
		if h != nil {
			if h.SSH != "" {
				sshT = h.SSH
			}
			if h.PS != "" {
				psExe = h.PS
			}
		}
		fmt.Fprintf(&b, "%s %-12s %-24s ps=%s\n", mark, name, sshT, psExe)
	}
	return b.String()
}

type callArgs struct {
	Command string `json:"command"`
	Host    string `json:"host"`
	Timeout int    `json:"timeout"`
	Lax     bool   `json:"lax"`
	Local   string `json:"local"`
	Remote  string `json:"remote"`
}

// mcpCall 执行一次工具调用；致命错误被 fail() 转成 toolError 后在这里恢复。
func mcpCall(cfg *config, cfgPath, name string, raw json.RawMessage) (out map[string]any) {
	var args callArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return mcpToolResult("参数解析失败: "+err.Error(), true)
		}
	}
	inMCPCall = true
	defer func() {
		inMCPCall = false
		if r := recover(); r != nil {
			if te, ok := r.(toolError); ok {
				out = mcpToolResult(te.msg, true)
				return
			}
			panic(r)
		}
	}()

	t := resolveTarget(cfg, cfgPath, args.Host)
	switch name {
	case "hosts":
		return mcpToolResult(hostsText(cfg), false)
	case "run":
		if strings.TrimSpace(args.Command) == "" {
			return mcpToolResult("command 不能为空", true)
		}
		limit := time.Duration(0)
		if args.Timeout > 0 {
			limit = time.Duration(args.Timeout) * time.Second
		}
		code, stdout, stderr := t.runScript(args.Command, "auto", args.Lax, false, limit)
		body := string(stdout)
		if len(stderr) > 0 {
			body += "[stderr]\n" + decodeStderr(stderr)
		}
		body += fmt.Sprintf("\n[exit=%d]", code)
		return mcpToolResult(body, code != 0)
	case "put":
		msg, err := putFile(t, args.Local, args.Remote)
		if err != nil {
			return mcpToolResult(err.Error(), true)
		}
		return mcpToolResult(msg, false)
	case "get":
		msg, err := getFile(t, args.Remote, args.Local)
		if err != nil {
			return mcpToolResult(err.Error(), true)
		}
		return mcpToolResult(msg, false)
	default:
		return mcpToolResult("未知工具: "+name, true)
	}
}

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
		mcpSend(out, rpcResponse{ID: req.ID, Result: mcpCall(cfg, cfgPath, p.Name, p.Arguments)})
	default:
		if !isNotify {
			mcpSend(out, rpcResponse{ID: req.ID, Error: &rpcError{Code: -32601, Message: "未知方法: " + req.Method}})
		}
	}
}
