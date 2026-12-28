package dnsmasq

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hpyer/fnos-apps/packages/go/privilege"
)

const (
	hostsMarker  = "# BEGIN dnsmasq-for-fnos hosts"
	hostsSnippet = "hosts.snippet"
)

var (
	helperNames      = []string{"setup-privileges", "dnsmasq-caps"}
	getcapCandidates = []string{"/usr/sbin/getcap", "/sbin/getcap", "/usr/bin/getcap", "/bin/getcap"}
	permissionHintRe = regexp.MustCompile(`(?i)permission denied|operation not permitted|failed to set capabilities|cannot set capabilities`)
	portInUseRe      = regexp.MustCompile(`(?i)address already in use`)
	addrUnavailRe    = regexp.MustCompile(`(?i)cannot assign requested address`)
	startupMarkerRe  = regexp.MustCompile(`(?i)started, version`)
	startupVersionRe = regexp.MustCompile(`(?i)started, version\s+([^\s,]+)`)
	dnsmasqLineRe    = regexp.MustCompile(`(?i)dnsmasq`)
)

// StartupFailure classifies a dnsmasq startup error into a user-friendly message.
type StartupFailure struct {
	Kind    string
	Message string
	Detail  string
}

// AuthOptions carries optional admin credentials for one-time privilege escalation.
type AuthOptions struct {
	Password string
	User     string
}

// StatusResponse is returned by GET /api/status and mutating operations.
type StatusResponse struct {
	Running           bool     `json:"running"`
	PID               int      `json:"pid"`
	StartedAt         int64    `json:"startedAt"`
	LastError         string   `json:"lastError"`
	DnsmasqVersion    string   `json:"dnsmasqVersion"`
	Settings          Settings `json:"settings"`
	Records           []Record `json:"records"`
	PlatformSupported bool     `json:"platformSupported"`
	LocalAddresses    []string `json:"localAddresses"`
	HelperReady       bool     `json:"helperReady"`
	Capability        *bool    `json:"capability"`
	CapabilityError   string   `json:"capabilityError"`
	HostsSyncActive   bool     `json:"hostsSyncActive"`
	HostsSyncError    string   `json:"hostsSyncError"`
}

// DiagnosticsResponse is returned by GET /api/diagnostics.
type DiagnosticsResponse struct {
	StatusResponse
	Binary       string `json:"binary"`
	BinaryExists bool   `json:"binaryExists"`
	ConfigPath   string `json:"configPath"`
	Config       string `json:"config"`
	HelperDir    string `json:"helperDir"`
	Platform     string `json:"platform"`
	Runtime      string `json:"node"`
	LogTail      string `json:"logTail"`
	LastOutput   string `json:"lastOutput"`
	HostsSnippet string `json:"hostsSnippet"`
}

// ConfigResponse is returned by GET /api/config.
type ConfigResponse struct {
	Settings Settings `json:"settings"`
	Records  []Record `json:"records"`
	Source   string   `json:"source"`
}

// ValidateResponse is returned by POST /api/config/validate.
type ValidateResponse struct {
	Valid bool   `json:"valid"`
	Path  string `json:"path,omitempty"`
	Error string `json:"error,omitempty"`
}

// Options configures Manager.
type Options struct {
	AppRoot             string
	Binary              string
	Run                 privilege.RunFunc
	Platform            string
	Arch                string
	PrivilegedHelperDir string
}

type managedChild struct {
	pid  int
	cmd  *exec.Cmd
	done chan struct{}
}

// Manager controls the embedded dnsmasq process, settings, records, privileges, and hosts sync.
type Manager struct {
	Root                string
	AppRoot             string
	Binary              string
	Run                 privilege.RunFunc
	Platform            string
	Arch                string
	PrivilegedHelperDir string
	Privilege           *privilege.Broker

	StateFile        string
	RecordsFile      string
	RuntimeDir       string
	ConfigFile       string
	PIDFile          string
	HostsSnippetFile string
	LogFile          string

	Settings        Settings
	Records         []Record
	LastError       string
	LastOutput      string
	StartedAt       int64
	HelperReady     bool
	Capability      *bool
	CapabilityError string
	HostsSyncActive bool
	HostsSyncError  string
	BinaryVersion   string

	opMu     sync.Mutex
	stateMu  sync.Mutex
	child    *managedChild
	closed   bool
	stopping bool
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
	if len(out) > 16000 {
		out = out[len(out)-16000:]
	}
	out = strings.TrimSpace(out)
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return "", errors.New("命令执行超时")
	}
	if err != nil {
		if out != "" {
			return "", errors.New(out)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("命令退出状态 %d", exitErr.ExitCode())
		}
		return "", err
	}
	return out, nil
}

func redactSecret(value, secret string) string {
	if secret == "" {
		return value
	}
	return strings.ReplaceAll(value, secret, "***")
}

func lastRelevantLine(output string) string {
	var all, matched []string
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		all = append(all, trimmed)
		if dnsmasqLineRe.MatchString(trimmed) {
			matched = append(matched, trimmed)
		}
	}
	if len(matched) > 0 {
		return matched[len(matched)-1]
	}
	if len(all) > 0 {
		return all[len(all)-1]
	}
	return ""
}

// DescribeStartupFailure converts dnsmasq stderr into an actionable message.
func DescribeStartupFailure(output string, code int) StartupFailure {
	detail := lastRelevantLine(output)
	if permissionHintRe.MatchString(output) {
		return StartupFailure{
			Kind:    "permission",
			Message: "dnsmasq 无法绑定 53 端口：缺少 CAP_NET_BIND_SERVICE 权限，请在诊断中初始化运行权限。",
			Detail:  detail,
		}
	}
	if portInUseRe.MatchString(output) {
		return StartupFailure{
			Kind:    "port",
			Message: "dnsmasq 无法启动：53 端口已被其他程序占用，请停止占用该端口的服务或调整监听地址。",
			Detail:  detail,
		}
	}
	if addrUnavailRe.MatchString(output) {
		return StartupFailure{
			Kind:    "address",
			Message: "dnsmasq 无法启动：监听地址不属于本机，请检查监听地址设置。",
			Detail:  detail,
		}
	}
	status := ""
	if code != 0 {
		status = fmt.Sprintf("（退出状态 %d）", code)
	}
	msg := "dnsmasq 启动失败" + status
	if detail != "" {
		msg += "：" + detail
	}
	return StartupFailure{Kind: "other", Message: msg, Detail: detail}
}

func localAddresses() []string {
	seen := make(map[string]struct{})
	result := []string{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return result
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			s := ip.String()
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				result = append(result, s)
			}
		}
	}
	return result
}

func randomHex() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func atomicWriteFile(file string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d-%s", file, os.Getpid(), randomHex())
	if err := os.WriteFile(tmp, content, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func atomicWriteJSON(file string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicWriteFile(file, data, 0o600)
}

// NewManager creates an uninitialized Dnsmasq Manager.
func NewManager(root string, opts Options) *Manager {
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
	helperDir := opts.PrivilegedHelperDir
	if helperDir == "" {
		helperDir = "/usr/local/lib/dnsmasq-for-fnos"
	}
	runtimeDir := filepath.Join(root, "runtime")
	return &Manager{
		Root:                root,
		AppRoot:             opts.AppRoot,
		Binary:              opts.Binary,
		Run:                 runner,
		Platform:            platform,
		Arch:                arch,
		PrivilegedHelperDir: helperDir,
		Privilege:           privilege.NewBroker(helperDir, runner),
		StateFile:           filepath.Join(root, "state.json"),
		RecordsFile:         filepath.Join(root, "records.json"),
		RuntimeDir:          runtimeDir,
		ConfigFile:          filepath.Join(runtimeDir, "dnsmasq.conf"),
		PIDFile:             filepath.Join(runtimeDir, "dnsmasq.pid"),
		HostsSnippetFile:    filepath.Join(runtimeDir, hostsSnippet),
		LogFile:             filepath.Join(root, "logs", "dnsmasq.log"),
		Settings:            DefaultSettings(),
		Records:             []Record{},
	}
}

// Init prepares directories, loads state/records, renders runtime config, and checks privilege state.
func (m *Manager) Init() error {
	for _, dir := range []string{m.Root, m.RuntimeDir, filepath.Join(m.Root, "logs")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	settings := DefaultSettings()
	if raw, err := os.ReadFile(m.StateFile); err == nil {
		_ = json.Unmarshal(raw, &settings)
	}
	validatedSettings, err := ValidateSettings(settings)
	if err != nil {
		return err
	}
	m.Settings = validatedSettings

	records := []Record{}
	if raw, err := os.ReadFile(m.RecordsFile); err == nil {
		_ = json.Unmarshal(raw, &records)
	}
	validatedRecords, err := NormalizeRecords(records)
	if err != nil {
		return err
	}
	m.Records = validatedRecords

	m.BinaryVersion = m.readBundledVersion()
	if err := m.writeRuntimeConfig(); err != nil {
		return err
	}
	m.refreshPrivilegeState()
	m.refreshHostsSyncState()
	if m.Settings.HostsSync {
		if !m.syncHostsSnippet(AuthOptions{}) && m.HostsSyncError == "" {
			m.HostsSyncError = "hosts 同步失败"
		}
	}
	return nil
}

func (m *Manager) readBundledVersion() string {
	if m.AppRoot == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(m.AppRoot, "dnsmasq-version"))
	if err != nil {
		return ""
	}
	ver := strings.TrimSpace(string(raw))
	if len(ver) > 32 {
		ver = ver[:32]
	}
	return ver
}

func (m *Manager) writeRuntimeConfig() error {
	conf, err := RenderConfig(m.Settings, m.Records, m.PIDFile)
	if err != nil {
		return err
	}
	return atomicWriteFile(m.ConfigFile, []byte(conf), 0o600)
}

// PlatformSupported reports whether dnsmasq can run on this OS/arch.
func (m *Manager) PlatformSupported() bool {
	if m.Platform != "linux" {
		return false
	}
	return m.Arch == "amd64" || m.Arch == "x64" || m.Arch == "arm64"
}

// Running reports whether the managed dnsmasq child process is alive.
func (m *Manager) Running() bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.child == nil {
		return false
	}
	select {
	case <-m.child.done:
		return false
	default:
		return true
	}
}

// SaveSettings validates, persists, renders config, and restarts if running.
func (m *Manager) SaveSettings(input Settings) (StatusResponse, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	input.HostsSync = m.Settings.HostsSync
	validated, err := ValidateSettings(input)
	if err != nil {
		return StatusResponse{}, err
	}
	m.Settings = validated
	if err := atomicWriteJSON(m.StateFile, m.Settings); err != nil {
		return StatusResponse{}, err
	}
	if err := m.writeRuntimeConfig(); err != nil {
		return StatusResponse{}, err
	}
	if m.Running() {
		if _, err := m.restartInternal(); err != nil {
			return StatusResponse{}, err
		}
	}
	return m.Status(), nil
}

// SaveRecords validates, persists, updates hosts snippet if enabled, and restarts if running.
func (m *Manager) SaveRecords(input []Record) (StatusResponse, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	validated, err := NormalizeRecords(input)
	if err != nil {
		return StatusResponse{}, err
	}
	m.Records = validated
	if err := atomicWriteJSON(m.RecordsFile, m.Records); err != nil {
		return StatusResponse{}, err
	}
	if err := m.writeRuntimeConfig(); err != nil {
		return StatusResponse{}, err
	}
	if m.Settings.HostsSync {
		m.syncHostsSnippet(AuthOptions{})
	}
	if m.Running() {
		if _, err := m.restartInternal(); err != nil {
			return StatusResponse{}, err
		}
	}
	return m.Status(), nil
}

// DeleteRecord removes the record at index.
func (m *Manager) DeleteRecord(index int) (StatusResponse, error) {
	if index < 0 || index >= len(m.Records) {
		return StatusResponse{}, fail("记录不存在", http.StatusNotFound)
	}
	next := make([]Record, 0, len(m.Records)-1)
	next = append(next, m.Records[:index]...)
	next = append(next, m.Records[index+1:]...)
	return m.SaveRecords(next)
}

// ValidateConfig writes runtime config and executes `dnsmasq --test`.
func (m *Manager) ValidateConfig() (ValidateResponse, error) {
	if err := m.writeRuntimeConfig(); err != nil {
		return ValidateResponse{}, err
	}
	if _, err := m.Run(context.Background(), m.Binary, []string{"--test", "--conf-file=" + m.ConfigFile}, 15*time.Second); err != nil {
		return ValidateResponse{Valid: false, Error: err.Error()}, nil
	}
	return ValidateResponse{Valid: true, Path: m.ConfigFile}, nil
}

func (m *Manager) helperFileReady(name string) bool {
	info, err := os.Stat(filepath.Join(m.PrivilegedHelperDir, name))
	if err != nil || info.IsDir() {
		return false
	}
	if info.Mode().Perm()&0o022 != 0 {
		return false
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
		return false
	}
	return true
}

func (m *Manager) helperFilesReady() bool {
	for _, name := range helperNames {
		if !m.helperFileReady(name) {
			return false
		}
	}
	return true
}

func (m *Manager) hostsHelperReady() bool {
	return m.helperFileReady("hosts-sync")
}

func (m *Manager) refreshHostsSyncState() bool {
	raw, err := os.ReadFile("/etc/hosts")
	active := err == nil && strings.Contains(string(raw), hostsMarker)
	m.HostsSyncActive = active
	return active
}

func (m *Manager) writeHostsSnippet() error {
	snippet, err := BuildHostsSnippet(m.Records)
	if err != nil {
		return err
	}
	return atomicWriteFile(m.HostsSnippetFile, []byte(snippet), 0o600)
}

func (m *Manager) syncHostsSnippet(auth AuthOptions) bool {
	if err := m.writeHostsSnippet(); err != nil {
		m.HostsSyncError = truncate(err.Error(), 300)
		return false
	}
	if !m.hostsHelperReady() {
		m.HostsSyncError = "hosts 同步 helper 未初始化"
		return false
	}
	_, err := m.Privilege.PrivilegedRun(context.Background(), filepath.Join(m.PrivilegedHelperDir, "hosts-sync"), []string{"apply", m.HostsSnippetFile}, privilege.RunOptions{
		Password: auth.Password,
		User:     auth.User,
	})
	if err != nil {
		m.HostsSyncError = truncate(redactSecret(err.Error(), auth.Password), 300)
		return false
	}
	m.HostsSyncActive = true
	m.HostsSyncError = ""
	return true
}

// SetHostsSync enables or disables syncing records into /etc/hosts via the root helper.
func (m *Manager) SetHostsSync(enabled bool, auth AuthOptions) (StatusResponse, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.closed {
		return StatusResponse{}, fail("管理服务正在停止", http.StatusServiceUnavailable)
	}
	if !m.PlatformSupported() {
		return StatusResponse{}, fail("当前系统不支持写入 NAS hosts", http.StatusConflict)
	}
	if enabled {
		if err := m.writeHostsSnippet(); err != nil {
			return StatusResponse{}, err
		}
		if !m.hostsHelperReady() {
			if auth.Password == "" {
				return StatusResponse{}, fail("运行权限未初始化，请输入管理员密码完成初始化", http.StatusForbidden)
			}
			if _, err := m.initializeServiceModeLocked(auth); err != nil {
				return StatusResponse{}, err
			}
		}
		if !m.syncHostsSnippet(auth) {
			msg := m.HostsSyncError
			if msg == "" {
				msg = "未知错误"
			}
			return StatusResponse{}, fail("同步 NAS hosts 失败："+msg, http.StatusForbidden)
		}
		m.Settings.HostsSync = true
	} else {
		if m.hostsHelperReady() {
			_, err := m.Privilege.PrivilegedRun(context.Background(), filepath.Join(m.PrivilegedHelperDir, "hosts-sync"), []string{"remove"}, privilege.RunOptions{
				Password: auth.Password,
				User:     auth.User,
			})
			if err != nil {
				status := http.StatusForbidden
				var pErr *privilege.PrivilegeError
				if errors.As(err, &pErr) && pErr.Status != 0 {
					status = pErr.Status
				}
				return StatusResponse{}, fail("移除 NAS hosts 同步失败："+redactSecret(err.Error(), auth.Password), status)
			}
		}
		m.Settings.HostsSync = false
		m.refreshHostsSyncState()
	}
	if err := atomicWriteJSON(m.StateFile, m.Settings); err != nil {
		return StatusResponse{}, err
	}
	return m.Status(), nil
}

func getcapBinary() string {
	for _, candidate := range getcapCandidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return "getcap"
}

func (m *Manager) readCapability() *bool {
	if !m.PlatformSupported() {
		return nil
	}
	out, err := m.Run(context.Background(), getcapBinary(), []string{m.Binary}, 5*time.Second)
	if err != nil {
		return nil
	}
	has := strings.Contains(out, "cap_net_bind_service")
	return &has
}

func (m *Manager) refreshPrivilegeState() {
	m.HelperReady = m.helperFilesReady()
	m.Capability = m.readCapability()
}

func (m *Manager) privilegedRun(helper string, args []string, opts privilege.RunOptions) (string, error) {
	out, err := m.Privilege.PrivilegedRun(context.Background(), helper, args, opts)
	if err != nil {
		status := http.StatusForbidden
		var pErr *privilege.PrivilegeError
		if errors.As(err, &pErr) && pErr.Status != 0 {
			status = pErr.Status
		}
		return "", fail(truncate(err.Error(), 400), status)
	}
	return out, nil
}

// InitializeServiceMode installs root helpers and sudoers rules, then applies CAP_NET_BIND_SERVICE.
func (m *Manager) InitializeServiceMode(auth AuthOptions) (StatusResponse, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	return m.initializeServiceModeLocked(auth)
}

func (m *Manager) initializeServiceModeLocked(auth AuthOptions) (StatusResponse, error) {
	if m.closed {
		return StatusResponse{}, fail("管理服务正在停止", http.StatusServiceUnavailable)
	}
	source := filepath.Join(m.AppRoot, "bin", "setup-privileges")
	info, err := os.Stat(source)
	if err != nil || info.IsDir() {
		return StatusResponse{}, fail("应用包缺少运行权限初始化脚本", http.StatusInternalServerError)
	}
	if _, err := m.privilegedRun(source, []string{m.AppRoot}, privilege.RunOptions{
		Password:          auth.Password,
		User:              auth.User,
		AllowPackageOwned: true,
	}); err != nil {
		status := http.StatusForbidden
		var appErr *AppError
		if errors.As(err, &appErr) {
			status = appErr.Status
		}
		return StatusResponse{}, fail("运行权限初始化失败："+redactSecret(err.Error(), auth.Password), status)
	}
	m.HelperReady = m.helperFilesReady()
	if !m.HelperReady {
		return StatusResponse{}, fail("运行权限初始化未生效：helper 未安装到系统目录，请检查管理员 sudo 权限", http.StatusForbidden)
	}
	if !m.ensureCapability(auth) {
		msg := "运行权限已初始化，但未能授予 53 端口能力"
		if m.CapabilityError != "" {
			msg += "：" + m.CapabilityError
		}
		return StatusResponse{}, fail(msg, http.StatusForbidden)
	}
	m.refreshPrivilegeState()
	if m.Settings.HostsSync {
		m.syncHostsSnippet(auth)
	}
	return m.Status(), nil
}

func (m *Manager) ensureCapability(auth AuthOptions) bool {
	if !m.helperFilesReady() {
		m.CapabilityError = "运行权限未初始化"
		return false
	}
	m.HelperReady = true
	_, err := m.Privilege.PrivilegedRun(context.Background(), filepath.Join(m.PrivilegedHelperDir, "dnsmasq-caps"), []string{"apply", m.Binary}, privilege.RunOptions{
		Password: auth.Password,
		User:     auth.User,
	})
	if err != nil {
		m.CapabilityError = truncate(redactSecret(err.Error(), auth.Password), 300)
		return false
	}
	ok := true
	m.Capability = &ok
	m.CapabilityError = ""
	return true
}

// ApplyCapability reapplies CAP_NET_BIND_SERVICE (initializing helpers first if password is supplied).
func (m *Manager) ApplyCapability(auth AuthOptions) (StatusResponse, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if !m.helperFilesReady() {
		if auth.Password != "" {
			return m.initializeServiceModeLocked(auth)
		}
		return StatusResponse{}, fail("运行权限未初始化，请输入管理员密码完成初始化", http.StatusForbidden)
	}
	if !m.ensureCapability(auth) {
		return StatusResponse{}, fail("授予 53 端口权限失败："+m.CapabilityError, http.StatusForbidden)
	}
	m.refreshPrivilegeState()
	return m.Status(), nil
}

// Start validates config and starts the dnsmasq foreground process.
func (m *Manager) Start() (StatusResponse, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	return m.startInternal()
}

type launchResult struct {
	ok      bool
	failure StartupFailure
}

func (m *Manager) launch() launchResult {
	cmd := exec.Command(m.Binary, "--keep-in-foreground", "--conf-file="+m.ConfigFile)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		msg := "dnsmasq 启动失败：" + err.Error()
		m.LastError = msg
		return launchResult{ok: false, failure: StartupFailure{Kind: "other", Message: msg}}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		msg := "dnsmasq 启动失败：" + err.Error()
		m.LastError = msg
		return launchResult{ok: false, failure: StartupFailure{Kind: "other", Message: msg}}
	}

	m.stateMu.Lock()
	m.StartedAt = time.Now().UnixMilli()
	m.LastError = ""
	m.LastOutput = ""
	m.stateMu.Unlock()

	if err := cmd.Start(); err != nil {
		msg := "dnsmasq 启动失败：" + err.Error()
		m.stateMu.Lock()
		m.LastError = msg
		m.LastOutput = tail("\ndnsmasq: "+err.Error()+"\n", 8192)
		m.stateMu.Unlock()
		return launchResult{ok: false, failure: DescribeStartupFailure(m.LastOutput, 0)}
	}

	proc := &managedChild{
		pid:  cmd.Process.Pid,
		cmd:  cmd,
		done: make(chan struct{}),
	}
	m.stateMu.Lock()
	m.child = proc
	m.stateMu.Unlock()

	startedCh := make(chan struct{}, 1)
	var exitCode int
	var bufMu sync.Mutex
	var buffer string
	var readWG sync.WaitGroup

	readStream := func(r io.Reader) {
		defer readWG.Done()
		chunk := make([]byte, 2048)
		for {
			n, readErr := r.Read(chunk)
			if n > 0 {
				text := string(chunk[:n])
				bufMu.Lock()
				buffer = tail(buffer+text, 8192)
				bufCopy := buffer
				bufMu.Unlock()

				m.stateMu.Lock()
				m.LastOutput = tail(m.LastOutput+text, 8192)
				if match := startupVersionRe.FindStringSubmatch(bufCopy); match != nil {
					m.BinaryVersion = truncate(match[1], 32)
				}
				m.stateMu.Unlock()

				appendLog(m.LogFile, text)
				if startupMarkerRe.MatchString(bufCopy) {
					select {
					case startedCh <- struct{}{}:
					default:
					}
				}
			}
			if readErr != nil {
				return
			}
		}
	}

	readWG.Add(2)
	go readStream(stdout)
	go readStream(stderr)

	go func() {
		readWG.Wait()
		waitErr := cmd.Wait()
		code := 0
		if waitErr != nil {
			code = 1
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				code = exitErr.ExitCode()
			}
		}
		exitCode = code

		m.stateMu.Lock()
		if m.child == proc {
			m.child = nil
		}
		if !m.closed && !m.stopping && code != 0 {
			m.LastError = DescribeStartupFailure(m.LastOutput, code).Message
		}
		m.stateMu.Unlock()
		close(proc.done)
	}()

	select {
	case <-startedCh:
		m.stateMu.Lock()
		m.LastError = ""
		m.stateMu.Unlock()
		return launchResult{ok: true}
	case <-proc.done:
		m.stateMu.Lock()
		out := m.LastOutput
		m.stateMu.Unlock()
		return launchResult{ok: false, failure: DescribeStartupFailure(out, exitCode)}
	case <-time.After(2 * time.Second):
		select {
		case <-proc.done:
			m.stateMu.Lock()
			out := m.LastOutput
			m.stateMu.Unlock()
			return launchResult{ok: false, failure: DescribeStartupFailure(out, exitCode)}
		default:
			m.stateMu.Lock()
			m.LastError = ""
			m.stateMu.Unlock()
			return launchResult{ok: true}
		}
	}
}

func (m *Manager) startInternal() (StatusResponse, error) {
	if m.Running() {
		return m.Status(), nil
	}
	if !m.PlatformSupported() {
		return StatusResponse{}, fail("当前系统或 CPU 架构不在支持范围内，请在 Linux x86_64/arm64 fnOS 上运行", http.StatusConflict)
	}
	validation, err := m.ValidateConfig()
	if err != nil {
		return StatusResponse{}, err
	}
	if !validation.Valid {
		return StatusResponse{}, fail("dnsmasq 配置校验失败："+validation.Error, http.StatusBadRequest)
	}
	m.refreshPrivilegeState()
	if m.HelperReady && (m.Capability == nil || !*m.Capability) {
		m.ensureCapability(AuthOptions{})
	}
	first := m.launch()
	if first.ok {
		return m.Status(), nil
	}
	if first.failure.Kind == "permission" && m.HelperReady {
		if m.ensureCapability(AuthOptions{}) {
			retry := m.launch()
			if retry.ok {
				return m.Status(), nil
			}
			m.stateMu.Lock()
			m.LastError = retry.failure.Message
			m.stateMu.Unlock()
			return StatusResponse{}, fail(retry.failure.Message, http.StatusInternalServerError)
		}
	}
	m.stateMu.Lock()
	m.LastError = first.failure.Message
	m.stateMu.Unlock()
	return StatusResponse{}, fail(first.failure.Message, http.StatusInternalServerError)
}

func (m *Manager) stopInternal() {
	m.stateMu.Lock()
	proc := m.child
	if proc == nil {
		m.stateMu.Unlock()
		return
	}
	m.stopping = true
	m.stateMu.Unlock()

	defer func() {
		m.stateMu.Lock()
		if m.child == proc {
			m.child = nil
		}
		m.stopping = false
		m.stateMu.Unlock()
	}()

	select {
	case <-proc.done:
		return
	default:
	}

	_ = syscall.Kill(proc.pid, syscall.SIGTERM)
	select {
	case <-proc.done:
		return
	case <-time.After(5 * time.Second):
	}
	_ = syscall.Kill(proc.pid, syscall.SIGKILL)
	select {
	case <-proc.done:
	case <-time.After(2 * time.Second):
	}
}

// Stop terminates the running dnsmasq process.
func (m *Manager) Stop() (StatusResponse, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.stopInternal()
	return m.Status(), nil
}

func (m *Manager) restartInternal() (StatusResponse, error) {
	m.stopInternal()
	return m.startInternal()
}

// Restart stops and starts dnsmasq.
func (m *Manager) Restart() (StatusResponse, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	return m.restartInternal()
}

// Close marks the manager closed and stops the child process.
func (m *Manager) Close() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.stateMu.Lock()
	m.closed = true
	m.stateMu.Unlock()
	m.stopInternal()
	return nil
}

// Status returns a snapshot of the current dnsmasq service state.
func (m *Manager) Status() StatusResponse {
	m.stateMu.Lock()
	running := false
	pid := 0
	if m.child != nil {
		select {
		case <-m.child.done:
		default:
			running = true
			pid = m.child.pid
		}
	}
	startedAt := m.StartedAt
	lastError := m.LastError
	ver := m.BinaryVersion
	m.stateMu.Unlock()

	records := m.Records
	if records == nil {
		records = []Record{}
	}
	return StatusResponse{
		Running:           running,
		PID:               pid,
		StartedAt:         startedAt,
		LastError:         lastError,
		DnsmasqVersion:    ver,
		Settings:          m.Settings,
		Records:           records,
		PlatformSupported: m.PlatformSupported(),
		LocalAddresses:    localAddresses(),
		HelperReady:       m.HelperReady,
		Capability:        m.Capability,
		CapabilityError:   m.CapabilityError,
		HostsSyncActive:   m.HostsSyncActive,
		HostsSyncError:    m.HostsSyncError,
	}
}

// Diagnostics returns detailed privilege, binary, config, and log diagnostics.
func (m *Manager) Diagnostics() (DiagnosticsResponse, error) {
	m.refreshPrivilegeState()
	info, err := os.Stat(m.Binary)
	binaryExists := err == nil && !info.IsDir()
	logBytes, _ := os.ReadFile(m.LogFile)
	cfgBytes, _ := os.ReadFile(m.ConfigFile)
	snippetBytes, _ := os.ReadFile(m.HostsSnippetFile)

	m.stateMu.Lock()
	lastOut := m.LastOutput
	m.stateMu.Unlock()

	return DiagnosticsResponse{
		StatusResponse: m.Status(),
		Binary:         m.Binary,
		BinaryExists:   binaryExists,
		ConfigPath:     m.ConfigFile,
		Config:         string(cfgBytes),
		HelperDir:      m.PrivilegedHelperDir,
		Platform:       fmt.Sprintf("%s/%s", m.Platform, m.Arch),
		Runtime:        runtime.Version(),
		LogTail:        tail(string(logBytes), 4000),
		LastOutput:     tail(lastOut, 4000),
		HostsSnippet:   string(snippetBytes),
	}, nil
}

// Config returns current settings, records, and rendered dnsmasq.conf source.
func (m *Manager) Config() (ConfigResponse, error) {
	src, _ := os.ReadFile(m.ConfigFile)
	records := m.Records
	if records == nil {
		records = []Record{}
	}
	return ConfigResponse{
		Settings: m.Settings,
		Records:  records,
		Source:   string(src),
	}, nil
}

func appendLog(file, text string) {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(text)
	_ = f.Chmod(0o600)
	_ = f.Close()
}

func tail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
