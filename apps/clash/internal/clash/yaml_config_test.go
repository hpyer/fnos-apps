package clash

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestYAMLComposeAndTunOverlay(t *testing.T) {
	src := "mixed-port: 9999\nexternal-controller: 0.0.0.0:9090\nsecret: old\nproxies:\n  - name: HK-01\n    type: ss\nproxy-providers:\n  sub1:\n    type: http\n    interval: 3600\n"
	if err := ValidateConfigSource(src); err != nil {
		t.Fatalf("ValidateConfigSource failed: %v", err)
	}
	providers := ProxyProviders(src)
	if len(providers) != 1 || providers[0].Name != "sub1" || providers[0].Interval != 3600 {
		t.Fatalf("unexpected providers: %+v", providers)
	}
	proxies := DirectProxies(src)
	if len(proxies) != 1 || proxies[0] != "HK-01" {
		t.Fatalf("unexpected direct proxies: %+v", proxies)
	}

	uid := 1000
	composed, err := ComposeRuntimeConfig(src, RuntimeComposeOptions{
		SocketPath: "/tmp/controller.sock",
		Secret:     "newsecret",
		LogLevel:   "info",
		Network:    &NetworkSettings{Ports: NetworkPorts{Mixed: 7890}, AllowLan: true},
		Health:     &HealthSettings{UnifiedDelay: true, TCPConcurrent: true},
		Mode:       "rule",
		Tun:        &TunOverlayOptions{Enabled: true, InterfaceName: "eth0", ExcludeUID: &uid, DNSServers: []string{"223.5.5.5"}},
	})
	if err != nil {
		t.Fatalf("ComposeRuntimeConfig failed: %v", err)
	}
	if strings.Contains(composed, "0.0.0.0:9090") || !strings.Contains(composed, "external-controller-unix: /tmp/controller.sock") {
		t.Fatalf("controller not properly replaced:\n%s", composed)
	}
	if !strings.Contains(composed, "mixed-port: 7890") || !strings.Contains(composed, "allow-lan: true") {
		t.Fatalf("network settings not applied:\n%s", composed)
	}
	if !strings.Contains(composed, "enable: true") || !strings.Contains(composed, "interface-name: eth0") || !strings.Contains(composed, "fake-ip-range") {
		t.Fatalf("tun/dns overlay missing:\n%s", composed)
	}
}

func TestAugmentSubscriptionConfig(t *testing.T) {
	nodeOnly := "proxies:\n  - name: NodeA\n    type: ss\n  - name: NodeB\n    type: ss\n"
	aug := AugmentSubscriptionConfig(nodeOnly)
	if len(aug.Added) != 2 || !strings.Contains(aug.Source, "proxy-groups:") || !strings.Contains(aug.Source, "MATCH,节点选择") {
		t.Fatalf("unexpected augmentation: %+v", aug)
	}
	// Full config should not be modified.
	full := DefaultConfig()
	unchanged := AugmentSubscriptionConfig(full)
	if len(unchanged.Added) != 0 {
		t.Fatalf("full config should not be augmented: %+v", unchanged.Added)
	}
}

func TestConfigServiceSSRFAndLifecycle(t *testing.T) {
	if !IsPrivateAddress("127.0.0.1") || !IsPrivateAddress("192.168.1.10") || !IsPrivateAddress("10.0.0.1") || !IsPrivateAddress("::1") {
		t.Fatal("private addresses must be detected")
	}
	if IsPrivateAddress("198.18.0.1") || IsPrivateAddress("1.1.1.1") {
		t.Fatal("fake-ip 198.18.0.1 and public 1.1.1.1 should be allowed")
	}

	root := t.TempDir()
	svc := NewConfigService(
		root,
		filepath.Join(root, "controller.sock"),
		"secret",
		"info",
		func(_ context.Context, _ string, _ map[string]string) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("proxies:\n  - name: SubNode\n    type: ss\n")),
				Header:     make(http.Header),
			}, nil
		},
		func(_ context.Context, host string) ([]string, error) {
			if host == "private.local" {
				return []string{"192.168.1.5"}, nil
			}
			return []string{"93.184.216.34"}, nil
		},
	)
	if err := svc.Init(); err != nil {
		t.Fatalf("ConfigService.Init failed: %v", err)
	}

	// Save default config creates backup.
	saved, err := svc.SaveDefault("mixed-port: 7891\nmode: rule\n", "manual")
	if err != nil || saved.Unchanged {
		t.Fatalf("SaveDefault failed: %+v err=%v", saved, err)
	}
	backups, err := svc.ListBackups()
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected 1 backup, got %+v err=%v", backups, err)
	}

	// Private host blocked unless allowPrivateNetwork is true.
	privName := "private"
	privURL := "https://private.local/sub.yaml"
	sub, err := svc.AddSubscription(context.Background(), AddSubscriptionInput{Name: &privName, URL: &privURL})
	if err != nil {
		t.Fatalf("AddSubscription failed: %v", err)
	}
	if !strings.Contains(sub.LastError, "内网或回环地址") {
		t.Fatalf("expected SSRF refusal in lastError, got %q", sub.LastError)
	}

	// Public host succeeds.
	pubName := "public"
	pubURL := "https://sub.example.com/clash.yaml"
	sub2, err := svc.AddSubscription(context.Background(), AddSubscriptionInput{Name: &pubName, URL: &pubURL})
	if err != nil || sub2.LastError != "" || sub2.Size == 0 {
		t.Fatalf("public subscription failed: %+v err=%v", sub2, err)
	}
	if _, err := svc.SetActive("subscription", sub2.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteSubscription(sub2.ID); err == nil || !strings.Contains(err.Error(), "不能删除当前正在使用的订阅") {
		t.Fatalf("expected active subscription delete conflict, got %v", err)
	}

	// Legacy config.yaml migration test.
	legacyRoot := t.TempDir()
	_ = os.MkdirAll(filepath.Join(legacyRoot, "config"), 0o700)
	_ = os.WriteFile(filepath.Join(legacyRoot, "config", "config.yaml"), []byte("mixed-port: 8888\nallow-lan: true\n"), 0o600)
	legacySvc := NewConfigService(legacyRoot, "/tmp/c.sock", "s", "info", nil, nil)
	if err := legacySvc.Init(); err != nil {
		t.Fatal(err)
	}
	if legacySvc.MigratedInfo == nil || legacySvc.MigratedInfo.Ports["mixed"] != 8888 {
		t.Fatalf("expected legacy migration info with port 8888, got %+v", legacySvc.MigratedInfo)
	}
}
