package dnsmasq

import (
	"strings"
	"testing"
)

func TestRenderDNSOnlyConfig(t *testing.T) {
	settings := DefaultSettings()
	settings.ListenAddresses = []string{"127.0.0.1", "192.168.1.10"}
	settings.Upstreams = []string{"1.1.1.1"}
	settings.QueryLogging = true

	source, err := RenderConfig(settings, []Record{
		{Type: "exact", Domain: "nas.example.com", Addresses: []string{"192.168.1.10"}},
		{Type: "suffix", Domain: "lan.example.com", Addresses: []string{"192.168.1.20"}},
	}, "")
	if err != nil {
		t.Fatalf("RenderConfig failed: %v", err)
	}
	for _, want := range []string{
		"no-resolv",
		"bind-interfaces",
		"host-record=nas.example.com,192.168.1.10",
		"address=/lan.example.com/192.168.1.20",
		"log-queries",
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("config missing %q:\n%s", want, source)
		}
	}
	for _, forbidden := range []string{"dhcp-range", "dhcp-host", "dhcp-option"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("config must not contain %q", forbidden)
		}
	}
}

func TestRejectsConfigInjectionAndInvalidAddresses(t *testing.T) {
	s := DefaultSettings()
	s.ListenAddresses = []string{"127.0.0.1\nserver=8.8.8.8"}
	if _, err := ValidateSettings(s); err == nil || !strings.Contains(err.Error(), "监听地址") {
		t.Fatalf("expected listen address error, got %v", err)
	}
	if _, err := ValidateRecord(Record{Type: "exact", Domain: "bad domain", Addresses: []string{"1.1.1.1"}}); err == nil || !strings.Contains(err.Error(), "域名") {
		t.Fatalf("expected domain error, got %v", err)
	}
	if _, err := ValidateRecord(Record{Type: "exact", Domain: "nas.example.com", Addresses: []string{"1.1.1.1\nserver=x"}}); err == nil || !strings.Contains(err.Error(), "记录地址") {
		t.Fatalf("expected record address error, got %v", err)
	}
}

func TestWritesPIDFileAndStderrLogFacility(t *testing.T) {
	source, err := RenderConfig(DefaultSettings(), nil, "/data/runtime/dnsmasq.pid")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(source, "\npid-file=/data/runtime/dnsmasq.pid\n") {
		t.Fatalf("missing pid-file:\n%s", source)
	}
	if !strings.Contains(source, "\nlog-facility=-\n") {
		t.Fatalf("missing log-facility=-:\n%s", source)
	}
	if strings.Contains(source, "log-queries") {
		t.Fatalf("unexpected log-queries:\n%s", source)
	}
}

func TestBuildHostsSnippet(t *testing.T) {
	snippet, err := BuildHostsSnippet([]Record{
		{Type: "exact", Domain: "nas.home.arpa", Addresses: []string{"192.168.1.20"}},
		{Type: "suffix", Domain: "lan.home.arpa", Addresses: []string{"192.168.1.20", "192.168.1.21"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "192.168.1.20 lan.home.arpa\n192.168.1.20 nas.home.arpa\n192.168.1.21 lan.home.arpa\n"
	if snippet != want {
		t.Fatalf("got:\n%s\nwant:\n%s", snippet, want)
	}
	if strings.Contains(snippet, "*") {
		t.Fatal("snippet must not contain wildcards")
	}
	empty, err := BuildHostsSnippet(nil)
	if err != nil || empty != "" {
		t.Fatalf("expected empty snippet, got %q, %v", empty, err)
	}
}
