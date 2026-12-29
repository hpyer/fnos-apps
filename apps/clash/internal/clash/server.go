package clash

import (
	"context"
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hpyer/fnos-apps/packages/go/gateway"
	"github.com/hpyer/fnos-apps/packages/go/privilege"
	"github.com/hpyer/fnos-apps/packages/go/versioncheck"
)

// Prefix is the fnOS unified gateway URL prefix for clash-for-fnos.
const Prefix = "/app/clash-for-fnos"

const (
	clashCSP     = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'self'; base-uri 'none'; form-action 'none'"
	maxClashBody = 3 * 1024 * 1024
)

// ServeOptions configures the Clash management HTTP server.
type ServeOptions struct {
	AssetsDir    string
	Socket       string
	DevPort      *int
	VersionPaths []string
	CheckUpdate  func(ctx context.Context) (versioncheck.Result, error)
}

// NewHandler creates the HTTP handler for all Clash APIs, SSE streams, and static assets.
func NewHandler(manager *Manager, opts ServeOptions, devAddr string) (http.Handler, error) {
	checkUpdate := opts.CheckUpdate
	if checkUpdate == nil {
		version, err := versioncheck.ReadAppVersion(opts.VersionPaths...)
		if err != nil {
			version = manager.Version
		}
		source := versioncheck.NewGitHubReleaseSource(versioncheck.Options{
			Repository: "hpyer/fnos-apps",
			TagPrefix:  "clash",
			FilePrefix: "clash-for-fnos",
			Version:    version,
		})
		source.Client = &http.Client{
			Timeout: 10 * time.Second,
			Transport: roundTripAdapter(func(req *http.Request) (*http.Response, error) {
				hdrs := make(map[string]string, len(req.Header))
				for k, v := range req.Header {
					if len(v) > 0 {
						hdrs[k] = v[0]
					}
				}
				return manager.GitHubFetch(req.Context(), req.URL.String(), hdrs)
			}),
		}
		checker := versioncheck.NewChecker(func(ctx context.Context, _ struct{}) (versioncheck.Result, error) {
			return source.Check(ctx)
		}, time.Hour)
		checkUpdate = func(ctx context.Context) (versioncheck.Result, error) {
			res, err := checker.Check(ctx, struct{}{})
			if err != nil {
				return versioncheck.Result{}, err
			}
			if res.Update != nil && res.Update.URL != "" {
				copied := *res.Update
				copied.URL = manager.MirrorURL(copied.URL)
				res.Update = &copied
			}
			return res, nil
		}
	}

	files, err := gateway.LoadAssets(opts.AssetsDir, []string{"index.html", "index.js", "index.css"})
	if err != nil {
		return nil, err
	}

	var (
		credMu  sync.Mutex
		credKey *ecdh.PrivateKey
	)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !gateway.Authorize(r, devAddr) {
			gateway.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "仅限飞牛管理员访问"})
			return
		}
		pathname := r.URL.Path
		if pathname == Prefix && r.Method == http.MethodGet {
			setClashSecurityHeaders(w)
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
				gateway.WriteStaticAsset(w, asset, data, clashCSP)
				return
			}
		}

		if r.Method == http.MethodGet {
			switch pathname {
			case Prefix + "/api/credential-key":
				key, err := privilege.CreateCredentialKey()
				if err != nil {
					writeClashError(w, manager, err)
					return
				}
				credMu.Lock()
				credKey = key.PrivateKey
				credMu.Unlock()
				gateway.WriteJSON(w, http.StatusOK, map[string]string{"publicKey": key.PublicKey})
				return
			case Prefix + "/api/status":
				res, err := manager.Status()
				writeClashResult(w, manager, http.StatusOK, res, err)
				return
			case Prefix + "/api/preparation":
				gateway.WriteJSON(w, http.StatusOK, map[string]any{"preparation": manager.PreparationSnapshot()})
				return
			case Prefix + "/api/update":
				res, err := checkUpdate(r.Context())
				if err != nil {
					gateway.WriteJSON(w, http.StatusOK, map[string]any{"update": nil, "error": "检查更新失败：" + err.Error()})
					return
				}
				gateway.WriteJSON(w, http.StatusOK, res)
				return
			case Prefix + "/api/config":
				res, err := manager.ReadConfig()
				writeClashResult(w, manager, http.StatusOK, res, err)
				return
			case Prefix + "/api/config/template":
				gateway.WriteJSON(w, http.StatusOK, map[string]string{"source": DefaultConfig()})
				return
			case Prefix + "/api/backups":
				list, err := manager.Config.ListBackups()
				writeClashResult(w, manager, http.StatusOK, map[string]any{"backups": list}, err)
				return
			case Prefix + "/api/diagnostics":
				res, err := manager.Diagnostics()
				writeClashResult(w, manager, http.StatusOK, res, err)
				return
			case Prefix + "/api/data":
				gateway.WriteJSON(w, http.StatusOK, manager.DataStatus())
				return
			case Prefix + "/api/logs":
				limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
				if limit <= 0 {
					limit = 300
				}
				minLevel := r.URL.Query().Get("level")
				var logs []LogEntry
				if manager.Logs != nil {
					logs = manager.Logs.History(limit, minLevel)
				} else {
					logs = []LogEntry{}
				}
				gateway.WriteJSON(w, http.StatusOK, map[string]any{"logs": logs, "stats": manager.LogsStats()})
				return
			case Prefix + "/api/proxies":
				res, err := manager.Proxies(r.Context())
				writeClashResult(w, manager, http.StatusOK, res, err)
				return
			case Prefix + "/api/connections":
				res, err := manager.Connections(r.Context())
				writeClashResult(w, manager, http.StatusOK, res, err)
				return
			case Prefix + "/api/rules":
				res, err := manager.RulesView()
				writeClashResult(w, manager, http.StatusOK, res, err)
				return
			case Prefix + "/api/rules/runtime":
				res, err := manager.RuntimeRules(r.Context())
				writeClashResult(w, manager, http.StatusOK, res, err)
				return
			case Prefix + "/api/stats":
				gateway.WriteJSON(w, http.StatusOK, manager.TrafficStat.Summary())
				return
			case Prefix + "/api/logs/stream":
				serveLogSSE(w, r, manager)
				return
			case Prefix + "/api/traffic/stream":
				serveTrafficSSE(w, r, manager)
				return
			}
		}

		apiPrefix := Prefix + "/api/"
		if r.Method != http.MethodPost || !strings.HasPrefix(pathname, apiPrefix) {
			gateway.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "未找到接口"})
			return
		}
		if r.Header.Get("X-Fnos-Request") != "1" {
			gateway.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "请求校验失败"})
			return
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			gateway.WriteJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "需要 JSON 请求"})
			return
		}

		var rawMap map[string]json.RawMessage
		if status, err := gateway.ReadJSONBody(r, maxClashBody, &rawMap); err != nil {
			if status == http.StatusBadRequest && err.Error() == "请求内容过大" {
				gateway.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "请求内容超过大小限制"})
				return
			}
			gateway.WriteJSON(w, status, map[string]string{"error": "请求内容不是有效 JSON"})
			return
		}

		password := ""
		if encRaw, ok := rawMap["encryptedCredential"]; ok && len(encRaw) > 0 && string(encRaw) != "null" {
			var enc privilege.EncryptedCredential
			if err := json.Unmarshal(encRaw, &enc); err != nil {
				gateway.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "凭据格式无效"})
				return
			}
			credMu.Lock()
			k := credKey
			credMu.Unlock()
			pwd, err := privilege.DecryptCredential(&enc, k)
			if err != nil {
				writeClashError(w, manager, err)
				return
			}
			password = pwd
		} else if pwdRaw, ok := rawMap["password"]; ok {
			_ = json.Unmarshal(pwdRaw, &password)
		}

		reencoded, _ := json.Marshal(rawMap)
		action := strings.TrimPrefix(pathname, apiPrefix)
		user := gateway.GatewayUser(r)
		auth := AuthInput{Password: password, User: user}

		var common struct {
			Source  string `json:"source"`
			Kind    string `json:"kind"`
			ID      string `json:"id"`
			Key     string `json:"key"`
			URL     string `json:"url"`
			Enabled bool   `json:"enabled"`
			Channel string `json:"channel"`
			Mode    string `json:"mode"`
			Group   string `json:"group"`
			Name    string `json:"name"`
			Scope   string `json:"scope"`
		}
		_ = json.Unmarshal(reencoded, &common)

		switch action {
		case "config/save":
			res, err := manager.SaveConfig(common.Source)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "config/validate":
			kind := "default"
			if common.Kind == "subscription" {
				kind = "subscription"
			}
			res, err := manager.ValidateConfig(common.Source, kind)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "config/restore":
			res, err := manager.RestoreBackup(common.ID)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "config/backup/delete":
			err := manager.Config.DeleteBackup(common.ID)
			if err == nil {
				manager.Log("info", "已删除配置备份", "app")
			}
			writeClashResult(w, manager, http.StatusOK, map[string]bool{"ok": true}, err)
		case "config/activate-default":
			res, err := manager.ActivateDefaultConfig()
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "data/save":
			var dataInput struct {
				AutoUpdate    *bool             `json:"autoUpdate"`
				IntervalHours *int              `json:"intervalHours"`
				Model         *string           `json:"model"`
				URLs          map[string]string `json:"urls"`
			}
			_ = json.Unmarshal(reencoded, &dataInput)
			res, err := manager.SaveDataSettings(dataInput)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "data/sync-all":
			res, err := manager.SyncAllData(r.Context(), true)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "data/sync":
			res, err := manager.SyncData(r.Context(), common.Key, true, common.URL)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "connectivity":
			res, err := manager.TestURL(r.Context(), common.URL)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "settings/save":
			var settingsInput SetSettingsInput
			_ = json.Unmarshal(reencoded, &settingsInput)
			res, err := manager.SetSettings(settingsInput, auth)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "settings/service-mode-init":
			res, err := manager.InitializeServiceMode(auth)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "settings/system-proxy":
			res, err := manager.SetSystemProxy(common.Enabled, auth)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "settings/tun":
			res, err := manager.SetTun(common.Enabled, auth)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "core/start":
			res, err := manager.StartCore(auth)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "core/stop":
			res, err := manager.StopCore()
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "core/restart":
			res, err := manager.RestartCore(auth)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "core/check":
			res, err := manager.CheckCores(r.Context(), common.Channel)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "core/install":
			res, err := manager.StartJob("install", common.ID)
			writeClashResult(w, manager, http.StatusAccepted, res, err)
		case "core/activate":
			res, err := manager.StartJob("activate", common.ID)
			writeClashResult(w, manager, http.StatusAccepted, res, err)
		case "core/rollback":
			res, err := manager.StartJob("rollback", "")
			writeClashResult(w, manager, http.StatusAccepted, res, err)
		case "core/remove":
			res, err := manager.StartJob("remove", common.ID)
			writeClashResult(w, manager, http.StatusAccepted, res, err)
		case "mode/set":
			res, err := manager.SetMode(r.Context(), common.Mode)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "subscription/add":
			var subIn AddSubscriptionInput
			_ = json.Unmarshal(reencoded, &subIn)
			res, err := manager.Config.AddSubscription(r.Context(), subIn)
			if err == nil {
				manager.Log("info", "已添加订阅 "+res.Name, "app")
			}
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "subscription/settings":
			var subIn AddSubscriptionInput
			_ = json.Unmarshal(reencoded, &subIn)
			res, err := manager.Config.UpdateSubscriptionSettings(common.ID, subIn)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "subscription/delete":
			err := manager.Config.DeleteSubscription(common.ID)
			if err == nil {
				manager.Log("info", "已删除订阅", "app")
			}
			writeClashResult(w, manager, http.StatusOK, map[string]bool{"ok": true}, err)
		case "subscription/update":
			res, err := manager.UpdateSubscription(r.Context(), common.ID, false)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "subscription/apply":
			res, err := manager.ApplySubscription(common.ID)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "subscription/save":
			res, err := manager.SaveSubscriptionContent(common.ID, common.Source)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "subscription/preview":
			res, err := manager.Config.PreviewSubscription(common.ID)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "subscription/detail":
			res, err := manager.Config.SubscriptionDetail(common.ID)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "proxy/select":
			res, err := manager.SelectProxy(r.Context(), common.Group, common.Name)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "proxy/provider/refresh":
			res, err := manager.RefreshProvider(r.Context(), common.Name)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "proxy/delay":
			res, err := manager.Delay(r.Context(), common.Name)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "proxy/group-delay":
			res, err := manager.GroupDelay(r.Context(), common.Group)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "proxy/delay-all":
			res, err := manager.DelayAll(r.Context())
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "connection/close":
			res, err := manager.CloseConnection(r.Context(), common.ID)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "connection/close-all":
			res, err := manager.CloseAllConnections(r.Context())
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "logs/clear":
			res, err := manager.ClearLogs(common.Scope)
			writeClashResult(w, manager, http.StatusOK, res, err)
		case "rules/save":
			var rulesInput struct {
				Revision string       `json:"revision"`
				Rules    []CustomRule `json:"rules"`
			}
			_ = json.Unmarshal(reencoded, &rulesInput)
			res, err := manager.SaveCustomRules(r.Context(), rulesInput.Revision, rulesInput.Rules)
			writeClashResult(w, manager, http.StatusOK, res, err)
		default:
			gateway.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "未找到接口"})
		}
	}), nil
}

// Serve starts the Clash management HTTP server over Unix socket or local dev TCP port.
func Serve(manager *Manager, opts ServeOptions) (*gateway.Server, error) {
	return gateway.Listen(gateway.ListenOptions{
		Socket:            opts.Socket,
		DevPort:           opts.DevPort,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		Handler: func(devAddr string) http.Handler {
			h, err := NewHandler(manager, opts, devAddr)
			if err != nil {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					gateway.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				})
			}
			return h
		},
	})
}

func startSSE(w http.ResponseWriter) (http.Flusher, bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, false
	}
	setClashSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()
	return flusher, true
}

func serveLogSSE(w http.ResponseWriter, r *http.Request, manager *Manager) {
	flusher, ok := startSSE(w)
	if !ok || manager.Logs == nil {
		return
	}
	for _, entry := range manager.Logs.History(200, "") {
		if data, err := json.Marshal(entry); err == nil {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
	}
	flusher.Flush()

	ch, unsub := manager.Logs.Subscribe()
	defer unsub()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case entry, open := <-ch:
			if !open {
				return
			}
			if data, err := json.Marshal(entry); err == nil {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
				flusher.Flush()
			}
		case <-ping.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func serveTrafficSSE(w http.ResponseWriter, r *http.Request, manager *Manager) {
	flusher, ok := startSSE(w)
	if !ok {
		return
	}
	manager.mu.Lock()
	initial := manager.Traffic
	manager.mu.Unlock()
	if data, err := json.Marshal(initial); err == nil {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	ch, unsub := manager.SubscribeTraffic()
	defer unsub()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case sample, open := <-ch:
			if !open {
				return
			}
			if data, err := json.Marshal(sample); err == nil {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
				flusher.Flush()
			}
		case <-ping.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func setClashSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", clashCSP)
}

func writeClashResult(w http.ResponseWriter, manager *Manager, status int, value any, err error) {
	if err != nil {
		writeClashError(w, manager, err)
		return
	}
	gateway.WriteJSON(w, status, value)
}

func writeClashError(w http.ResponseWriter, manager *Manager, err error) {
	var credErr *privilege.CredentialError
	if errors.As(err, &credErr) {
		gateway.WriteJSON(w, credErr.Status, map[string]string{"error": credErr.Message})
		return
	}
	var appErr *AppError
	if errors.As(err, &appErr) {
		gateway.WriteJSON(w, appErr.Status, map[string]string{"error": appErr.Message})
		return
	}
	if manager != nil {
		manager.Log("error", "接口异常："+err.Error(), "app")
	}
	gateway.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "服务内部错误，请查看应用日志"})
}

type roundTripAdapter func(*http.Request) (*http.Response, error)

func (f roundTripAdapter) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
