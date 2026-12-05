// winps - 远程 Windows PowerShell：零转义、UTF-8 正确、连接复用。
//
// 设计要点：
//   - 脚本一律走 -EncodedCommand（UTF-16LE base64）或远端 .ps1 文件，
//     不经过 cmd/bash 的引号地狱；
//   - 固定注入 UTF-8 输出编码 preamble，中文与 emoji 不再乱码；
//   - ssh ControlMaster 复用连接，后续调用只付 pwsh 启动时间；
//   - put/get 经用户目录中转，绕开 Windows 跨盘 scp 写 0 字节的坑。
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	progName = "winps"
	tmpName  = "winps-tmp"
	// Windows OpenSSH 把整条命令当单个 argv 交给 bash-Cygwin，实测 base64 超过
	// 约 8 KB 就被截断（pwsh 报 "EncodedCommand 未正确编码"）。按 UTF-16 单元数
	// 卡在 2800（≈7.4 KB base64），更长的脚本改走远端 .ps1 文件。
	encodedLimitUnits = 2800
	psFlags           = "-NoLogo -NoProfile -NonInteractive -OutputFormat Text"
	version           = "1.0.0"
)

type hostConfig struct {
	SSH     string `json:"ssh"`
	PS      string `json:"ps,omitempty"`
	Reuse   *bool  `json:"reuse,omitempty"`
	Timeout int    `json:"timeout,omitempty"`
}

type config struct {
	Default string                 `json:"default"`
	Hosts   map[string]*hostConfig `json:"hosts"`
	Reuse   *bool                  `json:"reuse,omitempty"`
	Timeout int                    `json:"timeout,omitempty"`
}

// target 是一次调用解析出来的连接参数。
type target struct {
	name    string
	ssh     string
	ps      string
	reuse   bool
	timeout time.Duration
	cfgPath string
	cfg     *config
	// consoleCP/cpKnown 缓存一次远端控制台代码页探测结果（F2：只有确认过才按它转码）
	consoleCP string
	cpKnown   bool
}

// defaultConfig 是空配置：主机参数属于部署方，不进仓库。
func defaultConfig() *config {
	return &config{Hosts: map[string]*hostConfig{}}
}

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "/root"
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(homeDir(), p[2:])
	}
	return p
}

func writable(path string) bool {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	probe := filepath.Join(dir, ".winps-probe")
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(probe)
	return true
}

func resolveConfigPath() string {
	var cands []string
	if p := os.Getenv("WINPS_CONFIG"); p != "" {
		cands = append(cands, expandHome(p))
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(homeDir(), ".config")
	}
	cands = append(cands, filepath.Join(base, "winps", "config.json"))
	cands = append(cands, "/tmp/winps/config.json")
	for _, p := range cands {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, p := range cands {
		if writable(p) {
			return p
		}
	}
	return cands[len(cands)-1]
}

func loadConfig() (*config, string) {
	path := resolveConfigPath()
	cfg := defaultConfig()
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, cfg); err != nil {
			fail("配置文件无法解析 %s: %v", path, err)
		}
		if cfg.Hosts == nil {
			cfg.Hosts = map[string]*hostConfig{}
		}
	} else {
		saveConfig(cfg, path)
	}
	applyDefaultHost(cfg)
	return cfg, path
}

// applyDefaultHost 只在配置里确实存在名为 windows 的主机时才兜底默认主机。
// 早先无条件把 cfg.Default 写成 "windows"，会让 resolveTarget 里
// 「没有配置主机但设了 WINPS_SSH」的分支永远走不到 —— 于是
// WINPS_SSH=user@host winps ... 报「未知主机 "windows"」（D5）。
func applyDefaultHost(cfg *config) {
	if cfg.Default != "" {
		return
	}
	if _, ok := cfg.Hosts["windows"]; ok {
		cfg.Default = "windows"
	}
}

func saveConfig(cfg *config, path string) {
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	os.WriteFile(path, append(raw, '\n'), 0o644)
}

// inMCPCall 为 true 时，致命错误转成 panic(toolError)，由 MCP 层变成一次工具调用失败，
// 而不是把整个 stdio server 干掉；inToolCall 同理，交给 `winps tool` 转成结构化 JSON 错误。
var (
	inMCPCall  bool
	inToolCall bool
)

func fail(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if inMCPCall {
		panic(toolError{msg})
	}
	if inToolCall {
		panic(toolFault{msg})
	}
	fmt.Fprintf(os.Stderr, "%s: %s\n", progName, msg)
	os.Exit(2)
}

func hostNames(cfg *config) []string {
	names := make([]string, 0, len(cfg.Hosts))
	for k := range cfg.Hosts {
		names = append(names, k)
	}
	return names
}

func resolveTarget(cfg *config, cfgPath, name string) *target {
	if name == "" {
		name = os.Getenv("WINPS_HOST")
	}
	if name == "" {
		name = cfg.Default
	}
	if name == "" && os.Getenv("WINPS_SSH") != "" {
		// 没有配置文件时，WINPS_SSH=user@host 也能直接用
		envPs := os.Getenv("WINPS_PWSH")
		if envPs == "" {
			envPs = "auto"
		}
		return &target{
			name:    "env",
			ssh:     os.Getenv("WINPS_SSH"),
			ps:      envPs,
			reuse:   true,
			timeout: 300 * time.Second,
			cfgPath: cfgPath,
			cfg:     cfg,
		}
	}
	if name == "" {
		fail("没有配置 Windows 主机：先写 %s（格式见 README），或设置 WINPS_SSH=user@host", cfgPath)
	}
	hc, ok := cfg.Hosts[name]
	if !ok || hc == nil {
		fail("未知主机 %q，可用：%s（写 %s 可添加）", name, strings.Join(hostNames(cfg), ", "), cfgPath)
	}
	t := &target{name: name, cfgPath: cfgPath, cfg: cfg}
	t.ssh = hc.SSH
	if t.ssh == "" {
		t.ssh = os.Getenv("WINPS_SSH")
	}
	if t.ssh == "" {
		fail("主机 %s 没有配置 ssh 目标（config 的 ssh 字段或 WINPS_SSH 环境变量）", name)
	}
	t.ps = hc.PS
	if t.ps == "" {
		t.ps = "auto"
	}
	if env := os.Getenv("WINPS_PWSH"); env != "" {
		t.ps = env
	}
	t.reuse = true
	if hc.Reuse != nil {
		t.reuse = *hc.Reuse
	} else if cfg.Reuse != nil {
		t.reuse = *cfg.Reuse
	}
	t.timeout = 300 * time.Second
	switch {
	case hc.Timeout > 0:
		t.timeout = time.Duration(hc.Timeout) * time.Second
	case cfg.Timeout > 0:
		t.timeout = time.Duration(cfg.Timeout) * time.Second
	}
	return t
}

func (t *target) controlArgs() []string {
	if !t.reuse {
		return nil
	}
	return []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=/tmp/winps-%C",
		"-o", "ControlPersist=600",
	}
}

func (t *target) sshArgs(remote string, tty bool) []string {
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15"}
	args = append(args, t.controlArgs()...)
	if tty {
		args = append(args, "-t")
	}
	return append(args, t.ssh, remote)
}

var errTimeout = errors.New("timeout")

// runCmd 执行一条本地进程（ssh/scp），带超时。
func runCmd(bin string, args []string, timeout time.Duration, stdin io.Reader) (int, []byte, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = stdin
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return -1, []byte(out.String()), []byte(errb.String()), errTimeout
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			return -1, []byte(out.String()), []byte(errb.String()), err
		}
	}
	return code, []byte(out.String()), []byte(errb.String()), nil
}

var (
	clixmlRe = regexp.MustCompile(`(?s)<S S="Error">(.*?)</S>`)
	ansiRe   = regexp.MustCompile("\x1b\\[[0-9;]*m")
)

// decodeStderr 把 stderr 还原成可读文本：CLIXML 解转义（含 _x005F_ 与 &#39; 实体）、
// 过滤泄漏的 preamble 行、剥离 ANSI。实现见本文件末尾「stderr 净化」一节（人类 CLI、MCP、tool 三条路径共用）。
func decodeStderr(raw []byte) string {
	return decodeStderrReadable(raw)
}

// stripSSHNoise 去掉 ssh 客户端本地的提示（主要是 post-quantum 警告），
// 它们不该进 agent 的命令输出。
func stripSSHNoise(s string) string {
	if !strings.Contains(s, "post-quantum") {
		return s
	}
	var keep []string
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if strings.Contains(line, "post-quantum") ||
			strings.Contains(line, "store now, decrypt later") ||
			strings.Contains(line, "openssh.com/pq.html") ||
			strings.HasPrefix(t, "** ") {
			continue
		}
		keep = append(keep, line)
	}
	return strings.TrimLeft(strings.Join(keep, "\n"), "\n")
}

// execSoft 与 exec 同一条 ssh 路径，但把超时/进程错误交回调用方（tool 模式要结构化结果）。
func (t *target) execSoft(remote string, timeout time.Duration) (int, []byte, []byte, error) {
	code, out, errb, err := runCmd("ssh", t.sshArgs(remote, false), timeout, nil)
	if err != nil {
		return code, out, errb, err
	}
	return code, out, []byte(stripSSHNoise(string(errb))), nil
}

func (t *target) exec(remote string, timeout time.Duration) (int, []byte, []byte) {
	code, out, errb, err := t.execSoft(remote, timeout)
	if err != nil {
		if errors.Is(err, errTimeout) {
			fail("超时（%s）。长任务请改用计划任务，或用 -t 提高上限。", timeout)
		}
		fail("无法执行 ssh: %v", err)
	}
	return code, out, errb
}

func preamble(psExe string, lax bool) []string {
	eap := "Stop"
	if lax {
		eap = "Continue"
	}
	lines := []string{
		"$ErrorActionPreference = '" + eap + "'",
		"$ProgressPreference = 'SilentlyContinue'",
		"[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new()",
		"[Console]::InputEncoding = [System.Text.UTF8Encoding]::new()",
		// wsl.exe 不看控制台代码页，固定吐 UTF-16LE，中文全成乱码。
		// WSL_UTF8=1 是 wsl 官方开关，只影响 wsl.exe，其它命令无副作用。
		"$env:WSL_UTF8 = '1'",
	}
	if !strings.Contains(strings.ToLower(psExe), "powershell.exe") {
		lines = append(lines, "$PSStyle.OutputRendering = 'PlainText'")
	}
	return lines
}

// encodedUnits 是脚本转成 UTF-16 后的单元数，决定 -EncodedCommand 会不会超长。
func encodedUnits(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// encodeCommand 生成 PowerShell 的 -EncodedCommand 参数（UTF-16LE + base64）。
func encodeCommand(script string) string {
	units := utf16.Encode([]rune(script))
	buf := make([]byte, len(units)*2)
	for i, v := range units {
		buf[i*2] = byte(v)
		buf[i*2+1] = byte(v >> 8)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// detectPS 决定远端用 pwsh（7.x）还是 powershell.exe（5.1）。
func (t *target) detectPSSoft(force string) (string, error) {
	switch force {
	case "ps5":
		return "powershell.exe", nil
	case "ps7":
		return "pwsh", nil
	}
	if t.ps != "" && t.ps != "auto" {
		return t.ps, nil
	}
	code, out, _, err := t.execSoft("command -v pwsh >/dev/null 2>&1 && echo pwsh || echo powershell.exe", 20*time.Second)
	if err != nil {
		return "", err
	}
	exe := "powershell.exe"
	if code == 0 {
		if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); len(lines) > 0 {
			if v := strings.TrimSpace(lines[len(lines)-1]); v != "" {
				exe = v
			}
		}
		// 探测失败时不写回配置，避免把错的 exe 固化下来
		if hc, ok := t.cfg.Hosts[t.name]; ok && hc != nil && hc.PS != exe {
			hc.PS = exe
			saveConfig(t.cfg, t.cfgPath)
		}
	}
	t.ps = exe
	return exe, nil
}

func (t *target) detectPS(force string) string {
	exe, err := t.detectPSSoft(force)
	if err != nil {
		fail("探测 PowerShell 失败: %v", err)
	}
	return exe
}

func buildScript(user, psExe string, lax bool) string {
	lines := preamble(psExe, lax)
	lines = append(lines, "", strings.TrimRight(user, "\r\n"))
	if !lax {
		// native 程序非零退出不会自动传导到 pwsh 退出码，这里补一刀
		lines = append(lines,
			"", "$__ok = $?", "$__lc = $global:LASTEXITCODE",
			"if (-not $__ok) { exit 1 }",
			"if ($__lc) { exit $__lc }")
	}
	return strings.Join(lines, "\n") + "\n"
}

// runViaFile 用于超出命令行长度上限的脚本：先落到远端用户目录再 -File 执行。
func (t *target) runViaFileSoft(body, psExe string, timeout time.Duration) (int, []byte, []byte, error) {
	name := fmt.Sprintf("script-%d-%d.ps1", time.Now().UnixNano(), os.Getpid())
	remoteRel := tmpName + "/" + name
	if _, _, _, err := t.execSoft("mkdir -p "+tmpName, 20*time.Second); err != nil {
		return -1, nil, nil, err
	}
	local := filepath.Join(os.TempDir(), "winps-"+name)
	payload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(body)...) // BOM 让 5.1 也按 UTF-8 读
	if err := os.WriteFile(local, payload, 0o600); err != nil {
		return -1, nil, nil, fmt.Errorf("写临时脚本失败: %v", err)
	}
	defer os.Remove(local)
	args := append(t.controlArgs(), "-q", local, t.ssh+":"+remoteRel)
	code, _, errb, err := runCmd("scp", args, 2*time.Minute, nil)
	if err != nil {
		return -1, nil, errb, err
	}
	if code != 0 {
		return -1, nil, errb, fmt.Errorf("上传脚本失败：%s", t.transferStderr(errb))
	}
	return t.execSoft(psExe+" "+psFlags+" -File "+remoteRel, timeout)
}

func (t *target) runViaFile(body, psExe string, timeout time.Duration) (int, []byte, []byte) {
	code, out, errb, err := t.runViaFileSoft(body, psExe, timeout)
	if err != nil {
		fail("%v", err)
	}
	return code, out, errb
}

func (t *target) runScript(script, force string, lax, raw bool, timeout time.Duration) (int, []byte, []byte) {
	_, code, out, errb, err := t.runScriptSoft(script, force, lax, raw, timeout)
	if err != nil {
		if errors.Is(err, errTimeout) {
			fail("超时（%s）。长任务请改用计划任务，或用 -t 提高上限。", timeout)
		}
		fail("%v", err)
	}
	return code, out, errb
}

func stdinIsTTY() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// cmdShell 直接开一个交互式远端 PowerShell，本地产出与远端 tty 直连。
func cmdShell(t *target, force string) int {
	psExe := t.detectPS(force)
	init := []string{
		"$ProgressPreference = 'SilentlyContinue'",
		"[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new()",
		"[Console]::InputEncoding = [System.Text.UTF8Encoding]::new()",
		"$env:WSL_UTF8 = '1'",
	}
	if !strings.Contains(strings.ToLower(psExe), "powershell.exe") {
		init = append(init, "$PSStyle.OutputRendering = 'PlainText'")
	}
	init = append(init,
		"Set-Location -LiteralPath $env:USERPROFILE",
		"Write-Host ('winps shell | PowerShell ' + $PSVersionTable.PSVersion + ' @ ' + $env:COMPUTERNAME + '  (exit 退出)') -ForegroundColor DarkGray")
	remote := "chcp 65001 >/dev/null 2>&1; " + psExe + " -NoLogo -NoProfile -NoExit -EncodedCommand " +
		encodeCommand(strings.Join(init, "\n"))
	cmd := exec.Command("ssh", t.sshArgs(remote, true)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return 1
	}
	return 0
}

func cmdPipe(t *target, file string, words []string, force string, lax, raw bool, timeout time.Duration) int {
	var script string
	switch {
	case file == "-":
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			fail("读 stdin 失败: %v", err)
		}
		script = string(data)
	case file != "":
		data, err := os.ReadFile(expandHome(file))
		if err != nil {
			fail("读不到脚本 %s: %v", file, err)
		}
		script = string(data)
	default:
		script = strings.Join(words, " ")
		if strings.TrimSpace(script) == "" {
			if stdinIsTTY() {
				return cmdShell(t, force)
			}
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				fail("读 stdin 失败: %v", err)
			}
			script = string(data)
		}
	}
	code, out, errb := t.runScript(script, force, lax, raw, timeout)
	if len(out) > 0 {
		os.Stdout.Write(out)
	}
	if len(errb) > 0 {
		text, _ := t.readableStderr(script, errb, lax, raw, timeout)
		fmt.Fprint(os.Stderr, text)
		if !strings.HasSuffix(text, "\n") {
			fmt.Fprintln(os.Stderr)
		}
	}
	return code
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// putFile 上传并校验字节数；返回给人和 MCP 共用的结果行。
// 真正实现在 tool.go 的 putFileInfo —— winps tool put 与 MCP 共用同一套逻辑。
func putFile(t *target, src, dst string) (string, error) {
	r, err := t.putFileInfo(src, dst)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s -> %s (%d 字节，已校验)", src, r.Path, r.Bytes), nil
}

// getFile 下载并校验字节数；真正实现在 tool.go 的 getFileInfo。
func getFile(t *target, src, dst string) (string, error) {
	r, err := t.getFileInfo(src, dst)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s -> %s (%d 字节，已校验)", src, r.Path, r.Bytes), nil
}

func cmdPut(t *target, src, dst string) int {
	msg, err := putFile(t, src, dst)
	if err != nil {
		fail("%v", err)
	}
	fmt.Println(msg)
	return 0
}

func cmdGet(t *target, src, dst string) int {
	msg, err := getFile(t, src, dst)
	if err != nil {
		fail("%v", err)
	}
	fmt.Println(msg)
	return 0
}

func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return -1
}

func cmdHosts(cfg *config) int {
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
		fmt.Printf("%s %-12s %-24s ps=%s\n", mark, name, sshT, psExe)
	}
	return 0
}

func usage() {
	fmt.Fprint(os.Stderr, strings.Join([]string{
		"winps " + version + " - 远程 Windows PowerShell",
		"",
		"  winps 'Get-Process | Sort CPU -Desc | Select -First 5'",
		"  winps -f local.ps1            本地脚本远程执行",
		"  echo 'Get-Date' | winps -     stdin 当脚本",
		"  winps shell                   交互式远端 PowerShell",
		"  winps put ./a.zip 'D:\\work\\a.zip'",
		"  winps get 'C:\\logs\\x.log' ./x.log",
		"  winps hosts                   列出主机",
		"  winps tool <verb> --json      结构化工具接口（verbs 见 winps tool）",
		"  winps mcp                     MCP stdio server（给 agent 当工具用）",
		"",
		"选项：-m/--host  -f/--file  --ps auto|ps7|ps5  -t/--timeout  --lax  --raw",
		"",
		"环境变量：WINPS_HOST WINPS_SSH WINPS_PWSH WINPS_CONFIG",
		"配置文件：~/.config/winps/config.json（不可写时回落 /tmp/winps/config.json）",
	}, "\n")+"\n")
}

func main() {
	args := os.Args[1:]
	cfg, cfgPath := loadConfig()

	if len(args) > 0 && (args[0] == "hosts" || args[0] == "list") {
		os.Exit(cmdHosts(cfg))
	}

	// 结构化工具接口：DSH 插件与 MCP server 的共同底座，输出与 OneSSH 同形的 JSON
	if len(args) > 0 && args[0] == "tool" {
		os.Exit(cmdTool(cfg, cfgPath, args[1:]))
	}

	// MCP stdio 服务器：工具表里暴露 winps_run / winps_put / winps_get / winps_hosts
	if len(args) > 0 && args[0] == "mcp" {
		os.Exit(serveMCP(cfg, cfgPath))
	}

	if len(args) > 0 {
		switch args[0] {
		case "shell", "put", "get":
			sub := args[0]
			fs := flag.NewFlagSet(progName+" "+sub, flag.ExitOnError)
			var host string
			fs.StringVar(&host, "m", "", "主机名")
			fs.StringVar(&host, "host", "", "主机名")
			ps := fs.String("ps", "auto", "auto|ps7|ps5")
			timeout := fs.Int("t", 0, "超时秒")
			fs.IntVar(timeout, "timeout", 0, "超时秒")
			fs.Parse(args[1:])
			t := resolveTarget(cfg, cfgPath, host)
			if *timeout > 0 {
				t.timeout = time.Duration(*timeout) * time.Second
			}
			rest := fs.Args()
			switch sub {
			case "shell":
				os.Exit(cmdShell(t, *ps))
			default:
				if len(rest) != 2 {
					fail("%s 需要两个参数：SRC DST", sub)
				}
				if sub == "put" {
					os.Exit(cmdPut(t, rest[0], rest[1]))
				}
				os.Exit(cmdGet(t, rest[0], rest[1]))
			}
		case "version", "-v", "--version":
			fmt.Println(progName, version)
			os.Exit(0)
		}
	}

	fs := flag.NewFlagSet(progName, flag.ExitOnError)
	fs.Usage = usage
	var host string
	fs.StringVar(&host, "m", "", "主机名")
	fs.StringVar(&host, "host", "", "主机名")
	file := fs.String("f", "", "本地 .ps1 文件，'-' 表示 stdin")
	fs.StringVar(file, "file", "", "本地 .ps1 文件，'-' 表示 stdin")
	ps := fs.String("ps", "auto", "auto|ps7|ps5")
	timeout := fs.Int("t", 0, "超时秒")
	fs.IntVar(timeout, "timeout", 0, "超时秒")
	lax := fs.Bool("lax", false, "不设 ErrorActionPreference=Stop")
	rawFlag := fs.Bool("raw", false, "不注入 preamble 与退出码补丁")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	t := resolveTarget(cfg, cfgPath, host)
	var limit time.Duration
	if *timeout > 0 {
		limit = time.Duration(*timeout) * time.Second
	}
	words := fs.Args()
	if *file == "" && len(words) == 1 && words[0] == "-" {
		*file = "-"
	}
	os.Exit(cmdPipe(t, *file, words, *ps, *lax, *rawFlag, limit))
}

// ---------------------------------------------------------------- stderr 净化
//
// 为什么需要这一层（D1 的根因）：
//   - PowerShell 把 -EncodedCommand 的整段文本先完整解析、再执行。语法错误发生在
//     任何语句运行之前，因此 preamble 里那两行 [Console]::OutputEncoding = UTF8 永远没机会执行。
//   - 于是 pwsh 7 用控制台代码页（中文 Windows 上是 CP936/GBK）把 ParserError 写进 stderr，
//     悬空的 UTF-8 解码在 Go 侧 json.Marshal 时被替换成 U+FFFD（每个坏字节一个）。
//   - 同理 $PSStyle.OutputRendering='PlainText' 也没执行，所以解析错误还带着 ANSI 颜色码。
//     证据：同一主机上 throw / Write-Error / 命令未找到（preamble 已生效）中文完全正常，
//     只有解析错误坏；英文脚本同样坏 → 与脚本语言无关，是本机化消息的渲染路径问题。
//
// 因此解析错误无法只靠 PowerShell 侧修（preamble 不可能先于解析执行），这里做「先判后补」：
//  1. 只要 stderr 仍是非法 UTF-8 且像解析错误，就用一次只解析不执行的远端调用
//     （Parser::ParseFile）在已切到 UTF-8 的会话里把同一条消息重讲一遍 —— 零副作用；
//  2. 拿不到就用本机 iconv 按 GB18030 兜底转码（可选外部工具，缺失则跳过）；
//  3. 仍然不行就把坏字节转义成十六进制字面量，绝不让 U+FFFD 出现在返回体里。
//
// clixmlEscapeRe 匹配 CLIXML 的 _xHHHH_ 转义（下划线本身被转义成 _x005F_）。
var clixmlEscapeRe = regexp.MustCompile(`_x([0-9A-Fa-f]{4})_`)

// clixmlTagRe 匹配残留的 CLIXML 标签片段（Objs / S 等）。
var clixmlTagRe = regexp.MustCompile(`</?(Objs|S|Props|Obj|I32)[^>]*>`)

// entityRe 匹配 XML 命名实体与数字实体（PS 5.1 会把单引号写成 &#39;）。
var entityRe = regexp.MustCompile(`&(#[0-9]+|#[xX][0-9A-Fa-f]+|lt|gt|quot|apos|amp);`)

// unescapeCLIXML 还原 CLIXML 文本转义与 XML 实体。
// 单趟扫描：_x005F_x000D_ 会先还原 _x005F_ 得到字面 _x000D_，不会被二次解码。
func unescapeCLIXML(s string) string {
	if strings.Contains(s, "_x") {
		s = clixmlEscapeRe.ReplaceAllStringFunc(s, func(m string) string {
			n, err := strconv.ParseUint(m[2:6], 16, 32)
			if err != nil {
				return m
			}
			return string(rune(n))
		})
	}
	if strings.Contains(s, "&") {
		s = entityRe.ReplaceAllStringFunc(s, func(m string) string {
			body := strings.TrimSuffix(strings.TrimPrefix(m, "&"), ";")
			switch body {
			case "lt":
				return "<"
			case "gt":
				return ">"
			case "quot":
				return "\""
			case "apos":
				return "'"
			case "amp":
				return "&"
			}
			if strings.HasPrefix(body, "#x") || strings.HasPrefix(body, "#X") {
				if n, err := strconv.ParseUint(body[2:], 16, 32); err == nil {
					return string(rune(n))
				}
				return m
			}
			if strings.HasPrefix(body, "#") {
				if n, err := strconv.ParseUint(body[1:], 10, 32); err == nil {
					return string(rune(n))
				}
			}
			return m
		})
	}
	// CLIXML 用 _x000D_/_x000A_ 表示 CRLF，统一成 LF
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// preambleNoise 列出我们注入脚本的每一行（两种 ps、两种 lax 的并集），
// 这些行只会出现在 CLIXML 的错误上下文里，属于实现泄漏，不该给调用方看到。
func preambleNoise() map[string]bool {
	set := map[string]bool{}
	for _, lax := range []bool{false, true} {
		for _, exe := range []string{"powershell.exe", "pwsh"} {
			for _, line := range preamble(exe, lax) {
				if t := strings.TrimSpace(line); t != "" {
					set[t] = true
				}
			}
		}
	}
	for _, extra := range []string{
		"$__ok = $?",
		"$__lc = $global:LASTEXITCODE",
		"if (-not $__ok) { exit 1 }",
		"if ($__lc) { exit $__lc }",
	} {
		set[extra] = true
	}
	return set
}

// stripPreambleNoise 去掉泄漏进来的注入语句、残留标签与 PS 的定位块。
func stripPreambleNoise(s string) string {
	noise := preambleNoise()
	lines := strings.Split(s, "\n")
	keep := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" && len(keep) > 0 && strings.TrimSpace(keep[len(keep)-1]) == "" {
			continue // 折叠连续空行
		}
		if noise[trimmed] {
			continue
		}
		if trimmed == "#< CLIXML" || strings.HasPrefix(trimmed, "__WINPS_META__") {
			continue
		}
		// PS 的定位块（At line: / + CategoryInfo / ~~~）对调用方没有价值，只留真正的消息
		if isPSErrorNoise(trimmed) {
			continue
		}
		if trimmed == "" && len(keep) == 0 {
			continue
		}
		keep = append(keep, line)
	}
	return strings.TrimRight(strings.Join(keep, "\n"), "\n")
}

// decodeStderrReadable 把原始 stderr 变成可直接阅读的文本：
// ANSI 一律剥掉（解析错误路径没有 preamble，pwsh 7 会带颜色码）；
// 只有 CLIXML 才做转义还原与噪音过滤，普通程序输出原样保留。
func decodeStderrReadable(raw []byte) string {
	s := string(raw)
	out := s
	if strings.Contains(s, "#< CLIXML") {
		if parts := clixmlRe.FindAllStringSubmatch(s, -1); len(parts) > 0 {
			var b strings.Builder
			for _, p := range parts {
				b.WriteString(p[1])
			}
			out = b.String()
		}
		out = clixmlTagRe.ReplaceAllString(out, "")
		out = unescapeCLIXML(out)
		out = stripPreambleNoise(out)
	}
	return ansiRe.ReplaceAllString(out, "")
}

// looksLikeParserError 只认 ASCII 的类型名，避免被本机化文本或乱码影响判断。
func looksLikeParserError(s string) bool {
	return strings.Contains(s, "ParserError") || strings.Contains(s, "ParseException")
}

// escapeInvalidBytes 把非法 UTF-8 字节转成十六进制字面量：信息不丢，也不会变成 U+FFFD。
func escapeInvalidBytes(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "\\x%02x", s[i])
			i++
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// consoleCodePageEnc 把 Windows 控制台代码页映射到 iconv 的源编码名。
// 只映射能确定对应关系的；未知代码页一律不转码 —— 宁可用无损 \xNN，也不静默替换字符。
var consoleCodePageEnc = map[string]string{
	"936":   "GB18030", // 简体中文（GBK/CP936），GB18030 是其超集
	"54936": "GB18030",
	"20936": "GB18030",
	"950":   "BIG5",
	"932":   "CP932",
	"949":   "CP949",
	"1361":  "JOHAB",
	"1250":  "CP1250",
	"1251":  "CP1251",
	"1252":  "CP1252",
	"874":   "CP874",
	"437":   "CP437",
	"850":   "CP850",
}

var codepageRe = regexp.MustCompile(`[0-9]{3,5}`)

// iconvTo 用本机 iconv 做一次显式转码（可选外部工具，不是必需运行时依赖）。
func iconvTo(enc, s string) (string, bool) {
	path, err := exec.LookPath("iconv")
	if err != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-f", enc, "-t", "UTF-8")
	cmd.Stdin = strings.NewReader(s)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return "", false
	}
	if !utf8.Valid(out.Bytes()) {
		return "", false
	}
	return out.String(), true
}

// transcodeKnown 只在【代码页已确认】时按该代码页转码。
// cp 为空或不在映射表里返回 false，调用方必须走无损转义：
// 无条件拿 GB18030 去猜会把 cp1252 的 "Grüße" 变成错字（0xFC 0xDF 被当双字节）。
func transcodeKnown(s, cp string) (string, bool) {
	enc, ok := consoleCodePageEnc[strings.TrimSpace(cp)]
	if !ok {
		return "", false
	}
	return iconvTo(enc, s)
}

// detectConsoleCodePage 问一次远端的控制台代码页。
// 这条命令不带 -EncodedCommand，因此走的是默认代码页，而不是我们 preamble 设的 65001。
// 环境变量 WINPS_CONSOLE_CODEPAGE 优先（chcp 不可用时的显式出口）。
func (t *target) detectConsoleCodePage() (string, bool) {
	if env := strings.TrimSpace(os.Getenv("WINPS_CONSOLE_CODEPAGE")); env != "" {
		return env, true
	}
	if t.cpKnown {
		return t.consoleCP, t.consoleCP != ""
	}
	t.cpKnown = true
	if t.ssh == "" {
		return "", false
	}
	code, out, _, err := t.execSoft("chcp.com 2>/dev/null || chcp", 20*time.Second)
	if err != nil || code != 0 {
		return "", false
	}
	// 中英文 chcp 输出都只取数字：「Active code page: 936」/「活动代码页: 936」
	if m := codepageRe.FindString(string(out)); m != "" {
		t.consoleCP = m
		return m, true
	}
	return "", false
}

// transferStderr 是「没有脚本上下文」的 stderr 出口（scp/ssh/远端落盘失败等）：
// 解码 → 仅在代码页已确认时转码 → 否则无损转义，并附一行说明，避免静默替换。
func (t *target) transferStderr(raw []byte) string {
	text, how := t.readableStderr("", raw, false, false, 0)
	switch {
	case strings.HasPrefix(how, "transcoded:"):
		text += "\n（提示：报告文本不是 UTF-8，已按控制台代码页 " + strings.TrimPrefix(how, "transcoded:") + " 转码）"
	case how == "escaped":
		text += "\n（提示：报告文本含非 UTF-8 字节且无法确认代码页，已按 \\xNN 无损转义）"
	}
	return text
}

// reparseForStderr 用「只解析、不执行」的远端调用，把同一条消息在已切到 UTF-8 的会话里
// 重新讲一遍。前提是调用方已经确认原错误是解析错误（脚本根本没执行），所以零副作用：
// 这里只调用 Parser::ParseFile，不 Invoke。
func (t *target) reparseForStderr(script string, lax bool, timeout time.Duration) (string, bool) {
	if strings.TrimSpace(script) == "" {
		return "", false
	}
	psExe, err := t.detectPSSoft("auto")
	if err != nil {
		return "", false
	}
	name := fmt.Sprintf("diag-%d-%d.ps1", time.Now().UnixNano(), os.Getpid())
	remoteRel := tmpName + "/" + name
	local := filepath.Join(os.TempDir(), "winps-"+name)
	// 带 BOM：让 5.1 与 7 都按 UTF-8 读这个诊断文件
	payload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(script)...)
	if werr := os.WriteFile(local, payload, 0o600); werr != nil {
		return "", false
	}
	defer os.Remove(local)
	if _, _, _, eerr := t.execSoft("mkdir -p "+tmpName, 20*time.Second); eerr != nil {
		return "", false
	}
	args := append(t.controlArgs(), "-q", local, t.ssh+":"+remoteRel)
	if code, _, _, serr := runCmd("scp", args, 2*time.Minute, nil); serr != nil || code != 0 {
		return "", false
	}
	defer func() {
		// 尽力清理，失败不影响结果
		t.execSoft("rm -f "+tmpName+"/"+name, 20*time.Second)
	}()

	lines := preamble(psExe, lax)
	lines = append(lines,
		"",
		"$__diag = Join-Path $env:USERPROFILE "+psQuote(remoteRel),
		"$__tokens = $null",
		"$__errors = $null",
		"[System.Management.Automation.Language.Parser]::ParseFile($__diag, [ref]$__tokens, [ref]$__errors) | Out-Null",
		"if ($__errors -and $__errors.Count -gt 0) {",
		"  foreach ($__e in $__errors) { [Console]::Error.WriteLine(('line {0}: {1}' -f $__e.Extent.StartLineNumber, $__e.Message)) }",
		"  exit 1",
		"}",
		"exit 0")
	wrapper := strings.Join(lines, "\n") + "\n"
	_, _, errb, ferr := t.execSoft(psExe+" "+psFlags+" -EncodedCommand "+encodeCommand(wrapper), timeout)
	if ferr != nil {
		return "", false
	}
	text := decodeStderrReadable(errb)
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) {
		return "", false
	}
	return text, true
}

// readableStderr 是工具/人类两条路径共用的 stderr 出口：
// 解码 → 解析错误兜底 → 转义，保证返回体永远是合法 UTF-8 且不含 ANSI。
func (t *target) readableStderr(script string, raw []byte, lax, rawMode bool, timeout time.Duration) (string, string) {
	decoded := decodeStderrReadable(raw)
	if strings.TrimSpace(decoded) == "" {
		return "", ""
	}
	if utf8.ValidString(decoded) {
		return decoded, "decoded"
	}
	if !rawMode && looksLikeParserError(decoded) {
		if fixed, ok := t.reparseForStderr(script, lax, timeout); ok {
			return fixed, "reparsed"
		}
	}
	// F2：只有确认了控制台代码页才转码；否则无损转义，绝不猜
	if cp, ok := t.detectConsoleCodePage(); ok {
		if fixed, ok := transcodeKnown(decoded, cp); ok {
			return fixed, "transcoded:" + cp
		}
	}
	return escapeInvalidBytes(decoded), "escaped"
}
