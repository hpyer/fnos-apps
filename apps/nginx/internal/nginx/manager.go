package nginx

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hpyer/fnos-apps/packages/go/versioncheck"
)

var (
	siteNameRe     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}\.conf$`)
	versionNameRe  = regexp.MustCompile(`^[0-9][a-zA-Z0-9._-]{0,39}$`)
	userDirective  = regexp.MustCompile(`^[ \t]*user[ \t]+[a-z_][a-z0-9_-]*(?:[ \t]+[a-z_][a-z0-9_-]*)?[ \t]*;[ \t]*\r?\n`)
	httpBlockRe    = regexp.MustCompile(`(^|\n)[ \t]*http[ \t\r\n]*\{`)
	notifyTokenRe  = regexp.MustCompile(`^\d{8}T\d{6}Z-\d{1,12}$`)
	tempDirectives = [][2]string{
		{"client_body_temp_path", "client_body"},
		{"proxy_temp_path", "proxy"},
		{"fastcgi_temp_path", "fastcgi"},
		{"uwsgi_temp_path", "uwsgi"},
		{"scgi_temp_path", "scgi"},
	}
)

// NotificationSettings configures certificate renewal notification polling.
type NotificationSettings struct {
	NotificationEnabled bool   `json:"notificationEnabled"`
	NotificationPath    string `json:"notificationPath"`
	IntervalMinutes     int    `json:"intervalMinutes"`
}

// State is persisted in state.json under TRIM_PKGVAR.
type State struct {
	NotificationEnabled bool              `json:"notificationEnabled"`
	NotificationPath    string            `json:"notificationPath"`
	IntervalMinutes     int               `json:"intervalMinutes"`
	LastHandled         string            `json:"lastHandled"`
	LastHandledAt       string            `json:"lastHandledAt"`
	LastResult          string            `json:"lastResult"`
	Channel             string            `json:"channel"`
	ActiveVersion       string            `json:"activeVersion"`
	TrustedVersions     map[string]string `json:"trustedVersions"`
}

// StatusResponse is returned by GET /api/status.
type StatusResponse struct {
	Running       bool                 `json:"running"`
	ActiveVersion string               `json:"activeVersion"`
	Versions      []string             `json:"versions"`
	Channel       string               `json:"channel"`
	Sites         []string             `json:"sites"`
	DisabledSites []string             `json:"disabledSites"`
	Settings      NotificationSettings `json:"settings"`
	LastHandled   string               `json:"lastHandled"`
	LastHandledAt string               `json:"lastHandledAt"`
	LastResult    string               `json:"lastResult"`
}

// CheckOfficialResponse is returned by POST /api/version/check.
type CheckOfficialResponse struct {
	Version         string `json:"version"`
	PackageVersion  string `json:"packageVersion"`
	Channel         string `json:"channel"`
	Distribution    string `json:"distribution"`
	Installed       bool   `json:"installed"`
	UpdateAvailable bool   `json:"updateAvailable"`
}

// InstallOfficialResponse is returned by POST /api/version/install.
type InstallOfficialResponse struct {
	Version       string `json:"version"`
	Channel       string `json:"channel"`
	Installed     bool   `json:"installed,omitempty"`
	AutoActivated bool   `json:"autoActivated,omitempty"`
	Message       string `json:"message,omitempty"`
	Warning       string `json:"warning,omitempty"`
}

// ActivateResponse is returned by POST /api/version/activate.
type ActivateResponse struct {
	ActiveVersion string `json:"activeVersion"`
	Unchanged     bool   `json:"unchanged,omitempty"`
}

// TestPathResponse is returned by POST /api/notification/test.
type TestPathResponse struct {
	Created bool   `json:"created"`
	Message string `json:"message"`
}

// CheckNotifyResponse is returned by POST /api/notification/check.
type CheckNotifyResponse struct {
	Skipped  bool `json:"skipped,omitempty"`
	Reloaded bool `json:"reloaded,omitempty"`
}

// CommandRunner executes external commands with argument arrays (no shell).
type CommandRunner func(ctx context.Context, binary string, args []string, timeout time.Duration) (string, error)

// Options configures NginxManager.
type Options struct {
	ShareRoot  string
	Platform   string
	Arch       string
	Run        CommandRunner
	Repository Repository
}

// ManagedProcess tracks a running nginx child process.
type ManagedProcess struct {
	PID  int
	cmd  *exec.Cmd
	done chan struct{}
}

// Manager manages Nginx configuration, versions, lifecycle, and notifications.
type Manager struct {
	Root            string
	ShareRoot       string
	Platform        string
	Arch            string
	Run             CommandRunner
	Repository      Repository
	Sites           string
	Versions        string
	RuntimeVersions string
	Logs            string
	Temp            string
	Config          string
	StateFile       string
	PIDFile         string

	State          State
	Child          *ManagedProcess
	versionChecker *versioncheck.Checker[string, OfficialEntry]

	// Hooks overridable in tests.
	startFn  func() error
	stopFn   func() error
	reloadFn func() error

	opMu      sync.Mutex
	timerMu   sync.Mutex
	timerStop chan struct{}
}

// SiteName validates a safe site configuration filename ending in .conf.
func SiteName(value string) (string, error) {
	if !siteNameRe.MatchString(value) || strings.Contains(value, "..") {
		return "", errors.New("站点文件名必须是安全的 .conf 文件名")
	}
	return value, nil
}

// VersionName validates a safe version directory name.
func VersionName(value string) (string, error) {
	if !versionNameRe.MatchString(value) || strings.Contains(value, "..") {
		return "", errors.New("版本号格式无效")
	}
	return value, nil
}

// ValidateNotificationSettings validates notification settings input.
func ValidateNotificationSettings(input NotificationSettings) (NotificationSettings, error) {
	pathVal := strings.TrimSpace(input.NotificationPath)
	if input.IntervalMinutes < 1 || input.IntervalMinutes > 1440 {
		return NotificationSettings{}, errors.New("检查间隔须为 1–1440 分钟")
	}
	if pathVal != "" && (!filepath.IsAbs(pathVal) || strings.ContainsRune(pathVal, 0)) {
		return NotificationSettings{}, errors.New("通知文件须使用绝对路径")
	}
	if input.NotificationEnabled && pathVal == "" {
		return NotificationSettings{}, errors.New("启用通知前请填写文件路径")
	}
	return NotificationSettings{
		NotificationEnabled: input.NotificationEnabled,
		NotificationPath:    pathVal,
		IntervalMinutes:     input.IntervalMinutes,
	}, nil
}

// ServerOnly verifies that a site file only contains top-level server blocks.
func ServerOnly(source string) (string, error) {
	if strings.TrimSpace(source) == "" || len(source) > 262144 {
		return "", errors.New("配置内容为空或超过 256 KiB")
	}
	var clean strings.Builder
	clean.Grow(len(source))
	var quote byte
	comment := false
	for i := 0; i < len(source); i++ {
		c := source[i]
		if comment {
			if c == '\n' {
				comment = false
				clean.WriteByte('\n')
			}
			continue
		}
		if quote != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '#' {
			comment = true
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		clean.WriteByte(c)
		if c == '\\' && i+1 < len(source) {
			i++
			clean.WriteByte(source[i])
		}
	}
	depth := 0
	blocks := 0
	var top strings.Builder
	cleaned := clean.String()
	for i := 0; i < len(cleaned); i++ {
		c := cleaned[i]
		if c == '{' {
			if depth == 0 {
				if strings.TrimSpace(top.String()) != "server" {
					return "", errors.New("站点文件顶层只能包含 server 块")
				}
				blocks++
				top.Reset()
			}
			depth++
		} else if c == '}' {
			depth--
			if depth < 0 {
				return "", errors.New("配置大括号不匹配")
			}
		} else if depth == 0 {
			top.WriteByte(c)
		}
	}
	if quote != 0 || depth != 0 || strings.TrimSpace(top.String()) != "" || blocks == 0 {
		return "", errors.New("站点文件顶层只能包含完整的 server 块")
	}
	return source, nil
}

func randomID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func atomicWriteFile(file string, data []byte, mode os.FileMode) error {
	temp := fmt.Sprintf("%s.%s.tmp", file, randomID())
	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(temp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, file); err != nil {
		_ = os.Remove(temp)
		return err
	}
	return nil
}

func resolveBinary(binary string) string {
	if strings.ContainsRune(binary, os.PathSeparator) {
		return binary
	}
	if found, err := exec.LookPath(binary); err == nil {
		return found
	}
	for _, dir := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		candidate := filepath.Join(dir, binary)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return binary
}

func defaultCommandRunner(ctx context.Context, binary string, args []string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, resolveBinary(binary), args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := buf.String()
	if len(out) > 8192 {
		out = out[len(out)-8192:]
	}
	out = strings.TrimSpace(out)
	if err != nil {
		if out != "" {
			return "", errors.New(out)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("%s 退出状态 %d", binary, exitErr.ExitCode())
		}
		return "", err
	}
	return out, nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func pathExists(p string) (bool, error) {
	_, err := os.Lstat(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// NewManager creates an uninitialized NginxManager.
func NewManager(root string, opts Options) *Manager {
	shareRoot := opts.ShareRoot
	if shareRoot == "" {
		shareRoot = root
	}
	platform := opts.Platform
	if platform == "" {
		platform = runtime.GOOS
	}
	arch := opts.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	runner := opts.Run
	if runner == nil {
		runner = defaultCommandRunner
	}
	repo := opts.Repository
	if repo == nil {
		repo = NewOfficialRepository(platform, arch)
	}
	m := &Manager{
		Root:            root,
		ShareRoot:       shareRoot,
		Platform:        platform,
		Arch:            arch,
		Run:             runner,
		Repository:      repo,
		Sites:           filepath.Join(shareRoot, "sites"),
		Versions:        filepath.Join(shareRoot, "versions"),
		RuntimeVersions: filepath.Join(root, "runtime-versions"),
		Logs:            filepath.Join(shareRoot, "logs"),
		Temp:            filepath.Join(shareRoot, "temp"),
		Config:          filepath.Join(shareRoot, "nginx.conf"),
		StateFile:       filepath.Join(root, "state.json"),
		PIDFile:         filepath.Join(root, "nginx.pid"),
		State: State{
			NotificationEnabled: false,
			NotificationPath:    "",
			IntervalMinutes:     30,
			Channel:             "stable",
			TrustedVersions:     make(map[string]string),
		},
	}
	m.versionChecker = versioncheck.NewChecker(func(ctx context.Context, channel string) (OfficialEntry, error) {
		return m.Repository.Latest(ctx, channel)
	}, 0)
	return m
}

// Exclusive serializes mutating operations.
func (m *Manager) Exclusive(fn func() (any, error)) (any, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	return fn()
}

// Init prepares directories, loads state, migrates legacy layout, prepares config, and starts nginx if configured.
func (m *Manager) Init() error {
	if err := os.MkdirAll(m.Root, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(m.ShareRoot, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(m.RuntimeVersions, 0o700); err != nil {
		return err
	}
	if raw, err := os.ReadFile(m.StateFile); err == nil {
		if err := json.Unmarshal(raw, &m.State); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if m.State.TrustedVersions == nil {
		m.State.TrustedVersions = make(map[string]string)
	}
	if m.State.Channel == "" {
		m.State.Channel = "stable"
	}
	if m.State.IntervalMinutes == 0 {
		m.State.IntervalMinutes = 30
	}
	if err := m.migrateLegacy(); err != nil {
		return err
	}
	for _, dir := range []struct {
		p    string
		mode os.FileMode
	}{
		{m.Sites, 0o750},
		{m.Versions, 0o700},
		{m.Logs, 0o750},
	} {
		if err := os.MkdirAll(dir.p, dir.mode); err != nil {
			return err
		}
	}
	if err := m.EnsureTempDirectories(); err != nil {
		return err
	}
	if err := m.PrepareConfig(); err != nil {
		return err
	}
	if m.State.ActiveVersion != "" {
		if err := m.startImpl(); err != nil {
			m.State.LastResult = fmt.Sprintf("启动失败：%s", err.Error())
		}
	}
	m.Schedule()
	return nil
}

func (m *Manager) migrateLegacy() error {
	absRoot, _ := filepath.Abs(m.Root)
	absShare, _ := filepath.Abs(m.ShareRoot)
	if absRoot == absShare {
		return nil
	}
	oldVersions := filepath.Join(m.Root, "versions")
	if ok, err := pathExists(oldVersions); err != nil {
		return err
	} else if ok {
		entries, err := os.ReadDir(oldVersions)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			ver := entry.Name()
			if !versionNameRe.MatchString(ver) {
				continue
			}
			src := filepath.Join(oldVersions, ver, "nginx")
			if srcExists, err := pathExists(src); err != nil {
				return err
			} else if !srcExists {
				continue
			}
			if m.State.TrustedVersions[ver] == "" {
				hash, err := fileSHA256(src)
				if err != nil {
					return err
				}
				m.State.TrustedVersions[ver] = hash
			}
		}
		if err := m.SaveState(); err != nil {
			return err
		}
	}

	for _, name := range []string{"sites", "versions", "logs"} {
		src := filepath.Join(m.Root, name)
		dst := filepath.Join(m.ShareRoot, name)
		srcExists, err := pathExists(src)
		if err != nil {
			return err
		}
		if !srcExists {
			continue
		}
		dstExists, err := pathExists(dst)
		if err != nil {
			return err
		}
		if !dstExists {
			if err := os.Rename(src, dst); err != nil {
				return err
			}
			continue
		}
		items, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, item := range items {
			dstItem := filepath.Join(dst, item.Name())
			itemExists, err := pathExists(dstItem)
			if err != nil {
				return err
			}
			if !itemExists {
				if err := os.Rename(filepath.Join(src, item.Name()), dstItem); err != nil {
					return err
				}
			}
		}
		if err := os.Remove(src); err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, os.ErrExist) {
			// Ignore non-empty directory error when existing targets were preserved.
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) || !errors.Is(pathErr.Err, syscall.ENOTEMPTY) {
				return err
			}
		}
	}

	oldConf := filepath.Join(m.Root, "nginx.conf")
	oldConfExists, err := pathExists(oldConf)
	if err != nil {
		return err
	}
	newConfExists, err := pathExists(m.Config)
	if err != nil {
		return err
	}
	if oldConfExists && !newConfExists {
		if err := os.Rename(oldConf, m.Config); err != nil {
			return err
		}
	}
	return nil
}

// SaveState atomically persists state.json.
func (m *Manager) SaveState() error {
	data, err := json.MarshalIndent(m.State, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicWriteFile(m.StateFile, data, 0o600)
}

func (m *Manager) tempDirectiveLines() []string {
	lines := make([]string, 0, len(tempDirectives))
	for _, pair := range tempDirectives {
		lines = append(lines, fmt.Sprintf("  %s %s;", pair[0], filepath.Join(m.Temp, pair[1])))
	}
	return lines
}

// EnsureTempDirectories creates the temp root and per-module directories without following symlinks.
func (m *Manager) EnsureTempDirectories() error {
	if err := os.MkdirAll(m.Temp, 0o711); err != nil {
		return err
	}
	for _, pair := range tempDirectives {
		loc := filepath.Join(m.Temp, pair[1])
		if err := os.MkdirAll(loc, 0o700); err != nil {
			return err
		}
		fd, err := syscall.Open(loc, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		chmodErr := syscall.Fchmod(fd, 0o700)
		_ = syscall.Close(fd)
		if chmodErr != nil {
			return chmodErr
		}
	}
	return nil
}

// PrepareConfig creates nginx.conf if absent, or migrates legacy paths/directives.
func (m *Manager) PrepareConfig() error {
	raw, err := os.ReadFile(m.Config)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return m.writeDefaultConfig(m.Config, m.Sites)
		}
		return err
	}
	current := string(raw)
	updated := current
	absRoot, _ := filepath.Abs(m.Root)
	absShare, _ := filepath.Abs(m.ShareRoot)
	if absRoot != absShare {
		updated = strings.ReplaceAll(updated, m.Root+"/sites", m.ShareRoot+"/sites")
		updated = strings.ReplaceAll(updated, m.Root+"/logs", m.ShareRoot+"/logs")
	}
	updated = userDirective.ReplaceAllString(updated, "")

	var uncommentedLines []string
	for _, line := range strings.Split(updated, "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		uncommentedLines = append(uncommentedLines, line)
	}
	uncommented := strings.Join(uncommentedLines, "\n")

	var missing []string
	for _, line := range m.tempDirectiveLines() {
		directive := strings.Fields(line)[0]
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(directive) + `\s+`)
		if !re.MatchString(uncommented) {
			missing = append(missing, line)
		}
	}
	if len(missing) > 0 {
		if loc := httpBlockRe.FindStringIndex(updated); loc != nil {
			pos := strings.LastIndexByte(updated[loc[0]:loc[1]], '{') + loc[0] + 1
			updated = updated[:pos] + "\n" + strings.Join(missing, "\n") + updated[pos:]
		}
	}
	if updated != current {
		return atomicWriteFile(m.Config, []byte(updated), 0o600)
	}
	return nil
}

func (m *Manager) writeDefaultConfig(file, siteDirectory string) error {
	conf := fmt.Sprintf("pid %s;\nerror_log %s warn;\nworker_processes auto;\nevents { worker_connections 1024; }\nhttp {\n  access_log %s;\n%s\n  include %s/*.conf;\n}\n",
		m.PIDFile,
		filepath.Join(m.Logs, "error.log"),
		filepath.Join(m.Logs, "access.log"),
		strings.Join(m.tempDirectiveLines(), "\n"),
		siteDirectory,
	)
	return atomicWriteFile(file, []byte(conf), 0o600)
}

func (m *Manager) candidateConfig(siteDirectory string, current *string) (string, error) {
	var text string
	if current != nil {
		text = *current
	} else {
		raw, err := os.ReadFile(m.Config)
		if err != nil {
			return "", err
		}
		text = string(raw)
	}
	managedInclude := fmt.Sprintf("include %s/*.conf;", m.Sites)
	lines := strings.Split(text, "\n")
	idx := -1
	for i, line := range lines {
		code := line
		if hash := strings.IndexByte(code, '#'); hash >= 0 {
			code = code[:hash]
		}
		if strings.Contains(code, managedInclude) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", fmt.Errorf("主配置须保留 %s，才能校验站点文件", managedInclude)
	}
	lines[idx] = strings.Replace(lines[idx], managedInclude, fmt.Sprintf("include %s/*.conf;", siteDirectory), 1)
	return strings.Join(lines, "\n"), nil
}

// Binary returns the runtime executable path for version (defaults to activeVersion).
func (m *Manager) Binary(version string) (string, error) {
	if version == "" {
		version = m.State.ActiveVersion
	}
	if version == "" {
		return "", errors.New("请先安装并选择 Nginx 版本")
	}
	v, err := VersionName(version)
	if err != nil {
		return "", err
	}
	return filepath.Join(m.RuntimeVersions, v, "nginx"), nil
}

// EnsureRuntime verifies the version binary hash and copies it to the private runtime directory.
func (m *Manager) EnsureRuntime(version string) error {
	if _, err := VersionName(version); err != nil {
		return err
	}
	expected := m.State.TrustedVersions[version]
	if !sha256LowerRe.MatchString(expected) {
		return fmt.Errorf("版本 %s 缺少可信校验记录，请重新从官方下载安装", version)
	}
	src := filepath.Join(m.Versions, version, "nginx")
	srcHash, err := fileSHA256(src)
	if err != nil {
		return err
	}
	if srcHash != expected {
		return fmt.Errorf("版本 %s 的文件已变化，请重新从官方下载安装", version)
	}
	dir := filepath.Join(m.RuntimeVersions, version)
	target := filepath.Join(dir, "nginx")
	if ok, err := pathExists(target); err == nil && ok {
		if h, err := fileSHA256(target); err == nil && h == expected {
			return nil
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf("nginx-%s.tmp", randomID()))
	defer os.Remove(tmp)
	if err := copyFile(src, tmp); err != nil {
		return err
	}
	h, err := fileSHA256(tmp)
	if err != nil {
		return err
	}
	if h != expected {
		return fmt.Errorf("版本 %s 复制校验失败", version)
	}
	if err := os.Chmod(tmp, 0o700); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// Args returns the standard nginx command-line arguments.
func (m *Manager) Args(conf string) []string {
	if conf == "" {
		conf = m.Config
	}
	return []string{"-p", m.ShareRoot + "/", "-e", filepath.Join(m.Logs, "error.log"), "-c", conf}
}

// Validate runs `nginx -t` on conf using version (or activeVersion).
func (m *Manager) Validate(conf, version string) (string, error) {
	if err := m.EnsureTempDirectories(); err != nil {
		return "", err
	}
	bin, err := m.Binary(version)
	if err != nil {
		return "", err
	}
	args := append(m.Args(conf), "-t")
	return m.Run(context.Background(), bin, args, 15*time.Second)
}

// Status returns the current service, versions, sites, and notification status.
func (m *Manager) Status() (StatusResponse, error) {
	verEntries, err := os.ReadDir(m.Versions)
	if err != nil {
		return StatusResponse{}, err
	}
	versions := []string{}
	for _, e := range verEntries {
		if versionNameRe.MatchString(e.Name()) {
			versions = append(versions, e.Name())
		}
	}
	sort.Strings(versions)

	siteEntries, err := os.ReadDir(m.Sites)
	if err != nil {
		return StatusResponse{}, err
	}
	sites := []string{}
	disabledSites := []string{}
	for _, e := range siteEntries {
		name := e.Name()
		if siteNameRe.MatchString(name) {
			sites = append(sites, name)
		} else if strings.HasSuffix(name, ".disabled") {
			base := strings.TrimSuffix(name, ".disabled")
			if siteNameRe.MatchString(base) {
				disabledSites = append(disabledSites, base)
			}
		}
	}
	sort.Strings(sites)
	sort.Strings(disabledSites)

	return StatusResponse{
		Running:       m.Child != nil && processAlive(m.Child.PID),
		ActiveVersion: m.State.ActiveVersion,
		Versions:      versions,
		Channel:       m.State.Channel,
		Sites:         sites,
		DisabledSites: disabledSites,
		Settings: NotificationSettings{
			NotificationEnabled: m.State.NotificationEnabled,
			NotificationPath:    m.State.NotificationPath,
			IntervalMinutes:     m.State.IntervalMinutes,
		},
		LastHandled:   m.State.LastHandled,
		LastHandledAt: m.State.LastHandledAt,
		LastResult:    m.State.LastResult,
	}, nil
}

func (m *Manager) startImpl() error {
	if m.startFn != nil {
		return m.startFn()
	}
	return m.Start()
}

func (m *Manager) stopImpl() error {
	if m.stopFn != nil {
		return m.stopFn()
	}
	return m.Stop()
}

func (m *Manager) reloadImpl() error {
	if m.reloadFn != nil {
		return m.reloadFn()
	}
	return m.Reload()
}

// Start launches the managed nginx process in foreground mode.
func (m *Manager) Start() error {
	if m.Child != nil && processAlive(m.Child.PID) {
		return nil
	}
	if err := m.EnsureRuntime(m.State.ActiveVersion); err != nil {
		return err
	}
	if _, err := m.Validate(m.Config, ""); err != nil {
		return err
	}
	bin, err := m.Binary("")
	if err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(m.Logs, "process.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()

	args := append(m.Args(m.Config), "-g", "daemon off;")
	cmd := exec.Command(bin, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		return err
	}
	proc := &ManagedProcess{
		PID:  cmd.Process.Pid,
		cmd:  cmd,
		done: make(chan struct{}),
	}
	m.Child = proc
	go func() {
		_ = cmd.Wait()
		close(proc.done)
		if m.Child == proc {
			m.Child = nil
		}
	}()

	select {
	case <-proc.done:
		return errors.New("Nginx 启动后立即退出")
	case <-time.After(800 * time.Millisecond):
		if !processAlive(proc.PID) {
			return errors.New("Nginx 启动后立即退出")
		}
	}
	m.State.LastResult = "Nginx 已启动"
	return m.SaveState()
}

// Stop gracefully shuts down the running nginx process.
func (m *Manager) Stop() error {
	proc := m.Child
	if proc == nil {
		return nil
	}
	_ = syscall.Kill(proc.PID, syscall.SIGQUIT)
	for i := 0; i < 50 && processAlive(proc.PID); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if processAlive(proc.PID) {
		_ = syscall.Kill(proc.PID, syscall.SIGTERM)
		for i := 0; i < 20 && processAlive(proc.PID); i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if processAlive(proc.PID) {
		return errors.New("Nginx 停止超时")
	}
	if m.Child == proc {
		m.Child = nil
	}
	return nil
}

// Restart stops and starts the currently running nginx process.
func (m *Manager) Restart() error {
	if m.Child == nil || !processAlive(m.Child.PID) {
		return errors.New("Nginx 未运行")
	}
	if err := m.stopImpl(); err != nil {
		return err
	}
	return m.startImpl()
}

// Reload validates configuration and sends SIGHUP to the running nginx process.
func (m *Manager) Reload() error {
	if _, err := m.Validate(m.Config, ""); err != nil {
		return err
	}
	if m.Child == nil || !processAlive(m.Child.PID) {
		return errors.New("Nginx 未运行")
	}
	if err := syscall.Kill(m.Child.PID, syscall.SIGHUP); err != nil {
		return errors.New("无法向 Nginx 发送重载信号")
	}
	m.State.LastResult = fmt.Sprintf("已发送平滑重载信号：%s", time.Now().UTC().Format(time.RFC3339Nano))
	return m.SaveState()
}

// ReadConfig returns the contents of nginx.conf.
func (m *Manager) ReadConfig() (string, error) {
	data, err := os.ReadFile(m.Config)
	return string(data), err
}

// SaveConfig validates a candidate nginx.conf, atomically replaces it, and reloads if running.
func (m *Manager) SaveConfig(source string) error {
	_, err := m.Exclusive(func() (any, error) {
		if strings.TrimSpace(source) == "" || len(source) > 262144 {
			return nil, errors.New("主配置内容为空或超过 256 KiB")
		}
		previous, err := m.ReadConfig()
		if err != nil {
			return nil, err
		}
		candidateDir := filepath.Join(m.Root, "candidate-"+randomID())
		if err := os.MkdirAll(candidateDir, 0o700); err != nil {
			return nil, err
		}
		defer os.RemoveAll(candidateDir)

		candidateFile := filepath.Join(candidateDir, "nginx.conf")
		rendered, err := m.candidateConfig(m.Sites, &source)
		if err != nil {
			return nil, err
		}
		if err := atomicWriteFile(candidateFile, []byte(rendered), 0o600); err != nil {
			return nil, err
		}
		if _, err := m.Validate(candidateFile, ""); err != nil {
			return nil, err
		}
		if err := atomicWriteFile(m.Config, []byte(source), 0o600); err != nil {
			return nil, err
		}
		if m.Child != nil {
			if err := m.reloadImpl(); err != nil {
				_ = atomicWriteFile(m.Config, []byte(previous), 0o600)
				return nil, err
			}
		} else {
			m.State.LastResult = "已保存主配置，Nginx 未运行"
			if err := m.SaveState(); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	return err
}

type siteFileInfo struct {
	active   string
	inactive string
	enabled  bool
	disabled bool
	current  string
}

func (m *Manager) siteFiles(name string) (siteFileInfo, error) {
	validName, err := SiteName(name)
	if err != nil {
		return siteFileInfo{}, err
	}
	active := filepath.Join(m.Sites, validName)
	inactive := active + ".disabled"
	enabled, err := pathExists(active)
	if err != nil {
		return siteFileInfo{}, err
	}
	disabled, err := pathExists(inactive)
	if err != nil {
		return siteFileInfo{}, err
	}
	if enabled && disabled {
		return siteFileInfo{}, fmt.Errorf("站点 %s 同时存在启用和禁用文件", validName)
	}
	current := inactive
	if enabled {
		current = active
	}
	return siteFileInfo{active: active, inactive: inactive, enabled: enabled, disabled: disabled, current: current}, nil
}

func (m *Manager) validateSiteCandidate(name, source string) error {
	candidateDir := filepath.Join(m.Root, "candidate-"+randomID())
	candidateSites := filepath.Join(candidateDir, "sites")
	if err := os.MkdirAll(candidateSites, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(candidateDir)

	entries, err := os.ReadDir(m.Sites)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if siteNameRe.MatchString(e.Name()) {
			if err := copyFile(filepath.Join(m.Sites, e.Name()), filepath.Join(candidateSites, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := atomicWriteFile(filepath.Join(candidateSites, name), []byte(source), 0o600); err != nil {
		return err
	}
	conf, err := m.candidateConfig(candidateSites, nil)
	if err != nil {
		return err
	}
	candidateConf := filepath.Join(candidateDir, "nginx.conf")
	if err := atomicWriteFile(candidateConf, []byte(conf), 0o600); err != nil {
		return err
	}
	_, err = m.Validate(candidateConf, "")
	return err
}

// ListSite reads the contents of an enabled or disabled site file.
func (m *Manager) ListSite(name string) (string, error) {
	files, err := m.siteFiles(name)
	if err != nil {
		return "", err
	}
	if !files.enabled && !files.disabled {
		return "", errors.New("站点不存在")
	}
	data, err := os.ReadFile(files.current)
	return string(data), err
}

// SaveSite validates and saves a site configuration file.
func (m *Manager) SaveSite(name, source string) error {
	_, err := m.Exclusive(func() (any, error) {
		if _, err := SiteName(name); err != nil {
			return nil, err
		}
		if _, err := ServerOnly(source); err != nil {
			return nil, err
		}
		files, err := m.siteFiles(name)
		if err != nil {
			return nil, err
		}
		target := files.active
		if files.disabled {
			target = files.inactive
		}
		var previous *string
		if files.enabled || files.disabled {
			data, err := os.ReadFile(target)
			if err != nil {
				return nil, err
			}
			s := string(data)
			previous = &s
		}
		if err := m.validateSiteCandidate(name, source); err != nil {
			return nil, err
		}
		if err := atomicWriteFile(target, []byte(source), 0o600); err != nil {
			return nil, err
		}
		if !files.disabled && m.Child != nil {
			if err := m.reloadImpl(); err != nil {
				if previous == nil {
					_ = os.Remove(target)
				} else {
					_ = atomicWriteFile(target, []byte(*previous), 0o600)
				}
				return nil, err
			}
		}
		if m.Child == nil {
			m.State.LastResult = fmt.Sprintf("已保存 %s，Nginx 未运行", name)
			if err := m.SaveState(); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	return err
}

// DeleteSite removes a site configuration file and reloads nginx if it was enabled.
func (m *Manager) DeleteSite(name string) error {
	_, err := m.Exclusive(func() (any, error) {
		files, err := m.siteFiles(name)
		if err != nil {
			return nil, err
		}
		if !files.enabled && !files.disabled {
			return nil, errors.New("站点不存在")
		}
		old, err := os.ReadFile(files.current)
		if err != nil {
			return nil, err
		}
		if err := os.Remove(files.current); err != nil {
			return nil, err
		}
		if files.enabled && m.Child != nil {
			if err := m.reloadImpl(); err != nil {
				_ = atomicWriteFile(files.current, old, 0o600)
				return nil, err
			}
		}
		return nil, nil
	})
	return err
}

// SetSiteEnabled toggles a site between enabled (.conf) and disabled (.conf.disabled).
func (m *Manager) SetSiteEnabled(name string, enabled bool) error {
	_, err := m.Exclusive(func() (any, error) {
		files, err := m.siteFiles(name)
		if err != nil {
			return nil, err
		}
		if !files.enabled && !files.disabled {
			return nil, errors.New("站点不存在")
		}
		if files.enabled == enabled {
			return nil, nil
		}
		if enabled {
			raw, err := os.ReadFile(files.inactive)
			if err != nil {
				return nil, err
			}
			src, err := ServerOnly(string(raw))
			if err != nil {
				return nil, err
			}
			if err := m.validateSiteCandidate(name, src); err != nil {
				return nil, err
			}
		}
		from, to := files.active, files.inactive
		if enabled {
			from, to = files.inactive, files.active
		}
		if err := os.Rename(from, to); err != nil {
			return nil, err
		}
		if m.Child != nil {
			if err := m.reloadImpl(); err != nil {
				_ = os.Rename(to, from)
				return nil, err
			}
		}
		return nil, nil
	})
	return err
}

// CheckOfficial queries the official repository for the latest version on channel.
func (m *Manager) CheckOfficial(ctx context.Context, channel string) (CheckOfficialResponse, error) {
	if channel == "" {
		channel = m.State.Channel
	}
	if _, err := ChannelName(channel); err != nil {
		return CheckOfficialResponse{}, err
	}
	entry, err := m.versionChecker.CheckNow(ctx, channel)
	if err != nil {
		return CheckOfficialResponse{}, err
	}
	m.State.Channel = channel
	if err := m.SaveState(); err != nil {
		return CheckOfficialResponse{}, err
	}
	entries, err := os.ReadDir(m.Versions)
	if err != nil {
		return CheckOfficialResponse{}, err
	}
	installed := false
	for _, e := range entries {
		if e.Name() == entry.Version {
			installed = true
			break
		}
	}
	updateAvailable := m.State.ActiveVersion == "" || compareThreePart(entry.Version, m.State.ActiveVersion) > 0
	return CheckOfficialResponse{
		Version:         entry.Version,
		PackageVersion:  entry.PackageVersion,
		Channel:         channel,
		Distribution:    entry.Distribution,
		Installed:       installed,
		UpdateAvailable: updateAvailable,
	}, nil
}

// InstallOfficial downloads, verifies, extracts, and installs the latest official Nginx binary.
func (m *Manager) InstallOfficial(ctx context.Context, channel string) (InstallOfficialResponse, error) {
	res, err := m.Exclusive(func() (any, error) {
		if channel == "" {
			channel = m.State.Channel
		}
		if _, err := ChannelName(channel); err != nil {
			return nil, err
		}
		entry, err := m.Repository.Latest(ctx, channel)
		if err != nil {
			return nil, err
		}
		if _, err := VersionName(entry.Version); err != nil {
			return nil, err
		}
		directory := filepath.Join(m.Versions, entry.Version)
		if ok, err := pathExists(directory); err != nil {
			return nil, err
		} else if ok {
			if !sha256LowerRe.MatchString(m.State.TrustedVersions[entry.Version]) {
				if err := os.RemoveAll(directory); err != nil {
					return nil, err
				}
			} else {
				m.State.Channel = channel
				if err := m.SaveState(); err != nil {
					return nil, err
				}
				return InstallOfficialResponse{
					Version:   entry.Version,
					Channel:   channel,
					Installed: true,
					Message:   "该版本已安装",
				}, nil
			}
		}

		stage := filepath.Join(m.Root, "download-"+randomID())
		if err := os.MkdirAll(stage, 0o700); err != nil {
			return nil, err
		}
		defer os.RemoveAll(stage)

		pkgFile := filepath.Join(stage, "nginx.deb")
		if err := m.Repository.Download(ctx, entry, pkgFile); err != nil {
			return nil, err
		}
		extracted := filepath.Join(stage, "extracted")
		if err := os.MkdirAll(extracted, 0o700); err != nil {
			return nil, err
		}
		if _, err := m.Run(ctx, "dpkg-deb", []string{"-x", pkgFile, extracted}, 120*time.Second); err != nil {
			return nil, err
		}
		source := filepath.Join(extracted, "usr", "sbin", "nginx")
		if err := verifyELFArchitecture(source, m.Arch); err != nil {
			return nil, err
		}

		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, err
		}
		target := filepath.Join(directory, "nginx")
		rollbackInstall := func(cause error) (any, error) {
			delete(m.State.TrustedVersions, entry.Version)
			_ = os.RemoveAll(directory)
			_ = os.RemoveAll(filepath.Join(m.RuntimeVersions, entry.Version))
			return nil, cause
		}
		if err := copyFile(source, target); err != nil {
			return rollbackInstall(err)
		}
		if err := os.Chmod(target, 0o700); err != nil {
			return rollbackInstall(err)
		}
		actual, err := m.Run(ctx, target, []string{"-v"}, 15*time.Second)
		if err != nil {
			return rollbackInstall(err)
		}
		if !strings.Contains(actual, "nginx/"+entry.Version) {
			return rollbackInstall(errors.New("下载的 Nginx 版本与仓库信息不符"))
		}
		details, err := m.Run(ctx, target, []string{"-V"}, 15*time.Second)
		if err != nil {
			return rollbackInstall(err)
		}
		buildInfo := fmt.Sprintf("%s · %s · %s\n%s\n", entry.Channel, entry.PackageVersion, entry.Distribution, details)
		if err := atomicWriteFile(filepath.Join(directory, "build.txt"), []byte(buildInfo), 0o600); err != nil {
			return rollbackInstall(err)
		}
		hash, err := fileSHA256(target)
		if err != nil {
			return rollbackInstall(err)
		}
		m.State.TrustedVersions[entry.Version] = hash
		if err := m.EnsureRuntime(entry.Version); err != nil {
			return rollbackInstall(err)
		}

		m.State.Channel = channel
		if err := m.SaveState(); err != nil {
			return nil, err
		}
		if m.State.ActiveVersion == "" {
			if _, err := m.activateVersionNow(entry.Version); err != nil {
				m.State.LastResult = fmt.Sprintf("自动启用失败：%s", err.Error())
				_ = m.SaveState()
				return InstallOfficialResponse{
					Version:       entry.Version,
					Channel:       channel,
					AutoActivated: false,
					Warning:       fmt.Sprintf("版本已安装，但自动启用失败：%s", err.Error()),
				}, nil
			}
			return InstallOfficialResponse{
				Version:       entry.Version,
				Channel:       channel,
				AutoActivated: true,
				Message:       "官方版本已安装并自动启用",
			}, nil
		}
		return InstallOfficialResponse{
			Version:       entry.Version,
			Channel:       channel,
			AutoActivated: false,
			Message:       "官方版本已安装，可在已安装版本中启用",
		}, nil
	})
	if err != nil {
		return InstallOfficialResponse{}, err
	}
	return res.(InstallOfficialResponse), nil
}

func verifyELFArchitecture(path, arch string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 20)
	if _, err := io.ReadFull(f, head); err != nil {
		return errors.New("官方软件包中的二进制架构不匹配")
	}
	var expected uint16
	switch arch {
	case "amd64", "x64":
		expected = 62
	case "arm64":
		expected = 183
	default:
		return errors.New("官方软件包中的二进制架构不匹配")
	}
	if head[0] != 0x7f || head[1] != 'E' || head[2] != 'L' || head[3] != 'F' || head[4] != 2 || head[5] != 1 || binary.LittleEndian.Uint16(head[18:20]) != expected {
		return errors.New("官方软件包中的二进制架构不匹配")
	}
	return nil
}

func (m *Manager) activateVersionNow(version string) (ActivateResponse, error) {
	if _, err := VersionName(version); err != nil {
		return ActivateResponse{}, err
	}
	if m.State.ActiveVersion == version && m.Child != nil && processAlive(m.Child.PID) {
		return ActivateResponse{ActiveVersion: version, Unchanged: true}, nil
	}
	if err := m.EnsureRuntime(version); err != nil {
		return ActivateResponse{}, err
	}
	if _, err := m.Validate(m.Config, version); err != nil {
		return ActivateResponse{}, err
	}
	previous := m.State.ActiveVersion
	if err := m.stopImpl(); err != nil {
		return ActivateResponse{}, err
	}
	m.State.ActiveVersion = version
	if err := m.startImpl(); err != nil {
		m.State.ActiveVersion = previous
		_ = m.SaveState()
		if previous != "" {
			_ = m.startImpl()
		}
		return ActivateResponse{}, err
	}
	return ActivateResponse{ActiveVersion: version}, nil
}

// ActivateVersion switches the active Nginx version and restarts the process.
func (m *Manager) ActivateVersion(version string) (ActivateResponse, error) {
	res, err := m.Exclusive(func() (any, error) {
		return m.activateVersionNow(version)
	})
	if err != nil {
		return ActivateResponse{}, err
	}
	return res.(ActivateResponse), nil
}

// RemoveVersion deletes an inactive installed Nginx version.
func (m *Manager) RemoveVersion(version string) error {
	_, err := m.Exclusive(func() (any, error) {
		if _, err := VersionName(version); err != nil {
			return nil, err
		}
		if version == m.State.ActiveVersion {
			return nil, errors.New("不能删除正在使用的版本")
		}
		if err := os.RemoveAll(filepath.Join(m.Versions, version)); err != nil {
			return nil, err
		}
		if err := os.RemoveAll(filepath.Join(m.RuntimeVersions, version)); err != nil {
			return nil, err
		}
		delete(m.State.TrustedVersions, version)
		return nil, m.SaveState()
	})
	return err
}

// SetNotification updates notification polling settings and reschedules the timer.
func (m *Manager) SetNotification(input NotificationSettings) error {
	_, err := m.Exclusive(func() (any, error) {
		valid, err := ValidateNotificationSettings(input)
		if err != nil {
			return nil, err
		}
		m.State.NotificationEnabled = valid.NotificationEnabled
		m.State.NotificationPath = valid.NotificationPath
		m.State.IntervalMinutes = valid.IntervalMinutes
		if err := m.SaveState(); err != nil {
			return nil, err
		}
		m.Schedule()
		return nil, nil
	})
	return err
}

// TestNotificationPath verifies directory/file read-write permissions, creating a test file if absent.
func (m *Manager) TestNotificationPath(file string) (TestPathResponse, error) {
	if !filepath.IsAbs(file) || strings.ContainsRune(file, 0) {
		return TestPathResponse{}, errors.New("请使用绝对路径")
	}
	parent := filepath.Dir(file)
	probe := filepath.Join(parent, ".nginx-test-"+randomID())
	if err := func() error {
		defer os.Remove(probe)
		f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, writeErr := f.WriteString("test\n")
		closeErr := f.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
		data, err := os.ReadFile(probe)
		if err != nil || string(data) != "test\n" {
			return errors.New("测试文件读取失败")
		}
		return nil
	}(); err != nil {
		return TestPathResponse{}, err
	}

	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err == nil {
		defer f.Close()
		info, statErr := f.Stat()
		if statErr != nil {
			return TestPathResponse{}, statErr
		}
		if info.Size() > 4096 {
			return TestPathResponse{}, errors.New("通知文件过大")
		}
		if _, readErr := io.ReadAll(f); readErr != nil {
			return TestPathResponse{}, readErr
		}
		return TestPathResponse{Created: false, Message: "目录及通知文件可读写"}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return TestPathResponse{}, err
	}

	nf, err := os.OpenFile(file, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o664)
	if err != nil {
		return TestPathResponse{}, err
	}
	token := fmt.Sprintf("test:%d\n", time.Now().UnixMilli())
	if _, err := nf.WriteString(token); err != nil {
		_ = nf.Close()
		return TestPathResponse{}, err
	}
	if err := nf.Sync(); err != nil {
		_ = nf.Close()
		return TestPathResponse{}, err
	}
	if err := nf.Close(); err != nil {
		return TestPathResponse{}, err
	}
	readBack, err := os.ReadFile(file)
	if err != nil || string(readBack) != token {
		return TestPathResponse{}, errors.New("通知文件写入后读回不一致")
	}
	return TestPathResponse{Created: true, Message: "已创建通知文件，读写测试通过"}, nil
}

// Schedule starts or stops the periodic certificate notification checker.
func (m *Manager) Schedule() {
	m.timerMu.Lock()
	if m.timerStop != nil {
		close(m.timerStop)
		m.timerStop = nil
	}
	if !m.State.NotificationEnabled {
		m.timerMu.Unlock()
		return
	}
	stop := make(chan struct{})
	m.timerStop = stop
	interval := time.Duration(m.State.IntervalMinutes) * time.Minute
	m.timerMu.Unlock()

	check := func() {
		if _, err := m.CheckNotification(); err != nil {
			m.State.LastResult = fmt.Sprintf("通知检查失败：%s", err.Error())
			_ = m.SaveState()
		}
	}
	go func() {
		check()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				check()
			}
		}
	}()
}

// CheckNotification reads the notification file and reloads nginx if a new valid token is found.
func (m *Manager) CheckNotification() (CheckNotifyResponse, error) {
	res, err := m.Exclusive(func() (any, error) {
		if !m.State.NotificationEnabled || m.State.NotificationPath == "" {
			return CheckNotifyResponse{Skipped: true}, nil
		}
		info, err := os.Stat(m.State.NotificationPath)
		if err != nil {
			return nil, err
		}
		if info.Size() > 4096 {
			return nil, errors.New("通知文件过大")
		}
		raw, err := os.ReadFile(m.State.NotificationPath)
		if err != nil {
			return nil, err
		}
		token := strings.TrimSpace(string(raw))
		if token == "" || strings.HasPrefix(token, "test:") || token == m.State.LastHandled {
			return CheckNotifyResponse{Skipped: true}, nil
		}
		if !notifyTokenRe.MatchString(token) {
			return nil, errors.New("通知内容须为时间戳和进程号")
		}
		if err := m.reloadImpl(); err != nil {
			return nil, err
		}
		m.State.LastHandled = token
		m.State.LastHandledAt = time.Now().UTC().Format(time.RFC3339Nano)
		if err := m.SaveState(); err != nil {
			return nil, err
		}
		return CheckNotifyResponse{Reloaded: true}, nil
	})
	if err != nil {
		return CheckNotifyResponse{}, err
	}
	return res.(CheckNotifyResponse), nil
}

// Close stops the notification timer and shuts down the managed nginx process.
func (m *Manager) Close() error {
	m.timerMu.Lock()
	if m.timerStop != nil {
		close(m.timerStop)
		m.timerStop = nil
	}
	m.timerMu.Unlock()
	return m.stopImpl()
}
