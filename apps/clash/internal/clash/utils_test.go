package clash

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeFakeELF(machine uint16) []byte {
	b := make([]byte, 2048)
	copy(b[0:4], []byte{0x7f, 'E', 'L', 'F'})
	b[4] = 2
	b[5] = 1
	binary.LittleEndian.PutUint16(b[18:20], machine)
	return b
}

func TestRedactAndMaskURL(t *testing.T) {
	got := Redact("secret: supersecretvalue\nhttps://user:pass@example.com/sub?token=abc123&k=1", []string{"my-known-secret"})
	if strings.Contains(got, "supersecretvalue") || strings.Contains(got, "pass@") || strings.Contains(got, "abc123") {
		t.Fatalf("redaction leaked secret: %s", got)
	}
	if masked := MaskURL("https://sub.example.com/api/v1?token=xyz"); masked != "https://sub.example.com/api/v1?***" {
		t.Fatalf("unexpected masked url: %s", masked)
	}
	if masked := MaskURL("ftp://bad"); masked != "***" {
		t.Fatalf("expected *** for non-http scheme, got %s", masked)
	}
}

func TestMirrorURLs(t *testing.T) {
	u := "https://github.com/MetaCubeX/mihomo/releases/download/v1.19.0/mihomo.gz"
	mirrored := MirrorGithubURL(u, "https://ghproxy.io")
	if mirrored != "https://ghproxy.io/"+u {
		t.Fatalf("mirrored = %s", mirrored)
	}
	if back := UnmirrorGithubURL(mirrored, "https://ghproxy.io/"); back != u {
		t.Fatalf("unmirrored = %s", back)
	}
	nonGH := "https://example.com/file.bin"
	if MirrorGithubURL(nonGH, "https://ghproxy.io/") != nonGH {
		t.Fatal("non-github url should not be mirrored")
	}
}

func TestExtractGzipAndELF(t *testing.T) {
	dir := t.TempDir()
	elf := makeFakeELF(62)
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write(elf)
	_ = gzw.Close()
	archive := filepath.Join(dir, "mihomo.gz")
	if err := os.WriteFile(archive, gzBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(gzBuf.Bytes())
	shaHex := hex.EncodeToString(sum[:])

	dst := filepath.Join(dir, "mihomo")
	res, err := ExtractGzip(context.Background(), archive, dst, ExtractOptions{
		ExpectedSHA256: shaHex,
		ExpectedSize:   int64(len(gzBuf.Bytes())),
		Arch:           "x86_64",
		Mode:           0o555,
	})
	if err != nil {
		t.Fatalf("ExtractGzip failed: %v", err)
	}
	if res.Size != int64(len(elf)) || ELFArchitecture(dst) != "x86_64" {
		t.Fatalf("unexpected extract result: %+v arch=%s", res, ELFArchitecture(dst))
	}
	if _, err := ExtractGzip(context.Background(), archive, filepath.Join(dir, "wrong"), ExtractOptions{Arch: "arm64"}); err == nil || !strings.Contains(err.Error(), "架构不匹配") {
		t.Fatalf("expected arch mismatch, got %v", err)
	}
}

func TestPreparationProgress(t *testing.T) {
	now := int64(1000)
	p := NewPreparationProgress(func() int64 { return now })
	p.Start("启动内核", startSteps)
	if !p.Active() || !p.Has("core") {
		t.Fatal("expected active progress with core step")
	}
	p.Step("core", "校验中")
	p.Step("verify", "校验配置")
	p.Bytes(512, 1024)
	now = 2500
	snap := p.Snapshot()
	if snap.ElapsedMs != 1500 || snap.Received != 512 || snap.Steps[0].State != "done" || snap.Steps[2].State != "active" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	p.Done()
	if p.Active() {
		t.Fatal("expected inactive after Done")
	}
}

func TestDownloadVerifiedAndText(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("hello-clash-core")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	dst := filepath.Join(dir, "core.gz")
	n, err := DownloadVerified(context.Background(), VerifiedDownloadOptions{
		URL:         "https://example.com/core.gz",
		Destination: dst,
		SHA256:      shaHex,
		Size:        int64(len(payload)),
		RetryBase:   time.Millisecond,
		Request: func(_ context.Context, _ string, _ map[string]string) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(payload)),
				Body:          io.NopCloser(bytes.NewReader(payload)),
				Header:        make(http.Header),
			}, nil
		},
	})
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("DownloadVerified failed: n=%d err=%v", n, err)
	}

	txt, err := DownloadText(context.Background(), "https://example.com/sub.yaml", func(_ context.Context, _ string, _ map[string]string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("mixed-port: 7890\n")),
			Header:     http.Header{"Etag": []string{`"v1"`}},
		}, nil
	}, 1024, time.Second, "订阅")
	if err != nil || !strings.Contains(txt.Text, "mixed-port") || txt.ETag != `"v1"` {
		t.Fatalf("DownloadText unexpected: %+v err=%v", txt, err)
	}
}
