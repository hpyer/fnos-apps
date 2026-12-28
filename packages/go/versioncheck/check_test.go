package versioncheck

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadAppVersion(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest")
	if err := os.WriteFile(manifest, []byte("appname = nginx-for-fnos\nversion = 1.1.2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadAppVersion(filepath.Join(dir, "missing"), manifest)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "1.1.2" {
		t.Fatalf("got %q, want 1.1.2", got)
	}
}

func TestSelectUpdate(t *testing.T) {
	opts := Options{
		Repository: "hpyer/fnos-apps",
		TagPrefix:  "nginx",
		FilePrefix: "nginx-for-fnos",
		Version:    "1.1.2",
		Arch:       "amd64",
	}
	releases := []Release{
		{
			TagName: "nginx/v1.1.3-r1",
			Assets: []Asset{
				{
					Name:               "nginx-for-fnos_v1.1.3_x86.fpk",
					State:              "uploaded",
					BrowserDownloadURL: "https://github.com/hpyer/fnos-apps/releases/download/nginx/v1.1.3-r1/nginx-for-fnos_v1.1.3_x86.fpk",
				},
			},
		},
		{
			TagName:    "nginx/v2.0.0",
			Prerelease: true,
			Assets: []Asset{
				{
					Name:               "nginx-for-fnos_v2.0.0_x86.fpk",
					State:              "uploaded",
					BrowserDownloadURL: "https://github.com/hpyer/fnos-apps/releases/download/nginx/v2.0.0/nginx-for-fnos_v2.0.0_x86.fpk",
				},
			},
		},
		{
			TagName: "nginx/v1.2.0",
			Assets: []Asset{
				{
					Name:               "nginx-for-fnos_v1.2.0_arm.fpk",
					State:              "uploaded",
					BrowserDownloadURL: "https://github.com/hpyer/fnos-apps/releases/download/nginx/v1.2.0/nginx-for-fnos_v1.2.0_arm.fpk",
				},
			},
		},
	}
	update, err := SelectUpdate(releases, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if update == nil || update.Version != "1.1.3" {
		t.Fatalf("got %+v, want version 1.1.3", update)
	}
}

func TestCheckerCachesResult(t *testing.T) {
	var calls atomic.Int32
	checker := NewChecker(func(_ context.Context, key string) (string, error) {
		calls.Add(1)
		return "v-" + key, nil
	}, time.Hour)

	v1, err := checker.Check(context.Background(), "stable")
	if err != nil || v1 != "v-stable" {
		t.Fatalf("got %q, %v", v1, err)
	}
	v2, err := checker.Check(context.Background(), "stable")
	if err != nil || v2 != "v-stable" {
		t.Fatalf("got %q, %v", v2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 call, got %d", calls.Load())
	}
	if _, err := checker.CheckNow(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls after CheckNow, got %d", calls.Load())
	}
}
