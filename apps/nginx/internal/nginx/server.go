package nginx

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/hpyer/fnos-apps/packages/go/gateway"
	"github.com/hpyer/fnos-apps/packages/go/versioncheck"
)

// Prefix is the fnOS unified gateway URL prefix for nginx-for-fnos.
const Prefix = "/app/nginx-for-fnos"

const maxBodyBytes = 300000

// Backend defines the manager operations required by the HTTP server.
type Backend interface {
	Status() (StatusResponse, error)
	ReadConfig() (string, error)
	SaveConfig(source string) error
	ListSite(name string) (string, error)
	SaveSite(name, source string) error
	DeleteSite(name string) error
	SetSiteEnabled(name string, enabled bool) error
	Exclusive(fn func() (any, error)) (any, error)
	Reload() error
	Start() error
	Stop() error
	Restart() error
	ActivateVersion(version string) (ActivateResponse, error)
	CheckOfficial(ctx context.Context, channel string) (CheckOfficialResponse, error)
	InstallOfficial(ctx context.Context, channel string) (InstallOfficialResponse, error)
	RemoveVersion(version string) error
	SetNotification(input NotificationSettings) error
	TestNotificationPath(file string) (TestPathResponse, error)
	CheckNotification() (CheckNotifyResponse, error)
}

// ServeOptions configures the nginx management HTTP server.
type ServeOptions struct {
	AssetsDir    string
	Socket       string
	DevPort      *int
	VersionPaths []string
	CheckUpdate  func(ctx context.Context) (versioncheck.Result, error)
}

// NewHandler builds the HTTP handler for the nginx management API and static assets.
func NewHandler(backend Backend, opts ServeOptions, devAddr string) (http.Handler, error) {
	checkUpdate := opts.CheckUpdate
	if checkUpdate == nil {
		version, err := versioncheck.ReadAppVersion(opts.VersionPaths...)
		if err != nil {
			return nil, err
		}
		source := versioncheck.NewGitHubReleaseSource(versioncheck.Options{
			Repository: "hpyer/fnos-apps",
			TagPrefix:  "nginx",
			FilePrefix: "nginx-for-fnos",
			Version:    version,
		})
		checker := versioncheck.NewChecker(func(ctx context.Context, _ struct{}) (versioncheck.Result, error) {
			return source.Check(ctx)
		}, time.Hour)
		checkUpdate = func(ctx context.Context) (versioncheck.Result, error) {
			return checker.Check(ctx, struct{}{})
		}
	}

	files, err := gateway.LoadAssets(opts.AssetsDir, []string{"index.html", "index.js", "index.css"})
	if err != nil {
		return nil, err
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleRequest(w, r, backend, files, devAddr, checkUpdate)
	}), nil
}

// Serve starts the nginx management HTTP server over Unix socket or local dev port.
func Serve(backend Backend, opts ServeOptions) (*gateway.Server, error) {
	checkUpdate := opts.CheckUpdate
	if checkUpdate == nil {
		version, err := versioncheck.ReadAppVersion(opts.VersionPaths...)
		if err != nil {
			return nil, err
		}
		source := versioncheck.NewGitHubReleaseSource(versioncheck.Options{
			Repository: "hpyer/fnos-apps",
			TagPrefix:  "nginx",
			FilePrefix: "nginx-for-fnos",
			Version:    version,
		})
		checker := versioncheck.NewChecker(func(ctx context.Context, _ struct{}) (versioncheck.Result, error) {
			return source.Check(ctx)
		}, time.Hour)
		checkUpdate = func(ctx context.Context) (versioncheck.Result, error) {
			return checker.Check(ctx, struct{}{})
		}
	}

	files, err := gateway.LoadAssets(opts.AssetsDir, []string{"index.html", "index.js", "index.css"})
	if err != nil {
		return nil, err
	}

	return gateway.Listen(gateway.ListenOptions{
		Socket:  opts.Socket,
		DevPort: opts.DevPort,
		Handler: func(devAddr string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handleRequest(w, r, backend, files, devAddr, checkUpdate)
			})
		},
	})
}

func handleRequest(
	w http.ResponseWriter,
	r *http.Request,
	backend Backend,
	files map[string][]byte,
	devAddr string,
	checkUpdate func(ctx context.Context) (versioncheck.Result, error),
) {
	if !gateway.Authorize(r, devAddr) {
		gateway.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "仅限飞牛管理员访问"})
		return
	}
	pathname := r.URL.Path
	if pathname == Prefix && r.Method == http.MethodGet {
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
			res, err := backend.Status()
			writeResult(w, res, err)
			return
		case Prefix + "/api/update":
			res, err := checkUpdate(r.Context())
			writeResult(w, res, err)
			return
		case Prefix + "/api/config":
			src, err := backend.ReadConfig()
			writeResult(w, map[string]string{"source": src}, err)
			return
		case Prefix + "/api/site":
			name := r.URL.Query().Get("name")
			src, err := backend.ListSite(name)
			writeResult(w, map[string]string{"name": name, "source": src}, err)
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

	action := strings.TrimPrefix(pathname, apiPrefix)
	var input struct {
		Source              string `json:"source"`
		Name                string `json:"name"`
		Enabled             *bool  `json:"enabled"`
		Version             string `json:"version"`
		Channel             string `json:"channel"`
		NotificationEnabled bool   `json:"notificationEnabled"`
		NotificationPath    string `json:"notificationPath"`
		IntervalMinutes     int    `json:"intervalMinutes"`
		Path                string `json:"path"`
	}
	if status, err := gateway.ReadJSONBody(r, maxBodyBytes, &input); err != nil {
		gateway.WriteJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	switch action {
	case "config/save":
		writeResult(w, map[string]bool{"ok": true}, backend.SaveConfig(input.Source))
	case "site/save":
		writeResult(w, map[string]bool{"ok": true}, backend.SaveSite(input.Name, input.Source))
	case "site/delete":
		writeResult(w, map[string]bool{"ok": true}, backend.DeleteSite(input.Name))
	case "site/enabled":
		if input.Enabled == nil {
			gateway.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "站点状态无效"})
			return
		}
		err := backend.SetSiteEnabled(input.Name, *input.Enabled)
		writeResult(w, map[string]any{"ok": true, "enabled": *input.Enabled}, err)
	case "reload":
		res, err := backend.Exclusive(func() (any, error) {
			if err := backend.Reload(); err != nil {
				return nil, err
			}
			return map[string]bool{"ok": true}, nil
		})
		writeResult(w, res, err)
	case "service/start":
		res, err := backend.Exclusive(func() (any, error) {
			if err := backend.Start(); err != nil {
				return nil, err
			}
			return map[string]bool{"ok": true}, nil
		})
		writeResult(w, res, err)
	case "service/stop":
		res, err := backend.Exclusive(func() (any, error) {
			if err := backend.Stop(); err != nil {
				return nil, err
			}
			return map[string]bool{"ok": true}, nil
		})
		writeResult(w, res, err)
	case "service/restart":
		res, err := backend.Exclusive(func() (any, error) {
			if err := backend.Restart(); err != nil {
				return nil, err
			}
			return map[string]bool{"ok": true}, nil
		})
		writeResult(w, res, err)
	case "version/activate":
		res, err := backend.ActivateVersion(input.Version)
		writeResult(w, res, err)
	case "version/check":
		res, err := backend.CheckOfficial(r.Context(), input.Channel)
		writeResult(w, res, err)
	case "version/install":
		res, err := backend.InstallOfficial(r.Context(), input.Channel)
		writeResult(w, res, err)
	case "version/remove":
		writeResult(w, map[string]bool{"ok": true}, backend.RemoveVersion(input.Version))
	case "notification/settings":
		err := backend.SetNotification(NotificationSettings{
			NotificationEnabled: input.NotificationEnabled,
			NotificationPath:    input.NotificationPath,
			IntervalMinutes:     input.IntervalMinutes,
		})
		writeResult(w, map[string]bool{"ok": true}, err)
	case "notification/test":
		res, err := backend.TestNotificationPath(input.Path)
		writeResult(w, res, err)
	case "notification/check":
		res, err := backend.CheckNotification()
		writeResult(w, res, err)
	default:
		gateway.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "未找到接口"})
	}
}

func writeResult(w http.ResponseWriter, value any, err error) {
	if err != nil {
		gateway.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	gateway.WriteJSON(w, http.StatusOK, value)
}
