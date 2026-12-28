package dnsmasq

import (
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/hpyer/fnos-apps/packages/go/gateway"
	"github.com/hpyer/fnos-apps/packages/go/privilege"
)

// Prefix is the fnOS unified gateway URL prefix for dnsmasq-for-fnos.
const Prefix = "/app/dnsmasq-for-fnos"

const maxBodyBytes = 1024 * 1024

// Backend defines the manager interface consumed by the HTTP server.
type Backend interface {
	Status() StatusResponse
	Config() (ConfigResponse, error)
	Diagnostics() (DiagnosticsResponse, error)
	SaveSettings(input Settings) (StatusResponse, error)
	SaveRecords(input []Record) (StatusResponse, error)
	DeleteRecord(index int) (StatusResponse, error)
	ValidateConfig() (ValidateResponse, error)
	Start() (StatusResponse, error)
	Stop() (StatusResponse, error)
	Restart() (StatusResponse, error)
	SetHostsSync(enabled bool, auth AuthOptions) (StatusResponse, error)
	InitializeServiceMode(auth AuthOptions) (StatusResponse, error)
	ApplyCapability(auth AuthOptions) (StatusResponse, error)
}

// ServeOptions configures the dnsmasq management HTTP server.
type ServeOptions struct {
	AssetsDir string
	Socket    string
	DevPort   *int
}

// NewHandler creates the HTTP handler for dnsmasq management APIs and static assets.
func NewHandler(backend Backend, assetsDir, devAddr string) (http.Handler, error) {
	files, err := gateway.LoadAssets(assetsDir, []string{"index.html", "index.js", "index.css"})
	if err != nil {
		return nil, err
	}
	var (
		keyMu          sync.Mutex
		credentialKeys []*ecdh.PrivateKey
	)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !gateway.Authorize(r, devAddr) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "仅限飞牛管理员访问"})
			return
		}
		pathname := r.URL.Path
		if pathname == Prefix && r.Method == http.MethodGet {
			setSecurityHeaders(w)
			w.Header().Set("Location", Prefix+"/")
			w.WriteHeader(http.StatusFound)
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(pathname, Prefix+"/") {
			asset := "index.html"
			if pathname != Prefix+"/" {
				asset = strings.TrimPrefix(pathname, Prefix+"/")
			}
			if data, ok := files[asset]; ok {
				gateway.WriteStaticAsset(w, asset, data, gateway.DefaultCSP)
				return
			}
		}

		if r.Method == http.MethodGet {
			switch pathname {
			case Prefix + "/api/status":
				writeJSON(w, http.StatusOK, backend.Status())
			case Prefix + "/api/config":
				res, err := backend.Config()
				writeResult(w, res, err)
			case Prefix + "/api/diagnostics":
				res, err := backend.Diagnostics()
				writeResult(w, res, err)
			case Prefix + "/api/credential-key":
				key, err := privilege.CreateCredentialKey()
				if err != nil {
					writeError(w, err)
					return
				}
				keyMu.Lock()
				credentialKeys = append([]*ecdh.PrivateKey{key.PrivateKey}, credentialKeys...)
				if len(credentialKeys) > 8 {
					credentialKeys = credentialKeys[:8]
				}
				keyMu.Unlock()
				writeJSON(w, http.StatusOK, map[string]string{"publicKey": key.PublicKey})
			default:
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到接口"})
			}
			return
		}

		apiPrefix := Prefix + "/api/"
		if r.Method != http.MethodPost || !strings.HasPrefix(pathname, apiPrefix) || r.Header.Get("X-Fnos-Request") != "1" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "请求校验失败"})
			return
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "需要 JSON 请求"})
			return
		}

		var rawPayload map[string]json.RawMessage
		if status, err := gateway.ReadJSONBody(r, maxBodyBytes, &rawPayload); err != nil {
			if status == http.StatusBadRequest && err.Error() == "请求内容过大" {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "请求内容过大"})
				return
			}
			writeJSON(w, status, map[string]string{"error": "请求不是有效 JSON"})
			return
		}

		password := ""
		if encRaw, ok := rawPayload["encryptedCredential"]; ok && len(encRaw) > 0 && string(encRaw) != "null" {
			var enc privilege.EncryptedCredential
			if err := json.Unmarshal(encRaw, &enc); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "凭据格式无效"})
				return
			}
			keyMu.Lock()
			keys := append([]*ecdh.PrivateKey(nil), credentialKeys...)
			keyMu.Unlock()
			if len(keys) == 0 {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "凭据通道未就绪，请刷新页面后重试"})
				return
			}
			var lastErr error
			for _, k := range keys {
				pwd, err := privilege.DecryptCredential(&enc, k)
				if err == nil {
					password = pwd
					lastErr = nil
					break
				}
				lastErr = err
			}
			if lastErr != nil {
				writeError(w, lastErr)
				return
			}
		}

		action := strings.TrimPrefix(pathname, apiPrefix)
		user := gateway.GatewayUser(r)
		reencoded, _ := json.Marshal(rawPayload)

		switch action {
		case "settings/save":
			var input Settings
			if err := json.Unmarshal(reencoded, &input); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求不是有效 JSON"})
				return
			}
			res, err := backend.SaveSettings(input)
			writeResult(w, res, err)
		case "records/save":
			var input struct {
				Records []Record `json:"records"`
			}
			if err := json.Unmarshal(reencoded, &input); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求不是有效 JSON"})
				return
			}
			res, err := backend.SaveRecords(input.Records)
			writeResult(w, res, err)
		case "records/delete":
			var input struct {
				Index *int `json:"index"`
			}
			if err := json.Unmarshal(reencoded, &input); err != nil || input.Index == nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "记录不存在"})
				return
			}
			res, err := backend.DeleteRecord(*input.Index)
			writeResult(w, res, err)
		case "config/validate":
			res, err := backend.ValidateConfig()
			writeResult(w, res, err)
		case "service/start":
			res, err := backend.Start()
			writeResult(w, res, err)
		case "service/stop":
			res, err := backend.Stop()
			writeResult(w, res, err)
		case "service/restart":
			res, err := backend.Restart()
			writeResult(w, res, err)
		case "hosts/sync":
			var input struct {
				Enabled bool `json:"enabled"`
			}
			_ = json.Unmarshal(reencoded, &input)
			res, err := backend.SetHostsSync(input.Enabled, AuthOptions{Password: password, User: user})
			writeResult(w, res, err)
		case "privilege/init":
			res, err := backend.InitializeServiceMode(AuthOptions{Password: password, User: user})
			writeResult(w, res, err)
		case "privilege/apply":
			res, err := backend.ApplyCapability(AuthOptions{Password: password, User: user})
			writeResult(w, res, err)
		default:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到接口"})
		}
	}), nil
}

// Serve starts the dnsmasq management HTTP server over Unix socket or local dev port.
func Serve(backend Backend, opts ServeOptions) (*gateway.Server, error) {
	return gateway.Listen(gateway.ListenOptions{
		Socket:  opts.Socket,
		DevPort: opts.DevPort,
		Handler: func(devAddr string) http.Handler {
			h, err := NewHandler(backend, opts.AssetsDir, devAddr)
			if err != nil {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				})
			}
			return h
		},
	})
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", gateway.DefaultCSP)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	setSecurityHeaders(w)
	gateway.WriteJSON(w, status, value)
}

func writeResult(w http.ResponseWriter, value any, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func writeError(w http.ResponseWriter, err error) {
	var credErr *privilege.CredentialError
	if errors.As(err, &credErr) {
		writeJSON(w, credErr.Status, map[string]string{"error": credErr.Message})
		return
	}
	var appErr *AppError
	if errors.As(err, &appErr) {
		writeJSON(w, appErr.Status, map[string]string{"error": appErr.Message})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "服务内部错误，请查看应用日志"})
}
