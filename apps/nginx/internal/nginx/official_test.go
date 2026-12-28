package nginx

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func testPackageBlock(version, architecture, hash string) string {
	return "Package: nginx\nVersion: " + version + "\nArchitecture: " + architecture +
		"\nFilename: pool/nginx/n/nginx/nginx_" + version + "_" + architecture + ".deb\nSHA256: " + hash + "\nSize: 4\n"
}

func TestChannelAndDistribution(t *testing.T) {
	if got, err := ChannelName("stable"); err != nil || got != "stable" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := ChannelName("custom"); err == nil || !strings.Contains(err.Error(), "稳定版或主线版") {
		t.Fatalf("expected invalid channel error, got %v", err)
	}
	dist, err := Distribution("ID=debian\nVERSION_CODENAME=bookworm\n", "linux", "x64")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dist != (DistInfo{Family: "debian", Codename: "bookworm", Architecture: "amd64"}) {
		t.Fatalf("unexpected dist: %+v", dist)
	}
	if _, err := Distribution("ID=fnos\nVERSION_CODENAME=bookworm\n", "linux", "x64"); err == nil || !strings.Contains(err.Error(), "没有可确认兼容") {
		t.Fatalf("expected unsupported dist error, got %v", err)
	}
}

func TestParsePackages(t *testing.T) {
	sha := strings.Repeat("a", 64)
	index := testPackageBlock("1.30.4-1~bookworm", "amd64", sha) + "\n" +
		testPackageBlock("1.30.5-1~bookworm", "amd64", sha) + "\n" +
		testPackageBlock("1.99.0-1~bookworm", "arm64", sha)
	entry, err := ParsePackages(index, "amd64")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if entry.Version != "1.30.5" {
		t.Fatalf("got version %q, want 1.30.5", entry.Version)
	}
	if _, err := ParsePackages(testPackageBlock("1.30.5-1~bookworm", "amd64", "bad"), "amd64"); err == nil || !strings.Contains(err.Error(), "未找到") {
		t.Fatalf("expected not found error, got %v", err)
	}
}

func TestOfficialRepositoryLatestAndDownload(t *testing.T) {
	root := t.TempDir()
	payload := []byte("test")
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte(testPackageBlock("1.30.5-1~bookworm", "amd64", hash)))
	_ = gzw.Close()
	indexBytes := gzBuf.Bytes()

	var requests []string
	repo := &OfficialRepository{
		Platform:  "linux",
		Arch:      "amd64",
		OSRelease: func() (string, error) { return "ID=debian\nVERSION_CODENAME=bookworm\n", nil },
		Client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.String())
				body := payload
				if strings.HasSuffix(req.URL.Path, "Packages.gz") {
					body = indexBytes
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    req,
					Body:       io.NopCloser(bytes.NewReader(body)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	latest, err := repo.Latest(context.Background(), "stable")
	if err != nil {
		t.Fatalf("Latest failed: %v", err)
	}
	if latest.Version != "1.30.5" {
		t.Fatalf("got version %q, want 1.30.5", latest.Version)
	}

	target := filepath.Join(root, "nginx.deb")
	if err := repo.Download(context.Background(), latest, target); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("downloaded payload mismatch: %q", string(got))
	}
	for _, u := range requests {
		if !strings.HasPrefix(u, "https://nginx.org/packages/debian/") {
			t.Fatalf("unexpected request url: %s", u)
		}
	}

	bad := latest
	bad.SHA256 = strings.Repeat("a", 64)
	if err := repo.Download(context.Background(), bad, filepath.Join(root, "bad.deb")); err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("expected SHA256 mismatch error, got %v", err)
	}
}
