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
	if cfg.Default == "" {
		cfg.Default = "windows"
	}
	return cfg, path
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
// 而不是把整个 stdio server 干掉。
var inMCPCall bool

func fail(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if inMCPCall {
		panic(toolError{msg})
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
	htmlPair = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", "\"", "&apos;", "'", "&amp;", "&")
)

// decodeStderr 把 PowerShell 5.1 在非 tty 下写出的 CLIXML 错误还原成可读文本。
func decodeStderr(raw []byte) string {
	s := string(raw)
	if !strings.Contains(s, "#< CLIXML") {
		return s
	}
	parts := clixmlRe.FindAllStringSubmatch(s, -1)
	if len(parts) == 0 {
		return s
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p[1])
	}
	out := b.String()
	out = strings.ReplaceAll(out, "_x000D__x000A_", "\n")
	out = strings.ReplaceAll(out, "_x000A_", "\n")
	out = strings.ReplaceAll(out, "_x000D_", "\n")
	out = htmlPair.Replace(out)
	return ansiRe.ReplaceAllString(out, "")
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

func (t *target) exec(remote string, timeout time.Duration) (int, []byte, []byte) {
	code, out, errb, err := runCmd("ssh", t.sshArgs(remote, false), timeout, nil)
	if err != nil {
		if errors.Is(err, errTimeout) {
			fail("超时（%s）。长任务请改用计划任务，或用 -t 提高上限。", timeout)
		}
		fail("无法执行 ssh: %v", err)
	}
	return code, out, []byte(stripSSHNoise(string(errb)))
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
func (t *target) detectPS(force string) string {
	switch force {
	case "ps5":
		return "powershell.exe"
	case "ps7":
		return "pwsh"
	}
	if t.ps != "" && t.ps != "auto" {
		return t.ps
	}
	_, out, _ := t.exec("command -v pwsh >/dev/null 2>&1 && echo pwsh || echo powershell.exe", 20*time.Second)
	exe := "powershell.exe"
	if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); len(lines) > 0 {
		if v := strings.TrimSpace(lines[len(lines)-1]); v != "" {
			exe = v
		}
	}
	if hc, ok := t.cfg.Hosts[t.name]; ok && hc != nil {
		hc.PS = exe
		saveConfig(t.cfg, t.cfgPath)
	}
	t.ps = exe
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
func (t *target) runViaFile(body, psExe string, timeout time.Duration) (int, []byte, []byte) {
	name := fmt.Sprintf("script-%d-%d.ps1", time.Now().UnixNano(), os.Getpid())
	remoteRel := tmpName + "/" + name
	t.exec("mkdir -p "+tmpName, 20*time.Second)
	local := filepath.Join(os.TempDir(), "winps-"+name)
	payload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(body)...) // BOM 让 5.1 也按 UTF-8 读
	if err := os.WriteFile(local, payload, 0o600); err != nil {
		fail("写临时脚本失败: %v", err)
	}
	defer os.Remove(local)
	args := append(t.controlArgs(), "-q", local, t.ssh+":"+remoteRel)
	code, _, errb, err := runCmd("scp", args, 2*time.Minute, nil)
	if err != nil || code != 0 {
		fail("上传脚本失败：%s", decodeStderr(errb))
	}
	return t.exec(psExe+" "+psFlags+" -File "+remoteRel, timeout)
}

func (t *target) runScript(script, force string, lax, raw bool, timeout time.Duration) (int, []byte, []byte) {
	psExe := t.detectPS(force)
	if timeout <= 0 {
		timeout = t.timeout
	}
	body := script
	if !raw {
		body = buildScript(script, psExe, lax)
	}
	if !raw && encodedUnits(body) > encodedLimitUnits {
		return t.runViaFile(body, psExe, timeout)
	}
	return t.exec(psExe+" "+psFlags+" -EncodedCommand "+encodeCommand(body), timeout)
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
		fmt.Fprint(os.Stderr, decodeStderr(errb))
	}
	return code
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func lastLine(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.TrimSpace(lines[len(lines)-1])
}

// putFile 上传并校验字节数；返回给人和 MCP 共用的结果行。
func putFile(t *target, src, dst string) (string, error) {
	fi, err := os.Stat(src)
	if err != nil || fi.IsDir() {
		return "", fmt.Errorf("本地文件不存在：%s", src)
	}
	size := fi.Size()
	base := filepath.Base(src)
	t.exec("mkdir -p "+tmpName, 20*time.Second)
	args := append(t.controlArgs(), "-q", src, t.ssh+":"+tmpName+"/"+base)
	code, _, errb, err := runCmd("scp", args, t.timeout, nil)
	if err != nil || code != 0 {
		return "", fmt.Errorf("上传失败：%s", decodeStderr(errb))
	}
	ps := strings.Join([]string{
		"$t = Join-Path (Join-Path $env:USERPROFILE " + psQuote(tmpName) + ") " + psQuote(base),
		"$d = " + psQuote(dst),
		"if (Test-Path -LiteralPath $d -PathType Container) { $d = Join-Path $d " + psQuote(base) + " }",
		"Move-Item -Force -LiteralPath $t -Destination $d",
		"(Get-Item -LiteralPath $d).Length",
	}, "\n")
	code, out, errb := t.runScript(ps, "auto", false, false, t.timeout)
	if code != 0 {
		return "", fmt.Errorf("远端落盘失败：%s", decodeStderr(errb))
	}
	remote := lastLine(out)
	if n, perr := strconv.ParseInt(remote, 10, 64); perr != nil || n != size {
		return "", fmt.Errorf("大小校验不一致：本地 %d 字节，远端 %s", size, remote)
	}
	return fmt.Sprintf("%s -> %s (%d 字节，已校验)", src, dst, size), nil
}

// getFile 下载并校验字节数。
func getFile(t *target, src, dst string) (string, error) {
	base := filepath.Base(strings.ReplaceAll(src, "\\", "/"))
	t.exec("mkdir -p "+tmpName, 20*time.Second)
	ps := strings.Join([]string{
		"$s = " + psQuote(src),
		"$t = Join-Path (Join-Path $env:USERPROFILE " + psQuote(tmpName) + ") " + psQuote(base),
		"Copy-Item -Force -LiteralPath $s -Destination $t",
		"(Get-Item -LiteralPath $t).Length",
	}, "\n")
	code, out, errb := t.runScript(ps, "auto", false, false, t.timeout)
	if code != 0 {
		return "", fmt.Errorf("远端读取失败：%s", decodeStderr(errb))
	}
	expect := lastLine(out)
	outPath := dst
	if fi, serr := os.Stat(dst); serr == nil && fi.IsDir() {
		outPath = filepath.Join(dst, base)
	}
	args := append(t.controlArgs(), "-q", t.ssh+":"+tmpName+"/"+base, outPath)
	code, _, errb, err := runCmd("scp", args, t.timeout, nil)
	if err != nil || code != 0 {
		return "", fmt.Errorf("下载失败：%s", decodeStderr(errb))
	}
	if n, perr := strconv.ParseInt(expect, 10, 64); perr != nil || n != fileSize(outPath) {
		return "", fmt.Errorf("大小校验不一致：远端 %s 字节，本地 %d", expect, fileSize(outPath))
	}
	return fmt.Sprintf("%s -> %s (%d 字节，已校验)", src, outPath, fileSize(outPath)), nil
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
