package nginx

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

type stubRepo struct {
	latestFn   func(ctx context.Context, channel string) (OfficialEntry, error)
	downloadFn func(ctx context.Context, entry OfficialEntry, target string) error
}

func (r *stubRepo) Latest(ctx context.Context, channel string) (OfficialEntry, error) {
	return r.latestFn(ctx, channel)
}

func (r *stubRepo) Download(ctx context.Context, entry OfficialEntry, target string) error {
	return r.downloadFn(ctx, entry, target)
}

func newTestManager(t *testing.T, opts Options) *Manager {
	t.Helper()
	root := t.TempDir()
	if opts.Run == nil {
		opts.Run = func(context.Context, string, []string, time.Duration) (string, error) {
			return "nginx test is successful", nil
		}
	}
	m := NewManager(root, opts)
	if err := m.Init(); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	m.State.ActiveVersion = "1.28.0"
	return m
}

func makeFakeELF(machine uint16) []byte {
	b := make([]byte, 20)
	copy(b[0:4], []byte{0x7f, 'E', 'L', 'F'})
	b[4] = 2
	b[5] = 1
	binary.LittleEndian.PutUint16(b[18:20], machine)
	return b
}

func confPathArg(args []string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-c" {
			return args[i+1]
		}
	}
	return ""
}

func extractIncludeDir(conf string) string {
	re := regexp.MustCompile(`include ([^;]+)/\*\.conf;`)
	m := re.FindStringSubmatch(conf)
	if m == nil {
		return ""
	}
	return m[1]
}

func TestServerOnlyAndSiteName(t *testing.T) {
	if s, err := ServerOnly("# 说明\nserver { location / { return 200 \"}\"; } }\nserver { listen 8080; }"); err != nil || !strings.Contains(s, "server") {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := ServerOnly("http { server { listen 80; } }"); err == nil || !strings.Contains(err.Error(), "顶层") {
		t.Fatalf("expected top-level error, got %v", err)
	}
	if _, err := ServerOnly("include elsewhere.conf;\nserver { listen 80; }"); err == nil || !strings.Contains(err.Error(), "顶层") {
		t.Fatalf("expected top-level error, got %v", err)
	}
	if _, err := SiteName("../bad.conf"); err == nil || !strings.Contains(err.Error(), "文件名") {
		t.Fatalf("expected filename error, got %v", err)
	}
}

func TestRestartAndIdempotentActivate(t *testing.T) {
	m := newTestManager(t, Options{})
	if err := m.Restart(); err == nil || !strings.Contains(err.Error(), "未运行") {
		t.Fatalf("expected not running error, got %v", err)
	}

	m.Child = &ManagedProcess{PID: os.Getpid()}
	var calls []string
	m.stopFn = func() error { calls = append(calls, "stop"); return nil }
	m.startFn = func() error { calls = append(calls, "start"); return nil }
	if err := m.Restart(); err != nil {
		t.Fatalf("Restart failed: %v", err)
	}
	if !reflect.DeepEqual(calls, []string{"stop", "start"}) {
		t.Fatalf("calls = %v, want [stop start]", calls)
	}

	m.State.ActiveVersion = "1.30.5"
	calls = nil
	res, err := m.ActivateVersion("1.30.5")
	if err != nil {
		t.Fatalf("ActivateVersion failed: %v", err)
	}
	if !res.Unchanged || res.ActiveVersion != "1.30.5" || len(calls) != 0 {
		t.Fatalf("unexpected idempotent activate: %+v calls=%v", res, calls)
	}
}

func TestCheckOfficial(t *testing.T) {
	var channels []string
	m := newTestManager(t, Options{
		Repository: &stubRepo{
			latestFn: func(_ context.Context, ch string) (OfficialEntry, error) {
				channels = append(channels, ch)
				return OfficialEntry{Version: "1.29.0", PackageVersion: "1.29.0-1", Distribution: "bookworm"}, nil
			},
		},
	})
	res, err := m.CheckOfficial(context.Background(), "mainline")
	if err != nil {
		t.Fatalf("CheckOfficial failed: %v", err)
	}
	if !reflect.DeepEqual(channels, []string{"mainline"}) || !res.UpdateAvailable || res.Channel != "mainline" || m.State.Channel != "mainline" {
		t.Fatalf("unexpected check result: %+v channels=%v", res, channels)
	}
}

func TestSaveSiteValidationAndToggle(t *testing.T) {
	m := newTestManager(t, Options{})
	conf, err := m.ReadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(conf, "user ") {
		t.Fatalf("default config should not contain user directive")
	}

	if err := m.SaveSite("example.conf", "server { listen 8080; }"); err != nil {
		t.Fatal(err)
	}
	m.Run = func(_ context.Context, _ string, args []string, _ time.Duration) (string, error) {
		raw, _ := os.ReadFile(confPathArg(args))
		inc := extractIncludeDir(string(raw))
		if inc != "" {
			if site, err := os.ReadFile(filepath.Join(inc, "example.conf")); err == nil && strings.Contains(string(site), "bad-upstream") {
				return "", errors.New("nginx: 配置验证失败")
			}
		}
		return "ok", nil
	}
	if err := m.SaveSite("example.conf", "server { listen 8080; # bad-upstream\n }"); err == nil || !strings.Contains(err.Error(), "配置验证失败") {
		t.Fatalf("expected validation error, got %v", err)
	}
	if got, err := m.ListSite("example.conf"); err != nil || got != "server { listen 8080; }" {
		t.Fatalf("site overwritten unexpectedly: %q, %v", got, err)
	}

	// Disable, edit, re-enable.
	m.Run = func(context.Context, string, []string, time.Duration) (string, error) { return "ok", nil }
	if err := m.SaveSite("beta.conf", "server { listen 8082; }"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSiteEnabled("example.conf", false); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(st.Sites, []string{"beta.conf"}) || !reflect.DeepEqual(st.DisabledSites, []string{"example.conf"}) {
		t.Fatalf("unexpected sites status: %+v", st)
	}
	if err := m.SaveSite("example.conf", "server { listen 8181; }"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSiteEnabled("example.conf", true); err != nil {
		t.Fatal(err)
	}
	st, _ = m.Status()
	if !reflect.DeepEqual(st.Sites, []string{"beta.conf", "example.conf"}) || len(st.DisabledSites) != 0 {
		t.Fatalf("unexpected sites after re-enable: %+v", st)
	}

	// Reload failure rolls back toggle; disabled site can be deleted.
	m.Child = &ManagedProcess{PID: os.Getpid()}
	m.reloadFn = func() error { return errors.New("重载失败") }
	if err := m.SetSiteEnabled("example.conf", false); err == nil || !strings.Contains(err.Error(), "重载失败") {
		t.Fatalf("expected reload error, got %v", err)
	}
	m.Child = nil
	if err := m.SetSiteEnabled("example.conf", false); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteSite("example.conf"); err != nil {
		t.Fatal(err)
	}
	st, _ = m.Status()
	if len(st.DisabledSites) != 0 {
		t.Fatalf("expected disabled site deleted, got %+v", st.DisabledSites)
	}
}

func TestSaveConfigRollback(t *testing.T) {
	m := newTestManager(t, Options{})
	original, err := m.ReadConfig()
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(original, "worker_processes auto;", "worker_processes 2;", 1)
	validated := 0
	m.Run = func(_ context.Context, _ string, args []string, _ time.Duration) (string, error) {
		f := confPathArg(args)
		raw, _ := os.ReadFile(f)
		validated++
		if strings.Contains(string(raw), "bad_directive;") {
			return "", errors.New("nginx: 配置验证失败")
		}
		return "ok", nil
	}
	if err := m.SaveConfig(strings.Replace(edited, "include "+m.Sites+"/*.conf;", "", 1)); err == nil || !strings.Contains(err.Error(), "须保留") {
		t.Fatalf("expected managed include error, got %v", err)
	}
	if err := m.SaveConfig(strings.Replace(edited, "worker_processes 2;", "bad_directive;", 1)); err == nil || !strings.Contains(err.Error(), "配置验证失败") {
		t.Fatalf("expected validation error, got %v", err)
	}
	if validated != 1 {
		t.Fatalf("validated = %d, want 1", validated)
	}
	m.Child = &ManagedProcess{PID: os.Getpid()}
	m.reloadFn = func() error { return errors.New("重载失败") }
	if err := m.SaveConfig(edited); err == nil || !strings.Contains(err.Error(), "重载失败") {
		t.Fatalf("expected reload error, got %v", err)
	}
	if got, _ := m.ReadConfig(); got != original {
		t.Fatal("config should have rolled back to original")
	}
	m.Child = nil
	if err := m.SaveConfig(edited); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	if got, _ := m.ReadConfig(); got != edited {
		t.Fatal("config was not saved")
	}
}

func TestTempDirectoriesRejectSymlink(t *testing.T) {
	m := newTestManager(t, Options{})
	external := filepath.Join(m.Root, "external")
	if err := os.Mkdir(external, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(m.Temp, "proxy")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(m.Temp, "proxy")); err != nil {
		t.Fatal(err)
	}
	_, err := m.Validate(m.Config, "")
	if !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("expected ELOOP or ENOTDIR on symlink temp dir, got %v", err)
	}
	info, err := os.Stat(external)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("external dir mode modified to %o", info.Mode().Perm())
	}
}

func TestNotificationLifecycle(t *testing.T) {
	m := newTestManager(t, Options{})
	file := filepath.Join(m.Root, "reload.trigger")
	res, err := m.TestNotificationPath(file)
	if err != nil || !res.Created {
		t.Fatalf("TestNotificationPath failed: %+v, %v", res, err)
	}
	m.State.NotificationEnabled = true
	m.State.NotificationPath = file
	reloads := 0
	m.reloadFn = func() error { reloads++; return nil }

	checkRes, err := m.CheckNotification()
	if err != nil || !checkRes.Skipped {
		t.Fatalf("test token should be skipped: %+v, %v", checkRes, err)
	}
	if err := os.WriteFile(file, []byte("20260928T120000Z-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	existing, err := m.TestNotificationPath(file)
	if err != nil || existing.Created {
		t.Fatalf("existing file test failed: %+v, %v", existing, err)
	}
	checkRes, err = m.CheckNotification()
	if err != nil || !checkRes.Reloaded || reloads != 1 {
		t.Fatalf("expected reload: %+v, reloads=%d, err=%v", checkRes, reloads, err)
	}
	handledAt := m.State.LastHandledAt
	checkRes, err = m.CheckNotification()
	if err != nil || !checkRes.Skipped || m.State.LastHandledAt != handledAt {
		t.Fatalf("duplicate token should be skipped: %+v, %v", checkRes, err)
	}
}

func TestInstallOfficialAndAutoActivate(t *testing.T) {
	latestVer := "1.30.5"
	repo := &stubRepo{
		latestFn: func(context.Context, string) (OfficialEntry, error) {
			return OfficialEntry{
				Version:        latestVer,
				PackageVersion: latestVer + "-1~bookworm",
				Channel:        "stable",
				Distribution:   "debian bookworm / amd64",
			}, nil
		},
		downloadFn: func(_ context.Context, _ OfficialEntry, target string) error {
			return os.WriteFile(target, []byte("deb"), 0o600)
		},
	}
	m := newTestManager(t, Options{Platform: "linux", Arch: "amd64", Repository: repo})

	// Wrong ELF arch (arm64 = 183) must fail.
	m.Run = func(_ context.Context, bin string, args []string, _ time.Duration) (string, error) {
		if bin == "dpkg-deb" {
			_ = os.MkdirAll(filepath.Join(args[2], "usr/sbin"), 0o700)
			_ = os.WriteFile(filepath.Join(args[2], "usr/sbin/nginx"), makeFakeELF(183), 0o700)
			return "", nil
		}
		return "nginx version: nginx/" + latestVer, nil
	}
	if _, err := m.InstallOfficial(context.Background(), "stable"); err == nil || !strings.Contains(err.Error(), "架构不匹配") {
		t.Fatalf("expected arch mismatch error, got %v", err)
	}

	// Matching ELF arch (amd64 = 62) succeeds and auto-activates when activeVersion is empty.
	m.State.ActiveVersion = ""
	starts := 0
	m.startFn = func() error { starts++; return nil }
	m.Run = func(_ context.Context, bin string, args []string, _ time.Duration) (string, error) {
		if bin == "dpkg-deb" {
			_ = os.MkdirAll(filepath.Join(args[2], "usr/sbin"), 0o700)
			_ = os.WriteFile(filepath.Join(args[2], "usr/sbin/nginx"), makeFakeELF(62), 0o700)
			return "", nil
		}
		return "nginx version: nginx/" + latestVer, nil
	}
	first, err := m.InstallOfficial(context.Background(), "stable")
	if err != nil || !first.AutoActivated || m.State.ActiveVersion != "1.30.5" || starts != 1 {
		t.Fatalf("first install unexpected: %+v active=%q starts=%d err=%v", first, m.State.ActiveVersion, starts, err)
	}

	// Re-installing existing version is idempotent.
	dup, err := m.InstallOfficial(context.Background(), "stable")
	if err != nil || !dup.Installed {
		t.Fatalf("duplicate install unexpected: %+v err=%v", dup, err)
	}

	// Failed auto-activate preserves downloaded version and returns warning.
	m.State.ActiveVersion = ""
	latestVer = "1.30.7"
	m.startFn = func() error { return errors.New("端口不可用") }
	failed, err := m.InstallOfficial(context.Background(), "stable")
	if err != nil || failed.AutoActivated || !strings.Contains(failed.Warning, "端口不可用") {
		t.Fatalf("failed auto-activate unexpected: %+v err=%v", failed, err)
	}
	st, _ := m.Status()
	if !slices.Contains(st.Versions, "1.30.7") {
		t.Fatalf("expected 1.30.7 preserved in versions: %v", st.Versions)
	}
}

func TestMigrateLegacyAndTrustVerification(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "@appdata", "nginx-for-fnos")
	shareRoot := filepath.Join(parent, "@appshare", "nginx-for-fnos")
	_ = os.MkdirAll(filepath.Join(root, "sites"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "versions", "1.30.5"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "logs"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "sites", "example.conf"), []byte("server { listen 8080; }"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "versions", "1.30.5", "nginx"), []byte("trusted binary"), 0o700)
	_ = os.WriteFile(filepath.Join(root, "logs", "error.log"), []byte("old log\n"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "nginx.conf"), []byte("user nobody;\npid "+root+"/nginx.pid;\nerror_log "+root+"/logs/error.log warn;\nworker_processes 2;\nevents { worker_connections 512; }\nhttp { include "+root+"/sites/*.conf; }\n"), 0o600)

	m := NewManager(root, Options{
		ShareRoot: shareRoot,
		Run: func(context.Context, string, []string, time.Duration) (string, error) {
			return "nginx: configuration file test is successful", nil
		},
	})
	if err := m.Init(); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer m.Close()

	conf, err := m.ReadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(conf, "user ") {
		t.Fatalf("user directive should be removed: %s", conf)
	}
	if !strings.Contains(conf, "include "+shareRoot+"/sites/*.conf;") || !strings.Contains(conf, "client_body_temp_path "+shareRoot+"/temp/client_body;") {
		t.Fatalf("config migration incomplete: %s", conf)
	}

	if err := m.EnsureRuntime("1.30.5"); err != nil {
		t.Fatalf("EnsureRuntime failed: %v", err)
	}
	_ = os.WriteFile(filepath.Join(shareRoot, "versions", "1.30.5", "nginx"), []byte("tampered"), 0o700)
	if err := m.EnsureRuntime("1.30.5"); err == nil || !strings.Contains(err.Error(), "文件已变化") {
		t.Fatalf("expected tamper error, got %v", err)
	}
}

func TestResolveBinaryFallback(t *testing.T) {
	t.Setenv("PATH", "")
	got := resolveBinary("sh")
	if got != "/bin/sh" && got != "/usr/bin/sh" {
		t.Fatalf("resolveBinary(sh) with empty PATH = %q, want /bin/sh or /usr/bin/sh", got)
	}
}
