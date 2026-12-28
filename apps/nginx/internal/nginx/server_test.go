package nginx

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/hpyer/fnos-apps/packages/go/versioncheck"
)

type stubBackend struct {
	readConfigFn     func() (string, error)
	saveConfigFn     func(string) error
	setSiteEnabledFn func(string, bool) error
	restartFn        func() error
}

func (s *stubBackend) Status() (StatusResponse, error)              { return StatusResponse{}, nil }
func (s *stubBackend) ReadConfig() (string, error)                  { return s.readConfigFn() }
func (s *stubBackend) SaveConfig(source string) error               { return s.saveConfigFn(source) }
func (s *stubBackend) ListSite(string) (string, error)              { return "", nil }
func (s *stubBackend) SaveSite(string, string) error                { return nil }
func (s *stubBackend) DeleteSite(string) error                      { return nil }
func (s *stubBackend) SetSiteEnabled(n string, e bool) error        { return s.setSiteEnabledFn(n, e) }
func (s *stubBackend) Exclusive(fn func() (any, error)) (any, error) { return fn() }
func (s *stubBackend) Reload() error                                { return nil }
func (s *stubBackend) Start() error                                 { return nil }
func (s *stubBackend) Stop() error                                  { return nil }
func (s *stubBackend) Restart() error                               { return s.restartFn() }
func (s *stubBackend) ActivateVersion(string) (ActivateResponse, error) {
	return ActivateResponse{}, nil
}
func (s *stubBackend) CheckOfficial(context.Context, string) (CheckOfficialResponse, error) {
	return CheckOfficialResponse{}, nil
}
func (s *stubBackend) InstallOfficial(context.Context, string) (InstallOfficialResponse, error) {
	return InstallOfficialResponse{}, nil
}
func (s *stubBackend) RemoveVersion(string) error { return nil }
func (s *stubBackend) SetNotification(NotificationSettings) error {
	return nil
}
func (s *stubBackend) TestNotificationPath(string) (TestPathResponse, error) {
	return TestPathResponse{}, nil
}
func (s *stubBackend) CheckNotification() (CheckNotifyResponse, error) {
	return CheckNotifyResponse{}, nil
}

func writeTestAssets(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"index.html", "index.js", "index.css"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("/* "+name+" */"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func adminReq(method, path string, body []byte) *http.Request {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://localhost"+path, r)
	req.Header.Set("X-Trim-Userid", "1000")
	req.Header.Set("X-Trim-Isadmin", "true")
	return req
}

func TestUnixSocketPermissions(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "fnos-ng-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "app.sock")
	srv, err := Serve(&stubBackend{}, ServeOptions{
		AssetsDir: writeTestAssets(t),
		Socket:    sock,
		CheckUpdate: func(context.Context) (versioncheck.Result, error) {
			return versioncheck.Result{}, nil
		},
	})
	if err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	defer srv.Close()

	info, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o660 {
		t.Fatalf("socket mode = %o, want 660", got)
	}
}

func TestConfigReadAndWriteEndpoints(t *testing.T) {
	var saved string
	backend := &stubBackend{
		readConfigFn: func() (string, error) { return "events { worker_connections 1024; }\n", nil },
		saveConfigFn: func(source string) error { saved = source; return nil },
	}
	handler, err := NewHandler(backend, ServeOptions{
		AssetsDir: writeTestAssets(t),
		CheckUpdate: func(context.Context) (versioncheck.Result, error) {
			return versioncheck.Result{}, nil
		},
	}, "")
	if err != nil {
		t.Fatalf("NewHandler failed: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, adminReq(http.MethodGet, Prefix+"/api/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	var readPayload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &readPayload); err != nil {
		t.Fatal(err)
	}
	if readPayload["source"] != "events { worker_connections 1024; }\n" {
		t.Fatalf("unexpected source: %q", readPayload["source"])
	}

	// Missing x-fnos-request header must be denied with 403.
	deniedReq := adminReq(http.MethodPost, Prefix+"/api/config/save", []byte(`{"source":"new"}`))
	deniedReq.Header.Set("Content-Type", "application/json")
	deniedRec := httptest.NewRecorder()
	handler.ServeHTTP(deniedRec, deniedReq)
	if deniedRec.Code != http.StatusForbidden {
		t.Fatalf("denied status = %d, want 403", deniedRec.Code)
	}

	writeReq := adminReq(http.MethodPost, Prefix+"/api/config/save", []byte(`{"source":"new"}`))
	writeReq.Header.Set("X-Fnos-Request", "1")
	writeReq.Header.Set("Content-Type", "application/json")
	writeRec := httptest.NewRecorder()
	handler.ServeHTTP(writeRec, writeReq)
	if writeRec.Code != http.StatusOK {
		t.Fatalf("write status = %d, want 200", writeRec.Code)
	}
	if saved != "new" {
		t.Fatalf("saved = %q, want new", saved)
	}
}

func TestSiteEnabledAndRestartEndpoints(t *testing.T) {
	var gotName string
	var gotEnabled bool
	var restarted int
	backend := &stubBackend{
		setSiteEnabledFn: func(name string, enabled bool) error {
			gotName = name
			gotEnabled = enabled
			return nil
		},
		restartFn: func() error {
			restarted++
			return nil
		},
	}
	handler, err := NewHandler(backend, ServeOptions{
		AssetsDir: writeTestAssets(t),
		CheckUpdate: func(context.Context) (versioncheck.Result, error) {
			return versioncheck.Result{}, nil
		},
	}, "")
	if err != nil {
		t.Fatalf("NewHandler failed: %v", err)
	}

	req := adminReq(http.MethodPost, Prefix+"/api/site/enabled", []byte(`{"name":"example.conf","enabled":false}`))
	req.Header.Set("X-Fnos-Request", "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotName != "example.conf" || gotEnabled {
		t.Fatalf("unexpected site/enabled result: status=%d name=%q enabled=%v", rec.Code, gotName, gotEnabled)
	}

	rReq := adminReq(http.MethodPost, Prefix+"/api/service/restart", []byte(`{}`))
	rReq.Header.Set("X-Fnos-Request", "1")
	rReq.Header.Set("Content-Type", "application/json")
	rRec := httptest.NewRecorder()
	handler.ServeHTTP(rRec, rReq)
	if rRec.Code != http.StatusOK || restarted != 1 {
		t.Fatalf("unexpected restart result: status=%d restarted=%d", rRec.Code, restarted)
	}
}
