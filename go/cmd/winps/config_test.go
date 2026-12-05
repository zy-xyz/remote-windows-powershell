package main

// D5：WINPS_SSH 单独使用时必须能解析成 env 目标。
// 这些用例不连任何主机，只覆盖配置解析与错误文案。

import (
	"path/filepath"
	"strings"
	"testing"
)

// 没有配置文件（hosts 为空、default 未写）+ WINPS_SSH：应走 env 分支，而不是「未知主机 windows」。
func TestResolveTargetWithOnlyWinpsSSH(t *testing.T) {
	t.Setenv("WINPS_HOST", "")
	t.Setenv("WINPS_PWSH", "")
	t.Setenv("WINPS_SSH", "fixture@host")

	cfg := defaultConfig()
	applyDefaultHost(cfg)
	if cfg.Default != "" {
		t.Fatalf("hosts 里没有 windows 时不应兜底 default，实际 %q", cfg.Default)
	}
	if names := hostNames(cfg); len(names) != 0 {
		t.Fatalf("夹具应当没有主机，实际 %v", names)
	}
	tgt := resolveTarget(cfg, filepath.Join(t.TempDir(), "config.json"), "")
	if tgt.name != "env" {
		t.Fatalf("应走 WINPS_SSH 分支（name=env），实际 %q", tgt.name)
	}
	if tgt.ssh != "fixture@host" {
		t.Fatalf("ssh 目标不对: %q", tgt.ssh)
	}
}

// 有配置且写了 default：行为不变。
func TestDefaultHostPreserved(t *testing.T) {
	t.Setenv("WINPS_HOST", "")
	t.Setenv("WINPS_SSH", "")
	cfg := defaultConfig()
	cfg.Default = "office"
	cfg.Hosts["office"] = &hostConfig{SSH: "fixture@office"}
	applyDefaultHost(cfg)
	if cfg.Default != "office" {
		t.Fatalf("default 不应被改写，实际 %q", cfg.Default)
	}
	tgt := resolveTarget(cfg, filepath.Join(t.TempDir(), "config.json"), "")
	if tgt.name != "office" || tgt.ssh != "fixture@office" {
		t.Fatalf("解析结果不对: name=%q ssh=%q", tgt.name, tgt.ssh)
	}
}

// 老配置只写了 hosts.windows 而没写 default：仍然兜底到 windows（向后兼容）。
func TestDefaultHostFallsBackToWindowsWhenPresent(t *testing.T) {
	t.Setenv("WINPS_HOST", "")
	t.Setenv("WINPS_SSH", "")
	cfg := defaultConfig()
	cfg.Hosts["windows"] = &hostConfig{SSH: "fixture@windows"}
	applyDefaultHost(cfg)
	if cfg.Default != "windows" {
		t.Fatalf("hosts 里有 windows 时应兜底，实际 %q", cfg.Default)
	}
	tgt := resolveTarget(cfg, filepath.Join(t.TempDir(), "config.json"), "")
	if tgt.name != "windows" || tgt.ssh != "fixture@windows" {
		t.Fatalf("解析结果不对: name=%q ssh=%q", tgt.name, tgt.ssh)
	}
}

// 既没有配置主机、也没有 WINPS_SSH：错误文案必须仍然清晰。
// 走工具错误通道（fail -> toolFault），不会直接退出进程。
func TestNoHostConfiguredMessage(t *testing.T) {
	t.Setenv("WINPS_HOST", "")
	t.Setenv("WINPS_SSH", "")
	t.Setenv("WINPS_PWSH", "")
	cfg := defaultConfig()
	applyDefaultHost(cfg)

	inToolCall = true
	defer func() { inToolCall = false }()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("没有可用主机时应当报错")
		}
		tf, ok := r.(toolFault)
		if !ok {
			t.Fatalf("应转成工具错误（toolFault），实际 %T: %v", r, r)
		}
		if !strings.Contains(tf.msg, "没有配置 Windows 主机") {
			t.Fatalf("错误文案应点明没有配置主机，实际 %q", tf.msg)
		}
		if !strings.Contains(tf.msg, "WINPS_SSH") {
			t.Fatalf("错误文案应给出 WINPS_SSH 这条出路，实际 %q", tf.msg)
		}
	}()
	resolveTarget(cfg, filepath.Join(t.TempDir(), "config.json"), "")
}
