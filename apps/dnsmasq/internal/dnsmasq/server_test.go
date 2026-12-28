package dnsmasq

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hpyer/fnos-apps/packages/go/privilege"
)

type stubBackend struct {
	running  bool
	lastCall string
	lastAuth AuthOptions
	lastSync bool
}

func (s *stubBackend) Status() StatusResponse {
	return StatusResponse{
		Running:           s.running,
		DnsmasqVersion:    "2.93",
		Settings:          DefaultSettings(),
		Records:           []Record{},
		PlatformSupported: true,
		LocalAddresses:    []string{},
	}
}
func (s *stubBackend) Config() (ConfigResponse, error)           { return ConfigResponse{Source: "server=8.8.8.8"}, nil }
func (s *stubBackend) Diagnostics() (DiagnosticsResponse, error) { return DiagnosticsResponse{StatusResponse: s.Status(), Binary: "/missing/dnsmasq"}, nil }
func (s *stubBackend) SaveSettings(Settings) (StatusResponse, error) {
	s.lastCall = "saveSettings"
	return s.Status(), nil
}
func (s *stubBackend) SaveRecords([]Record) (StatusResponse, error) {
	s.lastCall = "saveRecords"
	return s.Status(), nil
}
func (s *stubBackend) DeleteRecord(int) (StatusResponse, error) {
	s.lastCall = "deleteRecord"
	return s.Status(), nil
}
func (s *stubBackend) ValidateConfig() (ValidateResponse, error) {
	return ValidateResponse{Valid: true}, nil
}
func (s *stubBackend) Start() (StatusResponse, error) {
	s.lastCall = "start"
	s.running = true
	return s.Status(), nil
}
func (s *stubBackend) Stop() (StatusResponse, error) {
	s.lastCall = "stop"
	s.running = false
	return s.Status(), nil
}
func (s *stubBackend) Restart() (StatusResponse, error) {
	s.lastCall = "restart"
	return s.Status(), nil
}
func (s *stubBackend) SetHostsSync(enabled bool, auth AuthOptions) (StatusResponse, error) {
	s.lastCall = "setHostsSync"
	s.lastSync = enabled
	s.lastAuth = auth
	return s.Status(), nil
}
func (s *stubBackend) InitializeServiceMode(auth AuthOptions) (StatusResponse, error) {
	s.lastCall = "initializeServiceMode"
	s.lastAuth = auth
	return s.Status(), nil
}
func (s *stubBackend) ApplyCapability(auth AuthOptions) (StatusResponse, error) {
	s.lastCall = "applyCapability"
	s.lastAuth = auth
	return s.Status(), nil
}

func encryptTestPassword(t *testing.T, password, publicKeyJSON string) *privilege.EncryptedCredential {
	t.Helper()
	var jwk struct {
		X string `json:"x"`
		Y string `json:"y"`
	}
	if err := json.Unmarshal([]byte(publicKeyJSON), &jwk); err != nil {
		t.Fatal(err)
	}
	xb, _ := base64.RawURLEncoding.DecodeString(jwk.X)
	yb, _ := base64.RawURLEncoding.DecodeString(jwk.Y)
	point := make([]byte, 65)
	point[0] = 0x04
	copy(point[1:33], xb)
	copy(point[33:65], yb)
	serverPub, err := ecdh.P256().NewPublicKey(point)
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := ecdh.P256().GenerateKey(rand.Reader)
	shared, _ := priv.ECDH(serverPub)
	aesKey, _ := hkdf.Key(sha256.New, shared, make([]byte, 32), "", 32)
	block, _ := aes.NewCipher(aesKey)
	gcm, _ := cipher.NewGCM(block)
	iv := make([]byte, 12)
	_, _ = rand.Read(iv)
	sealed := gcm.Seal(nil, iv, []byte(password), nil)
	return &privilege.EncryptedCredential{
		EphemeralPublicKey: base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()),
		IV:                 base64.StdEncoding.EncodeToString(iv),
		Tag:                base64.StdEncoding.EncodeToString(sealed[len(sealed)-16:]),
		Data:               base64.StdEncoding.EncodeToString(sealed[:len(sealed)-16]),
	}
}

func newAdminReq(method, path string, body []byte) *http.Request {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://localhost"+Prefix+path, r)
	req.Header.Set("X-Trim-Userid", "1000")
	req.Header.Set("X-Trim-Isadmin", "true")
	return req
}

func TestSocketPermissionsAndGatewayAuth(t *testing.T) {
	webDir := filepath.Join("..", "..", "src", "web")
	dir, err := os.MkdirTemp("/tmp", "fnos-dns-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "app.sock")
	srv, err := Serve(&stubBackend{}, ServeOptions{AssetsDir: webDir, Socket: sock})
	if err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	defer srv.Close()
	info, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode = %o, want 660", info.Mode().Perm())
	}

	h, err := NewHandler(&stubBackend{}, webDir, "")
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated / non-admin / cross-site requests rejected.
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "http://localhost"+Prefix+"/", nil),
		func() *http.Request { r := newAdminReq(http.MethodGet, "/api/status", nil); r.Header.Set("X-Trim-Isadmin", "false"); return r }(),
		func() *http.Request { r := newAdminReq(http.MethodGet, "/api/status", nil); r.Header.Set("X-Trim-Userid", "abc"); return r }(),
		func() *http.Request { r := newAdminReq(http.MethodGet, "/api/status", nil); r.Header.Set("Sec-Fetch-Site", "cross-site"); return r }(),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d", rec.Code)
		}
	}

	// Admin page and assets succeed with strict CSP.
	pageRec := httptest.NewRecorder()
	h.ServeHTTP(pageRec, newAdminReq(http.MethodGet, "/", nil))
	if pageRec.Code != http.StatusOK || !strings.Contains(pageRec.Body.String(), "DNS 服务") {
		t.Fatalf("unexpected page response: %d", pageRec.Code)
	}
	cssRec := httptest.NewRecorder()
	h.ServeHTTP(cssRec, newAdminReq(http.MethodGet, "/index.css", nil))
	if cssRec.Code != http.StatusOK || !strings.Contains(cssRec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("unexpected css response: %d %q", cssRec.Code, cssRec.Header().Get("Content-Type"))
	}
}

func TestDevModeHostCheck(t *testing.T) {
	webDir := filepath.Join("..", "..", "src", "web")
	h, err := NewHandler(&stubBackend{}, webDir, "127.0.0.1:3084")
	if err != nil {
		t.Fatal(err)
	}

	okReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3084"+Prefix+"/api/status", nil)
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for matching dev host, got %d", okRec.Code)
	}

	badReq := httptest.NewRequest(http.MethodGet, "http://gateway.internal"+Prefix+"/api/status", nil)
	badReq.Header.Set("X-Trim-Userid", "1000")
	badReq.Header.Set("X-Trim-Isadmin", "true")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched host in dev mode, got %d", badRec.Code)
	}
}

func TestCredentialChannelAndPostValidation(t *testing.T) {
	webDir := filepath.Join("..", "..", "src", "web")
	backend := &stubBackend{}
	h, err := NewHandler(backend, webDir, "")
	if err != nil {
		t.Fatal(err)
	}

	// Missing X-Fnos-Request -> 403; wrong content-type -> 415.
	noHdr := newAdminReq(http.MethodPost, "/api/service/start", []byte(`{}`))
	noHdr.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, noHdr)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}

	badCT := newAdminReq(http.MethodPost, "/api/service/start", []byte(`{}`))
	badCT.Header.Set("X-Fnos-Request", "1")
	badCT.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, badCT)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415, got %d", rec.Code)
	}

	// Fetch credential public key and submit encrypted admin password.
	keyRec := httptest.NewRecorder()
	h.ServeHTTP(keyRec, newAdminReq(http.MethodGet, "/api/credential-key", nil))
	if keyRec.Code != http.StatusOK {
		t.Fatalf("credential-key status = %d", keyRec.Code)
	}
	var keyResp struct {
		PublicKey string `json:"publicKey"`
	}
	_ = json.Unmarshal(keyRec.Body.Bytes(), &keyResp)
	enc := encryptTestPassword(t, "admin-secret", keyResp.PublicKey)
	body, _ := json.Marshal(map[string]any{"encryptedCredential": enc})

	initReq := newAdminReq(http.MethodPost, "/api/privilege/init", body)
	initReq.Header.Set("X-Trim-Username", "admin")
	initReq.Header.Set("X-Fnos-Request", "1")
	initReq.Header.Set("Content-Type", "application/json")
	initRec := httptest.NewRecorder()
	h.ServeHTTP(initRec, initReq)
	if initRec.Code != http.StatusOK || backend.lastCall != "initializeServiceMode" || backend.lastAuth.Password != "admin-secret" || backend.lastAuth.User != "admin" {
		t.Fatalf("unexpected privilege/init result: code=%d call=%q auth=%+v", initRec.Code, backend.lastCall, backend.lastAuth)
	}

	// Plaintext password field must be ignored (passed as empty string).
	plainReq := newAdminReq(http.MethodPost, "/api/privilege/init", []byte(`{"password":"plain"}`))
	plainReq.Header.Set("X-Trim-Username", "admin")
	plainReq.Header.Set("X-Fnos-Request", "1")
	plainReq.Header.Set("Content-Type", "application/json")
	plainRec := httptest.NewRecorder()
	h.ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusOK || backend.lastAuth.Password != "" {
		t.Fatalf("plaintext password was not stripped: %+v", backend.lastAuth)
	}

	// Hosts sync endpoint.
	syncReq := newAdminReq(http.MethodPost, "/api/hosts/sync", []byte(`{"enabled":true}`))
	syncReq.Header.Set("X-Trim-Username", "admin")
	syncReq.Header.Set("X-Fnos-Request", "1")
	syncReq.Header.Set("Content-Type", "application/json")
	syncRec := httptest.NewRecorder()
	h.ServeHTTP(syncRec, syncReq)
	if syncRec.Code != http.StatusOK || backend.lastCall != "setHostsSync" || !backend.lastSync || backend.lastAuth.User != "admin" {
		t.Fatalf("unexpected hosts/sync result: code=%d call=%q sync=%v auth=%+v", syncRec.Code, backend.lastCall, backend.lastSync, backend.lastAuth)
	}
}
