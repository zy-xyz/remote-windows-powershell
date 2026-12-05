package main

// 用例的输入来自 docs/VERIFICATION.md §6 记录的字节流（D1/D2/D3），
// 以及 F1/F2 评审发现的传输失败路径与非 CJK 代码页场景。
// 目标：不依赖 Windows 主机也能回归 stderr 净化行为。

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// D2/D3 的样本：ps5 的 CLIXML，含 _x005F_（字面下划线）、_x000D__x000A_（换行）、
// &#39;（单引号实体）以及泄漏进来的 preamble 语句与定位块。
const clixmlSample = "#< CLIXML\n" +
	"<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\">" +
	"<S S=\"Error\">Get-Item : 找不到路径“C:\\no_such_x005F_xyz.txt”，因为该路径不存在。_x000D__x000A_</S>" +
	"<S S=\"Error\">$ErrorActionPreference = &#39;Stop&#39;_x000D__x000A_</S>" +
	"<S S=\"Error\">[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new()_x000D__x000A_</S>" +
	"<S S=\"Error\">At line:1 char:1_x000D__x000A_</S>" +
	"<S S=\"Error\">+ Get-Item C:\\no_such_xyz.txt_x000D__x000A_</S>" +
	"<S S=\"Error\">    + CategoryInfo          : ObjectNotFound_x000D__x000A_</S>" +
	"</Objs>"

// gbkParserErrorMsg 是「表达式或语句中包含意外的标记」的 GBK 字节，
// 写死成字节字面量，保证夹具与本机是否装 iconv 无关。
const gbkParserErrorMsg = "\xb1\xed\xb4\xef\xca\xbd\xbb\xf2\xd3\xef\xbe\xe4\xd6\xd0\xb0\xfc" +
	"\xba\xac\xd2\xe2\xcd\xe2\xb5\xc4\xb1\xea\xbc\xc7"

// D1 的样本：pwsh 7 的 ParserError 以 GBK 字节写出，并带 ANSI 颜色码。
func gbkParserErrorBytes() []byte {
	return []byte("\x1b[31;1mParserError: \x1b[0m\n" +
		"\x1b[36;1mLine |\x1b[0m\n" +
		"\x1b[31;1m   8 | \x1b[0m Write-Output (1+\n" +
		"\x1b[31;1m     | \x1b[0m " + gbkParserErrorMsg + "\n")
}

// D3：_x005F_ 必须还原成下划线，路径可直接复制重试。
func TestDecodeCLIXMLRestoresUnderscore(t *testing.T) {
	got := decodeStderrReadable([]byte(clixmlSample))
	if strings.Contains(got, "_x005F_") {
		t.Fatalf("_x005F_ 未还原: %q", got)
	}
	if !strings.Contains(got, `C:\no_such_xyz.txt`) {
		t.Fatalf("路径未还原成下划线形式: %q", got)
	}
	if strings.Contains(got, "_x000D_") || strings.Contains(got, "_x000A_") {
		t.Fatalf("换行转义残留: %q", got)
	}
	if strings.Contains(got, "#< CLIXML") || strings.Contains(got, "<Objs") || strings.Contains(got, "</S>") {
		t.Fatalf("CLIXML 标签残留: %q", got)
	}
	if strings.Contains(got, "&#39;") || strings.Contains(got, "&#x") {
		t.Fatalf("XML 数字实体残留: %q", got)
	}
}

// D2：泄漏的 preamble 语句与 PS 定位块必须被过滤，只留真正的错误消息。
func TestDecodeCLIXMLDropsPreambleNoise(t *testing.T) {
	got := decodeStderrReadable([]byte(clixmlSample))
	for _, junk := range []string{
		"$ErrorActionPreference",
		"[Console]::OutputEncoding",
		"At line:",
		"CategoryInfo",
		"+ Get-Item",
	} {
		if strings.Contains(got, junk) {
			t.Fatalf("泄漏 %q 未被过滤: %q", junk, got)
		}
	}
	if !strings.HasPrefix(got, "Get-Item : 找不到路径") {
		t.Fatalf("首行不是错误消息: %q", got)
	}
}

// D1 前半：ANSI 一律剥掉（解析错误路径 preamble 没执行，颜色码会漏出来）。
func TestDecodeStripsANSI(t *testing.T) {
	got := decodeStderrReadable(gbkParserErrorBytes())
	if strings.Contains(got, "\x1b[") || strings.Contains(got, "[31;1m") || strings.Contains(got, "[36;1m") {
		t.Fatalf("ANSI 未剥离: %q", got)
	}
	if !strings.Contains(got, "ParserError") {
		t.Fatalf("解析错误标记丢失: %q", got)
	}
}

// D1 后半（F13）：无论有没有 iconv，最终呈现都必须是合法 UTF-8 且不含 U+FFFD。
// 没有 iconv 或代码页未知时，唯一允许的形态是无损 \xNN 转义。
func TestLegacyBytesAlwaysBecomeValidUTF8(t *testing.T) {
	raw := decodeStderrReadable(gbkParserErrorBytes())
	if utf8.ValidString(raw) {
		t.Fatalf("样本应当是非法 UTF-8（GBK 字节），实际合法: %q", raw)
	}
	esc := escapeInvalidBytes(raw)
	if !utf8.ValidString(esc) {
		t.Fatalf("转义结果非法: %q", esc)
	}
	if strings.ContainsRune(esc, '\uFFFD') {
		t.Fatalf("出现 U+FFFD: %q", esc)
	}
	if !strings.Contains(esc, `\xb1`) {
		t.Fatalf("坏字节未按 \\xNN 呈现: %q", esc)
	}
	// 代码页确认是 936 且本机有 iconv 时，才应该变成可读中文
	if _, err := exec.LookPath("iconv"); err == nil {
		if out, ok := transcodeKnown(raw, "936"); ok {
			if !utf8.ValidString(out) || strings.ContainsRune(out, '\uFFFD') {
				t.Fatalf("转码结果非法: %q", out)
			}
			if !strings.Contains(out, "表达式或语句中包含意外的标记") {
				t.Fatalf("中文未还原: %q", out)
			}
		}
	}
}

// F2：非 CJK 旧代码页不得被无条件 GB18030 强解 —— 代码页未知时只允许无损转义。
func TestTranscodeOnlyForConfirmedCodePage(t *testing.T) {
	cp1252 := []byte("Gr\xfc\xdfe") // cp1252 的 Grüße
	if out, ok := transcodeKnown(string(cp1252), ""); ok {
		t.Fatalf("代码页未知时不应转码，却得到 %q", out)
	}
	if out, ok := transcodeKnown(string(cp1252), "99999"); ok {
		t.Fatalf("未知代码页不应转码，却得到 %q", out)
	}
	esc := escapeInvalidBytes(string(cp1252))
	if !utf8.ValidString(esc) || strings.ContainsRune(esc, '\uFFFD') {
		t.Fatalf("转义结果非法: %q", esc)
	}
	if !strings.HasPrefix(esc, "Gr") || !strings.HasSuffix(esc, "e") || !strings.Contains(esc, `\xfc`) {
		t.Fatalf("没有保留原字节: %q", esc)
	}
	// 代码页确认是 1252 时（需要 iconv）才按它转码，且必须还原成 Grüße 而不是错字
	if _, err := exec.LookPath("iconv"); err == nil {
		if out, ok := transcodeKnown(string(cp1252), "1252"); ok && out != "Grüße" {
			t.Fatalf("按 1252 解码结果不对: %q", out)
		}
	}
}

// _x005F_x000D_ 必须先还原下划线得到字面 _x000D_，不能被二次解码成换行。
func TestUnescapeIsSinglePass(t *testing.T) {
	got := unescapeCLIXML("a_x005F_x000D_b")
	if got != "a_x000D_b" {
		t.Fatalf("单趟还原结果不对（期望 a_x000D_b）: %q", got)
	}
}

// F1：put 的上传失败路径（scp 以 GBK 写 stderr）不得把 U+FFFD 漏给调用方。
// 用 PATH 上的 ssh/scp 假 shim 驱动真实代码路径，不需要 Windows 主机。
func TestPutUploadFailureIsValidUTF8(t *testing.T) {
	dir := t.TempDir()
	writeShim(t, dir, "ssh", "#!/bin/sh\nexit 0\n")
	writeShim(t, dir, "scp", gbkStderrShim)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WINPS_CONSOLE_CODEPAGE", "") // 强制「代码页未知」分支，等价于精简镜像

	tgt := &target{
		name:    "fixture",
		ssh:     "fixture@host",
		ps:      "pwsh",
		timeout: 20 * time.Second,
		cfg:     defaultConfig(),
		cfgPath: filepath.Join(dir, "config.json"),
	}
	local := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(local, []byte("x"), 0o600); err != nil {
		t.Fatalf("准备本地文件失败: %v", err)
	}
	_, err := tgt.putFileInfo(local, "C:/x.bin")
	if err == nil {
		t.Fatal("scp 失败时 put 应当返回错误")
	}
	msg := err.Error()
	if !utf8.ValidString(msg) {
		t.Fatalf("错误串含非法 UTF-8: %q", msg)
	}
	if strings.ContainsRune(msg, '\uFFFD') {
		t.Fatalf("错误串含 U+FFFD: %q", msg)
	}
	if !strings.Contains(msg, "上传失败") {
		t.Fatalf("错误前缀不对: %q", msg)
	}
	if !strings.Contains(msg, `\xb1`) {
		t.Fatalf("GBK 字节未按 \\xNN 呈现: %q", msg)
	}
}

// F9：ssh 自身建连失败必须能被识别成工具错误，而不是「远端退出码 255」。
func TestSSHFailureDetection(t *testing.T) {
	cases := []struct {
		code int
		in   string
		want bool
	}{
		{255, "ssh: connect to host 203.0.113.5 port 22: Operation timed out", true},
		{255, "ssh: Could not resolve hostname nope: Name or service not known", true},
		{255, "user@host: Permission denied (publickey).", true},
		{255, "", false},
		{0, "ssh: connect to host x port 22: nope", false},
		{255, "Get-Item : 找不到路径", false},
	}
	for _, c := range cases {
		if got := isSSHFailure(c.code, c.in); got != c.want {
			t.Fatalf("isSSHFailure(%d, %q) = %v，期望 %v", c.code, c.in, got, c.want)
		}
	}
}

func writeShim(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatalf("写 shim %s 失败: %v", name, err)
	}
}

// gbkStderrShim 让 scp 以 GBK 写错误并失败（模拟 Windows 侧用控制台代码页报错）。
const gbkStderrShim = `#!/bin/sh
printf '\261\355\264\357\312\275\273\362\323\357\276\344\326\320\260\374\272\254\322\342\315\342\265\304\261\352\274\307' >&2
exit 1
`
