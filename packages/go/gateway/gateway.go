package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// DefaultCSP is the strict Content-Security-Policy for fnOS app webviews.
	DefaultCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'self'; base-uri 'none'; form-action 'none'"
)

var (
	digitsOnly = regexp.MustCompile(`^\d+$`)
	loginUser  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`)
)

// GatewayUser resolves the authoritative fnOS login username from gateway headers,
// falling back to /etc/passwd lookup by X-Trim-Userid only when the header is missing.
func GatewayUser(r *http.Request) string {
	header := r.Header.Get("X-Trim-Username")
	if len(header) > 64 {
		header = header[:64]
	}
	if loginUser.MatchString(header) {
		return header
	}
	uid := r.Header.Get("X-Trim-Userid")
	if digitsOnly.MatchString(uid) {
		if raw, err := os.ReadFile("/etc/passwd"); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				fields := strings.Split(line, ":")
				if len(fields) >= 3 && fields[2] == uid && loginUser.MatchString(fields[0]) {
					return fields[0]
				}
			}
		}
	}
	return header
}

// StaticContentTypes maps standard frontend asset filenames to HTTP Content-Type values.
var StaticContentTypes = map[string]string{
	"index.html": "text/html; charset=utf-8",
	"index.js":   "text/javascript; charset=utf-8",
	"index.css":  "text/css; charset=utf-8",
}

// WriteJSON writes a JSON response with standard no-store security headers.
func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// WriteStaticAsset serves a preloaded static file with strict security headers.
func WriteStaticAsset(w http.ResponseWriter, name string, data []byte, csp string) {
	if csp == "" {
		csp = DefaultCSP
	}
	if ct, ok := StaticContentTypes[name]; ok {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", csp)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// Authorize checks whether the incoming request is from an fnOS administrator
// (or local dev host when devAddr is non-empty) and not cross-site.
func Authorize(r *http.Request, devAddr string) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	if devAddr != "" {
		return r.Host == devAddr
	}
	return digitsOnly.MatchString(r.Header.Get("X-Trim-Userid")) && r.Header.Get("X-Trim-Isadmin") == "true"
}

// ReadJSONBody enforces Content-Type, byte limit, and decodes JSON into dst.
// An empty body is treated as `{}`.
func ReadJSONBody(r *http.Request, limit int64, dst any) (int, error) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return http.StatusUnsupportedMediaType, errors.New("需要 JSON 请求")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return http.StatusBadRequest, err
	}
	if int64(len(raw)) > limit {
		return http.StatusBadRequest, errors.New("请求内容过大")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return http.StatusBadRequest, err
	}
	return http.StatusOK, nil
}

// LoadAssets reads the specified asset filenames from dir into memory.
func LoadAssets(dir string, names []string) (map[string][]byte, error) {
	files := make(map[string][]byte, len(names))
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		files[name] = data
	}
	return files, nil
}

// ListenOptions configures the gateway HTTP server listener.
type ListenOptions struct {
	Socket            string
	DevPort           *int
	Handler           func(devAddr string) http.Handler
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
}

// Server wraps an HTTP server listening on either a Unix socket or local TCP port.
type Server struct {
	HTTP     *http.Server
	Listener net.Listener
	Socket   string
	Addr     string
}

// Listen starts an HTTP server on a Unix socket (mode 0660) or 127.0.0.1:<DevPort>.
func Listen(opts ListenOptions) (*Server, error) {
	if opts.Handler == nil {
		return nil, errors.New("handler is required")
	}
	readHeaderTimeout := opts.ReadHeaderTimeout
	if readHeaderTimeout == 0 {
		readHeaderTimeout = 10 * time.Second
	}
	readTimeout := opts.ReadTimeout
	if readTimeout == 0 {
		readTimeout = 30 * time.Second
	}

	var (
		ln      net.Listener
		devAddr string
		err     error
	)
	if opts.Socket != "" {
		_ = os.Remove(opts.Socket)
		ln, err = net.Listen("unix", opts.Socket)
		if err != nil {
			return nil, err
		}
		if err := os.Chmod(opts.Socket, 0o660); err != nil {
			ln.Close()
			_ = os.Remove(opts.Socket)
			return nil, err
		}
	} else {
		port := 0
		if opts.DevPort != nil {
			port = *opts.DevPort
		}
		ln, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return nil, err
		}
		devAddr = ln.Addr().String()
	}

	srv := &http.Server{
		Handler:           opts.Handler(devAddr),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return &Server{
		HTTP:     srv,
		Listener: ln,
		Socket:   opts.Socket,
		Addr:     ln.Addr().String(),
	}, nil
}

// Close gracefully shuts down the server and removes the Unix socket if present.
func (s *Server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.HTTP.Shutdown(ctx)
	if s.Socket != "" {
		_ = os.Remove(s.Socket)
	}
	return err
}
