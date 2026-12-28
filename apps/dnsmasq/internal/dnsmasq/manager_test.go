package dnsmasq

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func noopRun(context.Context, string, []string, time.Duration) (string, error) {
	return "", nil
}

func TestPersistsSettingsAndRecordsAtomically(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root, Options{Binary: "/missing/dnsmasq", Platform: "linux", Arch: "x64", Run: noopRun})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SaveSettings(Settings{
		ListenAddresses: []string{"127.0.0.1"},
		Upstreams:       []string{"8.8.8.8"},
		CacheSize:       500,
		QueryLogging:    false,
		AutoStart:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SaveRecords([]Record{{Type: "suffix", Domain: "home.arpa", Addresses: []string{"192.168.1.1"}}}); err != nil {
		t.Fatal(err)
	}

	rawState, err := os.ReadFile(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved Settings
	if err := json.Unmarshal(rawState, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.CacheSize != 500 {
		t.Fatalf("cacheSize = %d, want 500", saved.CacheSize)
	}
	conf, err := os.ReadFile(filepath.Join(root, "runtime", "dnsmasq.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(conf), "address=/home.arpa/192.168.1.1") {
		t.Fatalf("unexpected config:\n%s", string(conf))
	}
	if len(m.Status().Records) != 1 {
		t.Fatalf("records count = %d, want 1", len(m.Status().Records))
	}
}

func TestClassifyStartupFailures(t *testing.T) {
	perm := DescribeStartupFailure("dnsmasq: failed to create listening socket for 127.0.0.1: Permission denied", 2)
	if perm.Kind != "permission" || !strings.Contains(perm.Message, "CAP_NET_BIND_SERVICE") {
		t.Fatalf("unexpected permission classification: %+v", perm)
	}
	used := DescribeStartupFailure("dnsmasq: failed to create listening socket for 127.0.0.1: Address already in use", 2)
	if used.Kind != "port" || !strings.Contains(used.Message, "53 端口") {
		t.Fatalf("unexpected port classification: %+v", used)
	}
	moved := DescribeStartupFailure("dnsmasq: failed to create listening socket for 10.0.0.9: Cannot assign requested address", 2)
	if moved.Kind != "address" {
		t.Fatalf("unexpected address classification: %+v", moved)
	}
}

func TestStartsInForegroundAndRefreshesVersion(t *testing.T) {
	root := t.TempDir()
	appRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(appRoot, "dnsmasq-version"), []byte("2.93\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(root, "args.txt")
	binary := filepath.Join(appRoot, "dnsmasq")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + argsFile + "\"\necho 'dnsmasq[1]: started, version 2.94 cachesize 1000' >&2\nexec sleep 30\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(root, Options{
		AppRoot:             appRoot,
		Binary:              binary,
		Platform:            "linux",
		Arch:                "x64",
		Run:                 noopRun,
		PrivilegedHelperDir: filepath.Join(root, "helpers"),
	})
	defer m.Close()
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	if m.Status().DnsmasqVersion != "2.93" {
		t.Fatalf("bundled version = %q, want 2.93", m.Status().DnsmasqVersion)
	}
	if _, err := m.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer m.Stop()

	if !m.Status().Running || m.Status().DnsmasqVersion != "2.94" {
		t.Fatalf("unexpected status after start: %+v", m.Status())
	}
	argsRaw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(argsRaw)), "\n")
	wantArgs := []string{"--keep-in-foreground", "--conf-file=" + filepath.Join(root, "runtime", "dnsmasq.conf")}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("args = %v, want %v", gotArgs, wantArgs)
	}
}

func TestReportsMissing53Capability(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "dnsmasq")
	script := "#!/bin/sh\necho \"dnsmasq: failed to create listening socket for 127.0.0.1: Permission denied\" >&2\nexit 2\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(root, Options{
		AppRoot:             root,
		Binary:              binary,
		Platform:            "linux",
		Arch:                "x64",
		Run:                 noopRun,
		PrivilegedHelperDir: filepath.Join(root, "helpers"),
	})
	defer m.Close()
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(); err == nil || !strings.Contains(err.Error(), "CAP_NET_BIND_SERVICE") {
		t.Fatalf("expected capability error, got %v", err)
	}
	if strings.Contains(m.Status().LastError, "退出状态 2") {
		t.Fatalf("lastError should not contain bare exit status: %s", m.Status().LastError)
	}
}

func TestHostsSyncRequiresHelper(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root, Options{
		AppRoot:             root,
		Binary:              "/missing/dnsmasq",
		Platform:            "linux",
		Arch:                "x64",
		Run:                 noopRun,
		PrivilegedHelperDir: filepath.Join(root, "helpers"),
	})
	defer m.Close()
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SaveRecords([]Record{{Type: "suffix", Domain: "lan.home.arpa", Addresses: []string{"192.168.1.20"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetHostsSync(true, AuthOptions{}); err == nil || !strings.Contains(err.Error(), "运行权限未初始化") {
		t.Fatalf("expected helper uninitialized error, got %v", err)
	}
	if m.Settings.HostsSync {
		t.Fatal("hostsSync should remain false")
	}
	m.Settings.HostsSync = true
	if _, err := m.SetHostsSync(false, AuthOptions{}); err != nil {
		t.Fatal(err)
	}
	if m.Settings.HostsSync {
		t.Fatal("hostsSync should be false after disable")
	}
}
