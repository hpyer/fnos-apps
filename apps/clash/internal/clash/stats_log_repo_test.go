package clash

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTrafficStatsAndClassifyChains(t *testing.T) {
	topo := &TrafficTopology{
		Groups:    map[string]bool{"节点选择": true, "自动选择": true},
		Nodes:     map[string]bool{"HK-01": true},
		Providers: map[string]string{"HK-01": "机场A"},
	}
	cls := ClassifyChains([]string{"HK-01", "自动选择", "节点选择"}, topo)
	if cls.Kind != "proxy" || cls.Node != "HK-01" || cls.Provider != "机场A" || len(cls.Groups) != 2 {
		t.Fatalf("unexpected classification: %+v", cls)
	}
	dirCls := ClassifyChains([]string{"DIRECT"}, topo)
	if dirCls.Kind != "direct" {
		t.Fatalf("expected direct, got %+v", dirCls)
	}

	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.Local).UnixMilli()
	stats := NewTrafficStats(func() int64 { return now })
	ok := stats.AddSample(
		ByteTotals{Up: 1000, Down: 5000},
		[]ConnectionDelta{{Up: 1000, Down: 5000, Kind: "proxy", Groups: []string{"节点选择"}, Node: "HK-01", Provider: "机场A"}},
		now,
	)
	if !ok {
		t.Fatal("expected sample recorded")
	}
	sum := stats.Summary()
	if sum.Cumulative.Down != 5000 || sum.Distribution.Today.Proxy.Down != 5000 || len(sum.Lists.Nodes) != 1 || sum.Lists.Nodes[0].Name != "HK-01" {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.Heatmap.ActiveDays != 1 || sum.Heatmap.Total != 6000 {
		t.Fatalf("unexpected heatmap: %+v", sum.Heatmap)
	}

	// Reload snapshot preserves state.
	snap := stats.Snapshot()
	reloaded := NewTrafficStats(func() int64 { return now })
	if !reloaded.Load(snap) || reloaded.Cumulative().Down != 5000 {
		t.Fatal("snapshot reload failed")
	}
}

func TestLogHubRotatePruneAndClear(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC).UnixMilli()
	hub := NewLogHub(LogHubOptions{
		File:        filepath.Join(dir, "manager.log"),
		Limit:       10,
		FileLimit:   120,
		MaxArchives: 5,
		Now:         func() int64 { return now },
		Secrets:     func() []string { return []string{"top-secret-token"} },
	})
	if err := hub.Init(); err != nil {
		t.Fatal(err)
	}
	defer hub.Close()

	entry := hub.Add("info", "using top-secret-token here", "app")
	if strings.Contains(entry.Message, "top-secret-token") {
		t.Fatalf("secret leaked into log: %s", entry.Message)
	}
	for i := 0; i < 6; i++ {
		now += 1000
		hub.Add("warning", strings.Repeat("x", 40), "core")
	}
	if st := hub.Stats(); st.Files < 2 {
		t.Fatalf("expected rotated archive, got stats: %+v", st)
	}
	hist := hub.History(10, "warning")
	if len(hist) != 6 {
		t.Fatalf("expected 6 warning entries, got %d", len(hist))
	}
	cleared := hub.ClearAll()
	if cleared.Stats.Bytes != 0 || len(hub.History(10, "")) != 0 {
		t.Fatalf("expected empty logs after ClearAll, got %+v", cleared)
	}
}

func TestLogHubLoadsPersistedHistoryOnInit(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "manager.log")
	seed := "2026-12-28T10:00:00.000Z [info] app: old entry one\n2026-12-28T10:00:01.000Z [warning] core: old entry two\n"
	if err := os.WriteFile(logPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	// Trigger rotation on init (FileLimit < len(seed)) and verify history still loads from the rotated archive.
	hub := NewLogHub(LogHubOptions{
		File:      logPath,
		Limit:     10,
		FileLimit: 50,
	})
	if err := hub.Init(); err != nil {
		t.Fatal(err)
	}
	defer hub.Close()

	hist := hub.History(10, "")
	if len(hist) != 2 || hist[0].Message != "old entry one" || hist[1].Level != "warning" || hist[1].Source != "core" {
		t.Fatalf("expected 2 persisted entries loaded after rotation, got %+v", hist)
	}
}

func TestRepositoryParseAndFallbackCatalog(t *testing.T) {
	sha := strings.Repeat("a", 64)
	rel := GitHubRelease{
		TagName: "v1.19.10",
		Assets: []GitHubAsset{
			{
				Name:               "mihomo-linux-amd64-compatible-v1.19.10.gz",
				State:              "uploaded",
				BrowserDownloadURL: "https://github.com/MetaCubeX/mihomo/releases/download/v1.19.10/mihomo-linux-amd64-compatible-v1.19.10.gz",
				Size:               1024,
				Digest:             "sha256:" + sha,
			},
		},
	}
	entries, err := ParseRelease(rel, "metacubex-stable")
	if err != nil || len(entries) != 1 || entries[0].SHA256 != sha || !entries[0].Verified {
		t.Fatalf("ParseRelease unexpected: %+v err=%v", entries, err)
	}

	// API 403 triggers fallback to releases.atom.
	repo := NewCoreRepository(func(_ context.Context, rawURL string, _ map[string]string) (*http.Response, error) {
		if strings.Contains(rawURL, "api.github.com") {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(strings.NewReader("rate limited")),
				Header:     http.Header{"X-Ratelimit-Remaining": []string{"0"}},
			}, nil
		}
		if strings.HasSuffix(rawURL, "releases.atom") {
			atom := `<feed><entry><id>tag:github.com,2008:Repository/1/v1.19.12</id></entry></feed>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(atom)),
				Header:     make(http.Header),
			}, nil
		}
		raw, _ := json.Marshal([]GitHubRelease{rel})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
	}, nil, nil, nil)

	cat, err := repo.Catalog(context.Background(), "metacubex-stable")
	if err != nil || !cat.Fallback || len(cat.Entries) != 2 || cat.Entries[0].Version != "v1.19.12" {
		t.Fatalf("fallback catalog unexpected: %+v err=%v", cat, err)
	}
	_ = os.ErrNotExist
}
