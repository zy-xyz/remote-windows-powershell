package main

// tool 子命令：winps tool <verb> [--json] —— 给 DSH Host 插件与 MCP server 共用的
// 结构化接口，输出一次性 JSON（单个对象 + 末尾换行），字段与 OneSSH 的工具形态对齐。
//
// 底座约束（docs/TOOL-CONTRACT.md §1）：插件与 MCP 都只调这里，
// 哈希校验、行号切片、截断、artifact 落盘全部在 Go 里做一次，Node 侧不重实现业务逻辑。
//
// 输入：命令行 flag；或 --stdin 时从 stdin 读一个 JSON 对象（JSON 里出现的键覆盖 flag）。
// 输出：成功 -> 各工具自己的字段 + §3.2 公共包络；失败 -> 同一对象上加 error 字段，
//       进程退出码 1。远端非零退出不是工具错误（exit_code 照实返回，进程仍退 0）。
//
// 非 exec 工具的 stdout/output 字段是「给人看的文本形态」，与其 structuredContent 信息等价
// （contract §3.2）；exec 的 stdout/output 就是远端真实输出。

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	metaMarker      = "__WINPS_META__"
	artifactTTL     = 7 * 24 * time.Hour
	defaultMaxLines = 200
	maxMaxLines     = 5000
	maxTimeoutSec   = 600
	fileReadMaxByte = 4 << 20
	fileListMax     = 1000
	statusStaleSec  = 60
	// cwdMissingMarker 是脚本里标记「cwd 不存在」的哨兵，Go 侧据此转成工具错误
	cwdMissingMarker = "__WINPS_CWD_MISSING__ "
)

// toolFault 让 fail() 在 tool 模式下变成一次结构化错误，而不是杀掉进程。
type toolFault struct{ msg string }

func (e toolFault) Error() string { return e.msg }

// ---------------------------------------------------------------- 参数

// toolArgs 里全部是指针：flag 先填一遍，--stdin 的 JSON 再按下标覆盖。
// json.Unmarshal 只改 JSON 里出现的键，天然得到「JSON 覆盖 flag」的合并语义。
type toolArgs struct {
	Host          *string `json:"host"`
	Timeout       *int    `json:"timeout"`
	Script        *string `json:"script"`
	Cwd           *string `json:"cwd"`
	Lax           *bool   `json:"lax"`
	Raw           *bool   `json:"raw"`
	PS            *string `json:"ps"`
	MaxLines      *int    `json:"max_lines"`
	Tail          *bool   `json:"tail"`
	Path          *string `json:"path"`
	Offset        *int    `json:"offset"`
	Limit         *int    `json:"limit"`
	Content       *string `json:"content"`
	Local         *string `json:"local"`
	Remote        *string `json:"remote"`
	Mode          *string `json:"mode"`
	ExpectedSHA   *string `json:"expected_sha256"`
	CreateParents *bool   `json:"create_parents"`
	ArtifactID    *string `json:"artifact_id"`
	Grep          *string `json:"grep"`
	Fresh         *bool   `json:"fresh"`
}

// newToolArgs 预置全部指针：flag.StringVar 需要非 nil 的接收者，
// 预置过的默认值也让 --stdin 只覆盖 JSON 里出现的键。
func newToolArgs() *toolArgs {
	str := func(s string) *string { return &s }
	num := func(n int) *int { return &n }
	bl := func(b bool) *bool { return &b }
	return &toolArgs{
		Host:          str(""),
		Timeout:       num(0),
		Script:        str(""),
		Cwd:           str(""),
		Lax:           bl(false),
		Raw:           bl(false),
		PS:            str("auto"),
		MaxLines:      num(defaultMaxLines),
		Tail:          bl(false),
		Path:          str(""),
		Offset:        num(1),
		Limit:         num(0),
		Content:       str(""),
		Local:         str(""),
		Remote:        str(""),
		Mode:          str(""),
		ExpectedSHA:   str(""),
		CreateParents: bl(false),
		ArtifactID:    str(""),
		Grep:          str(""),
		Fresh:         bl(false),
	}
}

func (a *toolArgs) s(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (a *toolArgs) n(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func (a *toolArgs) b(p *bool) bool {
	return p != nil && *p
}

// dur 取本机等待上限：未设置用 fallback，超界按 600 秒截断而不是报错。
func (a *toolArgs) dur(fallback time.Duration) time.Duration {
	n := a.n(a.Timeout)
	if n <= 0 {
		return fallback
	}
	if n > maxTimeoutSec {
		n = maxTimeoutSec
	}
	return time.Duration(n) * time.Second
}

// ---------------------------------------------------------------- 输出

func emitJSON(value map[string]any) {
	raw, err := json.Marshal(value)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: 序列化失败: %v\n", progName, err)
		os.Exit(1)
	}
	os.Stdout.Write(append(raw, '\n'))
}

// emitToolError 输出错误。--json 时是带 error 键的对象（res 里已有字段如 expired 会带上）；
// 人类模式下按契约 §3.2 打一行 [exit=error] <tool>: <message>，不再吐 JSON 给终端。
func emitToolError(verb string, res map[string]any, err error, jsonOut bool) int {
	if res == nil {
		res = map[string]any{}
	}
	res["error"] = err.Error()
	res["tool"] = verb
	if !jsonOut {
		fmt.Fprintf(os.Stderr, "[exit=error] %s: %s\n", verb, err.Error())
		return 1
	}
	emitJSON(res)
	return 1
}

// ---------------------------------------------------------------- artifact

func artifactDir() string {
	dir := filepath.Join(os.TempDir(), "winps-artifacts")
	os.MkdirAll(dir, 0o755)
	return dir
}

// pruneArtifacts 顺手清掉超过 7 天的 artifact（文档承诺，不起定时任务）。
func pruneArtifacts(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cut := time.Now().Add(-artifactTTL)
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		if fi, ferr := e.Info(); ferr == nil && fi.ModTime().Before(cut) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// saveArtifact 落盘完整输出，文件名即 run_id。失败返回空串（调用方置 output_recorded=false）。
func saveArtifact(runID, content string) string {
	dir := artifactDir()
	pruneArtifacts(dir)
	if err := os.WriteFile(filepath.Join(dir, runID+".txt"), []byte(content), 0o600); err != nil {
		return ""
	}
	return runID
}

var artifactIDRe = regexp.MustCompile(`^[0-9]+-[0-9]+$`)

func newRunID() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
}

// ---------------------------------------------------------------- 文本工具

func normalizeLF(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func countLines(text string) int {
	if text == "" {
		return 0
	}
	return strings.Count(text, "\n") + 1
}

func headLines(text string, max int) string {
	if max <= 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= max {
		return text
	}
	return strings.Join(lines[:max], "\n")
}

func tailLines(text string, max int) string {
	if max <= 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= max {
		return text
	}
	return strings.Join(lines[len(lines)-max:], "\n")
}

// composeOutput 与 index.js / mcp.go 的 renderExec() 输出同形：stdout，再一段 [stderr]。
func composeOutput(stdout, stderr string) string {
	switch {
	case stderr == "":
		return stdout
	case stdout == "":
		return "[stderr]\n" + stderr
	default:
		return strings.TrimRight(stdout, "\n") + "\n[stderr]\n" + stderr
	}
}

// splitMeta 剥离脚本末尾写入的 __WINPS_META__ 行，拿到脚本结束时的远端目录。
// 用 LastIndex：用户输出里出现同名前缀不会误切。
func splitMeta(stdout string) (string, string) {
	idx := strings.LastIndex(stdout, metaMarker)
	if idx < 0 {
		return stdout, ""
	}
	tail := stdout[idx+len(metaMarker):]
	body := stdout[:idx]
	if nl := strings.Index(tail, "\n"); nl >= 0 {
		tail = tail[:nl]
	}
	return strings.TrimRight(body, "\r\n"), strings.TrimSpace(tail)
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case string:
		i, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i
	}
	return 0
}

func toStr(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	default:
		return fmt.Sprint(s)
	}
}

func toBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func truncateForMsg(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func psBool(v bool) string {
	if v {
		return "$true"
	}
	return "$false"
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(文件不存在)"
	}
	return s
}

// mustRaw 把接口值重新编成 json.RawMessage，便于复用 asObjectList。
func mustRaw(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
}

// asArray 兼容 ConvertTo-Json 把单元素数组压成对象的行为。
func asArray(raw json.RawMessage) ([]json.RawMessage, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil, nil
	}
	if strings.HasPrefix(s, "[") {
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, err
		}
		return arr, nil
	}
	return []json.RawMessage{raw}, nil
}

func asObjectList(raw json.RawMessage) ([]any, error) {
	items, err := asArray(raw)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(items))
	for _, it := range items {
		var m map[string]any
		if jerr := json.Unmarshal(it, &m); jerr != nil {
			return nil, jerr
		}
		out = append(out, m)
	}
	return out, nil
}

func parseRemoteJSON(out []byte) (map[string]any, error) {
	s := strings.TrimSpace(normalizeLF(string(out)))
	if s == "" {
		return nil, errors.New("远端没有返回 JSON（脚本可能提前退出，或 raw=true）")
	}
	lines := strings.Split(s, "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	var m map[string]any
	if err := json.Unmarshal([]byte(last), &m); err != nil {
		return nil, fmt.Errorf("解析远端 JSON 失败: %v（原始输出：%s）", err, truncateForMsg(s, 400))
	}
	return m, nil
}

// cleanPSError 把 PowerShell 的异常渲染块压成一行有用的信息：
// PS 7 的真实消息在最后一个 "| <message>" 行，PS 5.1 的 CLIXML 还原后是首行 + 一堆定位行。
func cleanPSError(msg string) string {
	lines := strings.Split(normalizeLF(msg), "\n")
	var plains []string
	lastPipe := ""
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" || isPSErrorNoise(t) {
			continue
		}
		if strings.HasPrefix(t, "|") {
			if v := strings.TrimSpace(strings.TrimPrefix(t, "|")); v != "" {
				lastPipe = v
			}
			continue
		}
		plains = append(plains, t)
	}
	if len(plains) == 0 && lastPipe == "" {
		return strings.TrimSpace(msg)
	}
	// PS 7：定位块里的 | 行就是消息，源码回显行（含 … 或 |）丢掉
	if lastPipe != "" {
		return lastPipe
	}
	return strings.Join(plains, "\n")
}

func isPSErrorNoise(t string) bool {
	switch {
	case strings.HasPrefix(t, "Exception:"),
		strings.HasPrefix(t, "Line |"),
		strings.HasPrefix(t, "At line"),
		strings.HasPrefix(t, "+"),
		strings.HasPrefix(t, "CategoryInfo"),
		strings.HasPrefix(t, "FullyQualifiedErrorId"),
		strings.HasPrefix(t, "~~~"):
		return true
	}
	return strings.Trim(t, "~") == ""
}

func remoteErr(code int, stderr []byte) error {
	msg := cleanPSError(decodeStderrReadable(stderr))
	if !utf8.ValidString(msg) {
		// 解析错误等极端路径仍可能是本机代码页字节：转义而不是让 JSON 变成 U+FFFD
		msg = escapeInvalidBytes(msg)
	}
	if msg == "" {
		msg = fmt.Sprintf("远端脚本退出码 %d 且没有错误输出", code)
	}
	return errors.New(msg)
}

func statusCachePath(host string) string {
	h := fnv.New32a()
	h.Write([]byte(host))
	return filepath.Join(os.TempDir(), fmt.Sprintf("winps-status-%08x.json", h.Sum32()))
}

// ---------------------------------------------------------------- 执行封装

// runScriptSoft 与 runScript 同一条路径（EncodedCommand 优先、超长落远端 .ps1），
// 但把错误交回调用方。返回实际使用的 ps 可执行文件名，供 payload 的 ps_exe 字段。
func (t *target) runScriptSoft(script, force string, lax, raw bool, timeout time.Duration) (string, int, []byte, []byte, error) {
	psExe, err := t.detectPSSoft(force)
	if err != nil {
		return "", -1, nil, nil, err
	}
	if timeout <= 0 {
		timeout = t.timeout
	}
	body := script
	if !raw {
		body = buildScript(script, psExe, lax)
	}
	if !raw && encodedUnits(body) > encodedLimitUnits {
		code, out, errb, ferr := t.runViaFileSoft(body, psExe, timeout)
		return psExe, code, out, errb, ferr
	}
	code, out, errb, ferr := t.execSoft(psExe+" "+psFlags+" -EncodedCommand "+encodeCommand(body), timeout)
	return psExe, code, out, errb, ferr
}

// runJSON 跑一段自己吐 JSON 的脚本：自动追加 cwd 探测行，把 cwd 一起带回来。
// 远端非零退出转成可读错误；stderr 已经 decodeStderr 过（CLIXML 已还原）。
func (t *target) runJSON(script, force string, timeout time.Duration) (string, string, map[string]any, error) {
	probe := script + "\nWrite-Output (\"" + metaMarker + "$((Get-Location).Path)\")\n"
	psExe, code, out, errb, err := t.runScriptSoft(probe, force, false, false, timeout)
	if err != nil {
		if errors.Is(err, errTimeout) {
			return psExe, "", nil, fmt.Errorf("超时（%s）", timeout)
		}
		return psExe, "", nil, err
	}
	if code != 0 {
		return psExe, "", nil, remoteErr(code, errb)
	}
	body, cwd := splitMeta(normalizeLF(string(out)))
	m, perr := parseRemoteJSON([]byte(body))
	if perr != nil {
		return psExe, cwd, nil, perr
	}
	return psExe, cwd, m, nil
}

// envelope 是 contract §3.2 的公共包络（run_id/host/ps_exe 与 exec 同名字段）。
func envelope(t *target, psExe, cwd, text string, code int) map[string]any {
	body := normalizeLF(text)
	return map[string]any{
		"run_id":          newRunID(),
		"host":            t.name,
		"ps_exe":          psExe,
		"stdout":          body,
		"stderr":          "",
		"output":          body,
		"exit_code":       code,
		"cwd":             cwd,
		"timeout":         false,
		"truncated":       false,
		"total_lines":     countLines(strings.TrimRight(body, "\n")),
		"total_bytes":     len(body),
		"stdout_bytes":    len(body),
		"stderr_bytes":    0,
		"output_recorded": true,
	}
}

// runOutcome 是一次工具级执行的完整结果（对齐 onessh exec 的字段集）。
type runOutcome struct {
	runID       string
	host        string
	psExe       string
	stdout      string
	stderr      string
	exitCode    int
	cwd         string
	timeout     bool
	truncated   bool
	artifact    string
	totalLines  int
	totalBytes  int
	stdoutBytes int
	stderrBytes int
	recorded    bool
}

func (r *runOutcome) payload() map[string]any {
	res := map[string]any{
		"run_id":          r.runID,
		"host":            r.host,
		"ps_exe":          r.psExe,
		"stdout":          r.stdout,
		"stderr":          r.stderr,
		"output":          composeOutput(r.stdout, r.stderr),
		"exit_code":       r.exitCode,
		"cwd":             r.cwd,
		"timeout":         r.timeout,
		"truncated":       r.truncated,
		"total_lines":     r.totalLines,
		"total_bytes":     r.totalBytes,
		"stdout_bytes":    r.stdoutBytes,
		"stderr_bytes":    r.stderrBytes,
		"output_recorded": r.recorded,
	}
	if r.artifact != "" {
		res["artifact_id"] = r.artifact
	}
	return res
}

// isSSHFailure 判断 stderr 是不是 ssh 客户端自身的失败（建连/认证/主机密钥）。
// ssh 用 255 表示自身错误；远端 PowerShell 的 exit 255 也可能出现，所以还要求 stderr 带 ssh 的特征串。
func isSSHFailure(code int, stderr string) bool {
	if code != 255 {
		return false
	}
	for _, marker := range []string{
		"ssh: connect to host",
		"ssh: Could not resolve hostname",
		"ssh: Connection refused",
		"Connection timed out",
		"Operation timed out",
		"Permission denied",
		"Host key verification failed",
		"REMOTE HOST IDENTIFICATION HAS CHANGED",
	} {
		if strings.Contains(stderr, marker) {
			return true
		}
	}
	return false
}

// runToolScript 执行一段脚本：附加 cwd 探测、按 max_lines 截断、超限落 artifact。
func (t *target) runToolScript(script, force string, lax, raw bool, timeout time.Duration, maxLines int, tail bool) (runOutcome, error) {
	res := runOutcome{runID: newRunID(), host: t.name}
	probe := script
	if !raw {
		probe = script + "\nWrite-Output (\"" + metaMarker + "$((Get-Location).Path)\")\n"
	}
	psExe, code, stdout, errb, err := t.runScriptSoft(probe, force, lax, raw, timeout)
	res.psExe = psExe
	if err != nil {
		if errors.Is(err, errTimeout) {
			// R1：超时是结构化结果，不是工具错误
			res.timeout = true
			res.exitCode = -1
			res.stderr, _ = t.readableStderr(probe, errb, lax, raw, timeout)
			res.seal(string(stdout), maxLines, tail)
			return res, nil
		}
		return res, err
	}
	text := string(stdout)
	if !raw {
		text, res.cwd = splitMeta(text)
	}
	res.exitCode = code
	// D2：tool 通道与人类 CLI 共用同一个 stderr 出口（CLIXML 解码 + ANSI 剥离 + 兜底）
	res.stderr, _ = t.readableStderr(probe, errb, lax, raw, timeout)
	// F9：ssh 自己的建连/认证失败不是「远端脚本退出」，必须作为工具错误上抛
	if isSSHFailure(code, res.stderr) {
		return res, fmt.Errorf("ssh 连不上目标主机（%s）：%s", t.ssh, firstLine(res.stderr))
	}
	res.seal(text, maxLines, tail)
	return res, nil
}

// seal 归一化换行、统计字节/行数（截断前）、必要时截断并落 artifact。
func (r *runOutcome) seal(stdout string, maxLines int, tail bool) {
	full := normalizeLF(stdout)
	r.stdoutBytes = len(full)
	r.stderrBytes = len(r.stderr)
	output := composeOutput(full, r.stderr)
	// R2：total_lines 是 output（含 stderr 段）的行数，不把 stdout 与 stderr 相加
	r.totalBytes = r.stdoutBytes + r.stderrBytes
	r.totalLines = countLines(strings.TrimRight(output, "\n"))
	shown := full
	if maxLines > 0 && countLines(full) > maxLines {
		r.truncated = true
		// artifact 存 stdout + stderr 段，output_read 才能取回 exec 的全部输出
		if id := saveArtifact(r.runID, output); id != "" {
			r.artifact = id
			r.recorded = true
		}
		// R6：tail=true 保留末尾
		if tail {
			shown = tailLines(full, maxLines)
		} else {
			shown = headLines(full, maxLines)
		}
	} else {
		r.recorded = true
	}
	r.stdout = shown
}

// ---------------------------------------------------------------- 各工具

func toolHostsList(cfg *config, cfgPath string) map[string]any {
	names := hostNames(cfg)
	sort.Strings(names)
	hosts := make([]any, 0, len(names))
	for _, name := range names {
		hc := cfg.Hosts[name]
		sshT, psExe, reuse, timeout := "", "auto", true, 300
		if hc != nil {
			sshT = hc.SSH
			if hc.PS != "" {
				psExe = hc.PS
			}
			if hc.Reuse != nil {
				reuse = *hc.Reuse
			}
			if hc.Timeout > 0 {
				timeout = hc.Timeout
			}
		}
		hosts = append(hosts, map[string]any{
			"name":    name,
			"ssh":     sshT,
			"ps":      psExe,
			"reuse":   reuse,
			"timeout": timeout,
			"default": name == cfg.Default,
		})
	}
	return map[string]any{"hosts": hosts, "count": len(hosts), "config_path": cfgPath}
}

const testScript = `$os = Get-CimInstance Win32_OperatingSystem
[pscustomobject]@{
  whoami = [string]($env:USERDOMAIN + '\\' + $env:USERNAME)
  computer = [string]$env:COMPUTERNAME
  powershell = [string]$PSVersionTable.PSVersion
  os = [string]$os.Caption
  boot_time = [string]$os.LastBootUpTime.ToUniversalTime().ToString('o')
} | ConvertTo-Json -Compress`

func toolHostTest(t *target) (map[string]any, error) {
	start := time.Now()
	psExe, cwd, m, err := t.runJSON(testScript, "auto", 60*time.Second)
	if err != nil {
		return nil, err
	}
	whoami := strings.TrimSpace(toStr(m["whoami"]))
	psVer := strings.TrimSpace(toStr(m["powershell"]))
	// 目标不是 Windows 时 whoami 通常是 POSIX 的 user@host 或空
	ok := whoami != "" && strings.Contains(whoami, "\\") && psVer != ""
	text := strings.Join([]string{
		"whoami=" + whoami,
		"powershell=" + psVer,
		"os=" + toStr(m["os"]),
		"boot=" + toStr(m["boot_time"]),
		"ok=" + strconv.FormatBool(ok),
	}, "\n")
	res := envelope(t, psExe, cwd, text, 0)
	res["ok"] = ok
	res["whoami"] = whoami
	res["computer"] = toStr(m["computer"])
	res["powershell"] = psVer
	res["os"] = toStr(m["os"])
	res["boot_time"] = toStr(m["boot_time"])
	res["ssh_target"] = t.ssh
	res["elapsed_ms"] = time.Since(start).Milliseconds()
	if !ok {
		res["hint"] = "四项探测未全绿：确认 ssh 可达、账号可登录、目标确实是 Windows（whoami 应为 DOMAIN\\user）"
	}
	return res, nil
}

const statusScript = `$os = Get-CimInstance Win32_OperatingSystem
$cpu = (Get-CimInstance Win32_Processor | Measure-Object -Property LoadPercentage -Average).Average
$disks = @()
foreach ($d in (Get-CimInstance Win32_LogicalDisk -Filter 'DriveType=3')) {
  $disks += [pscustomobject]@{ mount = [string]$d.DeviceID; total_bytes = [int64]$d.Size; free_bytes = [int64]$d.FreeSpace }
}
[pscustomobject]@{
  cpu_percent = [double]$cpu
  mem_total_bytes = [int64]$os.TotalVisibleMemorySize * 1024
  mem_free_bytes = [int64]$os.FreePhysicalMemory * 1024
  boot_time = [string]$os.LastBootUpTime.ToUniversalTime().ToString('o')
  ps_version = [string]$PSVersionTable.PSVersion
  disks = @($disks)
} | ConvertTo-Json -Depth 4 -Compress`

func statusText(m map[string]any) string {
	disks, _ := asObjectList(mustRaw(m["disks"]))
	var b strings.Builder
	fmt.Fprintf(&b, "cpu=%.1f%% mem=%d/%d MB ps=%s",
		toFloat(m["cpu_percent"]), toInt64(m["mem_free_bytes"])>>20, toInt64(m["mem_total_bytes"])>>20,
		toStr(m["ps_version"]))
	for _, d := range disks {
		dm, _ := d.(map[string]any)
		fmt.Fprintf(&b, "\n%s free=%d/%d MB", toStr(dm["mount"]),
			toInt64(dm["free_bytes"])>>20, toInt64(dm["total_bytes"])>>20)
	}
	return b.String()
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	}
	return 0
}

func toolHostStatus(t *target, a *toolArgs) (map[string]any, error) {
	cachePath := statusCachePath(t.name)
	if !a.b(a.Fresh) {
		if raw, err := os.ReadFile(cachePath); err == nil {
			var cached map[string]any
			if json.Unmarshal(raw, &cached) == nil {
				stale := true
				if ts, perr := time.Parse(time.RFC3339Nano, toStr(cached["sampled_at"])); perr == nil {
					stale = time.Since(ts) > statusStaleSec*time.Second
				}
				cached["stale"] = stale
				cached["cached"] = true
				disks, _ := asObjectList(mustRaw(cached["disks"]))
				cached["disks"] = disks
				res := envelope(t, toStr(cached["ps_exe"]), "", statusText(cached), 0)
				for k, v := range cached {
					res[k] = v
				}
				return res, nil
			}
		}
	}
	psExe, cwd, m, err := t.runJSON(statusScript, "auto", 60*time.Second)
	if err != nil {
		return nil, err
	}
	disks, derr := asObjectList(mustRaw(m["disks"]))
	if derr != nil {
		return nil, fmt.Errorf("磁盘信息解析失败: %v", derr)
	}
	m["disks"] = disks
	m["ps_exe"] = psExe
	m["sampled_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	// fresh=false 却没有缓存时只能现场采：按契约用 stale=true 说明「这份不是缓存」
	m["stale"] = !a.b(a.Fresh)
	m["cached"] = false
	if raw, jerr := json.Marshal(m); jerr == nil {
		os.WriteFile(cachePath, raw, 0o600)
	}
	res := envelope(t, psExe, cwd, statusText(m), 0)
	for k, v := range m {
		if _, exists := res[k]; !exists {
			res[k] = v
		}
	}
	res["disks"] = disks
	res["sampled_at"] = m["sampled_at"]
	res["stale"] = !a.b(a.Fresh)
	return res, nil
}

func toolExec(t *target, a *toolArgs) (map[string]any, error) {
	script := a.s(a.Script)
	if strings.TrimSpace(script) == "" {
		return nil, errors.New("script 不能为空")
	}
	maxLines := a.n(a.MaxLines)
	if maxLines <= 0 {
		maxLines = defaultMaxLines
	}
	if maxLines > maxMaxLines {
		maxLines = maxMaxLines
	}
	body := script
	cwd := strings.TrimSpace(a.s(a.Cwd))
	if cwd != "" {
		body = strings.Join([]string{
			"$__cwd = " + psQuote(cwd),
			"if (-not (Test-Path -LiteralPath $__cwd -PathType Container)) { throw ('" + cwdMissingMarker + "' + $__cwd) }",
			"Set-Location -LiteralPath $__cwd",
			"",
			script,
		}, "\n")
	}
	res, err := t.runToolScript(body, a.s(a.PS), a.b(a.Lax), a.b(a.Raw), a.dur(t.timeout), maxLines, a.b(a.Tail))
	if err != nil {
		if errors.Is(err, errTimeout) {
			return res.payload(), nil
		}
		return nil, err
	}
	// 契约 §4.4：cwd 不存在是本机侧工具错误，不静默回落
	if cwd != "" && res.exitCode != 0 && strings.Contains(res.stderr, cwdMissingMarker) {
		return nil, fmt.Errorf("cwd 不存在：%s（不静默回落到用户主目录）", cwd)
	}
	return res.payload(), nil
}

// ------------------------------------------------- 远端路径归一化片段

const psNormPath = `if ([string]::IsNullOrWhiteSpace($p)) { $p = $env:USERPROFILE }
else { if (-not [System.IO.Path]::IsPathRooted($p)) { $p = Join-Path $env:USERPROFILE $p }; $p = [System.IO.Path]::GetFullPath($p) }`

const fileReadScript = `$p = __PATH__
` + psNormPath + `
if (-not (Test-Path -LiteralPath $p)) { throw ('路径不存在: ' + $p) }
$item = Get-Item -LiteralPath $p
if ($item.PSIsContainer) { throw ('是目录不是文件: ' + $p + '（列目录请用 file_list）') }
$bytes = [int64]$item.Length
if ($bytes -gt __MAXBYTES__) { throw ('文件过大: ' + $bytes + ' 字节，上限 __MAXBYTES__（改用 winps_get 下载）') }
$hasBom = $false
$fs = [System.IO.File]::OpenRead($p)
try {
  $b0 = $fs.ReadByte(); $b1 = $fs.ReadByte(); $b2 = $fs.ReadByte()
  $hasBom = ($b0 -eq 239 -and $b1 -eq 187 -and $b2 -eq 191)
  $fs.Position = 0
  $sr = [System.IO.StreamReader]::new($fs, [System.Text.UTF8Encoding]::new($false), $true)
  $text = $sr.ReadToEnd()
  $sr.Dispose()
} finally { $fs.Close() }
if ($text.IndexOf([char]0) -ge 0) { throw ('二进制文件: ' + $p + '（含 NUL 字节，改用 winps_get 下载）') }
$sha = (Get-FileHash -LiteralPath $p -Algorithm SHA256).Hash.ToLower()
if ($text.Length -eq 0) { $lines = @() } else { $lines = @($text -split "\r?\n") }
# 文件以换行结尾时不额外报一个空行（与 cat -n / onessh 的语义一致）
if ($lines.Count -gt 1 -and $lines[$lines.Count - 1] -eq '') { $lines = @($lines[0..($lines.Count - 2)]) }
$total = $lines.Count
$skip = __OFFSET0__
$take = __LIMIT__
$sel = @($lines | Select-Object -Skip $skip -First $take)
$numbered = @()
for ($i = 0; $i -lt $sel.Count; $i++) { $numbered += ("{0,5}| {1}" -f ($skip + $i + 1), $sel[$i]) }
$enc = $(if ($hasBom) { 'utf-8-bom' } else { 'utf-8' })
@{ path = $p; content = ($numbered -join ([char]10)); sha256 = $sha; bytes = $bytes; total_lines = [int64]$total; offset = [int64]($skip + 1); limit = [int64]$take; has_more = [bool](($skip + $sel.Count) -lt $total); encoding = $enc } | ConvertTo-Json -Compress`

func toolFileRead(t *target, a *toolArgs) (map[string]any, error) {
	path := strings.TrimSpace(a.s(a.Path))
	if path == "" {
		return nil, errors.New("path 不能为空")
	}
	offset := a.n(a.Offset)
	if offset < 1 {
		offset = 1
	}
	limit := a.n(a.Limit)
	if limit <= 0 {
		limit = 500
	}
	if limit > maxMaxLines {
		limit = maxMaxLines
	}
	script := strings.NewReplacer(
		"__PATH__", psQuote(path),
		"__OFFSET0__", strconv.Itoa(offset-1),
		"__LIMIT__", strconv.Itoa(limit),
		"__MAXBYTES__", strconv.Itoa(fileReadMaxByte),
	).Replace(fileReadScript)
	psExe, cwd, m, err := t.runJSON(script, "auto", a.dur(60*time.Second))
	if err != nil {
		return nil, err
	}
	res := envelope(t, psExe, cwd, toStr(m["content"]), 0)
	for k, v := range m {
		if _, exists := res[k]; !exists {
			res[k] = v
		}
	}
	// content 是片段，total_lines 必须是全文行数（契约 §4.5），不能沿用包络的文本行数
	res["content"] = toStr(m["content"])
	res["total_lines"] = toInt64(m["total_lines"])
	return res, nil
}

const fileListScript = `$p = __PATH__
` + psNormPath + `
if (-not (Test-Path -LiteralPath $p -PathType Container)) { throw ('不是目录: ' + $p) }
$limit = __LIMIT__
$items = @(Get-ChildItem -LiteralPath $p -Force)
if ($items.Count -gt $limit) { throw ('目录条目 ' + $items.Count + ' 条，超过上限 ' + $limit + ' 条（收窄路径或提高 limit）') }
$sorted = @($items | Sort-Object @{Expression = { if ($_.PSIsContainer) { 0 } else { 1 } }}, Name)
$entries = @()
foreach ($it in $sorted) {
  $linkTarget = ''
  if ($it.PSObject.Properties['LinkTarget'] -and $it.LinkTarget) { $linkTarget = [string]$it.LinkTarget }
  $entries += [pscustomobject]@{
    name = [string]$it.Name
    bytes = $(if ($it.PSIsContainer) { [int64]0 } else { [int64]$it.Length })
    mode = $(if ($it.PSIsContainer) { 'drwx' } else { '-rw-' })
    mtime = [string]$it.LastWriteTimeUtc.ToString('o')
    is_dir = [bool]($it.PSIsContainer)
    link = $linkTarget
  }
}
@{ path = $p; entries = @($entries); count = [int64]$entries.Count } | ConvertTo-Json -Depth 4 -Compress`

func toolFileList(t *target, a *toolArgs) (map[string]any, error) {
	limit := a.n(a.Limit)
	if limit <= 0 {
		limit = 500
	}
	if limit > fileListMax {
		limit = fileListMax
	}
	script := strings.NewReplacer(
		"__PATH__", psQuote(a.s(a.Path)),
		"__LIMIT__", strconv.Itoa(limit),
	).Replace(fileListScript)
	psExe, cwd, m, err := t.runJSON(script, "auto", a.dur(60*time.Second))
	if err != nil {
		return nil, err
	}
	entries, eerr := asObjectList(mustRaw(m["entries"]))
	if eerr != nil {
		return nil, fmt.Errorf("目录列表解析失败: %v", eerr)
	}
	var lines []string
	for _, e := range entries {
		em, _ := e.(map[string]any)
		lines = append(lines, fmt.Sprintf("%s %10d  %s  %s", toStr(em["mode"]), toInt64(em["bytes"]), toStr(em["mtime"]), toStr(em["name"])))
	}
	res := envelope(t, psExe, cwd, strings.Join(lines, "\n"), 0)
	res["path"] = toStr(m["path"])
	res["entries"] = entries
	res["count"] = len(entries)
	res["truncated"] = false
	return res, nil
}

// fileWritePreScript 做写前探测：父目录、目标是否存在、当前 sha256（乐观锁）。
const fileWritePreScript = `$p = __PATH__
` + psNormPath + `
$parent = [string](Split-Path -Parent $p)
$parentOk = $true
if ($parent) { $parentOk = [bool](Test-Path -LiteralPath $parent -PathType Container) }
$exists = $false
$sha = ''
if (Test-Path -LiteralPath $p -PathType Leaf) {
  $exists = $true
  $sha = (Get-FileHash -LiteralPath $p -Algorithm SHA256).Hash.ToLower()
}
@{ path = $p; parent = $parent; parent_exists = $parentOk; exists = $exists; sha256 = $sha } | ConvertTo-Json -Compress`

const fileWriteApplyScript = `$src = Join-Path $env:USERPROFILE __TMPREL__
$dst = __PATH__
$createParents = __CREATEPARENTS__
$mode = __MODE__
$parent = [string](Split-Path -Parent $dst)
if ($parent -and -not (Test-Path -LiteralPath $parent -PathType Container)) {
  if ($createParents) { New-Item -ItemType Directory -Force -Path $parent | Out-Null }
  else { throw ('父目录不存在: ' + $parent + '（传 create_parents=true 可自动创建）') }
}
$nonAtomic = $false
try {
  Move-Item -Force -LiteralPath $src -Destination $dst -ErrorAction Stop
} catch {
  Copy-Item -Force -LiteralPath $src -Destination $dst -ErrorAction Stop
  Remove-Item -Force -LiteralPath $src -ErrorAction SilentlyContinue
  $nonAtomic = $true
}
$modeApplied = $false
if ($mode -eq '0600') {
  try { icacls $dst /inheritance:r /grant:r ("{0}:(R,W)" -f $env:USERNAME) | Out-Null; $modeApplied = $true } catch { $modeApplied = $false }
}
$fi = Get-Item -LiteralPath $dst
@{ path = $fi.FullName; bytes = [int64]$fi.Length; sha256 = (Get-FileHash -LiteralPath $dst -Algorithm SHA256).Hash.ToLower(); mode_applied = $modeApplied; non_atomic = $nonAtomic } | ConvertTo-Json -Compress`

func toolFileWrite(t *target, a *toolArgs) (map[string]any, error) {
	path := strings.TrimSpace(a.s(a.Path))
	if path == "" {
		return nil, errors.New("path 不能为空")
	}
	content := a.s(a.Content)
	local := strings.TrimSpace(a.s(a.Local))
	if content != "" && local != "" {
		return nil, errors.New("content 与 local 互斥，只能给一个")
	}
	if content == "" && local == "" {
		return nil, errors.New("content 与 local 至少给一个")
	}
	timeout := a.dur(t.timeout)

	// 1) content 模式先落本机临时文件（后面与 local 模式走同一套上传路径）
	source := local
	if local == "" {
		source = "<content>"
		f, cerr := os.CreateTemp("", "winps-write-*.tmp")
		if cerr != nil {
			return nil, fmt.Errorf("写本机临时文件失败: %v", cerr)
		}
		if _, werr := f.WriteString(content); werr != nil {
			f.Close()
			os.Remove(f.Name())
			return nil, fmt.Errorf("写本机临时文件失败: %v", werr)
		}
		f.Close()
		local = f.Name()
		defer os.Remove(local)
	}
	localBytes, rerr := os.ReadFile(local)
	if rerr != nil {
		return nil, fmt.Errorf("读取本地文件失败: %v", rerr)
	}
	localSum := sha256Hex(localBytes)

	// 2) 写前探测；乐观锁冲突与父目录缺失都发生在零写入状态
	pre := strings.NewReplacer("__PATH__", psQuote(path)).Replace(fileWritePreScript)
	_, cwd, preRes, perr := t.runJSON(pre, "auto", timeout)
	if perr != nil {
		return nil, perr
	}
	dstPath := toStr(preRes["path"])
	if !toBool(preRes["parent_exists"]) && !a.b(a.CreateParents) {
		return nil, fmt.Errorf("父目录不存在：%s（传 create_parents=true 自动创建）", toStr(preRes["parent"]))
	}
	want := strings.ToLower(strings.TrimSpace(a.s(a.ExpectedSHA)))
	if want != "" && (!toBool(preRes["exists"]) || !strings.EqualFold(toStr(preRes["sha256"]), want)) {
		res := envelope(t, t.psExeName(), cwd, "", 1)
		res["path"] = dstPath
		res["conflict"] = true
		res["expected_sha256"] = want
		res["actual_sha256"] = toStr(preRes["sha256"])
		res["verified"] = false
		return res, fmt.Errorf("乐观锁冲突：远端当前 sha256 与 expected_sha256 不一致，未写入（远端 %s）", orUnknown(toStr(preRes["sha256"])))
	}

	// 3) scp 到远端临时区（不依赖 sftp 子系统），临时名带 run 后缀避免并发撞车
	seed := fmt.Sprintf("%d", time.Now().UnixNano())
	tmpBase := filepath.Base(local) + "." + seed
	t.exec("mkdir -p "+tmpName, 20*time.Second)
	args := append(t.controlArgs(), "-q", local, t.ssh+":"+tmpName+"/"+tmpBase)
	code, _, errb, uerr := runCmd("scp", args, timeout, nil)
	if uerr != nil || code != 0 {
		return nil, fmt.Errorf("上传失败：%s", t.transferStderr(errb))
	}

	// 4) 远端覆盖式落盘 + 重算 sha256（校验强度高于 put 的纯大小校验）
	apply := strings.NewReplacer(
		"__TMPREL__", psQuote(tmpName+"/"+tmpBase),
		"__PATH__", psQuote(dstPath),
		"__CREATEPARENTS__", psBool(a.b(a.CreateParents)),
		"__MODE__", psQuote(a.s(a.Mode)),
	).Replace(fileWriteApplyScript)
	psExe, applyCwd, m, aerr := t.runJSON(apply, "auto", timeout)
	if aerr != nil {
		return nil, aerr
	}
	got := strings.ToLower(toStr(m["sha256"]))
	verified := got == localSum
	text := fmt.Sprintf("%s -> %s（%d 字节，sha256 %s）", source, toStr(m["path"]), toInt64(m["bytes"]),
		map[bool]string{true: "一致", false: "不一致"}[verified])
	res := envelope(t, psExe, applyCwd, text, 0)
	res["path"] = toStr(m["path"])
	res["bytes"] = toInt64(m["bytes"])
	res["sha256"] = got
	res["local_sha256"] = localSum
	res["verified"] = verified
	res["mode_applied"] = toBool(m["mode_applied"])
	res["non_atomic"] = toBool(m["non_atomic"])
	res["conflict"] = false
	if !verified {
		return res, fmt.Errorf("sha256 不一致：本地 %s，远端 %s", localSum, got)
	}
	return res, nil
}

// sha256Hex 是小写 hex 的 sha256，与远端 Get-FileHash 的 .ToLower() 对齐。
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum[:])
}

// psExeName 返回当前 target 实际用过的 PowerShell 可执行文件名（未探测过则为 auto）。
func (t *target) psExeName() string {
	if t.ps != "" {
		return t.ps
	}
	return "auto"
}

// ---------------------------------------------------------------- 传输

// transferred 是一次 put/get 的结果（路径已解析成最终落点）。
type transferred struct {
	Path  string
	Bytes int64
	Cwd   string
}

// putFileInfo 上传并做「大小」校验（contract §4.9：put 只校验字节数）。
func (t *target) putFileInfo(src, dst string) (transferred, error) {
	fi, err := os.Stat(src)
	if err != nil || fi.IsDir() {
		return transferred{}, fmt.Errorf("本地文件不存在：%s", src)
	}
	size := fi.Size()
	base := filepath.Base(src)
	t.exec("mkdir -p "+tmpName, 20*time.Second)
	args := append(t.controlArgs(), "-q", src, t.ssh+":"+tmpName+"/"+base)
	code, _, errb, uerr := runCmd("scp", args, t.timeout, nil)
	if uerr != nil || code != 0 {
		return transferred{}, fmt.Errorf("上传失败：%s", t.transferStderr(errb))
	}
	ps := strings.Join([]string{
		"$t = Join-Path (Join-Path $env:USERPROFILE " + psQuote(tmpName) + ") " + psQuote(base),
		"$d = " + psQuote(dst),
		"if (Test-Path -LiteralPath $d -PathType Container) { $d = Join-Path $d " + psQuote(base) + " }",
		"Move-Item -Force -LiteralPath $t -Destination $d",
		"$fi = Get-Item -LiteralPath $d",
		"@{ path = $fi.FullName; bytes = [int64]$fi.Length; cwd = (Get-Location).Path } | ConvertTo-Json -Compress",
	}, "\n")
	code, out, errb := t.runScript(ps, "auto", false, false, t.timeout)
	if code != 0 {
		return transferred{}, fmt.Errorf("远端落盘失败：%s", cleanPSError(t.transferStderr(errb)))
	}
	m, perr := parseRemoteJSON(out)
	if perr != nil {
		return transferred{}, perr
	}
	remote := toInt64(m["bytes"])
	if remote != size {
		return transferred{}, fmt.Errorf("大小校验不一致：本地 %d 字节，远端 %d", size, remote)
	}
	return transferred{Path: toStr(m["path"]), Bytes: remote, Cwd: toStr(m["cwd"])}, nil
}

// getFileInfo 先远端复制到临时区（避免 scp 读被独占的文件），再拉回并校验大小。
func (t *target) getFileInfo(src, dst string) (transferred, error) {
	base := filepath.Base(strings.ReplaceAll(src, "\\", "/"))
	t.exec("mkdir -p "+tmpName, 20*time.Second)
	ps := strings.Join([]string{
		"$s = " + psQuote(src),
		"$t = Join-Path (Join-Path $env:USERPROFILE " + psQuote(tmpName) + ") " + psQuote(base),
		"Copy-Item -Force -LiteralPath $s -Destination $t",
		"@{ path = $s; bytes = [int64](Get-Item -LiteralPath $t).Length; cwd = (Get-Location).Path } | ConvertTo-Json -Compress",
	}, "\n")
	code, out, errb := t.runScript(ps, "auto", false, false, t.timeout)
	if code != 0 {
		return transferred{}, fmt.Errorf("远端读取失败：%s", cleanPSError(t.transferStderr(errb)))
	}
	m, perr := parseRemoteJSON(out)
	if perr != nil {
		return transferred{}, perr
	}
	expect := toInt64(m["bytes"])
	outPath := dst
	if fi, serr := os.Stat(dst); serr == nil && fi.IsDir() {
		outPath = filepath.Join(dst, base)
	}
	args := append(t.controlArgs(), "-q", t.ssh+":"+tmpName+"/"+base, outPath)
	code, _, errb, derr := runCmd("scp", args, t.timeout, nil)
	if derr != nil || code != 0 {
		return transferred{}, fmt.Errorf("下载失败：%s", t.transferStderr(errb))
	}
	got := fileSize(outPath)
	if got != expect {
		return transferred{}, fmt.Errorf("大小校验不一致：远端 %d 字节，本地 %d", expect, got)
	}
	return transferred{Path: outPath, Bytes: got, Cwd: toStr(m["cwd"])}, nil
}

func toolPut(t *target, a *toolArgs) (map[string]any, error) {
	local, remote := strings.TrimSpace(a.s(a.Local)), strings.TrimSpace(a.s(a.Remote))
	if local == "" || remote == "" {
		return nil, errors.New("put 需要 local 与 remote")
	}
	r, err := t.putFileInfo(local, remote)
	if err != nil {
		return nil, err
	}
	text := fmt.Sprintf("%s -> %s（%d 字节，已校验）", local, r.Path, r.Bytes)
	res := envelope(t, t.psExeName(), r.Cwd, text, 0)
	res["local"] = local
	res["path"] = r.Path
	res["bytes"] = r.Bytes
	res["verified"] = true
	return res, nil
}

func toolGet(t *target, a *toolArgs) (map[string]any, error) {
	remote, local := strings.TrimSpace(a.s(a.Remote)), strings.TrimSpace(a.s(a.Local))
	if remote == "" || local == "" {
		return nil, errors.New("get 需要 remote 与 local")
	}
	r, err := t.getFileInfo(remote, local)
	if err != nil {
		return nil, err
	}
	text := fmt.Sprintf("%s -> %s（%d 字节，已校验）", remote, r.Path, r.Bytes)
	res := envelope(t, t.psExeName(), r.Cwd, text, 0)
	res["remote"] = remote
	res["path"] = r.Path
	res["bytes"] = r.Bytes
	res["verified"] = true
	return res, nil
}

// ---------------------------------------------------------------- output_read

func lineText(n int, s string) string {
	return fmt.Sprintf("%5d| %s", n, s)
}

type markedLine struct {
	n int
	s string
}

func toolOutputRead(a *toolArgs) (map[string]any, error) {
	id := strings.TrimSpace(a.s(a.ArtifactID))
	if id == "" {
		return nil, errors.New("artifact_id 不能为空")
	}
	if !artifactIDRe.MatchString(id) {
		return nil, fmt.Errorf("artifact_id 格式不符（应为 <unix_nano>-<pid>，不做模糊匹配）：%s", id)
	}
	path := filepath.Join(artifactDir(), id+".txt")
	fi, err := os.Stat(path)
	if err != nil {
		return map[string]any{"expired": true, "artifact_id": id},
			fmt.Errorf("artifact %s 不存在（可能已超过 7 天被清理），请重新执行命令", id)
	}
	if time.Since(fi.ModTime()) > artifactTTL {
		return map[string]any{"expired": true, "artifact_id": id},
			fmt.Errorf("artifact %s 已过期（超过 7 天），请重新执行命令", id)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 artifact 失败: %v", err)
	}
	lines := strings.Split(normalizeLF(string(raw)), "\n")
	kept := make([]markedLine, 0, len(lines))
	if pattern := a.s(a.Grep); pattern != "" {
		re, rerr := regexp.Compile(pattern)
		if rerr != nil {
			return nil, fmt.Errorf("grep 正则无效: %v", rerr)
		}
		// 先过滤再分页；行号保留过滤前的原始行号
		for i, s := range lines {
			if re.MatchString(s) {
				kept = append(kept, markedLine{i + 1, s})
			}
		}
	} else {
		for i, s := range lines {
			kept = append(kept, markedLine{i + 1, s})
		}
	}
	total := len(kept)
	offset := a.n(a.Offset)
	if offset < 1 {
		offset = 1
	}
	limit := a.n(a.Limit)
	if limit <= 0 {
		limit = 200
	}
	if limit > maxMaxLines {
		limit = maxMaxLines
	}
	start := offset - 1
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	var b strings.Builder
	for i := start; i < end; i++ {
		if i > start {
			b.WriteByte('\n')
		}
		b.WriteString(lineText(kept[i].n, kept[i].s))
	}
	content := b.String()
	res := envelope(&target{name: "local"}, "n/a", "", content, 0)
	res["content"] = content
	res["artifact_id"] = id
	res["total_lines"] = total
	res["offset"] = offset
	res["limit"] = limit
	res["has_more"] = end < total
	res["expired"] = false
	return res, nil
}

// ---------------------------------------------------------------- 分发

var toolVerbs = []string{
	"hosts_list", "host_test", "host_status", "exec",
	"file_read", "file_write", "file_list", "output_read",
	"put", "get",
}

func normalizeVerb(v string) string {
	v = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(v)), "winps_")
	switch v {
	case "run":
		return "exec" // 弃用别名
	case "hosts", "list":
		return "hosts_list" // 弃用别名
	}
	return v
}

func knownVerb(v string) bool {
	for _, k := range toolVerbs {
		if k == v {
			return true
		}
	}
	return false
}

func toolUsage() {
	fmt.Fprint(os.Stderr, strings.Join([]string{
		progName + " tool <verb> [flags] [--json]",
		"",
		"  verbs: " + strings.Join(toolVerbs, " / "),
		"  弃用别名: run -> exec，hosts / list -> hosts_list",
		"",
		"  winps tool hosts_list --json",
		"  winps tool exec --json --script 'Get-Date'",
		"  winps tool file_read --json --path 'C:\\logs\\a.log' --offset 1 --limit 100",
		"  winps tool file_write --json --path 'C:\\tmp\\a.txt' --content 'hi'",
		"  winps tool output_read --json --artifact-id <run_id> --grep ERROR",
		"  winps tool exec --json --stdin     参数 JSON 从 stdin 读（插件 / MCP 走这条）",
		"",
		"  --json 缺省关闭（输出人类可读文本）；成功退出码 0，工具错误退出码 1",
	}, "\n")+"\n")
}

func collectToolArgs(argv []string) (*toolArgs, bool, []string, error) {
	fs := flag.NewFlagSet(progName+" tool", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	a := newToolArgs()
	fs.StringVar(a.Host, "host", "", "主机名，省略用配置 default")
	fs.StringVar(a.Host, "m", "", "主机名（简写）")
	fs.IntVar(a.Timeout, "timeout", 0, "超时秒数，默认按工具取 60/300")
	fs.IntVar(a.Timeout, "t", 0, "超时秒数（简写）")
	fs.StringVar(a.Script, "script", "", "PowerShell 源码，可多行")
	fs.StringVar(a.Cwd, "cwd", "", "执行前切到的远端目录")
	fs.BoolVar(a.Lax, "lax", false, "不设 ErrorActionPreference=Stop")
	fs.BoolVar(a.Raw, "raw", false, "不注入 preamble 与退出码补丁")
	fs.StringVar(a.PS, "ps", "auto", "auto|ps7|ps5")
	fs.IntVar(a.MaxLines, "max-lines", defaultMaxLines, "返回行数上限，默认 200，最大 5000")
	fs.BoolVar(a.Tail, "tail", false, "true 保留末尾 max_lines 行")
	fs.StringVar(a.Path, "path", "", "远端路径")
	fs.IntVar(a.Offset, "offset", 1, "起始行号（1 起）")
	fs.IntVar(a.Limit, "limit", 0, "返回条数上限，按工具取默认")
	fs.StringVar(a.Content, "content", "", "file_write 的文件全文")
	fs.StringVar(a.Local, "local", "", "本机路径（file_write 源 / put 源 / get 目标）")
	fs.StringVar(a.Remote, "remote", "", "远端路径（put 目标 / get 源）")
	fs.StringVar(a.Mode, "mode", "", "八进制 mode 串，仅 0600 映射为 ACL")
	fs.StringVar(a.ExpectedSHA, "expected-sha256", "", "file_write 乐观锁")
	fs.BoolVar(a.CreateParents, "create-parents", false, "file_write 自动创建父目录")
	fs.StringVar(a.ArtifactID, "artifact-id", "", "exec 返回的 artifact_id")
	fs.StringVar(a.ArtifactID, "artifact_id", "", "同上（下划线写法）")
	fs.StringVar(a.Grep, "grep", "", "Go 正则，按行过滤 artifact")
	fs.BoolVar(a.Fresh, "fresh", false, "host_status 现场采集")
	jsonOut := fs.Bool("json", false, "输出 JSON（缺省是人类可读文本）")
	stdinArgs := fs.Bool("stdin", false, "强制从 stdin 读一个 JSON 参数对象（管道已自动读）")
	if err := fs.Parse(argv); err != nil {
		return nil, false, nil, err
	}
	// 线协议：插件与 MCP 用管道把参数 JSON 送进来，不必给 --stdin。
	// 终端交互（字符设备）不读，避免卡在等输入上。
	if *stdinArgs || !stdinIsTTY() {
		if raw, rerr := io.ReadAll(os.Stdin); rerr != nil {
			return nil, false, nil, fmt.Errorf("读 stdin 失败: %v", rerr)
		} else if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
			// 只覆盖 JSON 里出现的键，其余保留 flag/默认值
			if jerr := json.Unmarshal([]byte(trimmed), a); jerr != nil {
				return nil, false, nil, fmt.Errorf("stdin 参数不是合法 JSON 对象: %v", jerr)
			}
		}
	}
	return a, *jsonOut, fs.Args(), nil
}

func dispatchTool(cfg *config, cfgPath, verb string, a *toolArgs) (map[string]any, error) {
	// 纯本机工具：不需要 target
	switch verb {
	case "hosts_list":
		return toolHostsList(cfg, cfgPath), nil
	case "output_read":
		return toolOutputRead(a)
	}
	t := resolveTarget(cfg, cfgPath, a.s(a.Host))
	switch verb {
	case "exec":
		return toolExec(t, a)
	case "host_test":
		return toolHostTest(t)
	case "host_status":
		return toolHostStatus(t, a)
	case "file_read":
		return toolFileRead(t, a)
	case "file_write":
		return toolFileWrite(t, a)
	case "file_list":
		return toolFileList(t, a)
	case "put":
		return toolPut(t, a)
	case "get":
		return toolGet(t, a)
	}
	return nil, fmt.Errorf("未知工具 %q", verb)
}

func printHuman(verb string, res map[string]any) {
	switch verb {
	case "exec":
		if s := toStr(res["stdout"]); s != "" {
			fmt.Print(s)
			if !strings.HasSuffix(s, "\n") {
				fmt.Println()
			}
		}
		if s := toStr(res["stderr"]); s != "" {
			fmt.Fprintf(os.Stderr, "[stderr]\n%s\n", s)
		}
		if toBool(res["timeout"]) {
			fmt.Println("[exit=timeout]")
			return
		}
		if toStr(res["cwd"]) == "" {
			fmt.Println("[cwd 未知：脚本提前 exit 或 raw=true]")
		}
		fmt.Printf("[exit=%d]\n", toInt64(res["exit_code"]))
		if id := toStr(res["artifact_id"]); id != "" {
			fmt.Printf("[truncated，完整输出：winps tool output_read --json --artifact-id %s]\n", id)
		}
	case "hosts_list":
		hosts, _ := res["hosts"].([]any)
		for _, h := range hosts {
			hm, _ := h.(map[string]any)
			mark := " "
			if toBool(hm["default"]) {
				mark = "*"
			}
			fmt.Printf("%s %-12s %-24s ps=%s\n", mark, toStr(hm["name"]), toStr(hm["ssh"]), toStr(hm["ps"]))
		}
		if len(hosts) == 0 {
			fmt.Printf("没有配置主机：%s\n", toStr(res["config_path"]))
		}
	default:
		if s := toStr(res["output"]); s != "" {
			fmt.Println(s)
		}
	}
}

func cmdTool(cfg *config, cfgPath string, argv []string) int {
	if len(argv) == 0 {
		toolUsage()
		return 2
	}
	verb := normalizeVerb(argv[0])
	a, jsonOut, rest, err := collectToolArgs(argv[1:])
	if err != nil {
		return emitToolError(verb, nil, err, jsonOut)
	}
	if !knownVerb(verb) {
		return emitToolError(verb, nil, fmt.Errorf("未知工具 %q；可用：%s", verb, strings.Join(toolVerbs, ", ")), jsonOut)
	}
	// 人用便利：winps tool exec 'Get-Date'（没有 --script 时把位置参数当脚本）
	if verb == "exec" && strings.TrimSpace(a.s(a.Script)) == "" && len(rest) > 0 {
		joined := strings.Join(rest, " ")
		a.Script = &joined
	}

	inToolCall = true
	var res map[string]any
	var herr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				if tf, ok := r.(toolFault); ok {
					herr = tf
					return
				}
				// 未知 panic 也转成结构化错误，不让插件看到进程直接死掉
				herr = fmt.Errorf("内部错误: %v", r)
				fmt.Fprintf(os.Stderr, "%s: %v\n%s\n", progName, r, debug.Stack())
			}
		}()
		res, herr = dispatchTool(cfg, cfgPath, verb, a)
	}()
	inToolCall = false

	if herr != nil {
		return emitToolError(verb, res, herr, jsonOut)
	}
	if jsonOut {
		emitJSON(res)
	} else {
		printHuman(verb, res)
	}
	return 0
}
