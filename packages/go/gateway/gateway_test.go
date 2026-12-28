package gateway

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestUnixSocketPermissions(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "app.sock")
	srv, err := Listen(ListenOptions{
		Socket: sock,
		Handler: func(_ string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
			})
		},
	})
	if err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	defer srv.Close()

	info, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o660 {
		t.Fatalf("socket perm = %o, want 660", got)
	}
}

func TestAuthorize(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Trim-Userid", "1000")
	req.Header.Set("X-Trim-Isadmin", "true")
	if !Authorize(req, "") {
		t.Fatal("expected admin request to be authorized")
	}

	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if Authorize(req, "") {
		t.Fatal("expected cross-site request to be rejected")
	}

	devReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3083/", nil)
	if !Authorize(devReq, "127.0.0.1:3083") {
		t.Fatal("expected matching dev host to be authorized")
	}
	if Authorize(devReq, "127.0.0.1:9999") {
		t.Fatal("expected mismatched dev host to be rejected")
	}
}
