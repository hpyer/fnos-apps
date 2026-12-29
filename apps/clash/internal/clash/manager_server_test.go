package clash

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hpyer/fnos-apps/packages/go/privilege"
	"github.com/hpyer/fnos-apps/packages/go/versioncheck"
)

func setupClashFixture(t *testing.T) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	appRoot := t.TempDir()
	_ = os.WriteFile(filepath.Join(appRoot, "version"), []byte("version = 1.3.4\n"), 0o600)

	// Create embedded x86_64 mihomo.gz and core-versions.json.
	elf := makeFakeELF(62)
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write(elf)
	_ = gzw.Close()
	gzBytes := gzBuf.Bytes()
	sum := sha256.Sum256(gzBytes)

	coreDir := filepath.Join(appRoot, "cores", "x86_64")
	_ = os.MkdirAll(coreDir, 0o755)
	_ = os.WriteFile(filepath.Join(coreDir, "mihomo.gz"), gzBytes, 0o444)
	meta := map[string]any{
		"version": "v1.19.22",
		"source":  "https://github.com/MetaCubeX/mihomo",
		"license": "GPL-3.0",
		"assets": map[string]any{
			"x86_64": map[string]any{"sha256": hex.EncodeToString(sum[:]), "size": len(gzBytes)},
		},
	}
	metaBytes, _ := json.Marshal(meta)
	_ = os.WriteFile(filepath.Join(appRoot, "cores", "core-versions.json"), metaBytes, 0o644)

	noBoot := false
	m := NewManager(root, ManagerOptions{
		AppRoot:               appRoot,
		Platform:              "linux",
		Arch:                  "amd64",
		BootstrapData:         &noBoot,
		SystemEnvironmentFile: filepath.Join(root, "environment"),
		PrivilegedHelperDir:   filepath.Join(root, "helpers"),
		Run: func(_ context.Context, _ string, args []string, _ CommandOptions) (string, error) {
			if len(args) > 0 && args[0] == "-v" {
				return "Mihomo Meta v1.19.22 linux amd64", nil
			}
			return "configuration file test is successful", nil
		},
	})
	m.State.AutoStart = false
	if err := m.Init(); err != nil {
		t.Fatalf("Manager.Init failed: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m, appRoot
}

func newClashAdminReq(method, path string, body []byte) *http.Request {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://localhost"+Prefix+path, r)
	req.Header.Set("X-Trim-Userid", "1000")
	req.Header.Set("X-Trim-Isadmin", "true")
	return req
}

func encryptClashPassword(t *testing.T, password, pubJWK string) *privilege.EncryptedCredential {
	t.Helper()
	var jwk struct {
		X string `json:"x"`
		Y string `json:"y"`
	}
	_ = json.Unmarshal([]byte(pubJWK), &jwk)
	xb, _ := base64.RawURLEncoding.DecodeString(jwk.X)
	yb, _ := base64.RawURLEncoding.DecodeString(jwk.Y)
	pt := make([]byte, 65)
	pt[0] = 0x04
	copy(pt[1:33], xb)
	copy(pt[33:65], yb)
	serverPub, err := ecdh.P256().NewPublicKey(pt)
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

func TestManagerInitSettingsConfigAndDiagnostics(t *testing.T) {
	m, _ := setupClashFixture(t)
	if m.EmbeddedEntry == nil || m.ActiveID != "embedded-v1.19.22-x86_64" {
		t.Fatalf("embedded core not activated: activeId=%q", m.ActiveID)
	}
	if !strings.Contains(m.UserAgent(), "Mihomo/v1.19.22; ClashForFNOS/v1.3.4") {
		t.Fatalf("unexpected user agent: %s", m.UserAgent())
	}

	// Save settings validation & persistence.
	port := 7891
	allowLan := true
	st, err := m.SetSettings(SetSettingsInput{MixedPort: &port, AllowLan: &allowLan}, AuthInput{})
	if err != nil {
		t.Fatalf("SetSettings failed: %v", err)
	}
	settings := st["settings"].(map[string]any)
	if settings["mixedPort"] != 7891 || settings["allowLan"] != true {
		t.Fatalf("unexpected settings: %+v", settings)
	}

	// Duplicate HTTP port must be rejected.
	if _, err := m.SetSettings(SetSettingsInput{HTTPPort: &port}, AuthInput{}); err == nil || !strings.Contains(err.Error(), "不能与混合端口相同") {
		t.Fatalf("expected duplicate port error, got %v", err)
	}

	// Config read & save.
	cfg, err := m.ReadConfig()
	if err != nil {
		t.Fatal(err)
	}
	rt := cfg["runtime"].(map[string]any)
	if !strings.Contains(rt["source"].(string), "mixed-port: 7891") {
		t.Fatalf("runtime preview missing updated port:\n%s", rt["source"])
	}

	saveRes, err := m.SaveConfig("mixed-port: 7890\nmode: rule\nproxies: []\n")
	if err != nil || saveRes["configSaved"] != true {
		t.Fatalf("SaveConfig failed: %+v err=%v", saveRes, err)
	}

	// Diagnostics runs cleanly.
	diag, err := m.Diagnostics()
	if err != nil || diag["userAgent"] == "" {
		t.Fatalf("Diagnostics failed: %+v err=%v", diag, err)
	}
}

func TestClashServerEndpointsAndSocket(t *testing.T) {
	m, _ := setupClashFixture(t)
	webDir := filepath.Join("..", "..", "src", "web")

	sockDir, err := os.MkdirTemp("/tmp", "fnos-cl-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sock := filepath.Join(sockDir, "app.sock")
	srv, err := Serve(m, ServeOptions{
		AssetsDir: webDir,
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
	if err != nil || info.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode = %o err=%v", info.Mode().Perm(), err)
	}

	h, err := NewHandler(m, ServeOptions{
		AssetsDir: webDir,
		CheckUpdate: func(context.Context) (versioncheck.Result, error) {
			return versioncheck.Result{}, nil
		},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	// Unauthorized request rejected.
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "http://localhost"+Prefix+"/api/status", nil))
	if unauth.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", unauth.Code)
	}

	// GET /api/status succeeds.
	stRec := httptest.NewRecorder()
	h.ServeHTTP(stRec, newClashAdminReq(http.MethodGet, "/api/status", nil))
	if stRec.Code != http.StatusOK || !strings.Contains(stRec.Body.String(), `"activeId":"embedded-v1.19.22-x86_64"`) {
		t.Fatalf("GET /api/status unexpected: code=%d body=%s", stRec.Code, stRec.Body.String())
	}

	// GET /api/credential-key + encrypted POST test.
	keyRec := httptest.NewRecorder()
	h.ServeHTTP(keyRec, newClashAdminReq(http.MethodGet, "/api/credential-key", nil))
	if keyRec.Code != http.StatusOK {
		t.Fatalf("credential-key status = %d", keyRec.Code)
	}
	var keyResp struct {
		PublicKey string `json:"publicKey"`
	}
	_ = json.Unmarshal(keyRec.Body.Bytes(), &keyResp)
	enc := encryptClashPassword(t, "secret-pass", keyResp.PublicKey)
	body, _ := json.Marshal(map[string]any{"encryptedCredential": enc, "mode": "global"})
	modeReq := newClashAdminReq(http.MethodPost, "/api/mode/set", body)
	modeReq.Header.Set("X-Fnos-Request", "1")
	modeReq.Header.Set("Content-Type", "application/json")
	modeRec := httptest.NewRecorder()
	h.ServeHTTP(modeRec, modeReq)
	if modeRec.Code != http.StatusOK || !strings.Contains(modeRec.Body.String(), `"mode":"global"`) {
		t.Fatalf("POST /api/mode/set unexpected: code=%d body=%s", modeRec.Code, modeRec.Body.String())
	}
}
